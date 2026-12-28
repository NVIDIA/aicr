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
	"context"
	"encoding/base64"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/distribution/reference"
	dockerconfig "github.com/docker/cli/cli/config"
	"github.com/docker/cli/cli/config/configfile"
	"github.com/docker/cli/cli/config/credentials"
	dockertypes "github.com/docker/cli/cli/config/types"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/opencontainers/go-digest"
	"golang.org/x/sync/errgroup"

	"aicr.run/pkg/defaults"
	apperrors "aicr.run/pkg/errors"
	"aicr.run/pkg/netutil"
)

// ImageResolver looks up the digest an image tag points at in its registry.
// A tag can move, so each call asks the registry again. Create one with
// NewImageResolver. It is safe for concurrent use.
type ImageResolver struct {
	plainHTTP []string
	// base sends the requests that pass the resolver's own transport
	// checks.
	base        http.RoundTripper
	remote      []remote.Option
	timeout     time.Duration
	concurrency int
}

// ImageResolverOption configures an ImageResolver.
type ImageResolverOption func(*ImageResolver)

// WithPlainHTTPHosts lets the registries at hosts be reached over plain HTTP,
// which protects neither credentials nor the digest in transit, so it suits
// only local and test registries. A listed registry can be reached over plain
// HTTP even when HTTPS works but answers slowly. Each host is matched against
// the registry as the image reference writes it, such as registry.local, or
// localhost:5000 when the reference sets a port. Docker Hub is matched as
// index.docker.io. A plain HTTP token realm or redirect target is refused
// unless its host, as that URL writes it, is listed too. Listing a host lifts
// only the HTTPS requirement. Every other registry is reached over HTTPS only.
func WithPlainHTTPHosts(hosts ...string) ImageResolverOption {
	return func(r *ImageResolver) {
		r.plainHTTP = append(r.plainHTTP, hosts...)
	}
}

// NewImageResolver returns an ImageResolver that authenticates with the
// credentials the Docker configuration holds for each registry, or, when
// there is no Docker configuration, the Podman auth file (REGISTRY_AUTH_FILE
// or containers/auth.json). When a configuration is found, DOCKER_AUTH_CONFIG
// takes precedence over its credentials for the image's repository and
// registry keys. A credential held for the image's repository, such as
// registry.example.com/team/app, takes precedence over one held for its
// registry, including one in DOCKER_AUTH_CONFIG. In the Podman auth file, as
// in Podman, a credential held for a namespace, such as
// registry.example.com/team, is used for the repositories under it, after the
// repository's own, and is read from the file alone. A repository credential
// in a Docker configuration is never used for another repository. When a
// registry's credentials cannot be read, because the credential
// configuration cannot be read or parsed or a credential helper fails, it
// logs a warning and looks up that registry anonymously.
//
// Credentials are read for one lookup at a time across the process. A lookup
// stops waiting for a credential helper when its timeout or ctx ends, and the
// helper finishes in the background, so a slow helper delays the lookups
// queued behind it until it returns or their own timeouts end.
//
// Each lookup is bounded by defaults.ImageDigestLookupTimeout, and ResolveAll
// runs at most defaults.ImageDigestLookupConcurrency lookups at once. Failed
// and throttled registry requests are retried, and a lookup can end one
// retry backoff, a few seconds at most, after its timeout or ctx ends.
func NewImageResolver(opts ...ImageResolverOption) *ImageResolver {
	r := &ImageResolver{
		base:        remote.DefaultTransport,
		timeout:     defaults.ImageDigestLookupTimeout,
		concurrency: defaults.ImageDigestLookupConcurrency,
	}
	for _, opt := range opts {
		opt(r)
	}
	r.remote = []remote.Option{
		remote.WithAuthFromKeychain(&dockerKeychain{}),
		remote.WithTransport(boundedBodies{next: boundedRedirects{next: recordManifestHead{
			next: httpsOnly{next: r.base, plainHTTP: r.plainHTTP}}}}),
	}
	return r
}

// dockerKeychain resolves each registry's credentials as NewImageResolver
// documents. A registry whose credentials cannot be read resolves as
// anonymous, so its failure leaves the others' credentials in use, and is
// warned about once.
type dockerKeychain struct {
	warned sync.Map
}

// Resolve resolves target as ResolveContext does, bounded by
// defaults.ImageDigestLookupTimeout.
func (k *dockerKeychain) Resolve(target authn.Resource) (authn.Authenticator, error) {
	ctx, cancel := context.WithTimeout(context.Background(), defaults.ImageDigestLookupTimeout)
	defer cancel()
	return k.ResolveContext(ctx, target)
}

// read returns target's credentials. Once ended reports that the lookup has
// stopped waiting, it starts no read and returns an error in place of a
// failed read's anonymous fallback. A read that has started can still launch
// a credential helper after the lookup ends.
func (k *dockerKeychain) read(target authn.Resource, ended func() error) (authn.Authenticator, error) {
	if err := ended(); err != nil {
		return nil, apperrors.WrapCtxErr(err, apperrors.ErrCodeTimeout,
			"read registry credentials for "+target.RegistryStr())
	}
	var cfg dockertypes.AuthConfig
	cf, found, err := loadCredentialConfig()
	if err == nil && found {
		cfg, err = readAuthConfig(cf, target, ended)
	}
	if err != nil {
		if endErr := ended(); endErr != nil {
			return nil, apperrors.WrapCtxErr(endErr, apperrors.ErrCodeTimeout,
				"read registry credentials for "+target.RegistryStr())
		}
		// The error is left out. A failing credential helper's error carries
		// what the helper wrote to stdout, which can be a credential.
		if _, seen := k.warned.LoadOrStore(target.RegistryStr(), true); !seen {
			slog.Warn("failed to read registry credentials, looking up the registry anonymously",
				"registry", target.RegistryStr(),
				"cause", "the credential configuration cannot be read or parsed, or a credential helper failed")
		}
		return authn.Anonymous, nil
	}
	if cfg == (dockertypes.AuthConfig{}) {
		return authn.Anonymous, nil
	}
	return authn.FromConfig(authn.AuthConfig{
		Username:      cfg.Username,
		Password:      cfg.Password,
		Auth:          cfg.Auth,
		IdentityToken: cfg.IdentityToken,
		RegistryToken: cfg.RegistryToken,
	}), nil
}

// loadCredentialConfig returns the Docker configuration when config.json
// exists in $DOCKER_CONFIG, or in $HOME/.docker when DOCKER_CONFIG is empty,
// and otherwise the first of REGISTRY_AUTH_FILE and containers/auth.json,
// under XDG_RUNTIME_DIR or the XDG configuration directory, that exists.
// found reports whether any does. It returns an error when a location cannot
// be checked or holds a file that is not a regular file, such as a named
// pipe, or when the file it finds cannot be read or parsed.
func loadCredentialConfig() (cf *credentialConfig, found bool, err error) {
	home, homeErr := os.UserHomeDir()
	dockerDir := os.Getenv("DOCKER_CONFIG")
	if dockerDir == "" && homeErr == nil {
		dockerDir = filepath.Join(home, ".docker")
	}
	if dockerDir != "" {
		exists, statErr := isFile(filepath.Join(dockerDir, "config.json"))
		if statErr != nil {
			return nil, false, statErr
		}
		if exists {
			// Given an empty path, Load reads the directory it cached on its
			// first call.
			docker, loadErr := dockerconfig.Load(dockerDir)
			if loadErr != nil {
				return nil, false, apperrors.Wrap(apperrors.ErrCodeInternal, "load the Docker configuration", loadErr)
			}
			return &credentialConfig{ConfigFile: docker}, true, nil
		}
	}
	configDir := os.Getenv("XDG_CONFIG_HOME")
	if configDir == "" && homeErr == nil {
		configDir = filepath.Join(home, ".config")
	}
	var candidates []string
	if path := os.Getenv("REGISTRY_AUTH_FILE"); path != "" {
		candidates = append(candidates, filepath.Clean(path))
	}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		candidates = append(candidates, filepath.Join(dir, "containers", "auth.json"))
	}
	if configDir != "" {
		candidates = append(candidates, filepath.Join(configDir, "containers", "auth.json"))
	}
	for _, path := range candidates {
		exists, statErr := isFile(path)
		if statErr != nil {
			return nil, false, statErr
		}
		if exists {
			cf, err = loadAuthFile(path)
			return cf, err == nil, err
		}
	}
	return nil, false, nil
}

// credentialConfig is a credential configuration. podman reports a Podman
// auth file, whose credHelpers podmanHelpers holds under the keys the file
// gives them. Its Docker configuration holds only the file's auths, with an
// entry that holds no credential for each one that failed to decode, and
// undecodable holds each such entry's error under the key the file gives it.
type credentialConfig struct {
	*configfile.ConfigFile
	podman        bool
	podmanHelpers map[string]string
	undecodable   map[string]error
}

// podmanAuthFile holds the fields Podman reads from an auth file. Any other
// field, such as credsStore, is ignored whatever its type.
type podmanAuthFile struct {
	Auths map[string]struct {
		Auth          string `json:"auth"`
		IdentityToken string `json:"identitytoken"`
	} `json:"auths"`
	CredHelpers map[string]string `json:"credHelpers"`
}

// loadAuthFile parses the Podman auth file at path as a credentialConfig
// whose Docker Hub auths keys are the ones withDockerHubKeys gives. An auths
// entry is decoded as Podman decodes it. One whose auth field is not base64
// fails a read of its key, not the whole file, and one that does not decode
// to user:password, an empty one included, holds no credential, even beside
// an identitytoken. A file that is empty or holds data after its JSON object
// is an error, as it is to Podman.
func loadAuthFile(path string) (*credentialConfig, error) {
	f, err := os.Open(path) //nolint:gosec // the path is the user's own auth file
	if err != nil {
		return nil, apperrors.Wrap(apperrors.ErrCodeInternal, "open the registry auth file", err)
	}
	defer func() { _ = f.Close() }()
	decoder := json.NewDecoder(f)
	var file podmanAuthFile
	if err = decoder.Decode(&file); err != nil {
		return nil, apperrors.Wrap(apperrors.ErrCodeInternal, "parse the registry auth file", err)
	}
	if _, trailing := decoder.Token(); !stderrors.Is(trailing, io.EOF) {
		return nil, apperrors.New(apperrors.ErrCodeInternal, "the registry auth file holds data after its JSON object")
	}
	auths := make(map[string]dockertypes.AuthConfig, len(file.Auths))
	undecodable := make(map[string]error)
	for key, entry := range file.Auths {
		auth := dockertypes.AuthConfig{ServerAddress: key}
		decoded, decodeErr := base64.StdEncoding.DecodeString(entry.Auth)
		if decodeErr != nil {
			auths[key] = auth
			undecodable[key] = apperrors.Wrap(apperrors.ErrCodeInternal,
				"decode the registry auth file's credential for "+key, decodeErr)
			continue
		}
		if user, password, ok := strings.Cut(string(decoded), ":"); ok {
			auth.Username, auth.Password = user, strings.Trim(password, "\x00")
			auth.IdentityToken = entry.IdentityToken
		}
		auths[key] = auth
	}
	return &credentialConfig{
		ConfigFile:    &configfile.ConfigFile{AuthConfigs: withDockerHubKeys(auths)},
		podman:        true,
		podmanHelpers: file.CredHelpers,
		undecodable:   undecodable,
	}, nil
}

// withDockerHubKeys returns a copy of entries in which each docker.io/<path>
// key is replaced by index.docker.io/<path>, and https://index.docker.io/v1/
// holds the entry of the Docker Hub alias that comes first by keyPrecedes for
// the host docker.io. Those are the keys a Docker configuration gives Docker
// Hub.
func withDockerHubKeys(entries map[string]dockertypes.AuthConfig) map[string]dockertypes.AuthConfig {
	renamed := make(map[string]dockertypes.AuthConfig, len(entries))
	for key, value := range entries {
		renamed[key] = value
	}
	var registryKey string
	for key, value := range entries {
		switch {
		case strings.HasPrefix(key, dockerHubPodmanKey+"/"):
			delete(renamed, key)
			renamed[name.DefaultRegistry+strings.TrimPrefix(key, dockerHubPodmanKey)] = value
		case !isDockerHubAlias(key):
		case registryKey == "" || keyPrecedes(key, registryKey, dockerHubPodmanKey, entries):
			registryKey = key
		}
	}
	if registryKey != "" {
		renamed[authn.DefaultAuthKey] = entries[registryKey]
	}
	return renamed
}

// isDockerHubAlias reports whether key is one Podman reads as Docker Hub's
// registry, such as docker.io, registry-1.docker.io or
// https://index.docker.io/v1/.
func isDockerHubAlias(key string) bool {
	host := strings.TrimPrefix(strings.TrimPrefix(key, "http://"), "https://")
	if host != key {
		host, _, _ = strings.Cut(host, "/")
	}
	switch host {
	case dockerHubPodmanKey, "registry-1.docker.io", name.DefaultRegistry:
		return true
	}
	return false
}

// dockerHubPodmanKey is the key a Podman auth file gives Docker Hub.
const dockerHubPodmanKey = "docker.io"

// isFile reports whether path is a regular file or a symbolic link to one. A
// directory is not one, and neither is a path that does not exist, including
// a path under a file, such as /dev/null/config.json. Any other file, such as
// a named pipe or a device, is an error, as is any other failure to check,
// such as a directory the process cannot search.
func isFile(path string) (bool, error) {
	fi, err := os.Stat(path) //nolint:gosec // only the user's own credential locations
	switch {
	case err == nil && fi.IsDir():
		return false, nil
	case err == nil && !fi.Mode().IsRegular():
		// Opening a named pipe blocks until a writer opens it. Passing over
		// the file would use a later location's credentials, which neither
		// Docker nor Podman reads in its place.
		return false, apperrors.New(apperrors.ErrCodeInvalidRequest,
			"a registry credential file is not a regular file: "+path)
	case err == nil:
		return true, nil
	case stderrors.Is(err, fs.ErrNotExist), stderrors.Is(err, syscall.ENOTDIR):
		return false, nil
	default:
		return false, apperrors.Wrap(apperrors.ErrCodeInternal, "check a registry credential file", err)
	}
}

// readAuthConfig returns target's credential from cf, held under its
// repository key or, failing that, its registry key. In a Podman auth file,
// as Podman reads one, each namespace that holds the repository is read
// between them, the longest first, so registry.example.com/team/app also
// reads registry.example.com/team, from the file alone and not from
// DOCKER_AUTH_CONFIG. Each key is read once, and the registry key reads only
// credentials keyed by a registry, so one repository's credential is never
// used for another. A read fails for a key whose entry did not decode. A
// failed read of a repository or namespace key goes on to the next key, and
// its error is returned when the registry key holds no credential. A
// credential helper that fails for the repository key is taken to fail for
// the registry key too, which then reads only DOCKER_AUTH_CONFIG. A target
// that is a registry has only its registry key. A Podman auth file's helper
// for the registry is read by readPodmanHelper in place of the file's
// registry credentials, after its repository and namespace credentials. No
// key is read once ended reports that the lookup has stopped waiting.
func readAuthConfig(cf *credentialConfig, target authn.Resource, ended func() error) (dockertypes.AuthConfig, error) {
	keys := []string{target.String()}
	if repository, ok := strings.CutPrefix(target.String(), target.RegistryStr()+"/"); ok && cf.podman {
		for i := strings.LastIndex(repository, "/"); i > 0; i = strings.LastIndex(repository[:i], "/") {
			keys = append(keys, target.RegistryStr()+"/"+repository[:i])
		}
	}
	if keys[0] != target.RegistryStr() {
		keys = append(keys, target.RegistryStr())
	}
	var repositoryErr error
	var failedHelper string
	for i, key := range keys {
		registryKey := i == len(keys)-1
		if err := ended(); err != nil {
			return dockertypes.AuthConfig{}, apperrors.WrapCtxErr(err, apperrors.ErrCodeTimeout,
				"read the credential for "+key)
		}
		if registryKey {
			scoped := *cf
			scoped.ConfigFile = withoutRepositoryKeys(cf.ConfigFile)
			cf = &scoped
		}
		podmanKey := key
		if key == name.DefaultRegistry {
			key, podmanKey = authn.DefaultAuthKey, dockerHubPodmanKey
		}
		var cfg dockertypes.AuthConfig
		var err error
		switch helper, ok := cf.podmanHelpers[podmanKey]; {
		case ok && registryKey:
			// Podman asks a helper only for a registry, by docker.io for Docker
			// Hub.
			cfg, err = readPodmanHelper(helper, key, podmanKey)
		case i > 0 && !registryKey:
			cfg = cf.AuthConfigs[key]
		case registryKey && failedHelper != "" && credentialHelper(cf.ConfigFile, key) == failedHelper:
			cfg, err = envAuthConfig(key)
		default:
			cfg, err = cf.GetAuthConfig(key)
			if err != nil {
				failedHelper = credentialHelper(cf.ConfigFile, key)
			}
		}
		// docker/cli returns no server address when it finds no entry, and
		// Podman never reads an entry under the empty key.
		if err == nil && cfg.ServerAddress != "" && !holdsCredential(cfg) {
			err = cf.undecodable[cfg.ServerAddress]
		}
		if err != nil {
			// A repository key that matches no credHelpers entry is read from
			// the default credsStore, whose failure, like that of a helper
			// for the repository, must not hide the registry's own helper.
			if !registryKey {
				repositoryErr = apperrors.Wrap(apperrors.ErrCodeUnavailable, "read the repository credential", err)
				continue
			}
			return dockertypes.AuthConfig{}, apperrors.Wrap(apperrors.ErrCodeUnavailable, "read the registry credential", err)
		}
		// GetAuthConfig sets ServerAddress even when it finds no credential.
		cfg.ServerAddress = ""
		if cfg != (dockertypes.AuthConfig{}) {
			return cfg, nil
		}
	}
	return dockertypes.AuthConfig{}, repositoryErr
}

// readPodmanHelper returns the credential DOCKER_AUTH_CONFIG holds for key
// or, failing that, the one helper holds for podmanKey, asked by that key as
// Podman asks it.
func readPodmanHelper(helper, key, podmanKey string) (dockertypes.AuthConfig, error) {
	cfg, err := envAuthConfig(key)
	if err != nil || holdsCredential(cfg) {
		return cfg, err
	}
	var none configfile.ConfigFile
	cfg, err = credentials.NewNativeStore(&none, helper).Get(podmanKey)
	if err != nil {
		return dockertypes.AuthConfig{}, apperrors.Wrap(apperrors.ErrCodeUnavailable,
			"ask credential helper "+helper+" for "+podmanKey, err)
	}
	return cfg, nil
}

// envAuthConfig returns the credential DOCKER_AUTH_CONFIG holds for key.
func envAuthConfig(key string) (dockertypes.AuthConfig, error) {
	var none configfile.ConfigFile
	cfg, err := none.GetAuthConfig(key)
	if err != nil {
		return dockertypes.AuthConfig{}, apperrors.Wrap(apperrors.ErrCodeUnavailable,
			"read DOCKER_AUTH_CONFIG for "+key, err)
	}
	return cfg, nil
}

// credentialHelper returns the credential helper cf asks for key, or "" when
// cf reads key from its own file.
func credentialHelper(cf *configfile.ConfigFile, key string) string {
	if helper, ok := cf.CredentialHelpers[key]; ok {
		return helper
	}
	return cf.CredentialsStore
}

// withoutRepositoryKeys returns a copy of cf with only the credentials keyed
// by a registry, which a read of a registry matches by host alone. A key with
// a leading scheme, such as https://index.docker.io/v1/, names its registry
// whatever its path. A key without one names a registry when it has no path,
// or only an API version with a trailing slash, such as
// registry.example.com/v1/. Any other path, such as
// registry.example.com/team/app or registry.example.com/v1, can scope the key
// to a repository, so it is kept out. Of each host's keys, only the one that
// comes first by keyPrecedes is kept, and Docker Hub's
// https://index.docker.io/v1/ is always kept.
func withoutRepositoryKeys(cf *configfile.ConfigFile) *configfile.ConfigFile {
	scoped := *cf
	scoped.AuthConfigs = make(map[string]dockertypes.AuthConfig, len(cf.AuthConfigs))
	chosen := make(map[string]string, len(cf.AuthConfigs))
	for key, auth := range cf.AuthConfigs {
		if !namesRegistry(key) {
			continue
		}
		// Docker Hub's credential is read by this exact key.
		if key == authn.DefaultAuthKey {
			scoped.AuthConfigs[key] = auth
			continue
		}
		// Docker matches a host's keys in map order, so one key per host is
		// kept to give the same credential on every read.
		host := credentials.ConvertToHostname(key)
		if held, ok := chosen[host]; ok && !keyPrecedes(key, held, host, cf.AuthConfigs) {
			continue
		}
		chosen[host] = key
	}
	for _, key := range chosen {
		scoped.AuthConfigs[key] = cf.AuthConfigs[key]
	}
	return &scoped
}

// keyPrecedes reports whether key comes before held, two keys in auths for
// host. The host itself comes first, then a key whose entry holds a
// credential, then the key that sorts first.
func keyPrecedes(key, held, host string, auths map[string]dockertypes.AuthConfig) bool {
	if (key == host) != (held == host) {
		return key == host
	}
	if keyHolds, heldHolds := holdsCredential(auths[key]), holdsCredential(auths[held]); keyHolds != heldHolds {
		return keyHolds
	}
	return key < held
}

// holdsCredential reports whether auth holds anything that authenticates,
// which its server address does not.
func holdsCredential(auth dockertypes.AuthConfig) bool {
	auth.ServerAddress = ""
	return auth != (dockertypes.AuthConfig{})
}

// namesRegistry reports whether key is a registry key as withoutRepositoryKeys
// defines one.
func namesRegistry(key string) bool {
	// Docker reads a key with a scheme by its host, and Podman reads an http
	// or https key the same way.
	if scheme, _, hasScheme := strings.Cut(key, "://"); hasScheme && !strings.Contains(scheme, "/") {
		return true
	}
	_, path, _ := strings.Cut(key, "/")
	switch path {
	case "", "v1/", "v2/":
		return true
	}
	return false
}

// credentialReads admits one credential read at a time across the process.
// It is released when the read returns, not when its caller stops waiting, so
// a hung credential helper leaves at most one read running and no reads
// queued behind it.
var credentialReads = make(chan struct{}, 1)

// ResolveContext returns target's credentials, read once credentialReads
// admits it. It returns once ctx ends and starts no read after ctx has ended.
// A credential helper cannot be interrupted, so a read that has started runs
// until its helper exits, and its result is dropped. Once ctx has ended it
// returns ctx's error, even for a read that has finished.
func (k *dockerKeychain) ResolveContext(ctx context.Context, target authn.Resource) (authn.Authenticator, error) {
	message := "read registry credentials for " + target.RegistryStr()
	select {
	case credentialReads <- struct{}{}:
	case <-ctx.Done():
		return nil, apperrors.WrapCtxErr(ctx.Err(), apperrors.ErrCodeTimeout, message)
	}
	type resolved struct {
		auth authn.Authenticator
		err  error
	}
	done := make(chan resolved, 1)
	go func() {
		defer func() { <-credentialReads }()
		auth, err := k.read(target, ctx.Err)
		done <- resolved{auth: auth, err: err}
	}()
	select {
	case r := <-done:
		// A read can finish after ctx ends without checking it, such as one
		// that finds no configuration.
		if err := ctx.Err(); err != nil {
			return nil, apperrors.WrapCtxErr(err, apperrors.ErrCodeTimeout, message)
		}
		return r.auth, r.err
	case <-ctx.Done():
		return nil, apperrors.WrapCtxErr(ctx.Err(), apperrors.ErrCodeTimeout, message)
	}
}

// Resolve returns the digest, written sha256:<hex>, of the manifest that the
// tag in ref points at. For a multi-platform image that is the digest of the
// image index. ref is read as a container runtime reads it, so busybox means
// docker.io/library/busybox:latest. A ref that carries a digest returns that
// digest without a request.
//
// The error names the reference and carries one of these codes:
//   - ErrCodeInvalidRequest: ref does not parse, or carries a digest that is
//     not sha256
//   - ErrCodeNotFound: the registry has no manifest for the tag
//   - ErrCodeUnauthorized: the registry refused the request (401 or 403)
//   - ErrCodeRateLimitExceeded: the registry throttled the request (429)
//   - ErrCodeTimeout: ctx expired, or the lookup ran past its own timeout
//   - ErrCodeCanceled: ctx was canceled
//   - ErrCodeUnavailable: any other registry or network failure
func (r *ImageResolver) Resolve(ctx context.Context, ref string) (string, error) {
	tagged, pinned, err := tagToResolve(ref)
	if err != nil || pinned != "" {
		return pinned, err
	}
	return r.lookup(ctx, tagged)
}

// ImageDigest is the outcome of resolving one image reference.
type ImageDigest struct {
	// Reference is the image reference as given.
	Reference string
	// Digest is the resolved digest. It is empty when Err is set.
	Digest string
	// Err is why the reference could not be resolved, with the codes Resolve
	// documents.
	Err error
}

// ResolveAll resolves every reference in refs as Resolve does and returns one
// result per reference, in the order of refs. References that normalize to
// the same image, such as busybox and docker.io/library/busybox:latest, are
// looked up once and share the result, so they never get different digests.
// A failure does not stop the other lookups. Once ctx ends, each lookup that
// has not finished reports the context error.
func (r *ImageResolver) ResolveAll(ctx context.Context, refs []string) []ImageDigest {
	results := make([]ImageDigest, len(refs))
	firstOf := make(map[string]int, len(refs))
	sameAs := map[int]int{}
	var group errgroup.Group
	group.SetLimit(r.concurrency)
	for i, ref := range refs {
		results[i].Reference = ref
		tagged, pinned, err := tagToResolve(ref)
		if err != nil || pinned != "" {
			results[i].Digest, results[i].Err = pinned, err
			continue
		}
		key := tagged.String()
		if first, ok := firstOf[key]; ok {
			sameAs[i] = first
			continue
		}
		firstOf[key] = i
		group.Go(func() error {
			results[i].Digest, results[i].Err = r.lookup(ctx, tagged)
			return nil
		})
	}
	// Every goroutine returns nil, so Wait only waits.
	_ = group.Wait()
	for i, first := range sameAs {
		results[i].Digest, results[i].Err = results[first].Digest, results[first].Err
	}
	return results
}

// tagToResolve returns the normalized tagged reference that ref names, or,
// when ref carries a digest, that digest.
func tagToResolve(ref string) (reference.NamedTagged, string, error) {
	named, err := parseImageReference(ref)
	if err != nil {
		return nil, "", err
	}
	if digested, ok := named.(reference.Digested); ok {
		return nil, digested.Digest().String(), nil
	}
	tagged, ok := named.(reference.NamedTagged)
	if !ok {
		return nil, "", apperrors.New(apperrors.ErrCodeInternal,
			fmt.Sprintf("image reference %q has neither a tag nor a digest after normalization", ref))
	}
	return tagged, "", nil
}

// parseImageReference parses ref as a container runtime does. It adds the
// latest tag when ref has neither a tag nor a digest, and drops the tag when
// ref has both. It returns an ErrCodeInvalidRequest error when ref does not
// parse or carries a digest that is not sha256.
func parseImageReference(ref string) (reference.Named, error) {
	named, err := reference.ParseDockerRef(ref)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.ErrCodeInvalidRequest,
			fmt.Sprintf("invalid image reference %q", netutil.UnlessCredential(ref)), netutil.CauseUnlessCredential(ref, err))
	}
	if digested, ok := named.(reference.Digested); ok && digested.Digest().Algorithm() != digest.SHA256 {
		return nil, apperrors.New(apperrors.ErrCodeInvalidRequest,
			fmt.Sprintf("image reference %q carries a %s digest, not sha256", ref, digested.Digest().Algorithm()))
	}
	return named, nil
}

// lookup asks the registry which digest named's tag points at.
func (r *ImageResolver) lookup(ctx context.Context, named reference.NamedTagged) (string, error) {
	key := named.String()
	if err := ctx.Err(); err != nil {
		return "", apperrors.WrapCtxErr(err, apperrors.ErrCodeTimeout, "resolve image "+key)
	}
	ctx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	tag, err := registryTag(named, r.plainHTTP)
	if err != nil {
		return "", apperrors.Wrap(apperrors.ErrCodeInvalidRequest,
			fmt.Sprintf("invalid image reference %s", key), err)
	}
	// One Puller per lookup lets the GET fallback reuse the HEAD's credential
	// and token.
	puller, err := remote.NewPuller(r.remote...)
	if err != nil {
		return "", apperrors.Wrap(apperrors.ErrCodeInternal, "resolve image "+key, err)
	}
	head := &manifestHead{tag: tag}
	desc, err := puller.Head(context.WithValue(ctx, manifestHeadKey{}, head), tag)
	status, refused := stderrors.AsType[*transport.Error](err)
	_, unreached := stderrors.AsType[*url.Error](err)
	headUnsupported := refused && askedForManifest(status.Request, tag) &&
		(status.StatusCode == http.StatusMethodNotAllowed || status.StatusCode == http.StatusNotImplemented)
	var typeParses bool
	if err == nil {
		// go-containerregistry accepts any Content-Type that is not empty.
		_, typeParses = parseMediaType(desc.MediaType)
	}
	headRejected := head.answered.Load() && (err != nil && !refused && !unreached || err == nil && !typeParses)
	switch {
	case (headUnsupported && head.answered.Load() || headRejected) && ctx.Err() == nil:
		// The registry answered the HEAD but does not serve HEAD, or answered
		// it without a usable digest, content type or length. A failure before
		// the HEAD was answered, such as a malformed token response, would only
		// repeat in the GET.
		var got *remote.Descriptor
		if got, err = puller.Get(ctx, tag); err == nil {
			if err = checkManifestBody(got); err == nil {
				desc = &got.Descriptor
			}
		}
	case headRejected:
		// The lookup ended before a GET. Any error the HEAD returned is
		// replaced, because go-containerregistry's error quotes a digest header
		// it cannot parse.
		err = stderrors.New("registry answered the manifest HEAD without a usable digest, content type or length")
	}
	if err != nil {
		return "", classifyImageLookupError(ctx, tag, key, err)
	}
	if desc.Digest.Algorithm != string(digest.SHA256) {
		return "", apperrors.New(apperrors.ErrCodeUnavailable,
			fmt.Sprintf("resolve image %s: registry returned a %s digest, not sha256", key, desc.Digest.Algorithm))
	}
	if _, ok := imageManifestMediaType(desc.MediaType); !ok {
		// The content type is left out, because a registry can put anything
		// in it.
		return "", apperrors.New(apperrors.ErrCodeUnavailable,
			fmt.Sprintf("resolve image %s: registry answered with a content type that is not an image manifest or index", key))
	}
	return desc.Digest.String(), nil
}

// registryTag returns the go-containerregistry tag for named, marked insecure
// when plainHTTP lists its registry.
func registryTag(named reference.NamedTagged, plainHTTP []string) (name.Tag, error) {
	domain := reference.Domain(named)
	registry, err := name.NewRegistry(domain)
	if err == nil && slices.Contains(plainHTTP, registry.RegistryStr()) {
		registry, err = name.NewRegistry(domain, name.Insecure)
	}
	if err != nil {
		return name.Tag{}, err
	}
	// Built from named's parts, because reparsing its string would reject
	// some registries it can hold, such as an uppercase single-label host.
	return registry.Repo(reference.Path(named)).Tag(named.Tag()), nil
}

// imageManifestMediaType returns the media type a Content-Type header names
// and whether it is an image manifest or index. Parameters such as charset
// are ignored, malformed ones included.
func imageManifestMediaType(contentType types.MediaType) (types.MediaType, bool) {
	mediaType, ok := parseMediaType(contentType)
	return mediaType, ok && isImageManifestMediaType(string(mediaType))
}

// parseMediaType returns the media type a Content-Type header names, without
// its parameters, and whether it parses as a type and subtype. The
// parameters are not parsed.
func parseMediaType(contentType types.MediaType) (types.MediaType, bool) {
	base, _, _ := strings.Cut(string(contentType), ";")
	mediaType, _, err := mime.ParseMediaType(base)
	// mime.ParseMediaType also accepts a Content-Disposition value, which
	// has no subtype.
	return types.MediaType(mediaType), err == nil && strings.Contains(mediaType, "/")
}

// checkManifestBody returns an error when a fetched manifest is not the image
// manifest or index its content type names, such as an error page served with
// a manifest content type, whose digest would pin nothing pullable. The body
// must be one JSON value with schemaVersion 2 and, if it declares a
// mediaType, the content type's. An image manifest must have a config and
// layers, each with a digest. An index must have manifests, each with a
// digest. Empty layers and manifests arrays are accepted. A content type that
// names neither kind is not checked.
func checkManifestBody(got *remote.Descriptor) error {
	mediaType, ok := imageManifestMediaType(got.MediaType)
	if !ok {
		return nil
	}
	notThat := fmt.Sprintf("registry served a body that is not the %s its content type names", mediaType)
	// The parsers below decode only the first JSON value, and trailing data
	// still changes the digest.
	if !json.Valid(got.Manifest) {
		return apperrors.New(apperrors.ErrCodeUnavailable, notThat+": not a single JSON value")
	}
	var schemaVersion int64
	var declared types.MediaType
	var missing string
	var err error
	if mediaType.IsIndex() {
		var index *v1.IndexManifest
		if index, err = v1.ParseIndexManifest(bytes.NewReader(got.Manifest)); err == nil {
			schemaVersion, declared = index.SchemaVersion, index.MediaType
			if index.Manifests == nil {
				missing = "manifests"
			}
			for i, manifest := range index.Manifests {
				if manifest.Digest.Hex == "" {
					missing = fmt.Sprintf("digest in manifests[%d]", i)
					break
				}
			}
		}
	} else {
		var manifest *v1.Manifest
		if manifest, err = v1.ParseManifest(bytes.NewReader(got.Manifest)); err == nil {
			schemaVersion, declared = manifest.SchemaVersion, manifest.MediaType
			// An empty layers array decodes to a non-nil slice, so only a
			// missing one is nil.
			switch {
			case manifest.Config.Digest.Hex == "":
				missing = "config"
			case manifest.Layers == nil:
				missing = "layers"
			default:
				for i, layer := range manifest.Layers {
					if layer.Digest.Hex == "" {
						missing = fmt.Sprintf("digest in layers[%d]", i)
						break
					}
				}
			}
		}
	}
	// A value from the body is named only when it is a known media type,
	// because a registry can put anything in it, and the parse error is left
	// out, because go-containerregistry quotes a digest it cannot parse.
	switch {
	case err != nil:
		return apperrors.New(apperrors.ErrCodeUnavailable, notThat+": it does not parse as one")
	case schemaVersion != 2:
		return apperrors.New(apperrors.ErrCodeUnavailable, notThat+": its schemaVersion is not 2")
	case declared != "" && declared != mediaType && isImageManifestMediaType(string(declared)):
		return apperrors.New(apperrors.ErrCodeUnavailable, fmt.Sprintf("%s: it declares %s", notThat, declared))
	case declared != "" && declared != mediaType:
		return apperrors.New(apperrors.ErrCodeUnavailable, notThat+": it declares another media type")
	case missing != "":
		return apperrors.New(apperrors.ErrCodeUnavailable, fmt.Sprintf("%s: it has no %s", notThat, missing))
	}
	return nil
}

// httpsOnly refuses a plain HTTP request to a host that WithPlainHTTPHosts
// did not name, loopback, .localhost and private network registries
// included.
type httpsOnly struct {
	next      http.RoundTripper
	plainHTTP []string
}

func (t httpsOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme == "http" && !slices.Contains(t.plainHTTP, req.URL.Host) {
		return nil, apperrors.New(apperrors.ErrCodeUnavailable,
			fmt.Sprintf("refusing plain HTTP to %s, which WithPlainHTTPHosts did not name", req.URL.Host))
	}
	return t.next.RoundTrip(req)
}

// manifestHead records whether the registry answered one lookup's HEAD of
// tag's manifest. lookup passes it in the request context under
// manifestHeadKey.
type manifestHead struct {
	tag      name.Tag
	answered atomic.Bool
}

type manifestHeadKey struct{}

// recordManifestHead marks the manifestHead in a request's context answered
// when the registry responds to that HEAD or to a redirect of it with anything
// but a 401, which is a challenge, not an answer.
type recordManifestHead struct {
	next http.RoundTripper
}

func (t recordManifestHead) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err == nil && req.Method == http.MethodHead && resp.StatusCode != http.StatusUnauthorized {
		if head, ok := req.Context().Value(manifestHeadKey{}).(*manifestHead); ok && askedForManifest(req, head.tag) {
			head.answered.Store(true)
		}
	}
	return resp, err
}

// boundedRedirects refuses a request that was reached through more than
// defaults.ImageLookupMaxRedirects redirects, a POST redirected to another
// host, and a redirect to another host given as a private, loopback,
// link-local or unspecified IP address. It sends a redirected request without
// a Referer header, and fails a redirect whose Location does not parse as a
// URL with an error that leaves the Location out.
type boundedRedirects struct {
	next http.RoundTripper
}

func (t boundedRedirects) RoundTrip(req *http.Request) (*http.Response, error) {
	// net/http sets Referer to the previous URL, query included, such as a
	// signed storage URL's signature.
	if req.Response != nil && req.Header.Get("Referer") != "" {
		req = req.Clone(req.Context())
		req.Header.Del("Referer")
	}
	// The manifest client's CheckRedirect sets no hop limit.
	hops, first := 0, req
	for ; first.Response != nil && first.Response.Request != nil; first = first.Response.Request {
		if hops++; hops > defaults.ImageLookupMaxRedirects {
			return nil, apperrors.New(apperrors.ErrCodeUnavailable,
				fmt.Sprintf("stopped after %d redirects", defaults.ImageLookupMaxRedirects))
		}
	}
	// The only POST is the OAuth token request, whose body holds the stored
	// identity token and is resent after a 307 or 308.
	if req.Method == http.MethodPost && !strings.EqualFold(req.URL.Host, first.URL.Host) {
		return nil, apperrors.New(apperrors.ErrCodeUnavailable,
			fmt.Sprintf("refusing to resend a POST to %s, which %s redirected it to", req.URL.Host, first.URL.Host))
	}
	// The ping client follows redirects with no check of its own.
	if host := req.URL.Hostname(); req.Response != nil && !strings.EqualFold(host, first.URL.Hostname()) &&
		isPrivateAddress(host) {

		return nil, apperrors.New(apperrors.ErrCodeUnavailable,
			fmt.Sprintf("refusing a redirect from %s to the private address %s", first.URL.Hostname(), host))
	}
	resp, err := t.next.RoundTrip(req)
	if err != nil || !isFollowedRedirect(resp.StatusCode) {
		return resp, err
	}
	// net/http's own error for this quotes the Location, query included.
	if loc := resp.Header.Get("Location"); loc != "" {
		if _, parseErr := req.URL.Parse(loc); parseErr != nil {
			_ = resp.Body.Close()
			return nil, apperrors.New(apperrors.ErrCodeUnavailable,
				fmt.Sprintf("%s answered %d with a Location header that is not a valid URL", req.URL.Host, resp.StatusCode))
		}
	}
	return resp, nil
}

// isFollowedRedirect reports whether net/http's client follows a response
// with status code to its Location.
func isFollowedRedirect(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	}
	return false
}

// isPrivateAddress reports whether host is an IP address that is private,
// loopback, link-local or unspecified. It accepts canonical IPv4 and IPv6,
// with a zone or IPv4-mapped, and the inet_aton IPv4 forms the system
// resolver accepts, such as 127.1 and 2130706433.
func isPrivateAddress(host string) bool {
	host, _, _ = strings.Cut(host, "%")
	addr, err := netip.ParseAddr(host)
	if err != nil {
		var ok bool
		if addr, ok = parseLegacyIPv4(host); !ok {
			return false
		}
	}
	addr = addr.Unmap()
	return addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsUnspecified()
}

// parseLegacyIPv4 parses an inet_aton IPv4 form, which has one to four
// dot-separated parts, each decimal, hexadecimal (0x) or octal (leading 0).
// The last part fills the bytes that remain, so 127.1 and 2130706433 are both
// 127.0.0.1.
func parseLegacyIPv4(host string) (netip.Addr, bool) {
	parts := strings.Split(host, ".")
	if len(parts) > 4 {
		return netip.Addr{}, false
	}
	var b [4]byte
	for i, part := range parts[:len(parts)-1] {
		v, err := strconv.ParseUint(part, 0, 8)
		if err != nil {
			return netip.Addr{}, false
		}
		b[i] = byte(v)
	}
	last, err := strconv.ParseUint(parts[len(parts)-1], 0, 8*(5-len(parts)))
	if err != nil {
		return netip.Addr{}, false
	}
	for i := len(parts) - 1; i < 4; i++ {
		b[i] = byte(last >> (8 * (3 - i))) //nolint:gosec // the shift leaves one byte of a value ParseUint bounded
	}
	return netip.AddrFrom4(b), true
}

// boundedBodies fails a registry response whose body grows past
// defaults.ImageManifestMaxBytes, whatever its path, because a manifest
// request can be redirected to any path. An error response's body, status
// 400 or higher, instead ends after defaults.ImageLookupErrorBodyMaxBytes, so
// a large error page keeps its status.
type boundedBodies struct {
	next http.RoundTripper
}

func (t boundedBodies) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	switch {
	case err != nil:
	case resp.StatusCode >= http.StatusBadRequest:
		// A longer error body is reported without its status, so a 429 or 503
		// would be neither retried nor classified.
		resp.Body = &truncatedBody{
			limited: io.LimitedReader{R: resp.Body, N: defaults.ImageLookupErrorBodyMaxBytes}, body: resp.Body}
	default:
		resp.Body = &boundedBody{ReadCloser: resp.Body}
	}
	return resp, err
}

// truncatedBody ends a response body after
// defaults.ImageLookupErrorBodyMaxBytes and closes it there, so its
// connection is released even when the body is replaced without being
// closed. Closing it again does nothing.
type truncatedBody struct {
	limited io.LimitedReader
	body    io.ReadCloser
	closed  bool
}

func (b *truncatedBody) Read(p []byte) (int, error) {
	n, err := b.limited.Read(p)
	if b.limited.N <= 0 {
		_ = b.Close()
	}
	return n, err
}

func (b *truncatedBody) Close() error {
	if b.closed {
		return nil
	}
	b.closed = true
	return b.body.Close()
}

type boundedBody struct {
	io.ReadCloser
	read int64
}

// Read fails once the body grows past defaults.ImageManifestMaxBytes and never
// returns a byte past it. Every Read after that returns 0 and the same error.
func (b *boundedBody) Read(p []byte) (int, error) {
	const limit = defaults.ImageManifestMaxBytes
	if b.read > limit {
		return 0, errResponseTooLarge()
	}
	// One byte past the cap tells a body of exactly the cap from a longer one.
	if room := limit - b.read + 1; int64(len(p)) > room {
		p = p[:room]
	}
	n, err := b.ReadCloser.Read(p)
	b.read += int64(n)
	if b.read > limit {
		return n - int(b.read-limit), errResponseTooLarge()
	}
	return n, err
}

func errResponseTooLarge() error {
	return apperrors.New(apperrors.ErrCodeUnavailable,
		fmt.Sprintf("registry response exceeds %d bytes", defaults.ImageManifestMaxBytes))
}

// classifyImageLookupError returns the error for a failed lookup of tag, a
// tag or digest reference written ref. Once ctx, the lookup's own context, has ended, the code is
// Timeout or Canceled whatever err is, and the text still names the step that
// stalled. A 404 is NotFound only when it answered tag's manifest request,
// not the ping or token exchange. Otherwise the code follows err's HTTP
// status. The returned error never wraps err. Its cause is ctx's error once
// ctx has ended and safeLookupCause(tag, err) otherwise, and its text
// describes err by safeLookupCause(tag, err) either way.
func classifyImageLookupError(ctx context.Context, tag name.Reference, ref string, err error) error {
	message := "resolve image " + ref
	if ctxErr := ctx.Err(); ctxErr != nil {
		cause := safeLookupCause(tag, err).Error()
		if stderrors.Is(err, ctxErr) {
			// ctxErr is the returned error's cause, which prints it.
			cause = strings.TrimSuffix(strings.TrimSuffix(cause, ctxErr.Error()), ": ")
		}
		if cause != "" {
			message += ": " + cause
		}
		return apperrors.WrapCtxErr(ctxErr, apperrors.ErrCodeTimeout, message)
	}
	code := apperrors.ErrCodeUnavailable
	if response, ok := stderrors.AsType[*transport.Error](err); ok {
		switch response.StatusCode {
		case http.StatusNotFound:
			if askedForManifest(response.Request, tag) {
				code = apperrors.ErrCodeNotFound
			}
		case http.StatusUnauthorized, http.StatusForbidden:
			code = apperrors.ErrCodeUnauthorized
		case http.StatusTooManyRequests:
			code = apperrors.ErrCodeRateLimitExceeded
		}
	}
	return apperrors.Wrap(code, message, safeLookupCause(tag, err))
}

// safeLookupCause returns text that describes err and wraps nothing. A
// *transport.Error is described by its request's method, the request URL
// without its query, the status and, for tag's manifest request only, the
// registry's error codes that registryErrorCodes lists, without the
// registry's messages. Any other error keeps its text, with these parts
// withheld:
//   - the text of a JSON decode error its chain reaches, replaced by fixed
//     text
//   - the userinfo, query and fragment of the URL of each url.Error its chain
//     reaches, of each absolute URL, and of each quoted URL
//   - the text after each responseQuotes marker, where the error quotes a
//     registry's response
func safeLookupCause(tag name.Reference, err error) error {
	// A *transport.Error keeps the request, whose header or body can hold a
	// credential, and quotes the response, which can hold one too.
	response, ok := stderrors.AsType[*transport.Error](err)
	if !ok {
		text := withoutJSONDecodeError(err, err.Error())
		for next := err; next != nil; {
			urlErr, isURLErr := stderrors.AsType[*url.Error](next)
			if !isURLErr {
				break
			}
			text = strings.ReplaceAll(text, strconv.Quote(urlErr.URL), strconv.Quote(withoutURLQuery(urlErr.URL)))
			next = urlErr.Err
		}
		// The text is scrubbed as well as the chain, because
		// go-containerregistry's ping error joins its HTTPS and plain HTTP
		// failures in a type that has no Unwrap. The url.Error that net/http
		// returns and go-containerregistry's errors quote a URL, relative ones
		// included, as a Go string. Quoted strings are scrubbed before
		// absoluteURL runs, because a quoted query can hold a space or a
		// quote, which ends absoluteURL's match. Response quotes are cut last,
		// because a marker inside a URL's query would otherwise cut off the
		// URL's closing quote, and the query with it would go unscrubbed.
		text = quotedString.ReplaceAllStringFunc(text, withoutQuotedURLQuery)
		text = absoluteURL.ReplaceAllString(text, "$1$2")
		return stderrors.New(withoutResponseQuotes(relativeURLQuery.ReplaceAllString(text, "$1")))
	}
	text := fmt.Sprintf("status %d %s", response.StatusCode, http.StatusText(response.StatusCode))
	if req := response.Request; req != nil && req.URL != nil {
		text = fmt.Sprintf("%s %s://%s%s: %s", req.Method, req.URL.Scheme, req.URL.Host, req.URL.Path, text)
	}
	if askedForManifest(response.Request, tag) {
		for _, diagnostic := range response.Errors {
			if slices.Contains(registryErrorCodes, diagnostic.Code) {
				text += "; " + string(diagnostic.Code)
			}
		}
	}
	return stderrors.New(text)
}

// registryErrorCodes are the error codes the distribution specification and
// docker/distribution define. A registry chooses each code's text, so a code
// outside this list could carry anything.
var registryErrorCodes = []transport.ErrorCode{
	transport.BlobUnknownErrorCode, transport.BlobUploadInvalidErrorCode,
	transport.BlobUploadUnknownErrorCode, transport.DigestInvalidErrorCode,
	transport.ManifestBlobUnknownErrorCode, transport.ManifestInvalidErrorCode,
	transport.ManifestUnknownErrorCode, transport.ManifestUnverifiedErrorCode,
	transport.NameInvalidErrorCode, transport.NameUnknownErrorCode,
	transport.SizeInvalidErrorCode, transport.TagInvalidErrorCode,
	transport.UnauthorizedErrorCode, transport.DeniedErrorCode,
	transport.UnsupportedErrorCode, transport.TooManyRequestsErrorCode,
	transport.UnknownErrorCode, transport.UnavailableErrorCode,
}

// absoluteURL matches an absolute URL, with its scheme as the first group and
// its host and path as the second, which leaves out its userinfo, query and
// fragment.
var absoluteURL = regexp.MustCompile(`(\b[a-zA-Z][a-zA-Z0-9+.-]*://)(?:[^\s"'/?#]*@)?([^\s"'?#]*)(?:[?#][^\s"']*)?`)

// quotedString matches a Go-quoted string.
var quotedString = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

// relativeURLQuery matches the query and fragment of a URL that begins with a
// slash after a double quote, keeping the quote and the part before them as
// its first group. It catches such a URL that quotedString paired wrongly
// because of a stray quote earlier in the text.
var relativeURLQuery = regexp.MustCompile(`("/[^\s"'?#]*)[?#][^\s"']*`)

// quotedUserinfo matches the userinfo of an absolute or scheme-relative URL in
// quoted text that has no query or fragment, from the // to the last @ before
// the next slash, so a space or a quote inside it is matched too.
var quotedUserinfo = regexp.MustCompile(`//[^/]*@`)

// withheldAuthority stands in for a URL's host and userinfo when a ? or # in
// them could belong to either.
const withheldAuthority = "(authority withheld)"

// withoutQuotedURLQuery returns quoted, a Go-quoted string, with the text it
// quotes cut off at its first ? or #, and with the userinfo removed from each
// URL left in it. When the cut falls inside a URL's authority and an @
// follows it before any slash, the ? or # could be part of the userinfo, so
// the authority is withheld. It returns quoted unchanged when there is
// nothing to remove.
func withoutQuotedURLQuery(quoted string) string {
	text, err := strconv.Unquote(quoted)
	if err != nil {
		text = quoted[1 : len(quoted)-1]
	}
	scrubbed := text
	if i := strings.IndexAny(text, "?#"); i >= 0 {
		scrubbed = text[:i]
		rest, _, _ := strings.Cut(text[i:], "/")
		if j := strings.LastIndex(scrubbed, "//"); j >= 0 && !strings.Contains(scrubbed[j+2:], "/") &&
			strings.Contains(rest, "@") {

			scrubbed = scrubbed[:j+2] + withheldAuthority
		}
	}
	scrubbed = quotedUserinfo.ReplaceAllString(scrubbed, "//")
	if scrubbed == text {
		return quoted
	}
	return strconv.Quote(scrubbed)
}

// withoutURLQuery returns ref, an absolute or relative URL, without its
// userinfo, query and fragment, or a placeholder when ref does not parse.
func withoutURLQuery(ref string) string {
	u, err := url.Parse(ref)
	if err != nil {
		return "(unparsed URL withheld)"
	}
	u.User = nil
	u.RawQuery, u.ForceQuery = "", false
	u.Fragment, u.RawFragment = "", ""
	return u.String()
}

// responseQuotes lists the text that begins an error which goes on to quote
// what a registry sent, with the note that replaces the quote.
var responseQuotes = []struct{ marker, note string }{
	// go-containerregistry v0.22.1 quotes the whole token response, which can
	// hold a refresh token.
	{"no token in bearer response", "(response withheld because it can carry a credential)"},
	// go-containerregistry v0.22.1 prints the challenge's parameters.
	{"malformed www-authenticate, missing realm", "(challenge withheld because the registry chose it)"},
	// net/http quotes the status line or header value it cannot parse, such
	// as a malformed Content-Length.
	{"net/http: HTTP/1.x transport connection broken", "(cause withheld because it can quote the response)"},
	// net/http quotes the GOAWAY frame's debug data.
	{"http2: server sent GOAWAY and closed the connection", "(details withheld because the server chose them)"},
}

// withoutJSONDecodeError returns text, the text of err, with the text of the
// first *json.UnmarshalTypeError and the first *json.SyntaxError err's chain
// holds replaced by fixed text, because either can quote text from the
// registry's response.
func withoutJSONDecodeError(err error, text string) string {
	// go-containerregistry v0.22.1 returns a token response's decode error as
	// encoding/json gives it, such as for an expires_in that does not fit an
	// int.
	if typeErr, ok := stderrors.AsType[*json.UnmarshalTypeError](err); ok {
		text = strings.ReplaceAll(text, typeErr.Error(), jsonDecodeNote)
	}
	if syntaxErr, ok := stderrors.AsType[*json.SyntaxError](err); ok {
		text = strings.ReplaceAll(text, syntaxErr.Error(), jsonDecodeNote)
	}
	return text
}

// jsonDecodeNote replaces the text of a JSON decode error.
const jsonDecodeNote = "registry response does not decode (details withheld because the registry chose them)"

// withoutResponseQuotes returns text cut off after each responseQuotes
// marker it holds, keeping the text before it, such as the request's URL.
func withoutResponseQuotes(text string) string {
	for _, quote := range responseQuotes {
		if i := strings.Index(text, quote.marker); i >= 0 {
			text = text[:i+len(quote.marker)] + " " + quote.note
		}
	}
	return text
}

// askedForManifest reports whether req, or the request whose redirects led to
// it, was the HEAD or GET of tag's manifest at its registry. The manifest URL
// has no query, so a token request to a realm at the same path, which carries
// scope and service parameters, does not match.
func askedForManifest(req *http.Request, tag name.Reference) bool {
	for req != nil && req.Response != nil && req.Response.Request != nil {
		req = req.Response.Request
	}
	if req == nil || req.URL == nil || (req.Method != http.MethodHead && req.Method != http.MethodGet) {
		return false
	}
	return req.URL.Host == tag.Context().RegistryStr() &&
		req.URL.Path == "/v2/"+tag.Context().RepositoryStr()+"/manifests/"+tag.Identifier() &&
		req.URL.RawQuery == ""
}
