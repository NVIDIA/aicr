// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package oci

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dockertypes "github.com/docker/cli/cli/config/types"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	ggcrremote "github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote"

	"aicr.run/pkg/defaults"
	apperrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

const dockerContentDigestHeader = "Docker-Content-Digest"

// manifestRequests counts the manifest requests other than PUT that a test
// registry receives, keyed by method and request path, and in all every
// request it receives, pings and pushes included.
type manifestRequests struct {
	mu     sync.Mutex
	counts map[string]int
	seen   chan struct{}
	all    atomic.Int64
}

func (m *manifestRequests) record(r *http.Request) {
	m.all.Add(1)
	if !strings.Contains(r.URL.Path, "/manifests/") || r.Method == http.MethodPut {
		return
	}
	m.mu.Lock()
	m.counts[r.Method+" "+r.URL.Path]++
	m.mu.Unlock()
	select {
	case m.seen <- struct{}{}:
	default:
	}
}

func (m *manifestRequests) count(method, repository, ref string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.counts[method+" /v2/"+repository+"/manifests/"+ref]
}

func (m *manifestRequests) total() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	total := 0
	for _, n := range m.counts {
		total += n
	}
	return total
}

func isManifestHead(r *http.Request) bool {
	return r.Method == http.MethodHead && strings.Contains(r.URL.Path, "/manifests/")
}

// receive returns the next value from ch, failing the test if none arrives
// within ten seconds.
func receive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

// startTestRegistry serves an in-memory registry, with wrap, when non-nil,
// placed in front of it. It returns the registry's host:port.
func startTestRegistry(t *testing.T, wrap func(http.Handler) http.Handler) (string, *manifestRequests, *httptest.Server) {
	t.Helper()
	requests := &manifestRequests{counts: map[string]int{}, seen: make(chan struct{}, 1)}
	handler := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	if wrap != nil {
		handler = wrap(handler)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.record(r)
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://"), requests, server
}

// testRetryAttempts is how many times a test resolver sends a request that
// keeps failing with a status it retries.
const testRetryAttempts = 3

// newTestImageResolver returns a resolver that reaches host over plain HTTP
// and retries without waiting. When isolateConfig is true it reads
// credentials from an empty Docker configuration. Otherwise the test must set
// DOCKER_CONFIG itself.
func newTestImageResolver(t *testing.T, host string, isolateConfig bool) *ImageResolver {
	t.Helper()
	if isolateConfig {
		t.Setenv("DOCKER_CONFIG", t.TempDir())
	}
	isolateRegistryCredentials(t)
	resolver := NewImageResolver(WithPlainHTTPHosts(host))
	resolver.remote = append(resolver.remote, ggcrremote.WithRetryBackoff(ggcrremote.Backoff{
		Duration: time.Millisecond, Factor: 1, Steps: testRetryAttempts}))
	return resolver
}

// isolateRegistryCredentials clears DOCKER_AUTH_CONFIG and points the Podman
// credential locations, which a resolver reads when there is no Docker
// configuration, at an empty directory.
func isolateRegistryCredentials(t *testing.T) {
	t.Helper()
	t.Setenv("DOCKER_AUTH_CONFIG", "")
	empty := t.TempDir()
	t.Setenv("REGISTRY_AUTH_FILE", filepath.Join(empty, "auth.json"))
	t.Setenv("XDG_RUNTIME_DIR", empty)
	t.Setenv("XDG_CONFIG_HOME", empty)
}

func pushTestContent(t *testing.T, server *httptest.Server, host, repository, mediaType string,
	content []byte, tag string) ociv1.Descriptor {

	t.Helper()
	repo, err := remote.NewRepository(host + "/" + repository)
	if err != nil {
		t.Fatalf("NewRepository() error = %v", err)
	}
	repo.PlainHTTP = server.TLS == nil
	repo.Client = server.Client()
	desc := ociv1.Descriptor{MediaType: mediaType, Digest: digest.FromBytes(content), Size: int64(len(content))}
	if tag == "" {
		err = repo.Push(t.Context(), desc, bytes.NewReader(content))
	} else {
		err = repo.PushReference(t.Context(), desc, bytes.NewReader(content), tag)
	}
	if err != nil {
		t.Fatalf("push %s to %s: %v", mediaType, repository, err)
	}
	return desc
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}
	return data
}

// pushTestImage pushes a single-platform image for arch and returns its
// manifest descriptor. An empty tag pushes the manifest by digest only.
func pushTestImage(t *testing.T, server *httptest.Server, host, repository, tag, arch string) ociv1.Descriptor {
	t.Helper()
	config := pushTestContent(t, server, host, repository, ociv1.MediaTypeImageConfig,
		[]byte(fmt.Sprintf(`{"architecture":%q,"os":"linux"}`, arch)), "")
	manifest := mustJSON(t, ociv1.Manifest{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociv1.MediaTypeImageManifest,
		Config:    config,
		Layers:    []ociv1.Descriptor{},
	})
	return pushTestContent(t, server, host, repository, ociv1.MediaTypeImageManifest, manifest, tag)
}

// pushTestIndex pushes a two-platform image and returns the index descriptor
// and the descriptors of its platform manifests.
func pushTestIndex(t *testing.T, server *httptest.Server, host, repository, tag string) (ociv1.Descriptor, []ociv1.Descriptor) {
	t.Helper()
	archs := []string{"amd64", "arm64"}
	platforms := make([]ociv1.Descriptor, 0, len(archs))
	for _, arch := range archs {
		desc := pushTestImage(t, server, host, repository, "", arch)
		desc.Platform = &ociv1.Platform{Architecture: arch, OS: "linux"}
		platforms = append(platforms, desc)
	}
	index := mustJSON(t, ociv1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociv1.MediaTypeImageIndex,
		Manifests: platforms,
	})
	return pushTestContent(t, server, host, repository, ociv1.MediaTypeImageIndex, index, tag), platforms
}

func TestImageResolverResolve(t *testing.T) {
	var accepts sync.Map
	host, requests, server := startTestRegistry(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isManifestHead(r) {
				accepts.Store(r.URL.Path, r.Header.Get("Accept"))
			}
			next.ServeHTTP(w, r)
		})
	})
	single := pushTestImage(t, server, host, "team/single", "v1", "amd64")
	latest := pushTestImage(t, server, host, "team/untagged", "latest", "amd64")
	index, platforms := pushTestIndex(t, server, host, "team/multi", "v2")
	pinned := digest.FromString("pinned elsewhere")

	tests := []struct {
		name      string
		ref       string
		want      digest.Digest
		wantPath  string
		wantHEADs int
	}{
		{name: "single-platform image", ref: host + "/team/single:v1", want: single.Digest,
			wantPath: "team/single:v1", wantHEADs: 1},
		{name: "multi-platform image resolves to its index", ref: host + "/team/multi:v2", want: index.Digest,
			wantPath: "team/multi:v2", wantHEADs: 1},
		{name: "untagged reference resolves latest", ref: host + "/team/untagged", want: latest.Digest,
			wantPath: "team/untagged:latest", wantHEADs: 1},
		{name: "digest only makes no request", ref: host + "/team/single@" + pinned.String(), want: pinned},
		{name: "tag and digest makes no request", ref: host + "/team/single:v1@" + pinned.String(), want: pinned},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolver := newTestImageResolver(t, host, true)
			before := requests.all.Load()
			got, err := resolver.Resolve(t.Context(), tt.ref)
			if err != nil {
				t.Fatalf("Resolve(%q) error = %v", tt.ref, err)
			}
			if got != tt.want.String() {
				t.Errorf("Resolve(%q) = %s, want %s", tt.ref, got, tt.want)
			}
			if tt.wantPath == "" {
				if n := requests.all.Load() - before; n != 0 {
					t.Errorf("Resolve(%q) made %d requests, want 0", tt.ref, n)
				}
				return
			}
			repository, tag, _ := strings.Cut(tt.wantPath, ":")
			if n := requests.count(http.MethodHead, repository, tag); n != tt.wantHEADs {
				t.Errorf("HEAD %s requests = %d, want %d", tt.wantPath, n, tt.wantHEADs)
			}
			if n := requests.count(http.MethodGet, repository, tag); n != 0 {
				t.Errorf("GET %s requests = %d, want 0", tt.wantPath, n)
			}
		})
	}

	for _, platform := range platforms {
		if platform.Digest == index.Digest {
			t.Fatalf("platform manifest %s shares the index digest", platform.Digest)
		}
	}
	// A registry that negotiates on Accept returns the index only when the
	// request offers the index types.
	accept, _ := accepts.Load("/v2/team/multi/manifests/v2")
	for _, mediaType := range []string{ociv1.MediaTypeImageIndex, "application/vnd.docker.distribution.manifest.list.v2+json"} {
		if !strings.Contains(fmt.Sprint(accept), mediaType) {
			t.Errorf("HEAD Accept = %q, want it to offer %s", accept, mediaType)
		}
	}
}

func TestParseImageReference(t *testing.T) {
	sum := digest.FromString("image").String()
	tests := []struct {
		name     string
		ref      string
		want     string
		wantHost string
		wantPath string
		wantErr  bool
	}{
		{name: "docker hub short name", ref: "busybox",
			want: "docker.io/library/busybox:latest", wantHost: "index.docker.io", wantPath: "library/busybox"},
		{name: "docker hub short name with tag", ref: "busybox:1.36",
			want: "docker.io/library/busybox:1.36", wantHost: "index.docker.io", wantPath: "library/busybox"},
		{name: "docker hub user repository", ref: "bitnami/kubectl:1.33",
			want: "docker.io/bitnami/kubectl:1.33", wantHost: "index.docker.io", wantPath: "bitnami/kubectl"},
		{name: "other registry", ref: "nvcr.io/nvidia/gpu-operator:v25.3.0",
			want: "nvcr.io/nvidia/gpu-operator:v25.3.0", wantHost: "nvcr.io", wantPath: "nvidia/gpu-operator"},
		{name: "registry with port and no tag", ref: "localhost:5000/team/app",
			want: "localhost:5000/team/app:latest", wantHost: "localhost:5000", wantPath: "team/app"},
		{name: "digest keeps no added tag", ref: "ghcr.io/org/app@" + sum,
			want: "ghcr.io/org/app@" + sum, wantHost: "ghcr.io", wantPath: "org/app"},
		{name: "tag and digest keeps the digest", ref: "ghcr.io/org/app:v1@" + sum,
			want: "ghcr.io/org/app@" + sum, wantHost: "ghcr.io", wantPath: "org/app"},
		{name: "empty", ref: "", wantErr: true},
		{name: "upper case repository", ref: "ghcr.io/Org/App:v1", wantErr: true},
		{name: "invalid tag", ref: "ghcr.io/org/app:bad tag", wantErr: true},
		{name: "truncated digest", ref: "ghcr.io/org/app@sha256:abc", wantErr: true},
		{name: "non-sha256 digest", ref: "ghcr.io/org/app@" + digest.SHA512.FromString("image").String(), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			named, err := parseImageReference(tt.ref)
			if tt.wantErr {
				errorstest.WantError(t, err, apperrors.ErrCodeInvalidRequest, fmt.Sprintf("%q", tt.ref))
				return
			}
			if err != nil {
				t.Fatalf("parseImageReference(%q) error = %v", tt.ref, err)
			}
			if named.String() != tt.want {
				t.Errorf("parseImageReference(%q) = %s, want %s", tt.ref, named, tt.want)
			}
			parsed, err := name.ParseReference(named.String())
			if err != nil {
				t.Fatalf("name.ParseReference(%q) error = %v", named, err)
			}
			repository := parsed.Context()
			if repository.RegistryStr() != tt.wantHost || repository.RepositoryStr() != tt.wantPath {
				t.Errorf("repository = %s/%s, want %s/%s",
					repository.RegistryStr(), repository.RepositoryStr(), tt.wantHost, tt.wantPath)
			}
		})
	}
}

func TestParseImageReferenceWithholdsCredential(t *testing.T) {
	_, err := parseImageReference("zuser:ZFAKESECRET@host.example/org/app:v1")
	errorstest.WantError(t, err, apperrors.ErrCodeInvalidRequest,
		`invalid image reference "(not shown because it can carry a credential)"`)
	if err != nil && strings.Contains(err.Error(), "ZFAKESECRET") {
		t.Errorf("error %q holds the credential", err)
	}
}

func TestImageResolverInvalidReferenceMakesNoRequest(t *testing.T) {
	host, requests, _ := startTestRegistry(t, nil)
	resolver := newTestImageResolver(t, host, true)
	ref := host + "/team/app:bad tag"
	_, err := resolver.Resolve(t.Context(), ref)
	errorstest.WantError(t, err, apperrors.ErrCodeInvalidRequest, ref)
	if n := requests.all.Load(); n != 0 {
		t.Errorf("requests = %d, want 0", n)
	}
}

func TestImageResolverResolveAllLooksUpEachImageOnce(t *testing.T) {
	host, requests, server := startTestRegistry(t, nil)
	image := pushTestImage(t, server, host, "team/app", "latest", "amd64")
	resolver := newTestImageResolver(t, host, true)

	refs := []string{
		host + "/team/app",
		host + "/team/missing:v1",
		host + "/team/app:latest",
		host + "/team/missing:v1",
		host + "/team/app",
	}
	results := resolver.ResolveAll(t.Context(), refs)
	if len(results) != len(refs) {
		t.Fatalf("ResolveAll() returned %d results, want %d", len(results), len(refs))
	}
	for i, result := range results {
		if result.Reference != refs[i] {
			t.Errorf("result %d reference = %q, want %q", i, result.Reference, refs[i])
		}
		if strings.Contains(refs[i], "missing") {
			errorstest.WantError(t, result.Err, apperrors.ErrCodeNotFound, host+"/team/missing:v1")
			continue
		}
		if result.Err != nil || result.Digest != image.Digest.String() {
			t.Errorf("result %d = %q, %v, want %s", i, result.Digest, result.Err, image.Digest)
		}
	}
	if n := requests.count(http.MethodHead, "team/app", "latest"); n != 1 {
		t.Errorf("HEAD team/app:latest requests = %d, want 1", n)
	}
	if n := requests.count(http.MethodHead, "team/missing", "v1"); n != 1 {
		t.Errorf("HEAD team/missing:v1 requests = %d, want 1", n)
	}

	// Each call asks the registry again.
	if _, err := resolver.Resolve(t.Context(), host+"/team/app:latest"); err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if n := requests.count(http.MethodHead, "team/app", "latest"); n != 2 {
		t.Errorf("HEAD team/app:latest requests after Resolve = %d, want 2", n)
	}
}

func TestImageResolverResolveAllKeepsOrderPastFailures(t *testing.T) {
	host, _, server := startTestRegistry(t, nil)
	first := pushTestImage(t, server, host, "team/first", "v1", "amd64")
	index, _ := pushTestIndex(t, server, host, "team/last", "v1")
	pinned := digest.FromString("pinned").String()
	resolver := newTestImageResolver(t, host, true)
	resolver.concurrency = 2

	refs := []string{
		host + "/team/first:v1",
		host + "/team/missing:v1",
		"not a reference",
		host + "/team/pinned@" + pinned,
		host + "/team/last:v1",
	}
	want := []struct {
		digest string
		code   apperrors.ErrorCode
	}{
		{digest: first.Digest.String()},
		{code: apperrors.ErrCodeNotFound},
		{code: apperrors.ErrCodeInvalidRequest},
		{digest: pinned},
		{digest: index.Digest.String()},
	}
	results := resolver.ResolveAll(t.Context(), refs)
	if len(results) != len(refs) {
		t.Fatalf("ResolveAll() returned %d results, want %d", len(results), len(refs))
	}
	for i, result := range results {
		if result.Reference != refs[i] {
			t.Errorf("result %d reference = %q, want %q", i, result.Reference, refs[i])
		}
		if want[i].code != "" {
			errorstest.WantReportedCode(t, result.Err, want[i].code)
			if result.Digest != "" {
				t.Errorf("result %d digest = %q, want empty", i, result.Digest)
			}
			continue
		}
		if result.Err != nil || result.Digest != want[i].digest {
			t.Errorf("result %d = %q, %v, want %s", i, result.Digest, result.Err, want[i].digest)
		}
	}
}

func TestImageResolverResolveAllBoundsConcurrency(t *testing.T) {
	var inFlight, peak atomic.Int64
	release := make(chan struct{})
	host, _, _ := startTestRegistry(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isManifestHead(r) {
				n := inFlight.Add(1)
				for {
					old := peak.Load()
					if n <= old || peak.CompareAndSwap(old, n) {
						break
					}
				}
				<-release
				inFlight.Add(-1)
			}
			next.ServeHTTP(w, r)
		})
	})
	resolver := newTestImageResolver(t, host, true)
	resolver.concurrency = 2

	refs := make([]string, 6)
	for i := range refs {
		refs[i] = fmt.Sprintf("%s/team/app:t%d", host, i)
	}
	done := make(chan []ImageDigest, 1)
	go func() { done <- resolver.ResolveAll(t.Context(), refs) }()

	deadline := time.Now().Add(10 * time.Second)
	for inFlight.Load() < int64(resolver.concurrency) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	// Give lookups past the limit time to reach the registry if nothing
	// holds them back.
	time.Sleep(100 * time.Millisecond)
	close(release)
	results := receive(t, done, "ResolveAll")

	if got := peak.Load(); got != int64(resolver.concurrency) {
		t.Errorf("peak concurrent lookups = %d, want %d", got, resolver.concurrency)
	}
	for i, result := range results {
		if result.Reference != refs[i] {
			t.Errorf("result %d reference = %q, want %q", i, result.Reference, refs[i])
		}
		errorstest.WantReportedCode(t, result.Err, apperrors.ErrCodeNotFound)
	}
}

func TestImageResolverErrors(t *testing.T) {
	status := func(code int) func(http.Handler) http.Handler {
		return func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(code)
			})
		}
	}
	blockManifests := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/manifests/") {
				<-r.Context().Done()
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	tokenRealmMissing := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/v2/":
				w.Header().Set("WWW-Authenticate",
					fmt.Sprintf(`Bearer realm="http://%s/auth/manifests/token",service="test"`, r.Host))
				w.WriteHeader(http.StatusUnauthorized)
			case strings.HasPrefix(r.URL.Path, "/auth/"):
				http.NotFound(w, r)
			default:
				next.ServeHTTP(w, r)
			}
		})
	}
	// go-containerregistry adds scope and service parameters to a token
	// request, so this realm's 404 answers a URL with a query.
	tokenRealmAtManifest := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/v2/":
				w.Header().Set("WWW-Authenticate",
					fmt.Sprintf(`Bearer realm="http://%s/v2/team/app/manifests/v1",service="test"`, r.Host))
				w.WriteHeader(http.StatusUnauthorized)
			case r.URL.RawQuery != "":
				http.NotFound(w, r)
			default:
				next.ServeHTTP(w, r)
			}
		})
	}
	redirectToMissing := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.Contains(r.URL.Path, "/manifests/"):
				http.Redirect(w, r, "/storage/missing", http.StatusTemporaryRedirect)
			case strings.HasPrefix(r.URL.Path, "/storage/"):
				http.NotFound(w, r)
			default:
				next.ServeHTTP(w, r)
			}
		})
	}
	// Rows with blocked set leave the manifest HEAD unanswered until the
	// lookup ends. They use go-containerregistry's default retry backoff, so a
	// retry after the context ends would take at least a second. Their
	// deadlines outlast the 300ms after which go-containerregistry tries plain
	// HTTP even while its HTTPS attempt is still pending, so the HEAD is sent
	// before they end.
	const blockedLimit = time.Second
	tests := []struct {
		name     string
		wrap     func(http.Handler) http.Handler
		closed   bool
		blocked  bool
		timeout  time.Duration
		deadline time.Duration
		cancel   bool
		wantCode apperrors.ErrorCode
	}{
		{name: "missing tag", wantCode: apperrors.ErrCodeNotFound},
		{name: "manifest redirected to a 404", wrap: redirectToMissing, wantCode: apperrors.ErrCodeNotFound},
		{name: "404 before the manifest request", wrap: status(http.StatusNotFound), wantCode: apperrors.ErrCodeUnavailable},
		{name: "404 from a token realm whose path names manifests", wrap: tokenRealmMissing,
			wantCode: apperrors.ErrCodeUnavailable},
		{name: "404 from a token realm at the manifest URL", wrap: tokenRealmAtManifest,
			wantCode: apperrors.ErrCodeUnavailable},
		{name: "401", wrap: status(http.StatusUnauthorized), wantCode: apperrors.ErrCodeUnauthorized},
		{name: "403", wrap: status(http.StatusForbidden), wantCode: apperrors.ErrCodeUnauthorized},
		{name: "429", wrap: status(http.StatusTooManyRequests), wantCode: apperrors.ErrCodeRateLimitExceeded},
		{name: "500", wrap: status(http.StatusInternalServerError), wantCode: apperrors.ErrCodeUnavailable},
		{name: "502", wrap: status(http.StatusBadGateway), wantCode: apperrors.ErrCodeUnavailable},
		{name: "unreachable registry", closed: true, wantCode: apperrors.ErrCodeUnavailable},
		{name: "lookup timeout", wrap: blockManifests, blocked: true, timeout: blockedLimit,
			wantCode: apperrors.ErrCodeTimeout},
		{name: "caller deadline", wrap: blockManifests, blocked: true, deadline: blockedLimit,
			wantCode: apperrors.ErrCodeTimeout},
		{name: "caller canceled during the manifest request", wrap: blockManifests, blocked: true, cancel: true,
			wantCode: apperrors.ErrCodeCanceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, requests, server := startTestRegistry(t, tt.wrap)
			if tt.closed {
				server.Close()
			}
			resolver := newTestImageResolver(t, host, true)
			if tt.blocked {
				resolver = NewImageResolver(WithPlainHTTPHosts(host))
			}
			if tt.timeout != 0 {
				resolver.timeout = tt.timeout
			}
			ctx := t.Context()
			if tt.deadline != 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tt.deadline)
				defer cancel()
			}
			var canceledAt atomic.Pointer[time.Time]
			if tt.cancel {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				defer cancel()
				go func() {
					select {
					case <-requests.seen:
						now := time.Now()
						canceledAt.Store(&now)
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			ref := host + "/team/app:v1"
			start := time.Now()
			got, err := resolver.Resolve(ctx, ref)
			// A retry would add its backoff after the context ends, so the
			// cancel row is timed from the cancel.
			if at := canceledAt.Load(); at != nil {
				start = *at
			}
			elapsed := time.Since(start)
			errorstest.WantError(t, err, tt.wantCode, ref)
			if got != "" {
				t.Errorf("Resolve() = %q, want empty", got)
			}
			if !tt.blocked {
				return
			}
			if n := requests.count(http.MethodHead, "team/app", "v1"); n != 1 {
				t.Errorf("HEAD requests = %d, want 1", n)
			}
			if n := requests.total(); n != 1 {
				t.Errorf("manifest requests = %d, want 1", n)
			}
			if limit := tt.timeout + tt.deadline + 800*time.Millisecond; elapsed >= limit {
				t.Errorf("Resolve() took %s, want under %s with no retry", elapsed, limit)
			}
		})
	}
}

func TestRegistryTag(t *testing.T) {
	tests := []struct {
		name           string
		ref            string
		plainHTTP      []string
		wantRegistry   string
		wantRepository string
		wantTag        string
		wantScheme     string
	}{
		{name: "uppercase single-label registry", ref: "REGISTRY/team/app:v1",
			wantRegistry: "REGISTRY", wantRepository: "team/app", wantTag: "v1", wantScheme: "https"},
		{name: "Docker Hub short name", ref: "busybox",
			wantRegistry: "index.docker.io", wantRepository: "library/busybox", wantTag: "latest", wantScheme: "https"},
		{name: "registry named for plain HTTP", ref: "registry.example:5000/team/app:v1",
			plainHTTP:    []string{"registry.example:5000"},
			wantRegistry: "registry.example:5000", wantRepository: "team/app", wantTag: "v1", wantScheme: "http"},
		{name: "registry not named for plain HTTP", ref: "registry.example:5000/team/app:v1",
			plainHTTP:    []string{"registry.example"},
			wantRegistry: "registry.example:5000", wantRepository: "team/app", wantTag: "v1", wantScheme: "https"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tagged, _, err := tagToResolve(tt.ref)
			if err != nil {
				t.Fatalf("tagToResolve(%q) error = %v", tt.ref, err)
			}
			tag, err := registryTag(tagged, tt.plainHTTP)
			if err != nil {
				t.Fatalf("registryTag(%q) error = %v", tt.ref, err)
			}
			if got := tag.RegistryStr(); got != tt.wantRegistry {
				t.Errorf("registry = %q, want %q", got, tt.wantRegistry)
			}
			if got := tag.RepositoryStr(); got != tt.wantRepository {
				t.Errorf("repository = %q, want %q", got, tt.wantRepository)
			}
			if got := tag.TagStr(); got != tt.wantTag {
				t.Errorf("tag = %q, want %q", got, tt.wantTag)
			}
			if got := tag.Scheme(); got != tt.wantScheme {
				t.Errorf("scheme = %q, want %q", got, tt.wantScheme)
			}
		})
	}
}

// installCredentialHelper makes the Docker configuration name a credential
// helper for host that records each run and then waits until released. It
// returns a function that counts the runs so far and one that releases every
// run, now and later. The test's cleanup releases them too and waits for a
// running one to exit.
func installCredentialHelper(t *testing.T, host string) (runs func() int, release func()) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake credential helper is a shell script")
	}
	isolateRegistryCredentials(t)
	helpers := t.TempDir()
	runsFile := filepath.Join(helpers, "runs")
	releaseFile := filepath.Join(helpers, "release")
	t.Setenv("AICR_TEST_HELPER_RUNS", runsFile)
	t.Setenv("AICR_TEST_HELPER_RELEASE", releaseFile)
	helper := filepath.Join(helpers, "docker-credential-aicr-test")
	// The wait gives up after about 30s, so a test that dies before releasing
	// the helper leaves no process behind.
	script := "#!/bin/sh\necho run >> \"$AICR_TEST_HELPER_RUNS\"\ni=0\n" +
		"while [ ! -e \"$AICR_TEST_HELPER_RELEASE\" ] && [ $i -lt 600 ]; do sleep 0.05; i=$((i + 1)); done\n"
	if err := os.WriteFile(helper, []byte(script), 0o755); err != nil { //nolint:gosec // test needs an executable stub
		t.Fatalf("write credential helper: %v", err)
	}
	t.Setenv("PATH", helpers+string(os.PathListSeparator)+os.Getenv("PATH"))
	config := t.TempDir()
	t.Setenv("DOCKER_CONFIG", config)
	writeTestFile(t, filepath.Join(config, "config.json"),
		[]byte(fmt.Sprintf(`{"credHelpers":{%q:"aicr-test"}}`, host)))
	release = func() {
		if err := os.WriteFile(releaseFile, nil, 0o600); err != nil {
			t.Errorf("release credential helper: %v", err)
		}
	}
	// Cleanups run in reverse, so this one waits for the helper to exit
	// before its directory, and the release file in it, are removed.
	t.Cleanup(func() {
		release()
		select {
		case credentialReads <- struct{}{}:
			<-credentialReads
		case <-time.After(5 * time.Second):
			t.Error("the credential helper did not exit after its release")
		}
	})
	runs = func() int {
		data, err := os.ReadFile(runsFile)
		if stderrors.Is(err, fs.ErrNotExist) {
			return 0
		}
		if err != nil {
			t.Fatalf("read credential helper runs: %v", err)
		}
		return strings.Count(string(data), "run\n")
	}
	return runs, release
}

func TestCredentialReadSkippedForEndedContext(t *testing.T) {
	const host = "registry.example.com"
	helperRuns, release := installCredentialHelper(t, host)
	release()
	target, err := name.NewRegistry(host)
	if err != nil {
		t.Fatalf("parse registry: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	keychain := &dockerKeychain{}
	// With both the free slot and ctx.Done ready, select picks at random, so
	// one attempt would miss a read started half the time.
	for range 50 {
		_, err := keychain.ResolveContext(ctx, target)
		errorstest.WantError(t, err, apperrors.ErrCodeCanceled, host)
	}
	// A read admitted before ctx ended checks it again before it starts.
	_, readErr := keychain.read(target, ctx.Err)
	errorstest.WantError(t, readErr, apperrors.ErrCodeCanceled, host)
	select {
	case credentialReads <- struct{}{}:
		<-credentialReads
	case <-time.After(5 * time.Second):
		t.Fatal("the credential slot was never released")
	}
	if n := helperRuns(); n != 0 {
		t.Errorf("credential helper ran %d times for an ended context, want 0", n)
	}
}

// endingContext is a context that ends once the file at ranFile exists. Its
// Err reports nil until then and context.Canceled after, and its Done closes
// when Err first sees the file, so a read that has already checked it finishes
// as though the context ended while it ran.
type endingContext struct {
	context.Context
	ranFile string
	done    chan struct{}
	once    sync.Once
}

func (c *endingContext) Done() <-chan struct{} { return c.done }

func (c *endingContext) Err() error {
	if _, err := os.Stat(c.ranFile); err != nil {
		return nil
	}
	c.once.Do(func() { close(c.done) })
	return context.Canceled
}

// TestCredentialReadFinishedAfterContextEnds checks that a credential read
// that succeeds after ctx has ended, which it does not check again once its
// helper runs, is not returned as a success.
func TestCredentialReadFinishedAfterContextEnds(t *testing.T) {
	const host = "registry.example.com"
	if runtime.GOOS == "windows" {
		t.Skip("the fake credential helper is a shell script")
	}
	isolateRegistryCredentials(t)
	helpers := t.TempDir()
	ranFile := filepath.Join(helpers, "ran")
	t.Setenv("AICR_TEST_HELPER_RAN", ranFile)
	script := "#!/bin/sh\ncat > /dev/null\n: > \"$AICR_TEST_HELPER_RAN\"\n" +
		"printf '{\"Username\":\"user\",\"Secret\":\"secret\"}'\n"
	helper := filepath.Join(helpers, "docker-credential-aicr-test-ends")
	if err := os.WriteFile(helper, []byte(script), 0o755); err != nil { //nolint:gosec // test needs an executable stub
		t.Fatalf("write credential helper: %v", err)
	}
	t.Setenv("PATH", helpers+string(os.PathListSeparator)+os.Getenv("PATH"))
	config := t.TempDir()
	t.Setenv("DOCKER_CONFIG", config)
	writeTestFile(t, filepath.Join(config, "config.json"), []byte(`{"credsStore":"aicr-test-ends"}`))
	target, err := name.NewRegistry(host)
	if err != nil {
		t.Fatalf("parse registry: %v", err)
	}
	ctx := &endingContext{Context: t.Context(), ranFile: ranFile, done: make(chan struct{})}
	auth, err := (&dockerKeychain{}).ResolveContext(ctx, target)
	errorstest.WantError(t, err, apperrors.ErrCodeCanceled, host)
	if auth != nil {
		t.Errorf("ResolveContext() authenticator = %v, want nil", auth)
	}
	if _, err := os.Stat(ranFile); err != nil {
		t.Errorf("credential helper did not run: %v", err)
	}
}

// TestDockerKeychainResolve checks that Resolve waits for the credential read
// slot, as ResolveContext does, and then returns the credentials
// ResolveContext returns.
func TestDockerKeychainResolve(t *testing.T) {
	const host = "registry.example.com"
	isolateRegistryCredentials(t)
	config := t.TempDir()
	t.Setenv("DOCKER_CONFIG", config)
	encoded := base64.StdEncoding.EncodeToString([]byte("user:secret"))
	writeTestFile(t, filepath.Join(config, "config.json"), []byte(`{"auths":{"`+host+`":{"auth":"`+encoded+`"}}}`))
	target, err := name.NewRegistry(host)
	if err != nil {
		t.Fatalf("parse registry: %v", err)
	}
	keychain := &dockerKeychain{}
	want, err := keychain.ResolveContext(t.Context(), target)
	if err != nil {
		t.Fatalf("ResolveContext() error = %v", err)
	}
	wantConfig, err := want.Authorization()
	if err != nil {
		t.Fatalf("ResolveContext() Authorization() error = %v", err)
	}
	if wantConfig.Username != "user" || wantConfig.Password != "secret" {
		t.Fatalf("ResolveContext() credential = %+v, want user:secret", wantConfig)
	}

	select {
	case credentialReads <- struct{}{}:
	case <-time.After(5 * time.Second):
		t.Fatal("credential read slot still held")
	}
	type resolved struct {
		auth authn.Authenticator
		err  error
	}
	done := make(chan resolved, 1)
	go func() {
		auth, resolveErr := keychain.Resolve(target)
		done <- resolved{auth: auth, err: resolveErr}
	}()
	select {
	case <-done:
		<-credentialReads
		t.Fatal("Resolve() returned while the credential read slot was held")
	case <-time.After(200 * time.Millisecond):
	}
	<-credentialReads
	var got resolved
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Resolve() did not return after the credential read slot was freed")
	}
	if got.err != nil {
		t.Fatalf("Resolve() error = %v", got.err)
	}
	gotConfig, err := got.auth.Authorization()
	if err != nil {
		t.Fatalf("Resolve() Authorization() error = %v", err)
	}
	if *gotConfig != *wantConfig {
		t.Errorf("Resolve() credential = %+v, want %+v", gotConfig, wantConfig)
	}
}

// TestReadAuthConfigReportsFailingPodmanHelper checks that a Podman auth
// file's failing helper for the registry fails the read with the step it
// failed in, and that the lookup warns and goes anonymous without logging
// what the helper wrote.
func TestReadAuthConfigReportsFailingPodmanHelper(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake credential helper is a shell script")
	}
	const host = "registry.example.com"
	const secret = "aicr-test-helper-secret"
	isolateRegistryCredentials(t)
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	helpers := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\ncat >/dev/null\nprintf '%%s' '{\"Username\":\"user\",\"Secret\":%q}'\nexit 1\n", secret)
	helper := filepath.Join(helpers, "docker-credential-aicr-test-failing")
	if err := os.WriteFile(helper, []byte(script), 0o755); err != nil { //nolint:gosec // test needs an executable stub
		t.Fatalf("write credential helper: %v", err)
	}
	t.Setenv("PATH", helpers+string(os.PathListSeparator)+os.Getenv("PATH"))
	authFile := filepath.Join(t.TempDir(), "auth.json")
	t.Setenv("REGISTRY_AUTH_FILE", authFile)
	writeTestFile(t, authFile, []byte(fmt.Sprintf(`{"credHelpers":{%q:"aicr-test-failing"}}`, host)))
	cf, found, err := loadCredentialConfig()
	if err != nil || !found {
		t.Fatalf("loadCredentialConfig() = %v, %v, want a configuration", found, err)
	}
	target, err := name.NewRepository(host + "/team/app")
	if err != nil {
		t.Fatalf("parse repository: %v", err)
	}
	_, err = readAuthConfig(cf, target, func() error { return nil })
	errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, "ask credential helper aicr-test-failing for "+host)

	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	auth, err := (&dockerKeychain{}).read(target, func() error { return nil })
	if err != nil || auth != authn.Anonymous {
		t.Errorf("read() = %v, %v, want anonymous", auth, err)
	}
	if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "registry="+host) {
		t.Errorf("read() logged no warning naming %s; logs:\n%s", host, logs.String())
	}
	if strings.Contains(logs.String(), secret) {
		t.Errorf("logs contain the credential helper's output:\n%s", logs.String())
	}
}

// TestReadAuthConfigKeepsRepositoryReadError checks that a failed read of the
// repository key is returned when the registry key holds no credential, so
// the lookup warns and goes anonymous, and that a registry credential is
// still used when it does, including one in DOCKER_AUTH_CONFIG when the
// default credsStore failed for the repository key.
func TestReadAuthConfigKeepsRepositoryReadError(t *testing.T) {
	const host = "registry.example.com"
	registryAuth := base64.StdEncoding.EncodeToString([]byte("registry-user:secret"))
	registryAuths := `{"` + host + `":{"auth":"` + registryAuth + `"}}`
	repositoryHelper := fmt.Sprintf(`"credHelpers":{%q:"aicr-test-missing-helper"}`, host+"/team/app")
	tests := []struct {
		name     string
		config   string
		env      string
		wantUser string
		wantErr  bool
	}{
		{name: "registry holds no credential", config: `{"auths":{},` + repositoryHelper + `}`, wantErr: true},
		{name: "registry holds a credential", config: `{"auths":` + registryAuths + `,` + repositoryHelper + `}`,
			wantUser: "registry-user"},
		{name: "failing credsStore with nothing in DOCKER_AUTH_CONFIG",
			config: `{"credsStore":"aicr-test-missing-helper"}`, wantErr: true},
		{name: "failing credsStore with the registry in DOCKER_AUTH_CONFIG",
			config: `{"credsStore":"aicr-test-missing-helper"}`, env: `{"auths":` + registryAuths + `}`,
			wantUser: "registry-user"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateRegistryCredentials(t)
			dir := t.TempDir()
			t.Setenv("DOCKER_CONFIG", dir)
			t.Setenv("DOCKER_AUTH_CONFIG", tt.env)
			writeTestFile(t, filepath.Join(dir, "config.json"), []byte(tt.config))
			cf, found, err := loadCredentialConfig()
			if err != nil || !found {
				t.Fatalf("loadCredentialConfig() = %v, %v, want a configuration", found, err)
			}
			target, err := name.NewRepository(host + "/team/app")
			if err != nil {
				t.Fatalf("parse repository: %v", err)
			}
			got, err := readAuthConfig(cf, target, func() error { return nil })
			if tt.wantErr {
				errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, "read the repository credential")
				var logs bytes.Buffer
				previousLogger := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
				t.Cleanup(func() { slog.SetDefault(previousLogger) })
				auth, readErr := (&dockerKeychain{}).read(target, func() error { return nil })
				if readErr != nil || auth != authn.Anonymous {
					t.Errorf("read() = %v, %v, want anonymous", auth, readErr)
				}
				if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "registry="+host) {
					t.Errorf("read() logged no warning naming %s; logs:\n%s", host, logs.String())
				}
				return
			}
			if err != nil || got.Username != tt.wantUser {
				t.Errorf("readAuthConfig() = %q, %v, want %q", got.Username, err, tt.wantUser)
			}
		})
	}
}

func TestImageResolverStopsWaitingForCredentialHelper(t *testing.T) {
	host, requests, _ := startTestRegistry(t, nil)
	helperRuns, release := installCredentialHelper(t, host)
	ref := host + "/team/app:v1"
	waiting := newTestImageResolver(t, host, false)
	resolver := newTestImageResolver(t, host, false)
	resolver.timeout = 100 * time.Millisecond

	// A lookup with no deadline of its own holds the credential read until
	// its helper has started, so the lookups below wait behind a running
	// helper however late their own reads are scheduled.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first := make(chan error, 1)
	go func() {
		_, err := waiting.Resolve(ctx, ref)
		first <- err
	}()
	for deadline := time.Now().Add(10 * time.Second); helperRuns() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the credential helper never started")
		}
	}
	cancel()
	errorstest.WantError(t, receive(t, first, "the first lookup to return"),
		apperrors.ErrCodeCanceled, "read registry credentials for "+host)

	for i := range 2 {
		start := time.Now()
		_, err := resolver.Resolve(t.Context(), ref)
		elapsed := time.Since(start)
		errorstest.WantError(t, err, apperrors.ErrCodeTimeout, "read registry credentials for "+host)
		if err != nil && !strings.Contains(err.Error(), ref) {
			t.Errorf("error %q does not name %s", err, ref)
		}
		if elapsed >= time.Second {
			t.Errorf("lookup %d took %s, want it to stop waiting at its timeout", i, elapsed)
		}
	}
	if n := requests.all.Load(); n != 0 {
		t.Errorf("requests = %d, want 0", n)
	}

	// Once the helper exits, a lookup that already returned must not start
	// another one.
	release()
	select {
	case credentialReads <- struct{}{}:
		<-credentialReads
	case <-time.After(5 * time.Second):
		t.Fatal("the credential read never finished")
	}
	for deadline := time.Now().Add(500 * time.Millisecond); time.Now().Before(deadline); {
		if n := helperRuns(); n > 1 {
			t.Fatalf("credential helper ran %d times, want 1", n)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if n := helperRuns(); n != 1 {
		t.Errorf("credential helper ran %d times, want 1", n)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestHTTPSOnlyMatchesHostAsWritten(t *testing.T) {
	tests := []struct {
		name        string
		listed      string
		url         string
		wantRefused bool
	}{
		{name: "host without a port listed without one", listed: "registry.local",
			url: "http://registry.local/v2/"},
		{name: "host without a port listed with the default port", listed: "registry.local:80",
			url: "http://registry.local/v2/", wantRefused: true},
		{name: "host with a port", listed: "localhost:5000", url: "http://localhost:5000/v2/"},
		{name: "unlisted host", listed: "localhost:5000", url: "http://registry.local/v2/", wantRefused: true},
		{name: "HTTPS to an unlisted host", listed: "localhost:5000", url: "https://registry.local/v2/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reached := false
			next := roundTripFunc(func(*http.Request) (*http.Response, error) {
				reached = true
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			})
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tt.url, nil)
			if err != nil {
				t.Fatalf("NewRequest() error = %v", err)
			}
			resp, err := httpsOnly{next: next, plainHTTP: []string{tt.listed}}.RoundTrip(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if tt.wantRefused {
				errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, "refusing plain HTTP")
			} else if err != nil {
				t.Fatalf("RoundTrip() error = %v", err)
			}
			if reached == tt.wantRefused {
				t.Errorf("request reached the transport = %t, want %t", reached, !tt.wantRefused)
			}
		})
	}
}

func TestImageResolverRetries(t *testing.T) {
	tests := []struct {
		name      string
		failures  int32
		status    int
		wantCode  apperrors.ErrorCode
		wantHEADs int
	}{
		{name: "transient failure", failures: 1, status: http.StatusServiceUnavailable, wantHEADs: 2},
		{name: "rate limited throughout", failures: testRetryAttempts, status: http.StatusTooManyRequests,
			wantCode: apperrors.ErrCodeRateLimitExceeded, wantHEADs: testRetryAttempts},
		{name: "not found is not retried", failures: testRetryAttempts, status: http.StatusNotFound,
			wantCode: apperrors.ErrCodeNotFound, wantHEADs: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var failed atomic.Int32
			host, requests, server := startTestRegistry(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if isManifestHead(r) && failed.Add(1) <= tt.failures {
						w.WriteHeader(tt.status)
						return
					}
					next.ServeHTTP(w, r)
				})
			})
			image := pushTestImage(t, server, host, "team/app", "v1", "amd64")
			ref := host + "/team/app:v1"
			got, err := newTestImageResolver(t, host, true).Resolve(t.Context(), ref)
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, ref)
			} else if err != nil || got != image.Digest.String() {
				t.Fatalf("Resolve() = %q, %v, want %s", got, err, image.Digest)
			}
			if n := requests.count(http.MethodHead, "team/app", "v1"); n != tt.wantHEADs {
				t.Errorf("HEAD requests = %d, want %d", n, tt.wantHEADs)
			}
		})
	}
}

// headStatusesBeforeFailure names each way a test's manifest HEADs can start
// before they fail, from the first HEAD or after one 503. The resolver
// retries a 503, which marks the HEAD answered, so only the shape of the
// final error keeps the lookup from sending a GET.
var headStatusesBeforeFailure = []struct {
	name   string
	status int
}{
	{name: "first HEAD"},
	{name: "HEAD after a 503", status: http.StatusServiceUnavailable},
}

func TestImageResolverDroppedConnectionMakesNoGet(t *testing.T) {
	for _, before := range headStatusesBeforeFailure {
		t.Run(before.name, func(t *testing.T) {
			var heads atomic.Int32
			host, requests, _ := startTestRegistry(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !isManifestHead(r) {
						next.ServeHTTP(w, r)
						return
					}
					if heads.Add(1) == 1 && before.status != 0 {
						w.WriteHeader(before.status)
						return
					}
					conn, _, err := http.NewResponseController(w).Hijack()
					if err != nil {
						t.Errorf("Hijack() error = %v", err)
						return
					}
					_ = conn.Close()
				})
			})
			ref := host + "/team/app:v1"
			_, err := newTestImageResolver(t, host, true).Resolve(t.Context(), ref)
			errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, ref)
			if n := requests.count(http.MethodHead, "team/app", "v1"); n == 0 {
				t.Errorf("HEAD requests = 0, want at least 1")
			}
			if n := requests.count(http.MethodGet, "team/app", "v1"); n != 0 {
				t.Errorf("GET requests = %d, want 0", n)
			}
		})
	}
}

func TestImageResolverRefusesUnlistedPlainHTTP(t *testing.T) {
	host, requests, server := startTestRegistry(t, nil)
	pushTestImage(t, server, host, "team/app", "v1", "amd64")
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	isolateRegistryCredentials(t)
	resolver := NewImageResolver()
	ref := host + "/team/app:v1"
	before := requests.all.Load()
	_, err := resolver.Resolve(t.Context(), ref)
	errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, ref)
	if n := requests.all.Load() - before; n != 0 {
		t.Errorf("requests = %d, want 0", n)
	}
}

// TestImageResolverReachesUnlistedLoopbackRegistryOverHTTPS checks that an
// unlisted loopback registry resolves over HTTPS alone. Its ping takes longer
// than the 300ms after which a plain HTTP attempt would otherwise start.
func TestImageResolverReachesUnlistedLoopbackRegistryOverHTTPS(t *testing.T) {
	requests := &manifestRequests{counts: map[string]int{}, seen: make(chan struct{}, 1)}
	handler := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" && r.Method == http.MethodGet {
			time.Sleep(400 * time.Millisecond)
		}
		requests.record(r)
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	host := strings.TrimPrefix(server.URL, "https://")
	if registry, err := name.NewRegistry(host); err != nil || registry.Scheme() != "http" {
		t.Fatalf("go-containerregistry no longer tries plain HTTP for %s on its own, so this test proves nothing", host)
	}
	image := pushTestImage(t, server, host, "team/app", "v1", "amd64")
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	isolateRegistryCredentials(t)

	var plainHTTP atomic.Int32
	trusted := server.Client().Transport
	resolver := NewImageResolver(func(r *ImageResolver) {
		r.base = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Scheme != "https" {
				plainHTTP.Add(1)
			}
			return trusted.RoundTrip(req)
		})
	})
	ref := host + "/team/app:v1"
	got, err := resolver.Resolve(t.Context(), ref)
	if err != nil || got != image.Digest.String() {
		t.Errorf("Resolve(%s) = %q, %v, want %s", ref, got, err, image.Digest)
	}
	missing := host + "/team/app:missing"
	_, err = resolver.Resolve(t.Context(), missing)
	errorstest.WantError(t, err, apperrors.ErrCodeNotFound, missing)
	if n := plainHTTP.Load(); n != 0 {
		t.Errorf("plain HTTP requests sent = %d, want 0", n)
	}
	if n := requests.count(http.MethodHead, "team/app", "v1"); n != 1 {
		t.Errorf("HEAD requests = %d, want 1", n)
	}
}

func TestImageResolverRefusesRedirectToUnlistedPlainHTTP(t *testing.T) {
	var unlistedHits atomic.Int32
	unlisted := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		unlistedHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(unlisted.Close)
	host, _, _ := startTestRegistry(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/manifests/") {
				http.Redirect(w, r, unlisted.URL+r.URL.Path, http.StatusTemporaryRedirect)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	ref := host + "/team/app:v1"
	_, err := newTestImageResolver(t, host, true).Resolve(t.Context(), ref)
	errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, "refusing plain HTTP")
	if n := unlistedHits.Load(); n != 0 {
		t.Errorf("requests to the unlisted host = %d, want 0", n)
	}
}

// TestImageResolverKeepsStatusOfLargeErrorPage checks that a 429 with a page
// longer than 64 KiB is still retried and reported as a 429. The page outlasts
// both the retry's read and the status check's read.
func TestImageResolverKeepsStatusOfLargeErrorPage(t *testing.T) {
	page := strings.Repeat("x", 4*int(defaults.ImageLookupErrorBodyMaxBytes))
	tests := []struct {
		name      string
		throttled int32
		wantCode  apperrors.ErrorCode
	}{
		{name: "retried until the registry answers", throttled: 1},
		{name: "throttled on every attempt", throttled: math.MaxInt32, wantCode: apperrors.ErrCodeRateLimitExceeded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var armed atomic.Bool
			var throttled atomic.Int32
			host, requests, server := startTestRegistry(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case isManifestHead(r):
						w.WriteHeader(http.StatusMethodNotAllowed)
					case armed.Load() && r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/manifests/") &&
						throttled.Add(1) <= tt.throttled:
						w.WriteHeader(http.StatusTooManyRequests)
						_, _ = io.WriteString(w, page)
					default:
						next.ServeHTTP(w, r)
					}
				})
			})
			image := pushTestImage(t, server, host, "team/app", "v1", "amd64")
			armed.Store(true)
			got, err := newTestImageResolver(t, host, true).Resolve(t.Context(), host+"/team/app:v1")
			gets := requests.count(http.MethodGet, "team/app", "v1")
			if tt.wantCode == "" {
				if err != nil || got != image.Digest.String() {
					t.Errorf("Resolve() = %q, %v, want %s", got, err, image.Digest)
				}
				if gets != 2 {
					t.Errorf("GET requests = %d, want 2", gets)
				}
				return
			}
			errorstest.WantError(t, err, tt.wantCode, "status 429")
			if gets < 2 {
				t.Errorf("GET requests = %d, want the 429 retried", gets)
			}
		})
	}
}

func TestImageResolverBoundsManifestRedirects(t *testing.T) {
	tests := []struct {
		name      string
		redirects int
		wantErr   bool
	}{
		{name: "redirects up to the limit are followed", redirects: defaults.ImageLookupMaxRedirects},
		{name: "a redirect loop stops at the limit", redirects: math.MaxInt, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var armed atomic.Bool
			host, requests, server := startTestRegistry(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					hop, _ := strconv.Atoi(r.URL.Query().Get("hop"))
					if armed.Load() && isManifestHead(r) && hop < tt.redirects {
						http.Redirect(w, r, fmt.Sprintf("%s?hop=%d", r.URL.Path, hop+1), http.StatusTemporaryRedirect)
						return
					}
					next.ServeHTTP(w, r)
				})
			})
			image := pushTestImage(t, server, host, "team/app", "v1", "amd64")
			armed.Store(true)
			before := requests.count(http.MethodHead, "team/app", "v1")
			resolver := newTestImageResolver(t, host, true)
			// Without a limit, a loop runs until the lookup times out.
			resolver.timeout = 5 * time.Second
			got, err := resolver.Resolve(t.Context(), host+"/team/app:v1")
			heads := requests.count(http.MethodHead, "team/app", "v1") - before
			if !tt.wantErr {
				if err != nil || got != image.Digest.String() {
					t.Errorf("Resolve() = %q, %v, want %s", got, err, image.Digest)
				}
				return
			}
			errorstest.WantError(t, err, apperrors.ErrCodeUnavailable,
				fmt.Sprintf("stopped after %d redirects", defaults.ImageLookupMaxRedirects))
			if want := defaults.ImageLookupMaxRedirects + 1; heads != want {
				t.Errorf("HEAD requests = %d, want %d", heads, want)
			}
		})
	}
}

// TestImageResolverWithholdsRelativeRedirectQuery checks that a request
// stopped by its redirect limit, whose last Location is a relative signed
// URL, fails without the signature. It covers a token request in the first
// token exchange and in a refresh during the manifest request, and a /v2/
// ping, whose error joins its HTTPS and plain HTTP failures.
func TestImageResolverWithholdsRelativeRedirectQuery(t *testing.T) {
	const signature = "aicr-test-signature"
	tests := []struct {
		name    string
		refresh bool
		ping    bool
		wantErr string
	}{
		{name: "first token exchange", wantErr: `Get "/token": stopped after 10 redirects`},
		{name: "refresh during the manifest request", refresh: true,
			wantErr: `/v2/team/app/manifests/v1": Get "/token": stopped after 10 redirects`},
		{name: "ping", ping: true, wantErr: `Get "/v2/": stopped after 10 redirects`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var armed, issued atomic.Bool
			host, _, server := startTestRegistry(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					challenge := fmt.Sprintf(`Bearer realm="http://%s/token",service="test"`, r.Host)
					switch {
					case !armed.Load():
						next.ServeHTTP(w, r)
					case r.URL.Path == "/v2/" && tt.ping:
						w.Header().Set("Location", "/v2/?sig="+signature)
						w.WriteHeader(http.StatusTemporaryRedirect)
					case r.URL.Path == "/v2/":
						w.Header().Set("WWW-Authenticate", challenge)
						w.WriteHeader(http.StatusUnauthorized)
					case r.URL.Path == "/token" && tt.refresh && issued.CompareAndSwap(false, true):
						_, _ = io.WriteString(w, `{"token":"first"}`)
					case r.URL.Path == "/token":
						w.Header().Set("Location", "/token?sig="+signature)
						w.WriteHeader(http.StatusTemporaryRedirect)
					default:
						// Every manifest request is challenged, so the first
						// token is refreshed during it.
						w.Header().Set("WWW-Authenticate", challenge)
						w.WriteHeader(http.StatusUnauthorized)
					}
				})
			})
			pushTestImage(t, server, host, "team/app", "v1", "amd64")
			armed.Store(true)
			ref := host + "/team/app:v1"
			_, err := newTestImageResolver(t, host, true).Resolve(t.Context(), ref)
			errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, tt.wantErr)
			if err != nil && strings.Contains(err.Error(), signature) {
				t.Errorf("error %q contains the redirect's signature", err)
			}
		})
	}
}

// TestImageResolverKeepsTokenRequestOnItsHost checks that an OAuth token POST,
// whose body holds the stored identity token, follows a 307 only on its own
// host. The other host is named localhost, which no IP address check refuses.
func TestImageResolverKeepsTokenRequestOnItsHost(t *testing.T) {
	const (
		identityToken = "aicr-test-identity-token"
		registryToken = "aicr-test-registry-token"
	)
	issueToken := func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.PostFormValue("grant_type") != "refresh_token" ||
			r.PostFormValue("refresh_token") != identityToken {

			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, fmt.Sprintf(`{"token":%q}`, registryToken))
	}
	var otherHostRequests atomic.Int32
	otherHost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHostRequests.Add(1)
		issueToken(w, r)
	}))
	t.Cleanup(otherHost.Close)
	otherHostURL := strings.Replace(otherHost.URL, "127.0.0.1", "localhost", 1)

	tests := []struct {
		name     string
		otherURL bool
		wantErr  string
	}{
		{name: "redirect on the token host is followed"},
		{name: "redirect to another host is refused", otherURL: true,
			wantErr: "refusing to resend a POST to " + strings.TrimPrefix(otherHostURL, "http://")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var armed atomic.Bool
			host, _, server := startTestRegistry(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case r.URL.Path == "/token" && tt.otherURL:
						http.Redirect(w, r, otherHostURL+"/token", http.StatusTemporaryRedirect)
					case r.URL.Path == "/token":
						http.Redirect(w, r, "/token/issue", http.StatusTemporaryRedirect)
					case r.URL.Path == "/token/issue":
						issueToken(w, r)
					case armed.Load() && r.Header.Get("Authorization") != "Bearer "+registryToken:
						w.Header().Set("WWW-Authenticate",
							fmt.Sprintf(`Bearer realm="http://%s/token",service="test"`, r.Host))
						w.WriteHeader(http.StatusUnauthorized)
					default:
						next.ServeHTTP(w, r)
					}
				})
			})
			image := pushTestImage(t, server, host, "team/app", "v1", "amd64")
			armed.Store(true)
			dir := t.TempDir()
			t.Setenv("DOCKER_CONFIG", dir)
			writeTestFile(t, filepath.Join(dir, "config.json"),
				[]byte(fmt.Sprintf(`{"auths":{%q:{"identitytoken":%q}}}`, host, identityToken)))
			isolateRegistryCredentials(t)
			resolver := NewImageResolver(WithPlainHTTPHosts(host, strings.TrimPrefix(otherHostURL, "http://")))
			got, err := resolver.Resolve(t.Context(), host+"/team/app:v1")
			if tt.wantErr == "" {
				if err != nil || got != image.Digest.String() {
					t.Errorf("Resolve() = %q, %v, want %s", got, err, image.Digest)
				}
				return
			}
			errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, tt.wantErr)
			if n := otherHostRequests.Load(); n != 0 {
				t.Errorf("requests to the other host = %d, want 0", n)
			}
		})
	}
}

// TestImageResolverRefusesPingRedirectToPrivateAddress checks that the /v2/
// ping is not redirected to another host's private address. The registry is
// named localhost so that 127.0.0.1 is another host.
func TestImageResolverRefusesPingRedirectToPrivateAddress(t *testing.T) {
	var privateHits atomic.Int32
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		privateHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(private.Close)
	privateHost := strings.TrimPrefix(private.URL, "http://")
	host, _, _ := startTestRegistry(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/" {
				http.Redirect(w, r, private.URL+"/v2/", http.StatusTemporaryRedirect)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	host = strings.Replace(host, "127.0.0.1", "localhost", 1)
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	isolateRegistryCredentials(t)
	resolver := NewImageResolver(WithPlainHTTPHosts(host, privateHost))
	_, err := resolver.Resolve(t.Context(), host+"/team/app:v1")
	errorstest.WantError(t, err, apperrors.ErrCodeUnavailable,
		"refusing a redirect from localhost to the private address 127.0.0.1")
	if n := privateHits.Load(); n != 0 {
		t.Errorf("requests to the private address = %d, want 0", n)
	}
}

func TestLoadCredentialConfig(t *testing.T) {
	const registry = "registry.example.com"
	authFile := func(user string) []byte {
		auth := base64.StdEncoding.EncodeToString([]byte(user + ":secret"))
		return []byte(fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, registry, auth))
	}
	tests := []struct {
		name      string
		setup     func(t *testing.T, home, other string)
		wantFound bool
		wantUser  string
		wantErr   bool
	}{
		{name: "nothing", setup: func(*testing.T, string, string) {}},
		{name: "Docker configuration under HOME", wantFound: true, wantUser: "home",
			setup: func(t *testing.T, home, _ string) {
				writeTestFile(t, filepath.Join(home, ".docker", "config.json"), authFile("home"))
			}},
		{name: "Docker configuration under DOCKER_CONFIG", wantFound: true, wantUser: "docker",
			setup: func(t *testing.T, _, other string) {
				t.Setenv("DOCKER_CONFIG", other)
				writeTestFile(t, filepath.Join(other, "config.json"), authFile("docker"))
			}},
		{name: "REGISTRY_AUTH_FILE", wantFound: true, wantUser: "auth-file",
			setup: func(t *testing.T, _, other string) {
				t.Setenv("REGISTRY_AUTH_FILE", filepath.Join(other, "auth.json"))
				writeTestFile(t, filepath.Join(other, "auth.json"), authFile("auth-file"))
			}},
		{name: "containers/auth.json under XDG_RUNTIME_DIR", wantFound: true, wantUser: "runtime",
			setup: func(t *testing.T, _, other string) {
				t.Setenv("XDG_RUNTIME_DIR", other)
				writeTestFile(t, filepath.Join(other, "containers", "auth.json"), authFile("runtime"))
			}},
		{name: "containers/auth.json under XDG_CONFIG_HOME", wantFound: true, wantUser: "config-home",
			setup: func(t *testing.T, _, other string) {
				t.Setenv("XDG_CONFIG_HOME", other)
				writeTestFile(t, filepath.Join(other, "containers", "auth.json"), authFile("config-home"))
			}},
		{name: "containers/auth.json under HOME/.config", wantFound: true, wantUser: "dot-config",
			setup: func(t *testing.T, home, _ string) {
				t.Setenv("XDG_CONFIG_HOME", "")
				writeTestFile(t, filepath.Join(home, ".config", "containers", "auth.json"), authFile("dot-config"))
			}},
		{name: "Docker configuration over REGISTRY_AUTH_FILE", wantFound: true, wantUser: "docker",
			setup: func(t *testing.T, _, other string) {
				t.Setenv("DOCKER_CONFIG", other)
				writeTestFile(t, filepath.Join(other, "config.json"), authFile("docker"))
				t.Setenv("REGISTRY_AUTH_FILE", filepath.Join(other, "auth.json"))
				writeTestFile(t, filepath.Join(other, "auth.json"), authFile("auth-file"))
			}},
		{name: "DOCKER_CONFIG without config.json passes over HOME's", wantFound: true, wantUser: "auth-file",
			setup: func(t *testing.T, home, other string) {
				writeTestFile(t, filepath.Join(home, ".docker", "config.json"), authFile("home"))
				t.Setenv("DOCKER_CONFIG", other)
				t.Setenv("REGISTRY_AUTH_FILE", filepath.Join(other, "auth.json"))
				writeTestFile(t, filepath.Join(other, "auth.json"), authFile("auth-file"))
			}},
		{name: "REGISTRY_AUTH_FILE over containers/auth.json", wantFound: true, wantUser: "auth-file",
			setup: func(t *testing.T, _, other string) {
				t.Setenv("REGISTRY_AUTH_FILE", filepath.Join(other, "auth.json"))
				writeTestFile(t, filepath.Join(other, "auth.json"), authFile("auth-file"))
				t.Setenv("XDG_RUNTIME_DIR", other)
				writeTestFile(t, filepath.Join(other, "containers", "auth.json"), authFile("runtime"))
			}},
		{name: "DOCKER_CONFIG that is a file passes over to REGISTRY_AUTH_FILE", wantFound: true, wantUser: "auth-file",
			setup: func(t *testing.T, _, other string) {
				notDir := filepath.Join(other, "not-a-directory")
				writeTestFile(t, notDir, nil)
				t.Setenv("DOCKER_CONFIG", notDir)
				t.Setenv("REGISTRY_AUTH_FILE", filepath.Join(other, "auth.json"))
				writeTestFile(t, filepath.Join(other, "auth.json"), authFile("auth-file"))
			}},
		{name: "config.json that is a directory passes over to REGISTRY_AUTH_FILE", wantFound: true, wantUser: "auth-file",
			setup: func(t *testing.T, _, other string) {
				if err := os.Mkdir(filepath.Join(other, "config.json"), 0o700); err != nil {
					t.Fatal(err)
				}
				t.Setenv("DOCKER_CONFIG", other)
				t.Setenv("REGISTRY_AUTH_FILE", filepath.Join(other, "auth.json"))
				writeTestFile(t, filepath.Join(other, "auth.json"), authFile("auth-file"))
			}},
		{name: "unparseable Docker configuration", wantErr: true,
			setup: func(t *testing.T, _, other string) {
				t.Setenv("DOCKER_CONFIG", other)
				writeTestFile(t, filepath.Join(other, "config.json"), []byte("{"))
			}},
		{name: "DOCKER_CONFIG that cannot be searched", wantErr: true,
			setup: func(t *testing.T, _, other string) {
				locked := lockedDirectory(t, other, "config.json")
				t.Setenv("DOCKER_CONFIG", locked)
			}},
		{name: "XDG_RUNTIME_DIR that cannot be searched", wantErr: true,
			setup: func(t *testing.T, _, other string) {
				locked := lockedDirectory(t, other, filepath.Join("containers", "auth.json"))
				t.Setenv("XDG_RUNTIME_DIR", locked)
			}},
		{name: "unparseable REGISTRY_AUTH_FILE", wantErr: true,
			setup: func(t *testing.T, _, other string) {
				t.Setenv("REGISTRY_AUTH_FILE", filepath.Join(other, "auth.json"))
				writeTestFile(t, filepath.Join(other, "auth.json"), []byte("{"))
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home, other := t.TempDir(), t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("DOCKER_CONFIG", "")
			isolateRegistryCredentials(t)
			tt.setup(t, home, other)
			cf, found, err := loadCredentialConfig()
			if (err != nil) != tt.wantErr {
				t.Fatalf("loadCredentialConfig() error = %v, wantErr %v", err, tt.wantErr)
			}
			if found != tt.wantFound {
				t.Fatalf("loadCredentialConfig() found = %v, want %v", found, tt.wantFound)
			}
			if !found {
				return
			}
			cfg, err := cf.GetAuthConfig(registry)
			if err != nil {
				t.Fatalf("GetAuthConfig() error = %v", err)
			}
			if cfg.Username != tt.wantUser {
				t.Errorf("credential user = %q, want %q", cfg.Username, tt.wantUser)
			}
		})
	}
}

// lockedDirectory writes file under a new directory in parent, then takes
// away the permission to search that directory until the test ends.
func lockedDirectory(t *testing.T, parent, file string) string {
	t.Helper()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory the process cannot search")
	}
	dir := filepath.Join(parent, "locked")
	writeTestFile(t, filepath.Join(dir, file), []byte("{}"))
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatalf("lock directory: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // the test's own temp directory
			t.Errorf("unlock directory: %v", err)
		}
	})
	return dir
}

// TestLoadAuthFileRenamesDockerHubKeys checks that a Podman auth file's
// docker.io credentials are read for Docker Hub images, as are those under a
// key Podman reads as Docker Hub's registry when the file has no docker.io
// key. A docker.io key comes before the Docker Hub key the file also holds for
// the same repository or registry, as it does in Podman. Of several Docker Hub
// registry keys, the same one is read on every load. Keys in empty hold no
// credential.
func TestLoadAuthFileRenamesDockerHubKeys(t *testing.T) {
	tests := []struct {
		name       string
		keys       []string
		empty      []string
		repository string
		wantUser   string
	}{
		{name: "docker.io registry key", keys: []string{"docker.io"},
			repository: "library/busybox", wantUser: "docker.io"},
		{name: "docker.io repository key, same repository", keys: []string{"docker.io/team/app"},
			repository: "team/app", wantUser: "docker.io/team/app"},
		{name: "docker.io repository key, other repository", keys: []string{"docker.io/team/app"},
			repository: "team/other"},
		{name: "Docker Hub key held beside docker.io", keys: []string{"docker.io", authn.DefaultAuthKey},
			repository: "library/busybox", wantUser: "docker.io"},
		{name: "Docker Hub repository key held beside docker.io's",
			keys:       []string{"docker.io/team/app", name.DefaultRegistry + "/team/app"},
			repository: "team/app", wantUser: "docker.io/team/app"},
		{name: "empty docker.io key beside an alias", keys: []string{"https://docker.io/v1/"},
			empty: []string{"docker.io"}, repository: "library/busybox"},
		{name: "https docker.io alias", keys: []string{"https://docker.io/v1/"},
			repository: "library/busybox", wantUser: "https+docker.io/v1/"},
		{name: "http registry-1 alias", keys: []string{"http://registry-1.docker.io/v2/"},
			repository: "library/busybox", wantUser: "http+registry-1.docker.io/v2/"},
		{name: "registry-1 host alias", keys: []string{"registry-1.docker.io"},
			repository: "library/busybox", wantUser: "registry-1.docker.io"},
		{name: "index host alias", keys: []string{name.DefaultRegistry},
			repository: "library/busybox", wantUser: "index.docker.io"},
		{name: "aliases sorted", keys: []string{"registry-1.docker.io", "https://docker.io/v1/", authn.DefaultAuthKey},
			repository: "library/busybox", wantUser: "https+docker.io/v1/"},
		{name: "alias holding a credential beside empty ones", keys: []string{"registry-1.docker.io"},
			empty:      []string{authn.DefaultAuthKey, "https://docker.io/v1/"},
			repository: "library/busybox", wantUser: "registry-1.docker.io"},
		{name: "not an alias", keys: []string{"https://docker.io.example.com/v1/", "docker.io.example.com", "index.docker.io/v1/"},
			repository: "library/busybox"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateRegistryCredentials(t)
			auths := map[string]map[string]string{}
			for _, key := range tt.keys {
				user := strings.ReplaceAll(key, "://", "+")
				auths[key] = map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(user + ":secret"))}
			}
			for _, key := range tt.empty {
				auths[key] = map[string]string{}
			}
			data, err := json.Marshal(map[string]any{"auths": auths})
			if err != nil {
				t.Fatalf("marshal auth file: %v", err)
			}
			path := filepath.Join(t.TempDir(), "auth.json")
			writeTestFile(t, path, data)
			target, err := name.NewRepository(tt.repository)
			if err != nil {
				t.Fatalf("parse repository: %v", err)
			}
			for range 32 {
				cf, err := loadAuthFile(path)
				if err != nil {
					t.Fatalf("loadAuthFile() error = %v", err)
				}
				got, err := readAuthConfig(cf, target, func() error { return nil })
				if err != nil {
					t.Fatalf("readAuthConfig() error = %v", err)
				}
				if got.Username != tt.wantUser {
					t.Fatalf("credential user = %q, want %q", got.Username, tt.wantUser)
				}
			}
		})
	}
}

// TestCredentialHelperKeys checks which credential helper each configuration
// asks for an image's credential, and by which key. A Podman auth file asks
// only its helper for the registry, by docker.io for Docker Hub, in place of
// the file's own credential for the registry, as Podman does, though a
// credential for the image's repository still comes first. A Docker
// configuration asks Docker Hub's helper by https://index.docker.io/v1/.
func TestCredentialHelperKeys(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake credential helper is a shell script")
	}
	const registry = "registry.example.com"
	fileAuth := base64.StdEncoding.EncodeToString([]byte("file-user:secret"))
	tests := []struct {
		name       string
		docker     bool
		config     string
		authConfig string
		// notFound makes the helper report that it holds no credential.
		notFound bool
		image    string
		wantUser string
		wantKeys []string
	}{
		{name: "Podman Docker Hub helper", config: `{"credHelpers":{"docker.io":"aicr-test-keys"}}`,
			image: "library/busybox", wantUser: "helper-user", wantKeys: []string{"docker.io"}},
		{name: "Podman registry helper", config: `{"credHelpers":{"` + registry + `":"aicr-test-keys"}}`,
			image: registry + "/team/app", wantUser: "helper-user", wantKeys: []string{registry}},
		{name: "Podman registry helper beside the file's registry credential",
			config: `{"auths":{"` + registry + `":{"auth":"` + fileAuth + `"}},` +
				`"credHelpers":{"` + registry + `":"aicr-test-keys"}}`,
			image: registry + "/team/app", wantUser: "helper-user", wantKeys: []string{registry}},
		{name: "Podman registry helper that finds nothing beside the file's registry credential",
			config: `{"auths":{"` + registry + `":{"auth":"` + fileAuth + `"}},` +
				`"credHelpers":{"` + registry + `":"aicr-test-keys"}}`,
			notFound: true, image: registry + "/team/app", wantKeys: []string{registry}},
		{name: "repository credential before the Podman registry helper",
			config: `{"auths":{"` + registry + `/team/app":{"auth":"` + fileAuth + `"}},` +
				`"credHelpers":{"` + registry + `":"aicr-test-keys"}}`,
			image: registry + "/team/app", wantUser: "file-user"},
		{name: "Podman Docker Hub helper under Docker's key",
			config: `{"auths":{"docker.io":{"auth":"` + fileAuth + `"}},` +
				`"credHelpers":{"` + authn.DefaultAuthKey + `":"aicr-test-keys"}}`,
			image: "library/busybox", wantUser: "file-user"},
		{name: "Podman repository helper", config: `{"credHelpers":{"` + registry + `/team/app":"aicr-test-keys"}}`,
			image: registry + "/team/app"},
		{name: "Podman credsStore", config: `{"credsStore":"aicr-test-keys"}`, image: registry + "/team/app"},
		{name: "DOCKER_AUTH_CONFIG before the Podman Docker Hub helper",
			config:     `{"credHelpers":{"docker.io":"aicr-test-keys"}}`,
			authConfig: `{"auths":{"` + authn.DefaultAuthKey + `":{"auth":"` + fileAuth + `"}}}`,
			image:      "library/busybox", wantUser: "file-user"},
		{name: "Docker Docker Hub helper", docker: true,
			config: `{"credHelpers":{"` + authn.DefaultAuthKey + `":"aicr-test-keys"}}`,
			image:  "library/busybox", wantUser: "helper-user", wantKeys: []string{authn.DefaultAuthKey}},
		{name: "Docker helper keyed docker.io", docker: true, config: `{"credHelpers":{"docker.io":"aicr-test-keys"}}`,
			image: "library/busybox"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateRegistryCredentials(t)
			t.Setenv("DOCKER_AUTH_CONFIG", tt.authConfig)
			helpers := t.TempDir()
			keys := filepath.Join(helpers, "keys")
			t.Setenv("AICR_TEST_HELPER_KEYS", keys)
			t.Setenv("AICR_TEST_HELPER_NOT_FOUND", strconv.FormatBool(tt.notFound))
			script := "#!/bin/sh\nkey=$(cat)\nprintf '%s\\n' \"$key\" >>\"$AICR_TEST_HELPER_KEYS\"\n" +
				"if [ \"$AICR_TEST_HELPER_NOT_FOUND\" = true ]; then\n" +
				"echo 'credentials not found in native keychain'\nexit 1\nfi\n" +
				"printf '{\"ServerURL\":\"%s\",\"Username\":\"helper-user\",\"Secret\":\"secret\"}' \"$key\"\n"
			helper := filepath.Join(helpers, "docker-credential-aicr-test-keys")
			if err := os.WriteFile(helper, []byte(script), 0o755); err != nil { //nolint:gosec // test needs an executable stub
				t.Fatalf("write credential helper: %v", err)
			}
			t.Setenv("PATH", helpers+string(os.PathListSeparator)+os.Getenv("PATH"))
			dockerDir := t.TempDir()
			t.Setenv("DOCKER_CONFIG", dockerDir)
			if tt.docker {
				writeTestFile(t, filepath.Join(dockerDir, "config.json"), []byte(tt.config))
			} else {
				writeTestFile(t, os.Getenv("REGISTRY_AUTH_FILE"), []byte(tt.config))
			}
			cf, found, err := loadCredentialConfig()
			if err != nil || !found {
				t.Fatalf("loadCredentialConfig() = %v, %v, want a configuration", found, err)
			}
			target, err := name.NewRepository(tt.image)
			if err != nil {
				t.Fatalf("parse repository: %v", err)
			}
			got, err := readAuthConfig(cf, target, func() error { return nil })
			if err != nil {
				t.Fatalf("readAuthConfig() error = %v", err)
			}
			if got.Username != tt.wantUser {
				t.Errorf("credential user = %q, want %q", got.Username, tt.wantUser)
			}
			var gotKeys []string
			if data, err := os.ReadFile(keys); err == nil {
				gotKeys = strings.Fields(string(data))
			} else if !stderrors.Is(err, fs.ErrNotExist) {
				t.Fatalf("read helper keys: %v", err)
			}
			if !slices.Equal(gotKeys, tt.wantKeys) {
				t.Errorf("keys the helper was asked = %q, want %q", gotKeys, tt.wantKeys)
			}
		})
	}
}

// TestReadAuthConfigKeepsRepositoryCredentialToItsRepository checks that a
// credential keyed by one repository is never read for another on the same
// registry, while registry keys, including every scheme-prefixed key whatever
// its path, still are.
func TestReadAuthConfigKeepsRepositoryCredentialToItsRepository(t *testing.T) {
	const registry = "registry.example.com"
	tests := []struct {
		name       string
		keys       []string
		repository string
		wantUser   string
	}{
		{name: "repository key, same repository", keys: []string{registry + "/team/app"},
			repository: "team/app", wantUser: registry + "/team/app"},
		{name: "repository key, other repository", keys: []string{registry + "/team/app"},
			repository: "team/other"},
		{name: "registry key", keys: []string{registry},
			repository: "team/other", wantUser: registry},
		{name: "registry key beside another repository's key", keys: []string{registry + "/team/app", registry},
			repository: "team/other", wantUser: registry},
		{name: "scheme-prefixed registry key", keys: []string{"https://" + registry},
			repository: "team/other", wantUser: "https+" + registry},
		{name: "scheme-prefixed registry key with a version path", keys: []string{"https://" + registry + "/v1/"},
			repository: "team/other", wantUser: "https+" + registry + "/v1/"},
		{name: "scheme-less registry key with a version path", keys: []string{registry + "/v1/"},
			repository: "team/other", wantUser: registry + "/v1/"},
		{name: "scheme-less registry key with the v2 version path", keys: []string{registry + "/v2/"},
			repository: "team/other", wantUser: registry + "/v2/"},
		{name: "scheme-prefixed key with a repository path", keys: []string{"https://" + registry + "/team/app"},
			repository: "team/other", wantUser: "https+" + registry + "/team/app"},
		{name: "scheme-prefixed key with an unsuffixed version path", keys: []string{"https://" + registry + "/v2"},
			repository: "team/other", wantUser: "https+" + registry + "/v2"},
		{name: "scheme-prefixed registry key with a trailing slash", keys: []string{"https://" + registry + "/"},
			repository: "team/other", wantUser: "https+" + registry + "/"},
		{name: "repository named v2, same repository", keys: []string{registry + "/v2"},
			repository: "v2", wantUser: registry + "/v2"},
		{name: "repository named v2, other repository", keys: []string{registry + "/v2"},
			repository: "team/other"},
		{name: "scheme separator inside a path", keys: []string{registry + "/a://" + registry + "/v1/"},
			repository: "team/other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateRegistryCredentials(t)
			cf := authFileWithKeys(t, tt.keys)
			target, err := name.NewRepository(registry + "/" + tt.repository)
			if err != nil {
				t.Fatalf("parse repository: %v", err)
			}
			got, err := readAuthConfig(cf, target, func() error { return nil })
			if err != nil {
				t.Fatalf("readAuthConfig() error = %v", err)
			}
			if got.Username != tt.wantUser {
				t.Errorf("credential user = %q, want %q", got.Username, tt.wantUser)
			}
		})
	}
}

// TestReadAuthConfigReadsPodmanNamespaces checks that a Podman auth file's
// credential for a namespace is used for the repositories under it, after the
// repository's own and before the registry's, the longest namespace first,
// and that neither a Docker configuration nor DOCKER_AUTH_CONFIG supplies a
// namespace's credential.
func TestReadAuthConfigReadsPodmanNamespaces(t *testing.T) {
	const registry = "registry.example.com"
	tests := []struct {
		name       string
		keys       []string
		repository string
		docker     bool
		envKey     string
		wantUser   string
	}{
		{name: "namespace holding the repository", keys: []string{registry + "/team"},
			repository: registry + "/team/app", wantUser: registry + "/team"},
		{name: "sibling namespace", keys: []string{registry + "/other"},
			repository: registry + "/team/app"},
		{name: "namespace that is only a name prefix", keys: []string{registry + "/te"},
			repository: registry + "/team/app"},
		{name: "longest namespace first", keys: []string{registry + "/team", registry + "/team/sub"},
			repository: registry + "/team/sub/app", wantUser: registry + "/team/sub"},
		{name: "repository before its namespace", keys: []string{registry + "/team", registry + "/team/app"},
			repository: registry + "/team/app", wantUser: registry + "/team/app"},
		{name: "namespace before the registry", keys: []string{registry, registry + "/team"},
			repository: registry + "/team/app", wantUser: registry + "/team"},
		{name: "Docker Hub namespace", keys: []string{"docker.io/team"},
			repository: "team/app", wantUser: "docker.io/team"},
		{name: "Docker configuration reads no namespace", keys: []string{registry + "/team"},
			repository: registry + "/team/app", docker: true},
		{name: "namespace in DOCKER_AUTH_CONFIG", envKey: registry + "/team",
			repository: registry + "/team/app"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateRegistryCredentials(t)
			if tt.envKey != "" {
				t.Setenv("DOCKER_AUTH_CONFIG", fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`,
					tt.envKey, base64.StdEncoding.EncodeToString([]byte("env:secret"))))
			}
			cf := authFileWithKeys(t, tt.keys)
			cf.podman = !tt.docker
			target, err := name.NewRepository(tt.repository)
			if err != nil {
				t.Fatalf("parse repository: %v", err)
			}
			got, err := readAuthConfig(cf, target, func() error { return nil })
			if err != nil {
				t.Fatalf("readAuthConfig() error = %v", err)
			}
			if got.Username != tt.wantUser {
				t.Errorf("credential user = %q, want %q", got.Username, tt.wantUser)
			}
		})
	}
}

// TestLoadAuthFileDecodesAsPodman checks that a Podman auth file is read as
// Podman reads it. A field Podman ignores, such as credsStore, is ignored
// whatever its type, an auth field that is not user:password holds no
// credential, even beside an identitytoken, and one that is not base64 fails
// the read of its own key only. A file that is empty or holds data after its
// JSON object is an error.
func TestLoadAuthFileDecodesAsPodman(t *testing.T) {
	const registry = "registry.example.com"
	encode := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	good := `{"auth":"` + encode("user:pass") + `"}`
	bad := `{"auth":"aicr-test-secret!"}`
	tests := []struct {
		name        string
		file        string
		target      string
		want        dockertypes.AuthConfig
		wantLoadErr bool
		wantReadErr bool
	}{
		{name: "credsStore that is not a string",
			file: `{"credsStore":{},"auths":{"` + registry + `":` + good + `}}`,
			want: dockertypes.AuthConfig{Username: "user", Password: "pass"}},
		{name: "password with trailing NUL bytes",
			file: `{"auths":{"` + registry + `":{"auth":"` + encode("user:pass\x00\x00") + `"}}}`,
			want: dockertypes.AuthConfig{Username: "user", Password: "pass"}},
		{name: "identitytoken beside user:password",
			file: `{"auths":{"` + registry + `":{"auth":"` + encode("user:") + `","identitytoken":"token"}}}`,
			want: dockertypes.AuthConfig{Username: "user", IdentityToken: "token"}},
		{name: "auth without a colon",
			file: `{"auths":{"` + registry + `":{"auth":"` + encode("aicr-test-secret") + `"}}}`},
		{name: "identitytoken without auth",
			file: `{"auths":{"` + registry + `":{"identitytoken":"token"}}}`},
		{name: "empty file", file: "", wantLoadErr: true},
		{name: "whitespace only", file: " \n", wantLoadErr: true},
		{name: "empty object", file: "{}"},
		{name: "data after the JSON object",
			file: `{"auths":{"` + registry + `":` + good + `}} {}`, wantLoadErr: true},
		{name: "auth that is not base64",
			file: `{"auths":{"` + registry + `":` + bad + `}}`, wantReadErr: true},
		{name: "auth that is not base64 under another registry",
			file: `{"auths":{"other.example.com":` + bad + `,"` + registry + `":` + good + `}}`,
			want: dockertypes.AuthConfig{Username: "user", Password: "pass"}},
		{name: "auth that is not base64 under a namespace, beside the registry's",
			file:   `{"auths":{"` + registry + `/team":` + bad + `,"` + registry + `":` + good + `}}`,
			target: registry + "/team/app",
			want:   dockertypes.AuthConfig{Username: "user", Password: "pass"}},
		{name: "auth that is not base64 under a namespace, alone",
			file:   `{"auths":{"` + registry + `/team":` + bad + `}}`,
			target: registry + "/team/app", wantReadErr: true},
		{name: "auth that is not base64 under Docker Hub",
			file:   `{"auths":{"docker.io":` + bad + `}}`,
			target: "index.docker.io", wantReadErr: true},
		{name: "auth that is not base64 under Docker Hub's own key, beside docker.io",
			file:   `{"auths":{"https://index.docker.io/v1/":` + bad + `,"docker.io":` + good + `}}`,
			target: "index.docker.io",
			want:   dockertypes.AuthConfig{Username: "user", Password: "pass"}},
		{name: "empty entry under Docker Hub's own key, beside docker.io",
			file:   `{"auths":{"https://index.docker.io/v1/":{},"docker.io":` + good + `}}`,
			target: "index.docker.io",
			want:   dockertypes.AuthConfig{Username: "user", Password: "pass"}},
		{name: "auth that is not base64 under the empty key",
			file: `{"auths":{"":` + bad + `}}`},
		{name: "auth that is not base64 under a Docker Hub alias",
			file:   `{"auths":{"registry-1.docker.io":` + bad + `}}`,
			target: "index.docker.io", wantReadErr: true},
		{name: "auth that is not base64 under a Docker Hub alias, beside another",
			file:   `{"auths":{"https://docker.io/v1/":` + bad + `,"registry-1.docker.io":` + good + `}}`,
			target: "index.docker.io",
			want:   dockertypes.AuthConfig{Username: "user", Password: "pass"}},
		{name: "auth that is not base64 under docker.io, beside a Docker Hub alias",
			file:   `{"auths":{"docker.io":` + bad + `,"registry-1.docker.io":` + good + `}}`,
			target: "index.docker.io", wantReadErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateRegistryCredentials(t)
			path := filepath.Join(t.TempDir(), "auth.json")
			writeTestFile(t, path, []byte(tt.file))
			cf, err := loadAuthFile(path)
			if tt.wantLoadErr {
				errorstest.WantError(t, err, apperrors.ErrCodeInternal, "auth file")
				return
			}
			if err != nil {
				t.Fatalf("loadAuthFile() error = %v", err)
			}
			var target authn.Resource
			if tt.target == "" || !strings.Contains(tt.target, "/") {
				target, err = name.NewRegistry(cmp.Or(tt.target, registry))
			} else {
				target, err = name.NewRepository(tt.target)
			}
			if err != nil {
				t.Fatalf("parse target: %v", err)
			}
			got, err := readAuthConfig(cf, target, func() error { return nil })
			if tt.wantReadErr {
				errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, "auth file's credential")
				if err != nil && strings.Contains(err.Error(), "aicr-test-secret") {
					t.Errorf("error %q contains the auth field", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("readAuthConfig() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("credential = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// authFileWithKeys loads an auth file that holds a credential under each of
// keys, whose user is the key with "://" written as "+", so the auth field
// decodes it whole, and an empty entry under each of emptyKeys.
func authFileWithKeys(t *testing.T, keys []string, emptyKeys ...string) *credentialConfig {
	t.Helper()
	auths := map[string]map[string]string{}
	for _, key := range keys {
		user := strings.ReplaceAll(key, "://", "+")
		auths[key] = map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(user + ":secret"))}
	}
	for _, key := range emptyKeys {
		auths[key] = map[string]string{}
	}
	data, err := json.Marshal(map[string]any{"auths": auths})
	if err != nil {
		t.Fatalf("marshal auth file: %v", err)
	}
	path := filepath.Join(t.TempDir(), "auth.json")
	writeTestFile(t, path, data)
	cf, err := loadAuthFile(path)
	if err != nil {
		t.Fatalf("loadAuthFile() error = %v", err)
	}
	return cf
}

// TestReadAuthConfigPicksOneRegistryAlias checks that the registry read
// returns the same credential on every read when several keys name the
// registry, and still reads Docker Hub's own key beside another key for its
// host.
func TestReadAuthConfigPicksOneRegistryAlias(t *testing.T) {
	const registry = "registry.example.com"
	tests := []struct {
		name      string
		keys      []string
		emptyKeys []string
		target    string
		wantUser  string
	}{
		{name: "two version aliases", keys: []string{registry + "/v2/", registry + "/v1/"},
			target: registry + "/team/app", wantUser: registry + "/v1/"},
		{name: "alias holding a credential beside an empty one that sorts first",
			keys: []string{"https://" + registry}, emptyKeys: []string{"http://" + registry},
			target: registry + "/team/app", wantUser: "https+" + registry},
		{name: "scheme-prefixed key and a version alias", keys: []string{registry + "/v1/", "https://" + registry},
			target: registry + "/team/app", wantUser: "https+" + registry},
		{name: "host key beside aliases", keys: []string{"https://" + registry, registry + "/v1/", registry},
			target: registry + "/team/app", wantUser: registry},
		{name: "Docker Hub key beside the Hub host key", keys: []string{authn.DefaultAuthKey, name.DefaultRegistry},
			target: name.DefaultRegistry + "/library/busybox", wantUser: "https+index.docker.io/v1/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateRegistryCredentials(t)
			cf := authFileWithKeys(t, tt.keys, tt.emptyKeys...)
			target, err := name.NewRepository(tt.target)
			if err != nil {
				t.Fatalf("parse repository: %v", err)
			}
			wantSameUserEveryRead(t, cf, target, tt.wantUser)
		})
	}
}

// wantSameUserEveryRead checks that every read of target's credential from cf
// returns wantUser. Docker reads a host's keys in map order, which changes
// from read to read, so one read could pick the wanted key by chance.
func wantSameUserEveryRead(t *testing.T, cf *credentialConfig, target authn.Resource, wantUser string) {
	t.Helper()
	for range 64 {
		got, err := readAuthConfig(cf, target, func() error { return nil })
		if err != nil {
			t.Fatalf("readAuthConfig() error = %v", err)
		}
		if got.Username != wantUser {
			t.Fatalf("credential user = %q, want %q", got.Username, wantUser)
		}
	}
}

// TestReadAuthConfigForRegistryTarget checks that a target that is a registry
// reads only registry keys, so no repository's credential reaches it.
func TestReadAuthConfigForRegistryTarget(t *testing.T) {
	const registry = "registry.example.com"
	tests := []struct {
		name     string
		keys     []string
		wantUser string
	}{
		{name: "repository keys only", keys: []string{registry + "/team/a", registry + "/team/b"}},
		{name: "registry key beside repository keys", keys: []string{registry + "/team/a", registry},
			wantUser: registry},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateRegistryCredentials(t)
			cf := authFileWithKeys(t, tt.keys)
			target, err := name.NewRegistry(registry)
			if err != nil {
				t.Fatalf("parse registry: %v", err)
			}
			wantSameUserEveryRead(t, cf, target, tt.wantUser)
		})
	}
}

// TestCredentialReadStopsBeforeEachKey checks that a lookup that stops
// waiting starts no further key read. It covers a lookup that stops while the
// configuration loads, before its repository key, whose read would run the
// default credsStore, and one that stops after its repository key's read
// found nothing or failed, before its registry key.
func TestCredentialReadStopsBeforeEachKey(t *testing.T) {
	const host = "registry.example.com"
	tests := []struct {
		name string
		// liveChecks is how many of the lookup's checks find it still waiting.
		liveChecks int
		config     string
	}{
		{name: "lookup ends while the configuration loads", liveChecks: 1,
			config: `{"credsStore":"aicr-test"}`},
		{name: "repository key finds nothing", liveChecks: 2,
			config: fmt.Sprintf(`{"credHelpers":{%q:"aicr-test"}}`, host)},
		{name: "repository key read fails", liveChecks: 2,
			config: fmt.Sprintf(`{"credsStore":"aicr-test-missing-helper","credHelpers":{%q:"aicr-test"}}`, host)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			helperRuns, release := installCredentialHelper(t, host)
			release()
			writeTestFile(t, filepath.Join(os.Getenv("DOCKER_CONFIG"), "config.json"), []byte(tt.config))
			target, err := name.NewRepository(host + "/team/app")
			if err != nil {
				t.Fatalf("parse repository: %v", err)
			}
			checks := 0
			ended := func() error {
				checks++
				if checks > tt.liveChecks {
					return context.Canceled
				}
				return nil
			}
			_, err = (&dockerKeychain{}).read(target, ended)
			errorstest.WantError(t, err, apperrors.ErrCodeCanceled, host)
			if n := helperRuns(); n != 0 {
				t.Errorf("credential helper ran %d times after the lookup ended, want 0", n)
			}
		})
	}
}

func TestIsPrivateAddress(t *testing.T) {
	tests := []struct {
		host string
		want bool
	}{
		{"10.1.2.3", true},
		{"172.16.0.1", true},
		{"192.168.1.1", true},
		{"127.0.0.1", true},
		{"169.254.169.254", true},
		{"0.0.0.0", true},
		{"::1", true},
		{"fd00:ec2::254", true},
		{"fe80::1%eth0", true},
		{"::ffff:10.0.0.1", true},
		{"::ffff:0.0.0.0", true},
		{"ff02::1", true},
		{"2130706433", true},
		{"0x7f000001", true},
		{"127.1", true},
		{"0177.0.0.1", true},
		{"2852039166", true},
		{"10.0x10203", true},
		{"8.8.8.8", false},
		{"134744072", false},
		{"2001:4860:4860::8888", false},
		{"localhost", false},
		{"registry.example.com", false},
		{"127.0.0.1.5", false},
		{"127.256", true},
		{"0x100000000", false},
		{"266.0.0.1", false},
		{"x.0", false},
		{"127.0x1000000", false},
	}
	for _, tt := range tests {
		t.Run(tt.host, func(t *testing.T) {
			if got := isPrivateAddress(tt.host); got != tt.want {
				t.Errorf("isPrivateAddress(%q) = %v, want %v", tt.host, got, tt.want)
			}
		})
	}
}

// TestImageResolverSendsNoRefererAfterRedirect checks that a signed storage
// URL's query does not reach the host it redirects to in a Referer header.
func TestImageResolverSendsNoRefererAfterRedirect(t *testing.T) {
	const signature = "aicr-test-signature"
	referers := make(chan string, 1)
	otherHost := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case referers <- r.Header.Get("Referer"):
		default:
		}
		http.Redirect(w, r, r.URL.Query().Get("back"), http.StatusTemporaryRedirect)
	}))
	t.Cleanup(otherHost.Close)
	otherHostURL := strings.Replace(otherHost.URL, "127.0.0.1", "localhost", 1)

	var armed, redirected atomic.Bool
	host, _, server := startTestRegistry(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case armed.Load() && isManifestHead(r) && redirected.CompareAndSwap(false, true):
				http.Redirect(w, r, "/storage/manifest?X-Amz-Signature="+signature, http.StatusTemporaryRedirect)
			case r.URL.Path == "/storage/manifest":
				back := fmt.Sprintf("http://%s/v2/team/app/manifests/v1", r.Host)
				http.Redirect(w, r, otherHostURL+"/blob?back="+url.QueryEscape(back), http.StatusTemporaryRedirect)
			default:
				next.ServeHTTP(w, r)
			}
		})
	})
	image := pushTestImage(t, server, host, "team/app", "v1", "amd64")
	armed.Store(true)
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	isolateRegistryCredentials(t)
	resolver := NewImageResolver(WithPlainHTTPHosts(host, strings.TrimPrefix(otherHostURL, "http://")))
	got, err := resolver.Resolve(t.Context(), host+"/team/app:v1")
	if err != nil || got != image.Digest.String() {
		t.Fatalf("Resolve() = %q, %v, want %s", got, err, image.Digest)
	}
	if referer := receive(t, referers, "the other host's request"); referer != "" {
		t.Errorf("Referer sent to the other host = %q, want none", referer)
	}
}

func TestImageResolverWithholdsMalformedRedirectLocation(t *testing.T) {
	const signature = "aicr-test-signature"
	tests := []struct {
		name     string
		location string
	}{
		{"relative", "/storage/%zz?X-Amz-Signature=" + signature},
		{"scheme-relative", "//storage.example/%zz?X-Amz-Signature=" + signature},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var armed atomic.Bool
			host, _, server := startTestRegistry(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if armed.Load() && isManifestHead(r) {
						w.Header().Set("Location", tt.location)
						w.WriteHeader(http.StatusFound)
						return
					}
					next.ServeHTTP(w, r)
				})
			})
			pushTestImage(t, server, host, "team/app", "v1", "amd64")
			armed.Store(true)
			_, err := newTestImageResolver(t, host, true).Resolve(t.Context(), host+"/team/app:v1")
			if err == nil {
				t.Fatal("Resolve() error = nil, want Unavailable")
			}
			errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, "Location header that is not a valid URL")
			if strings.Contains(err.Error(), signature) {
				t.Errorf("Resolve() error = %q, want no Location query", err)
			}
		})
	}
}

func TestImageResolverCanceledContext(t *testing.T) {
	host, requests, server := startTestRegistry(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isManifestHead(r) {
				<-r.Context().Done()
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	pushTestImage(t, server, host, "team/app", "v1", "amd64")
	resolver := newTestImageResolver(t, host, true)
	resolver.concurrency = 2

	t.Run("canceled before the call makes no request", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		before := requests.all.Load()
		_, err := resolver.Resolve(ctx, host+"/team/app:v1")
		errorstest.WantError(t, err, apperrors.ErrCodeCanceled, host+"/team/app:v1")
		if n := requests.all.Load() - before; n != 0 {
			t.Errorf("requests = %d, want 0", n)
		}
	})

	t.Run("canceled during a list ends every remaining lookup", func(t *testing.T) {
		refs := make([]string, 6)
		for i := range refs {
			refs[i] = fmt.Sprintf("%s/team/app:t%d", host, i)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		requested := make(chan bool, 1)
		go func() {
			select {
			case <-requests.seen:
				requested <- true
			case <-time.After(10 * time.Second):
				requested <- false
			}
			cancel()
		}()
		start := time.Now()
		results := resolver.ResolveAll(ctx, refs)
		if !<-requested {
			t.Fatal("no manifest request arrived before the batch was canceled")
		}
		if elapsed := time.Since(start); elapsed > defaults.ImageDigestLookupTimeout/2 {
			t.Errorf("ResolveAll() took %v after cancellation", elapsed)
		}
		if len(results) != len(refs) {
			t.Fatalf("ResolveAll() returned %d results, want %d", len(results), len(refs))
		}
		for i, result := range results {
			if result.Reference != refs[i] {
				t.Errorf("result %d reference = %q, want %q", i, result.Reference, refs[i])
			}
			errorstest.WantReportedCode(t, result.Err, apperrors.ErrCodeCanceled)
		}
		if n := requests.total(); n > resolver.concurrency {
			t.Errorf("manifest requests = %d, want at most %d", n, resolver.concurrency)
		}
	})
}

// headerRewriter lets a test change the headers of a registry response before
// they are sent.
type headerRewriter struct {
	http.ResponseWriter
	rewrite func(http.Header)
	done    bool
}

func (w *headerRewriter) WriteHeader(code int) {
	if !w.done {
		w.done = true
		w.rewrite(w.Header())
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *headerRewriter) Write(b []byte) (int, error) {
	if !w.done {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

// rewriteManifestHeaders applies rewrite to the headers of every manifest
// HEAD and GET response.
func rewriteManifestHeaders(rewrite func(http.Header)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if (r.Method == http.MethodHead || r.Method == http.MethodGet) && strings.Contains(r.URL.Path, "/manifests/") {
				w = &headerRewriter{ResponseWriter: w, rewrite: rewrite}
			}
			next.ServeHTTP(w, r)
		})
	}
}

// TestImageResolverWithholdsHeadHeaderOnceContextEnds checks that a lookup
// whose context ends after a HEAD answered with a digest, or a content type,
// that does not parse fails without repeating the header.
func TestImageResolverWithholdsHeadHeaderOnceContextEnds(t *testing.T) {
	const headerSecret = "aicr-test-header-secret"
	for header, value := range map[string]string{
		dockerContentDigestHeader: headerSecret,
		"Content-Type":            headerSecret + "/",
	} {
		t.Run(header, func(t *testing.T) {
			testHeadHeaderWithheldOnceContextEnds(t, header, value, headerSecret)
		})
	}
}

// testHeadHeaderWithheldOnceContextEnds resolves an image whose manifest
// responses set header to value, ending the lookup's context once the HEAD is
// answered, and checks that the error is Canceled and omits headerSecret.
func testHeadHeaderWithheldOnceContextEnds(t *testing.T, header, value, headerSecret string) {
	t.Helper()
	host, _, server := startTestRegistry(t, rewriteManifestHeaders(func(h http.Header) {
		h.Set(header, value)
	}))
	pushTestImage(t, server, host, "team/app", "v1", "amd64")
	resolver := newTestImageResolver(t, host, true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	endsAfterHead := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := ggcrremote.DefaultTransport.RoundTrip(req)
		if err == nil && req.Method == http.MethodHead && strings.Contains(req.URL.Path, "/manifests/") {
			cancel()
		}
		return resp, err
	})
	resolver.remote = append(resolver.remote, ggcrremote.WithTransport(boundedBodies{next: boundedRedirects{
		next: recordManifestHead{next: httpsOnly{next: endsAfterHead, plainHTTP: resolver.plainHTTP}}}}))
	_, err := resolver.Resolve(ctx, host+"/team/app:v1")
	errorstest.WantError(t, err, apperrors.ErrCodeCanceled, "without a usable digest")
	if err != nil && strings.Contains(err.Error(), headerSecret) {
		t.Errorf("error %q repeats the %s header", err, header)
	}
}

func TestImageResolverHeadWithoutDigest(t *testing.T) {
	host, requests, server := startTestRegistry(t, rewriteManifestHeaders(func(h http.Header) {
		h.Del(dockerContentDigestHeader)
	}))
	single := pushTestImage(t, server, host, "team/single", "v1", "amd64")
	index, _ := pushTestIndex(t, server, host, "team/multi", "v1")
	resolver := newTestImageResolver(t, host, true)

	for _, tc := range []struct {
		repository string
		want       digest.Digest
	}{
		{repository: "team/single", want: single.Digest},
		{repository: "team/multi", want: index.Digest},
	} {
		got, err := resolver.Resolve(t.Context(), host+"/"+tc.repository+":v1")
		if err != nil || got != tc.want.String() {
			t.Errorf("Resolve(%s) = %q, %v, want %s", tc.repository, got, err, tc.want)
		}
		if n := requests.count(http.MethodGet, tc.repository, "v1"); n != 1 {
			t.Errorf("GET %s requests = %d, want 1", tc.repository, n)
		}
	}
}

// TestImageResolverFallsBackToGetForUnparseableHeadContentType checks that a
// HEAD answered with a content type whose media type does not parse as a type
// and subtype is followed by a GET, and that a GET answered the same way is
// rejected without repeating it.
func TestImageResolverFallsBackToGetForUnparseableHeadContentType(t *testing.T) {
	type testCase struct {
		name        string
		contentType string
		methods     []string
		wantErr     bool
	}
	contentTypes := []struct{ label, value string }{
		{label: "empty subtype", value: "aicr-test-secret/"},
		{label: "no subtype", value: "aicr-test-secret"},
		{label: "no subtype with a parameter", value: "aicr-test-secret; a=1"},
	}
	tests := make([]testCase, 0, 2*len(contentTypes))
	for _, ct := range contentTypes {
		tests = append(tests,
			testCase{name: ct.label + " on HEAD only", contentType: ct.value,
				methods: []string{http.MethodHead}},
			testCase{name: ct.label + " on HEAD and GET", contentType: ct.value,
				methods: []string{http.MethodHead, http.MethodGet}, wantErr: true})
	}
	for _, tc := range tests {
		contentType := tc.contentType
		t.Run(tc.name, func(t *testing.T) {
			host, requests, server := startTestRegistry(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if slices.Contains(tc.methods, r.Method) && strings.Contains(r.URL.Path, "/manifests/") {
						w = &headerRewriter{ResponseWriter: w, rewrite: func(h http.Header) {
							h.Set("Content-Type", contentType)
						}}
					}
					next.ServeHTTP(w, r)
				})
			})
			image := pushTestImage(t, server, host, "team/app", "v1", "amd64")
			resolver := newTestImageResolver(t, host, true)
			ref := host + "/team/app:v1"
			got, err := resolver.Resolve(t.Context(), ref)
			if tc.wantErr {
				errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, ref)
				if err != nil && strings.Contains(err.Error(), "aicr-test-secret") {
					t.Errorf("error %q repeats the content type", err)
				}
			} else if err != nil || got != image.Digest.String() {
				t.Errorf("Resolve() = %q, %v, want %s", got, err, image.Digest)
			}
			if n := requests.count(http.MethodHead, "team/app", "v1"); n != 1 {
				t.Errorf("HEAD requests = %d, want 1", n)
			}
			if n := requests.count(http.MethodGet, "team/app", "v1"); n != 1 {
				t.Errorf("GET requests = %d, want 1", n)
			}
		})
	}
}

func TestImageResolverFallsBackToGetWhenHeadUnsupported(t *testing.T) {
	for _, status := range []int{http.StatusMethodNotAllowed, http.StatusNotImplemented} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			host, requests, server := startTestRegistry(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if isManifestHead(r) {
						w.WriteHeader(status)
						return
					}
					next.ServeHTTP(w, r)
				})
			})
			image := pushTestImage(t, server, host, "team/app", "v1", "amd64")
			resolver := newTestImageResolver(t, host, true)
			got, err := resolver.Resolve(t.Context(), host+"/team/app:v1")
			if err != nil || got != image.Digest.String() {
				t.Errorf("Resolve() = %q, %v, want %s", got, err, image.Digest)
			}
			if n := requests.count(http.MethodGet, "team/app", "v1"); n != 1 {
				t.Errorf("GET requests = %d, want 1", n)
			}
		})
	}
}

func TestImageResolverMalformedTokenResponseMakesNoGet(t *testing.T) {
	var tokens atomic.Int32
	host, requests, _ := startTestRegistry(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v2/":
				w.Header().Set("WWW-Authenticate",
					fmt.Sprintf(`Bearer realm="http://%s/token",service="test"`, r.Host))
				w.WriteHeader(http.StatusUnauthorized)
			case "/token":
				tokens.Add(1)
				w.Header().Set("Content-Type", "text/html")
				_, _ = io.WriteString(w, "<html>sign in</html>")
			default:
				next.ServeHTTP(w, r)
			}
		})
	})
	resolver := newTestImageResolver(t, host, true)
	ref := host + "/team/app:v1"
	_, err := resolver.Resolve(t.Context(), ref)
	errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, ref)
	if n := tokens.Load(); n != 1 {
		t.Errorf("token requests = %d, want 1", n)
	}
	if n := requests.total(); n != 0 {
		t.Errorf("manifest requests = %d, want 0", n)
	}
}

func TestImageResolverWithholdsUndecodableTokenResponse(t *testing.T) {
	const secret = "4242424242"
	bodies := map[string]string{
		"fractional expires_in":    `{"token":"t","expires_in":` + secret + `.5}`,
		"out of range expires_in":  `{"token":"t","expires_in":` + secret + `e99}`,
		"string expires_in":        `{"token":"t","expires_in":"` + secret + `"}`,
		"number token":             `{"token":` + secret + `}`,
		"syntax error after value": `{"token":"t","expires_in":` + secret + `x}`,
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			host, requests, _ := startTestRegistry(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/v2/":
						w.Header().Set("WWW-Authenticate",
							fmt.Sprintf(`Bearer realm="http://%s/token",service="test"`, r.Host))
						w.WriteHeader(http.StatusUnauthorized)
					case "/token":
						_, _ = io.WriteString(w, body)
					default:
						next.ServeHTTP(w, r)
					}
				})
			})
			ref := host + "/team/app:v1"
			_, err := newTestImageResolver(t, host, true).Resolve(t.Context(), ref)
			errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, "registry response does not decode (details withheld")
			if err != nil && strings.Contains(err.Error(), secret) {
				t.Errorf("error %q contains the token response's value", err)
			}
			if n := requests.total(); n != 0 {
				t.Errorf("manifest requests = %d, want 0", n)
			}
		})
	}
}

func TestImageResolverWithholdsTokenResponseWithoutToken(t *testing.T) {
	const refreshToken = "aicr-test-refresh-secret"
	host, _, _ := startTestRegistry(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v2/":
				w.Header().Set("WWW-Authenticate",
					fmt.Sprintf(`Bearer realm="http://%s/token",service="test"`, r.Host))
				w.WriteHeader(http.StatusUnauthorized)
			case "/token":
				_, _ = fmt.Fprintf(w, `{"refresh_token":%q}`, refreshToken)
			default:
				next.ServeHTTP(w, r)
			}
		})
	})
	ref := host + "/team/app:v1"
	_, err := newTestImageResolver(t, host, true).Resolve(t.Context(), ref)
	if err == nil {
		t.Fatal("Resolve() error = nil, want Unavailable")
	}
	errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, "no token in bearer response")
	if strings.Contains(err.Error(), refreshToken) {
		t.Errorf("error %q contains the token response's refresh token", err)
	}
}

func TestImageResolverWithholdsChallengeWithoutRealm(t *testing.T) {
	const service = "aicr-test-challenge-secret"
	host, requests, _ := startTestRegistry(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v2/" {
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer service=%q`, service))
			w.WriteHeader(http.StatusUnauthorized)
		})
	})
	ref := host + "/team/app:v1"
	_, err := newTestImageResolver(t, host, true).Resolve(t.Context(), ref)
	errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, "missing realm (challenge withheld")
	if err != nil && strings.Contains(err.Error(), service) {
		t.Errorf("error %q contains the challenge's parameters", err)
	}
	if n := requests.count(http.MethodGet, "team/app", "v1"); n != 0 {
		t.Errorf("GET requests = %d, want 0", n)
	}
}

func TestImageResolverWithholdsUnparsableResponse(t *testing.T) {
	const length = "aicr-test-length-secret"
	host, requests, _ := startTestRegistry(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !isManifestHead(r) {
				next.ServeHTTP(w, r)
				return
			}
			conn, rw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				t.Errorf("Hijack() error = %v", err)
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: " + length + "\r\n\r\n")
			_ = rw.Flush()
		})
	})
	ref := host + "/team/app:v1"
	_, err := newTestImageResolver(t, host, true).Resolve(t.Context(), ref)
	errorstest.WantError(t, err, apperrors.ErrCodeUnavailable,
		"transport connection broken (cause withheld because it can quote the response)")
	if err != nil && strings.Contains(err.Error(), length) {
		t.Errorf("error %q contains the response's Content-Length", err)
	}
	if n := requests.count(http.MethodGet, "team/app", "v1"); n != 0 {
		t.Errorf("GET requests = %d, want 0", n)
	}
}

func TestImageResolverRefusedTokenRequestKeepsCodeNotResponse(t *testing.T) {
	const secret = "aicr-test-token-secret"
	tests := []struct {
		name string
		body string
	}{
		{name: "raw body", body: secret},
		{name: "registry errors quoting the missing-token text",
			body: fmt.Sprintf(`{"errors":[{"code":"DENIED","message":"%s %s"}]}`, "no token in bearer response", secret)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, _, _ := startTestRegistry(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/v2/":
						w.Header().Set("WWW-Authenticate",
							fmt.Sprintf(`Bearer realm="http://%s/token",service="test"`, r.Host))
						w.WriteHeader(http.StatusUnauthorized)
					case "/token":
						w.WriteHeader(http.StatusForbidden)
						_, _ = io.WriteString(w, tt.body)
					default:
						next.ServeHTTP(w, r)
					}
				})
			})
			ref := host + "/team/app:v1"
			_, err := newTestImageResolver(t, host, true).Resolve(t.Context(), ref)
			if err == nil {
				t.Fatal("Resolve() error = nil, want Unauthorized")
			}
			errorstest.WantError(t, err, apperrors.ErrCodeUnauthorized, "GET http://"+host+"/token: status 403")
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error %q contains the token response", err)
			}
			if _, ok := stderrors.AsType[*transport.Error](err); ok {
				t.Errorf("error %q carries go-containerregistry's *transport.Error and its request", err)
			}
		})
	}
}

func TestSafeLookupCause(t *testing.T) {
	tag, err := name.NewTag("registry.example.com/team/app:v1")
	if err != nil {
		t.Fatalf("NewTag() error = %v", err)
	}
	request := func(method, rawURL string) *http.Request {
		req, err := http.NewRequest(method, rawURL, nil)
		if err != nil {
			t.Fatalf("NewRequest() error = %v", err)
		}
		return req
	}
	diagnostics := []transport.Diagnostic{
		{Code: transport.ManifestUnknownErrorCode, Message: "manifest unknown aicr-test-secret"},
		{Code: "AICR-TEST-SECRET", Message: "unlisted code"},
	}
	const tokenURL = "https://auth.example.com/token?scope=repository:team/app:pull&secret=aicr-test-secret"
	tests := []struct {
		name string
		err  error
		want string
	}{
		{name: "manifest request keeps the registry's listed error codes only",
			err: &transport.Error{StatusCode: http.StatusNotFound, Errors: diagnostics,
				Request: request(http.MethodGet, "https://registry.example.com/v2/team/app/manifests/v1")},
			want: "GET https://registry.example.com/v2/team/app/manifests/v1: status 404 Not Found; MANIFEST_UNKNOWN"},
		{name: "token POST to a realm at the manifest path drops the registry's errors",
			err: &transport.Error{StatusCode: http.StatusNotFound, Errors: diagnostics,
				Request: request(http.MethodPost, "https://registry.example.com/v2/team/app/manifests/v1")},
			want: "POST https://registry.example.com/v2/team/app/manifests/v1: status 404 Not Found"},
		{name: "token request drops the query and the registry's errors",
			err: &transport.Error{StatusCode: http.StatusForbidden, Errors: diagnostics,
				Request: request(http.MethodGet, "https://auth.example.com/token?scope=repository:team/app:pull&service=x")},
			want: "GET https://auth.example.com/token: status 403 Forbidden"},
		{name: "wrapped in a url.Error",
			err: &url.Error{Op: "Get", URL: "https://registry.example.com/v2/", Err: &transport.Error{
				StatusCode: http.StatusTooManyRequests, Request: request(http.MethodGet, "https://registry.example.com/v2/")}},
			want: "GET https://registry.example.com/v2/: status 429 Too Many Requests"},
		{name: "token request that got no response drops the query",
			err:  &url.Error{Op: "Get", URL: tokenURL, Err: io.ErrUnexpectedEOF},
			want: `Get "https://auth.example.com/token": unexpected EOF`},
		{name: "realm quoted in go-containerregistry's own error drops the query and fragment",
			err:  stderrors.New(`refusing token-server redirect to "` + tokenURL + `#aicr-test-secret": denied`),
			want: `refusing token-server redirect to "https://auth.example.com/token": denied`},
		{name: "refused relative redirect drops the query and fragment",
			err:  &url.Error{Op: "Get", URL: "/token?sig=aicr-test-secret#aicr-test-secret", Err: stderrors.New("stopped after 10 redirects")},
			want: `Get "/token": stopped after 10 redirects`},
		{name: "refused relative redirect nested in a manifest request drops the query",
			err: &url.Error{Op: "Head", URL: "https://registry.example.com/v2/team/app/manifests/v1",
				Err: &url.Error{Op: "Get", URL: "/token?sig=aicr-test-secret", Err: stderrors.New("stopped after 10 redirects")}},
			want: `Head "https://registry.example.com/v2/team/app/manifests/v1": Get "/token": stopped after 10 redirects`},
		{name: "refused scheme-relative redirect drops the query",
			err:  &url.Error{Op: "Get", URL: "//storage.example.com/blob?sig=aicr-test-secret", Err: stderrors.New("denied")},
			want: `Get "//storage.example.com/blob": denied`},
		{name: "refused scheme-relative redirect drops the userinfo",
			err:  &url.Error{Op: "Get", URL: "//user:aicr-test-secret@storage.example.com/blob", Err: stderrors.New("denied")},
			want: `Get "//storage.example.com/blob": denied`},
		{name: "refused absolute redirect drops the userinfo and query",
			err:  &url.Error{Op: "Get", URL: "https://user:aicr-test-secret@storage.example.com/blob?sig=aicr-test-secret", Err: stderrors.New("denied")},
			want: `Get "https://storage.example.com/blob": denied`},
		{name: "relative URL quoted in text no url.Error carries drops the query",
			err:  stderrors.New(`Get "https://registry.example.com/v2/": refused; Get "/v2/?sig=aicr-test-secret": stopped after 10 redirects`),
			want: `Get "https://registry.example.com/v2/": refused; Get "/v2/": stopped after 10 redirects`},
		{name: "relative URL after a stray quote drops the query",
			err:  stderrors.New(`malformed " reply; Get "/token?sig=aicr-test-secret": stopped after 10 redirects`),
			want: `malformed " reply; Get "/token": stopped after 10 redirects`},
		{name: "url.Error after a stray quote drops the query of a relative URL without a leading slash",
			err: stderrors.Join(stderrors.New(`malformed " reply`),
				&url.Error{Op: "Get", URL: "token?sig=aicr-test-secret", Err: stderrors.New("denied")}),
			want: "malformed \" reply\n" + `Get "token": denied`},
		{name: "url.Error after a stray quote drops the userinfo of a scheme-relative URL",
			err: stderrors.Join(stderrors.New(`malformed " reply`),
				&url.Error{Op: "Get", URL: "//user:aicr-test-secret@storage.example.com/blob", Err: stderrors.New("denied")}),
			want: "malformed \" reply\n" + `Get "//storage.example.com/blob": denied`},
		{name: "nested url.Error after a stray quote drops the query of a relative URL without a leading slash",
			err: stderrors.Join(stderrors.New(`malformed " reply`),
				&url.Error{Op: "Head", URL: "https://registry.example.com/v2/team/app/manifests/v1",
					Err: &url.Error{Op: "Get", URL: "token?sig=aicr-test-secret", Err: stderrors.New("denied")}}),
			want: "malformed \" reply\n" + `Head "https://registry.example.com/v2/team/app/manifests/v1": Get "token": denied`},
		{name: "quoted relative URL without a leading slash that no url.Error carries drops the query",
			err:  stderrors.New(`Get "https://registry.example.com/v2/": refused; Get "token?sig=aicr-test-secret": denied`),
			want: `Get "https://registry.example.com/v2/": refused; Get "token": denied`},
		{name: "quoted scheme-relative URL that no url.Error carries drops the userinfo",
			err:  stderrors.New(`Get "//user:aicr-test-secret@storage.example.com/blob": denied`),
			want: `Get "//storage.example.com/blob": denied`},
		{name: "quoted absolute URL whose userinfo holds a space drops the userinfo",
			err:  stderrors.New(`invalid proxy address "http://user:ab aicr-test-secret@proxy.example.com:3128": invalid userinfo`),
			want: `invalid proxy address "http://proxy.example.com:3128": invalid userinfo`},
		{name: "quoted absolute URL whose userinfo holds an escaped quote drops the userinfo",
			err:  stderrors.New(`Get "https://user:ab\"aicr-test-secret@storage.example.com/blob": denied`),
			want: `Get "https://storage.example.com/blob": denied`},
		{name: "quoted absolute URL whose password holds a fragment mark withholds the authority",
			err:  stderrors.New(`invalid proxy address "http://user:aicr#test-secret@proxy.example.com:3128": denied`),
			want: `invalid proxy address "http://(authority withheld)": denied`},
		{name: "quoted path-less URL with an at sign in its query withholds the authority",
			err:  stderrors.New(`Get "https://auth.example.com?account=me@example.com&token=aicr-test-secret": denied`),
			want: `Get "https://(authority withheld)": denied`},
		{name: "quoted scheme-relative URL with an at sign in its fragment withholds the authority",
			err:  stderrors.New(`Get "//storage.example.com#frag@aicr-test-secret": denied`),
			want: `Get "//(authority withheld)": denied`},
		{name: "quoted URL with a doubled slash before a query holding an at sign withholds the last segment",
			err:  stderrors.New(`Get "https://registry.example.com/a//b?sig=x@aicr-test-secret": denied`),
			want: `Get "https://registry.example.com/a//(authority withheld)": denied`},
		{name: "quoted scheme-relative URL with userinfo and a withheld last segment drops the userinfo",
			err:  stderrors.New(`Get "//user:aicr-test-secret@registry.example.com/a//b?account=me@example.com": denied`),
			want: `Get "//registry.example.com/a//(authority withheld)": denied`},
		{name: "quoted URL with an at sign in a query after its path drops the query",
			err:  stderrors.New(`Get "https://storage.example.com/blob?account=me@example.com&sig=aicr-test-secret": denied`),
			want: `Get "https://storage.example.com/blob": denied`},
		{name: "quoted path-less URL with an at sign after a slash in its query drops the query",
			err:  stderrors.New(`Get "https://auth.example.com?next=/a@aicr-test-secret": denied`),
			want: `Get "https://auth.example.com": denied`},
		{name: "quoted string that does not unquote drops the query",
			err:  stderrors.New(`Get "a/b?sig=aicr-test-secret\q": x`),
			want: `Get "a/b": x`},
		{name: "quoted absolute URL whose query holds a space drops the whole query",
			err:  stderrors.New(`Get "https://storage.example.com/blob?a= &sig=aicr-test-secret": denied`),
			want: `Get "https://storage.example.com/blob": denied`},
		{name: "quoted absolute URL whose query holds an escaped quote drops the whole query",
			err:  stderrors.New(`Get "https://storage.example.com/blob?a=\"&sig=aicr-test-secret": denied`),
			want: `Get "https://storage.example.com/blob": denied`},
		{name: "absolute URL after a space inside a quoted string drops the userinfo",
			err:  stderrors.New(`bad "GET /v2/ https://user:aicr-test-secret@storage.example.com/blob?x=1" reply`),
			want: `bad "GET /v2/ https://storage.example.com/blob" reply`},
		{name: "unquoted URL whose password holds an at sign drops the userinfo",
			err:  stderrors.New(`dial https://user:aicr@test-secret@storage.example.com/blob refused`),
			want: `dial https://storage.example.com/blob refused`},
		{name: "redirect URL quoted in go-containerregistry's own error drops the userinfo",
			err:  stderrors.New(`refusing token-server redirect to "http://user:aicr-test-secret@10.0.0.9/token": private`),
			want: `refusing token-server redirect to "http://10.0.0.9/token": private`},
		{name: "unquoted URL drops the userinfo, query and fragment",
			err:  stderrors.New(`dial https://user:aicr-test-secret@storage.example.com/blob?sig=aicr-test-secret#x refused`),
			want: `dial https://storage.example.com/blob refused`},
		{name: "quoted text without a query keeps its text",
			err:  stderrors.New(`unexpected media type "text/html" from "https://registry.example.com/v2/"`),
			want: `unexpected media type "text/html" from "https://registry.example.com/v2/"`},
		{name: "token response without a token is withheld after the marker",
			err:  stderrors.New(`GET https://auth.example.com/token: no token in bearer response: {"refresh_token":"aicr-test-secret"}`),
			want: "GET https://auth.example.com/token: no token in bearer response (response withheld because it can carry a credential)"},
		{name: "challenge without a realm is withheld after the marker",
			err:  stderrors.New(`malformed www-authenticate, missing realm: map[service:aicr-test-secret]`),
			want: "malformed www-authenticate, missing realm (challenge withheld because the registry chose it)"},
		{name: "unparsable HTTP/1 response is withheld after the marker, keeping the request",
			err: &url.Error{Op: "Head", URL: "https://registry.example.com/v2/team/app/manifests/v1",
				Err: stderrors.New(`net/http: HTTP/1.x transport connection broken: bad Content-Length "aicr-test-secret"`)},
			want: `Head "https://registry.example.com/v2/team/app/manifests/v1": ` +
				"net/http: HTTP/1.x transport connection broken (cause withheld because it can quote the response)"},
		{name: "HTTP/2 GOAWAY debug data is withheld after the marker",
			err: stderrors.New("http2: server sent GOAWAY and closed the connection; " +
				`LastStreamID=1, ErrCode=NO_ERROR, debug="aicr-test-secret"`),
			want: "http2: server sent GOAWAY and closed the connection (details withheld because the server chose them)"},
		{name: "marker inside a redirect URL's query is scrubbed with the query",
			err: &url.Error{Op: "Head", URL: "http://127.0.0.1:1/gone?x=aicr test secret net/http: HTTP/1.x transport connection broken&z=1",
				Err: stderrors.New("connection refused")},
			want: `Head "http://127.0.0.1:1/gone": connection refused`},
		{name: "the first of two markers cuts off the rest",
			err: stderrors.New(`net/http: HTTP/1.x transport connection broken: bad "aicr-test-secret"; ` +
				`no token in bearer response: {"refresh_token":"aicr-test-secret"}`),
			want: "net/http: HTTP/1.x transport connection broken (cause withheld because it can quote the response)"},
		{name: "JSON decode error in a token refresh during the HEAD is replaced, keeping the request",
			err: &url.Error{Op: "Head", URL: "https://registry.example.com/v2/team/app/manifests/v1",
				Err: &json.UnmarshalTypeError{Value: "number 4242424242.5", Type: reflect.TypeFor[int](),
					Struct: "Token", Field: "expires_in"}},
			want: `Head "https://registry.example.com/v2/team/app/manifests/v1": ` +
				"registry response does not decode (details withheld because the registry chose them)"},
		{name: "other errors keep their text", err: io.ErrUnexpectedEOF, want: io.ErrUnexpectedEOF.Error()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := safeLookupCause(tag, tt.err)
			if got.Error() != tt.want {
				t.Errorf("safeLookupCause() = %q, want %q", got, tt.want)
			}
			if stderrors.Unwrap(got) != nil {
				t.Errorf("safeLookupCause() wraps %v, want text only", stderrors.Unwrap(got))
			}
		})
	}
}

func TestClassifyImageLookupErrorAfterContextEnds(t *testing.T) {
	const ref = "registry.example.com/team/app:v1"
	tag, err := name.NewTag(ref)
	if err != nil {
		t.Fatalf("NewTag() error = %v", err)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelExpired()
	const tokenURL = "https://auth.example.com/token?scope=repository:team/app:pull&secret=aicr-test-secret"
	tests := []struct {
		name     string
		ctx      context.Context
		err      error
		wantCode apperrors.ErrorCode
		want     string
	}{
		{name: "canceled token request", ctx: canceled,
			err:      &url.Error{Op: "Get", URL: tokenURL, Err: context.Canceled},
			wantCode: apperrors.ErrCodeCanceled,
			want:     `resolve image ` + ref + `: Get "https://auth.example.com/token": context canceled`},
		{name: "timed-out token request", ctx: expired,
			err:      &url.Error{Op: "Get", URL: tokenURL, Err: context.DeadlineExceeded},
			wantCode: apperrors.ErrCodeTimeout,
			want:     `resolve image ` + ref + `: Get "https://auth.example.com/token": context deadline exceeded`},
		{name: "context error alone", ctx: canceled, err: context.Canceled,
			wantCode: apperrors.ErrCodeCanceled, want: `resolve image ` + ref + `: context canceled`},
		{name: "other error after the deadline", ctx: expired,
			err:      &url.Error{Op: "Get", URL: tokenURL, Err: io.ErrUnexpectedEOF},
			wantCode: apperrors.ErrCodeTimeout,
			want:     `resolve image ` + ref + `: Get "https://auth.example.com/token": unexpected EOF: context deadline exceeded`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifyImageLookupError(tt.ctx, tag, ref, tt.err)
			errorstest.WantError(t, got, tt.wantCode, tt.want)
			if n := strings.Count(got.Error(), tt.ctx.Err().Error()); n != 1 {
				t.Errorf("error %q names %q %d times, want once", got, tt.ctx.Err(), n)
			}
			if !stderrors.Is(got, tt.ctx.Err()) {
				t.Errorf("error %q does not match %v", got, tt.ctx.Err())
			}
			if _, ok := stderrors.AsType[*url.Error](got); ok {
				t.Errorf("error %q keeps the *url.Error and its query", got)
			}
			if strings.Contains(got.Error(), "secret") {
				t.Errorf("error %q contains the token request's query", got)
			}
		})
	}
}

func TestImageResolverRefreshFailedDuringHeadMakesNoGet(t *testing.T) {
	tests := []struct {
		name    string
		refresh func(http.ResponseWriter)
	}{
		{name: "refused with 405", refresh: func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusMethodNotAllowed)
		}},
		{name: "malformed token response", refresh: func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<html>sign in</html>")
		}},
	}
	for _, tt := range tests {
		for _, before := range headStatusesBeforeFailure {
			t.Run(tt.name+" on the "+before.name, func(t *testing.T) {
				var tokens, heads atomic.Int32
				host, requests, _ := startTestRegistry(t, func(next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						challenge := fmt.Sprintf(`Bearer realm="http://%s/token",service="test"`, r.Host)
						switch {
						case r.URL.Path == "/v2/":
							w.Header().Set("WWW-Authenticate", challenge)
							w.WriteHeader(http.StatusUnauthorized)
						case r.URL.Path == "/token":
							// The first exchange succeeds. The refresh that the
							// manifest HEAD's challenge starts fails.
							if tokens.Add(1) > 1 {
								tt.refresh(w)
								return
							}
							_, _ = io.WriteString(w, `{"token":"test"}`)
						case isManifestHead(r) && heads.Add(1) == 1 && before.status != 0:
							w.WriteHeader(before.status)
						case isManifestHead(r):
							w.Header().Set("WWW-Authenticate", challenge+`,scope="repository:team/app:pull"`)
							w.WriteHeader(http.StatusUnauthorized)
						default:
							next.ServeHTTP(w, r)
						}
					})
				})
				resolver := newTestImageResolver(t, host, true)
				ref := host + "/team/app:v1"
				_, err := resolver.Resolve(t.Context(), ref)
				errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, ref)
				if n := tokens.Load(); n != 2 {
					t.Errorf("token requests = %d, want 2, with no GET to start another exchange", n)
				}
				if n := requests.count(http.MethodGet, "team/app", "v1"); n != 0 {
					t.Errorf("GET requests = %d, want 0", n)
				}
			})
		}
	}
}

func TestImageResolverHeadWithoutDigestThenFailedGet(t *testing.T) {
	host, requests, _ := startTestRegistry(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isManifestHead(r) {
				w.Header().Set("Content-Type", ociv1.MediaTypeImageManifest)
				w.Header().Set("Content-Length", "2")
				w.WriteHeader(http.StatusOK)
				return
			}
			if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/manifests/") {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	resolver := newTestImageResolver(t, host, true)
	ref := host + "/team/app:v1"
	_, err := resolver.Resolve(t.Context(), ref)
	errorstest.WantError(t, err, apperrors.ErrCodeRateLimitExceeded, ref)
	if n := requests.count(http.MethodGet, "team/app", "v1"); n != testRetryAttempts {
		t.Errorf("GET requests = %d, want %d", n, testRetryAttempts)
	}
}

func TestImageResolverUnreadableDockerConfigResolvesAnonymously(t *testing.T) {
	host, _, server := startTestRegistry(t, nil)
	image := pushTestImage(t, server, host, "team/app", "v1", "amd64")
	dir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", dir)
	writeTestFile(t, filepath.Join(dir, "config.json"), []byte(`{"auths":`))

	got, err := newTestImageResolver(t, host, false).Resolve(t.Context(), host+"/team/app:v1")
	if err != nil || got != image.Digest.String() {
		t.Fatalf("Resolve() = %q, %v, want %s", got, err, image.Digest)
	}
}

// TestImageResolverWarnsOncePerUnreadableRegistry checks that a registry whose
// credential helper fails is looked up anonymously, with one warning that
// leaves out the helper's output, and that the helper runs once per lookup,
// whether credHelpers names it for the registry or it is the default
// credsStore, which both the repository and the registry key would ask.
func TestImageResolverWarnsOncePerUnreadableRegistry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake credential helper is a shell script")
	}
	host, _, server := startTestRegistry(t, nil)
	image := pushTestImage(t, server, host, "team/app", "v1", "amd64")
	for _, tt := range []struct {
		name   string
		config string
	}{
		{name: "credHelpers entry for the registry", config: fmt.Sprintf(`{"credHelpers":{%q:"aicr-test-failing"}}`, host)},
		{name: "default credsStore", config: `{"credsStore":"aicr-test-failing"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			previousLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previousLogger) })
			// The helper records each run, writes a credential and then
			// fails, so its error carries the credential.
			const secret = "aicr-test-helper-secret"
			helpers := t.TempDir()
			runs := filepath.Join(helpers, "runs")
			script := fmt.Sprintf("#!/bin/sh\ncat >/dev/null\necho run >>%q\n"+
				"printf '%%s' '{\"Username\":\"user\",\"Secret\":%q}'\nexit 1\n", runs, secret)
			helper := filepath.Join(helpers, "docker-credential-aicr-test-failing")
			if err := os.WriteFile(helper, []byte(script), 0o755); err != nil { //nolint:gosec // test needs an executable stub
				t.Fatalf("write credential helper: %v", err)
			}
			t.Setenv("PATH", helpers+string(os.PathListSeparator)+os.Getenv("PATH"))
			dir := t.TempDir()
			t.Setenv("DOCKER_CONFIG", dir)
			writeTestFile(t, filepath.Join(dir, "config.json"), []byte(tt.config))
			resolver := newTestImageResolver(t, host, false)
			for range 2 {
				got, err := resolver.Resolve(t.Context(), host+"/team/app:v1")
				if err != nil || got != image.Digest.String() {
					t.Fatalf("Resolve() = %q, %v, want %s", got, err, image.Digest)
				}
			}
			warnings := 0
			for line := range strings.Lines(logs.String()) {
				if strings.Contains(line, "level=WARN") && strings.Contains(line, "registry="+host+" ") {
					warnings++
				}
			}
			if warnings != 1 {
				t.Errorf("warnings naming %s = %d, want 1; logs:\n%s", host, warnings, logs.String())
			}
			if recorded, err := os.ReadFile(runs); err != nil {
				t.Errorf("read helper runs: %v", err)
			} else if n := strings.Count(string(recorded), "run\n"); n != 2 {
				t.Errorf("credential helper runs = %d, want 2, one per lookup", n)
			}
			if strings.Contains(logs.String(), secret) {
				t.Errorf("logs contain the credential helper's output:\n%s", logs.String())
			}
		})
	}
}

func TestImageResolverGetFallbackReusesHeadAuthentication(t *testing.T) {
	var tokens atomic.Int32
	var requireToken atomic.Bool
	host, requests, server := startTestRegistry(t, func(next http.Handler) http.Handler {
		withoutDigest := rewriteManifestHeaders(func(h http.Header) { h.Del(dockerContentDigestHeader) })(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v2/":
				w.Header().Set("WWW-Authenticate",
					fmt.Sprintf(`Bearer realm="http://%s/token",service="test"`, r.Host))
				w.WriteHeader(http.StatusUnauthorized)
			case "/token":
				tokens.Add(1)
				_, _ = io.WriteString(w, `{"token":"test"}`)
			default:
				if requireToken.Load() && r.Header.Get("Authorization") != "Bearer test" {
					w.Header().Set("WWW-Authenticate",
						fmt.Sprintf(`Bearer realm="http://%s/token",service="test"`, r.Host))
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				withoutDigest.ServeHTTP(w, r)
			}
		})
	})
	image := pushTestImage(t, server, host, "team/app", "v1", "amd64")
	requireToken.Store(true)
	got, err := newTestImageResolver(t, host, true).Resolve(t.Context(), host+"/team/app:v1")
	if err != nil || got != image.Digest.String() {
		t.Fatalf("Resolve() = %q, %v, want %s", got, err, image.Digest)
	}
	if n := requests.count(http.MethodGet, "team/app", "v1"); n != 1 {
		t.Errorf("GET requests = %d, want 1", n)
	}
	if n := tokens.Load(); n != 1 {
		t.Errorf("token requests = %d, want 1, shared by the HEAD and the GET", n)
	}
}

func TestImageResolverBoundsManifestBody(t *testing.T) {
	oversized := bytes.Repeat([]byte(" "), int(defaults.ImageManifestMaxBytes)+1)
	serveOversized := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ociv1.MediaTypeImageManifest)
		w.Header().Set("Content-Length", fmt.Sprint(len(oversized)))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(oversized)
		}
	}
	tests := []struct {
		name     string
		redirect bool
	}{
		{name: "served at the manifest path"},
		{name: "redirected to another path", redirect: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, requests, _ := startTestRegistry(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case strings.Contains(r.URL.Path, "/manifests/") && tt.redirect:
						http.Redirect(w, r, "/storage/manifest", http.StatusTemporaryRedirect)
					case strings.Contains(r.URL.Path, "/manifests/"), strings.HasPrefix(r.URL.Path, "/storage/"):
						serveOversized(w, r)
					default:
						next.ServeHTTP(w, r)
					}
				})
			})
			ref := host + "/team/app:v1"
			_, err := newTestImageResolver(t, host, true).Resolve(t.Context(), ref)
			errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, "registry response exceeds")
			if n := requests.count(http.MethodGet, "team/app", "v1"); n != 1 {
				t.Errorf("GET requests = %d, want 1", n)
			}
		})
	}
}

func TestImageResolverHeadWithoutDigestThenNotAManifest(t *testing.T) {
	const page = "<html>not a registry</html>"
	host, requests, _ := startTestRegistry(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.Contains(r.URL.Path, "/manifests/") {
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Content-Length", fmt.Sprint(len(page)))
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, page)
			}
		})
	})
	resolver := newTestImageResolver(t, host, true)
	ref := host + "/team/app:v1"
	got, err := resolver.Resolve(t.Context(), ref)
	errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, ref)
	if got != "" {
		t.Errorf("Resolve() = %q, want empty", got)
	}
	if n := requests.count(http.MethodHead, "team/app", "v1"); n != 1 {
		t.Errorf("HEAD requests = %d, want 1", n)
	}
	if n := requests.count(http.MethodGet, "team/app", "v1"); n != 1 {
		t.Errorf("GET requests = %d, want 1", n)
	}
}

func TestImageResolverChecksFallbackManifestBody(t *testing.T) {
	const page = "<html>sign in</html>"
	const bodySecret = "aicr-test-body-secret"
	const numberSecret = "4242424242"
	manifest := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":%q,"digest":%q,"size":2},"layers":[]}`,
		ociv1.MediaTypeImageManifest, ociv1.MediaTypeImageConfig, digest.FromString("{}"))
	index := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"manifests":[]}`, ociv1.MediaTypeImageIndex)
	indexOf := func(manifests string) string {
		return strings.Replace(index, `"manifests":[]`, `"manifests":[`+manifests+`]`, 1)
	}
	layer := fmt.Sprintf(`{"mediaType":%q,"digest":%q,"size":2}`, ociv1.MediaTypeImageLayerGzip, digest.FromString("{}"))
	listed := fmt.Sprintf(`{"mediaType":%q,"digest":%q,"size":%d}`,
		ociv1.MediaTypeImageManifest, digest.FromString(manifest), len(manifest))
	tests := []struct {
		name      string
		mediaType string
		body      string
		wantErr   string
	}{
		{name: "image manifest", mediaType: ociv1.MediaTypeImageManifest, body: manifest},
		{name: "image manifest with trailing whitespace", mediaType: ociv1.MediaTypeImageManifest, body: manifest + "\n"},
		{name: "image index", mediaType: ociv1.MediaTypeImageIndex, body: index},
		{name: "image index with a manifest", mediaType: ociv1.MediaTypeImageIndex, body: indexOf(listed)},
		{name: "index with a manifest that has no digest", mediaType: ociv1.MediaTypeImageIndex,
			body: indexOf(listed + ",{}"), wantErr: "it has no digest in manifests[1]"},
		{name: "page served as an image manifest", mediaType: ociv1.MediaTypeImageManifest, body: page,
			wantErr: "not the " + ociv1.MediaTypeImageManifest},
		{name: "page served as an image index", mediaType: ociv1.MediaTypeImageIndex, body: page,
			wantErr: "not the " + ociv1.MediaTypeImageIndex},
		{name: "manifest followed by a page", mediaType: ociv1.MediaTypeImageManifest, body: manifest + page,
			wantErr: "not a single JSON value"},
		{name: "manifest followed by a second JSON value", mediaType: ociv1.MediaTypeImageManifest, body: manifest + "{}",
			wantErr: "not a single JSON value"},
		{name: "manifest without schemaVersion 2", mediaType: ociv1.MediaTypeImageManifest, body: "{}",
			wantErr: "its schemaVersion is not 2"},
		{name: "manifest with another schemaVersion", mediaType: ociv1.MediaTypeImageManifest,
			body:    strings.Replace(manifest, `"schemaVersion":2`, `"schemaVersion":`+numberSecret, 1),
			wantErr: "its schemaVersion is not 2"},
		{name: "index with another schemaVersion", mediaType: ociv1.MediaTypeImageIndex,
			body:    strings.Replace(index, `"schemaVersion":2`, `"schemaVersion":`+numberSecret, 1),
			wantErr: "its schemaVersion is not 2"},
		{name: "index served as an image manifest", mediaType: ociv1.MediaTypeImageManifest, body: index,
			wantErr: "it declares " + ociv1.MediaTypeImageIndex},
		{name: "index without mediaType served as an image manifest", mediaType: ociv1.MediaTypeImageManifest,
			body: `{"schemaVersion":2,"manifests":[]}`, wantErr: "it has no config"},
		{name: "manifest without layers", mediaType: ociv1.MediaTypeImageManifest,
			body: strings.Replace(manifest, `,"layers":[]`, "", 1), wantErr: "it has no layers"},
		{name: "manifest with a layer that has no digest", mediaType: ociv1.MediaTypeImageManifest,
			body:    strings.Replace(manifest, `"layers":[]`, `"layers":[`+layer+`,{}]`, 1),
			wantErr: "it has no digest in layers[1]"},
		{name: "manifest with a layer", mediaType: ociv1.MediaTypeImageManifest,
			body: strings.Replace(manifest, `"layers":[]`, `"layers":[`+layer+`]`, 1)},
		{name: "manifest without mediaType served as an image index", mediaType: ociv1.MediaTypeImageIndex,
			body:    strings.Replace(manifest, `"mediaType":"`+ociv1.MediaTypeImageManifest+`",`, "", 1),
			wantErr: "it has no manifests"},
		{name: "manifest declaring an unknown media type", mediaType: ociv1.MediaTypeImageManifest,
			body:    strings.Replace(manifest, ociv1.MediaTypeImageManifest, bodySecret, 1),
			wantErr: "it declares another media type"},
		{name: "manifest with a config digest that does not parse", mediaType: ociv1.MediaTypeImageManifest,
			body:    strings.Replace(manifest, digest.FromString("{}").String(), bodySecret, 1),
			wantErr: "it does not parse as one"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, requests, _ := startTestRegistry(t, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !strings.Contains(r.URL.Path, "/manifests/") {
						next.ServeHTTP(w, r)
						return
					}
					w.Header().Set("Content-Type", tt.mediaType)
					w.Header().Set("Content-Length", fmt.Sprint(len(tt.body)))
					w.WriteHeader(http.StatusOK)
					if r.Method == http.MethodGet {
						_, _ = io.WriteString(w, tt.body)
					}
				})
			})
			ref := host + "/team/app:v1"
			got, err := newTestImageResolver(t, host, true).Resolve(t.Context(), ref)
			if tt.wantErr == "" {
				if want := digest.FromString(tt.body).String(); err != nil || got != want {
					t.Errorf("Resolve() = %q, %v, want %s", got, err, want)
				}
			} else {
				errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, tt.wantErr)
				if got != "" {
					t.Errorf("Resolve() = %q, want empty", got)
				}
				if err != nil && (strings.Contains(err.Error(), bodySecret) || strings.Contains(err.Error(), numberSecret)) {
					t.Errorf("error %q repeats a value from the body", err)
				}
			}
			if n := requests.count(http.MethodGet, "team/app", "v1"); n != 1 {
				t.Errorf("GET requests = %d, want 1", n)
			}
		})
	}
}

func TestBoundedBodyReturnsNoBytesPastTheCap(t *testing.T) {
	limit := int(defaults.ImageManifestMaxBytes)
	tests := []struct {
		name    string
		size    int
		wantErr bool
	}{
		{name: "exactly the cap", size: limit},
		{name: "one byte past the cap", size: limit + 1, wantErr: true},
		{name: "far past the cap", size: 2 * limit, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body := &boundedBody{ReadCloser: io.NopCloser(bytes.NewReader(make([]byte, tt.size)))}
			data, err := io.ReadAll(body)
			if tt.wantErr {
				errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, "registry response exceeds")
				n, readErr := body.Read(make([]byte, 8))
				if n != 0 {
					t.Errorf("Read() after the cap = %d bytes, want 0", n)
				}
				errorstest.WantError(t, readErr, apperrors.ErrCodeUnavailable, "registry response exceeds")
			} else if err != nil {
				t.Fatalf("ReadAll() error = %v", err)
			}
			if len(data) > limit {
				t.Errorf("read %d bytes, want at most %d", len(data), limit)
			}
			if !tt.wantErr && len(data) != limit {
				t.Errorf("read %d bytes, want %d", len(data), limit)
			}
		})
	}
}

type countingCloser struct {
	io.Reader
	closes int
}

func (c *countingCloser) Close() error {
	c.closes++
	return nil
}

// TestTruncatedBodyClosesAtTheCut checks that an error body longer than the
// cut-off is closed once it is read to the cut-off, and closed only once.
func TestTruncatedBodyClosesAtTheCut(t *testing.T) {
	limit := int(defaults.ImageLookupErrorBodyMaxBytes)
	tests := []struct {
		name            string
		size            int
		wantClosedAtCut bool
	}{
		{name: "shorter than the cut-off", size: limit - 1},
		{name: "longer than the cut-off", size: limit + 100, wantClosedAtCut: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inner := &countingCloser{Reader: bytes.NewReader(make([]byte, tt.size))}
			body := &truncatedBody{limited: io.LimitedReader{R: inner, N: int64(limit)}, body: inner}
			data, err := io.ReadAll(body)
			if err != nil {
				t.Fatalf("ReadAll() error = %v", err)
			}
			if want := min(tt.size, limit); len(data) != want {
				t.Errorf("read %d bytes, want %d", len(data), want)
			}
			if closedAtCut := inner.closes == 1; closedAtCut != tt.wantClosedAtCut {
				t.Errorf("closes after reading = %d, want closed at the cut-off %v", inner.closes, tt.wantClosedAtCut)
			}
			for range 2 {
				if err := body.Close(); err != nil {
					t.Errorf("Close() error = %v", err)
				}
			}
			if inner.closes != 1 {
				t.Errorf("closes = %d, want 1", inner.closes)
			}
		})
	}
}

func TestImageResolverChecksManifestContentType(t *testing.T) {
	tests := []struct {
		name        string
		contentType func(original string) string
		wantErr     bool
	}{
		{name: "media type with a parameter",
			contentType: func(original string) string { return original + "; charset=utf-8" }},
		{name: "media type with a malformed parameter",
			contentType: func(original string) string { return original + "; charset" }},
		{name: "media type with a duplicate parameter",
			contentType: func(original string) string { return original + "; a=1; a=2" }},
		{name: "OCI image index",
			contentType: func(string) string { return ociv1.MediaTypeImageIndex }},
		{name: "Docker image manifest",
			contentType: func(string) string { return "application/vnd.docker.distribution.manifest.v2+json" }},
		{name: "Docker manifest list",
			contentType: func(string) string { return "application/vnd.docker.distribution.manifest.list.v2+json" }},
		{name: "Docker schema 1 manifest",
			contentType: func(string) string { return "application/vnd.docker.distribution.manifest.v1+prettyjws" },
			wantErr:     true},
		{name: "not a manifest despite a digest",
			contentType: func(string) string { return "text/html" }, wantErr: true},
		{name: "content type carrying a secret",
			contentType: func(string) string { return "application/x-aicr-test-secret" }, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, requests, server := startTestRegistry(t, rewriteManifestHeaders(func(h http.Header) {
				h.Set("Content-Type", tt.contentType(h.Get("Content-Type")))
			}))
			image := pushTestImage(t, server, host, "team/app", "v1", "amd64")
			resolver := newTestImageResolver(t, host, true)
			ref := host + "/team/app:v1"

			got, err := resolver.Resolve(t.Context(), ref)
			if tt.wantErr {
				errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, ref)
				if sent := tt.contentType(""); err != nil && strings.Contains(err.Error(), sent) {
					t.Errorf("error %q repeats the content type %q", err, sent)
				}
			} else if err != nil || got != image.Digest.String() {
				t.Fatalf("Resolve() = %q, %v, want %s", got, err, image.Digest)
			}
			if n := requests.count(http.MethodHead, "team/app", "v1"); n != 1 {
				t.Errorf("HEAD requests = %d, want 1", n)
			}
			if n := requests.count(http.MethodGet, "team/app", "v1"); n != 0 {
				t.Errorf("GET requests = %d, want 0", n)
			}
		})
	}
}

func TestImageResolverRejectsNonSHA256RegistryDigest(t *testing.T) {
	host, _, server := startTestRegistry(t, rewriteManifestHeaders(func(h http.Header) {
		h.Set(dockerContentDigestHeader, digest.SHA512.FromString("manifest").String())
	}))
	pushTestImage(t, server, host, "team/app", "v1", "amd64")
	resolver := newTestImageResolver(t, host, true)
	ref := host + "/team/app:v1"
	_, err := resolver.Resolve(t.Context(), ref)
	errorstest.WantError(t, err, apperrors.ErrCodeUnavailable, "sha512 digest")
}

func TestImageResolverUsesDockerCredentials(t *testing.T) {
	const (
		username      = "registry-user"
		password      = "registry-secret"
		registryToken = "registry-token-secret"
	)
	encoded := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
	var requireAuth atomic.Bool
	host, _, server := startTestRegistry(t, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			authorization := r.Header.Get("Authorization")
			if requireAuth.Load() && authorization != "Basic "+encoded && authorization != "Bearer "+registryToken {
				w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	image := pushTestImage(t, server, host, "team/private", "v1", "amd64")
	requireAuth.Store(true)
	ref := host + "/team/private:v1"

	writeConfig := func(t *testing.T, auth string, failingHelperFor string) {
		t.Helper()
		dir := t.TempDir()
		t.Setenv("DOCKER_CONFIG", dir)
		helpers := ""
		if failingHelperFor != "" {
			helpers = fmt.Sprintf(`,"credHelpers":{%q:"aicr-test-missing-helper"}`, failingHelperFor)
		}
		writeTestFile(t, filepath.Join(dir, "config.json"),
			[]byte(fmt.Sprintf(`{"auths":{%q:{"auth":%q}}%s}`, host, auth, helpers)))
	}

	t.Run("credential from Docker config", func(t *testing.T) {
		writeConfig(t, encoded, "")
		got, err := newTestImageResolver(t, host, false).Resolve(t.Context(), ref)
		if err != nil || got != image.Digest.String() {
			t.Fatalf("Resolve() = %q, %v, want %s", got, err, image.Digest)
		}
	})

	t.Run("registry token from Docker config", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("DOCKER_CONFIG", dir)
		writeTestFile(t, filepath.Join(dir, "config.json"),
			[]byte(fmt.Sprintf(`{"auths":{%q:{"registrytoken":%q}}}`, host, registryToken)))
		got, err := newTestImageResolver(t, host, false).Resolve(t.Context(), ref)
		if err != nil || got != image.Digest.String() {
			t.Fatalf("Resolve() = %q, %v, want %s", got, err, image.Digest)
		}
	})

	other := base64.StdEncoding.EncodeToString([]byte("other-user:other-secret"))
	for _, tc := range []struct {
		name                string
		configKey           string
		configAuth, envAuth string
	}{
		{name: "DOCKER_AUTH_CONFIG overrides the config for the registry",
			configKey: host, configAuth: other, envAuth: encoded},
		{name: "a repository credential in the config is read before DOCKER_AUTH_CONFIG",
			configKey: host + "/team/private", configAuth: encoded, envAuth: other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("DOCKER_CONFIG", dir)
			writeTestFile(t, filepath.Join(dir, "config.json"),
				[]byte(fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, tc.configKey, tc.configAuth)))
			resolver := newTestImageResolver(t, host, false)
			t.Setenv("DOCKER_AUTH_CONFIG", fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, host, tc.envAuth))
			got, err := resolver.Resolve(t.Context(), ref)
			if err != nil || got != image.Digest.String() {
				t.Fatalf("Resolve() = %q, %v, want %s", got, err, image.Digest)
			}
		})
	}

	t.Run("failing helper for another registry keeps this credential", func(t *testing.T) {
		writeConfig(t, encoded, "index.docker.io")
		got, err := newTestImageResolver(t, host, false).Resolve(t.Context(), ref)
		if err != nil || got != image.Digest.String() {
			t.Fatalf("Resolve() = %q, %v, want %s", got, err, image.Digest)
		}
	})

	t.Run("failing helper for this registry looks it up anonymously", func(t *testing.T) {
		writeConfig(t, encoded, host)
		_, err := newTestImageResolver(t, host, false).Resolve(t.Context(), ref)
		errorstest.WantError(t, err, apperrors.ErrCodeUnauthorized, ref)
	})

	t.Run("failing credsStore keeps this registry's own helper", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("the fake credential helper is a shell script")
		}
		helpers := t.TempDir()
		script := fmt.Sprintf("#!/bin/sh\ncat >/dev/null\nprintf '%%s' '{\"Username\":%q,\"Secret\":%q}'\n",
			username, password)
		helper := filepath.Join(helpers, "docker-credential-aicr-test-registry")
		if err := os.WriteFile(helper, []byte(script), 0o755); err != nil { //nolint:gosec // test needs an executable stub
			t.Fatalf("write credential helper: %v", err)
		}
		t.Setenv("PATH", helpers+string(os.PathListSeparator)+os.Getenv("PATH"))
		dir := t.TempDir()
		t.Setenv("DOCKER_CONFIG", dir)
		writeTestFile(t, filepath.Join(dir, "config.json"), []byte(fmt.Sprintf(
			`{"credsStore":"aicr-test-missing-helper","credHelpers":{%q:"aicr-test-registry"}}`, host)))
		got, err := newTestImageResolver(t, host, false).Resolve(t.Context(), ref)
		if err != nil || got != image.Digest.String() {
			t.Fatalf("Resolve() = %q, %v, want %s", got, err, image.Digest)
		}
	})

	t.Run("no credential", func(t *testing.T) {
		_, err := newTestImageResolver(t, host, true).Resolve(t.Context(), ref)
		errorstest.WantError(t, err, apperrors.ErrCodeUnauthorized, ref)
	})

	t.Run("wrong credential is not echoed", func(t *testing.T) {
		const wrongPassword = "wrong-secret"
		wrong := base64.StdEncoding.EncodeToString([]byte(username + ":" + wrongPassword))
		writeConfig(t, wrong, "")
		_, err := newTestImageResolver(t, host, false).Resolve(t.Context(), ref)
		if err == nil {
			t.Fatal("Resolve() error = nil, want Unauthorized")
		}
		errorstest.WantError(t, err, apperrors.ErrCodeUnauthorized, ref)
		for _, secret := range []string{wrongPassword, wrong, password, encoded} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error %q contains a credential", err)
			}
		}
	})
}
