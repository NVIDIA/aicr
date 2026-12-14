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
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/distribution/reference"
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
)

// ImageResolver looks up the digest an image tag points at in its registry.
// A tag can move, so a digest is what the tag pointed at when it was looked
// up, and each call asks the registry again. Create one with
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

// WithPlainHTTPHosts lets the registries at hosts be reached over plain HTTP.
// go-containerregistry races a plain HTTP attempt against HTTPS and uses
// whichever succeeds first, so plain HTTP can be chosen whenever HTTPS fails
// or is merely slow. Plain HTTP
// protects neither the request, credentials included, nor the digest in
// transit, so it suits only local and test registries. Each host must match
// the registry as written in the image reference: the host alone, such as
// registry.local, or host:port when the reference sets a port, such as
// localhost:5000. Docker Hub is matched as index.docker.io. The list applies
// to every request of every lookup, so a plain HTTP token realm or redirect
// target is refused unless its host, as written in that URL, is listed too.
// Listing does not override the redirect and token realm checks that
// go-containerregistry applies on its own. Every other registry is reached
// over HTTPS only.
func WithPlainHTTPHosts(hosts ...string) ImageResolverOption {
	return func(r *ImageResolver) {
		r.plainHTTP = append(r.plainHTTP, hosts...)
	}
}

// NewImageResolver returns an ImageResolver that authenticates with the
// credentials the Docker configuration holds for each registry, or, when
// there is no Docker configuration, the Podman auth file (REGISTRY_AUTH_FILE
// or containers/auth.json). When a configuration is found, credentials in
// DOCKER_AUTH_CONFIG take precedence over the configuration's credentials for
// the same key. The image's repository, such as registry.example.com/team/app,
// is read before its registry, so a credential that the configuration or its
// credential store holds for the repository is used even when
// DOCKER_AUTH_CONFIG holds one for the registry. When the credentials of a
// registry cannot be read, because the configuration does not parse or its
// credential helper fails, it logs a warning and looks up that registry
// anonymously. A lookup stops waiting for a credential helper when its
// timeout or ctx ends, and the helper finishes in the background. Credentials
// are read for one lookup at a time across the process, so a slow helper
// delays the lookups queued behind it until it returns or their own timeouts
// end.
//
// Each lookup is bounded by defaults.ImageDigestLookupTimeout, and ResolveAll
// runs at most defaults.ImageDigestLookupConcurrency lookups at once.
//
// Registry requests are retried with go-containerregistry's default retry
// policy. go-containerregistry sleeps between retries without watching the
// context, so a lookup can end one backoff wait, a few seconds at most, after
// its timeout or ctx ends.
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

// dockerKeychain reads each registry's credentials through
// authn.DefaultKeychain and falls back to anonymous for a registry whose
// credentials cannot be read, so that registry's failure leaves the others'
// credentials in use. It warns once per registry. DefaultKeychain reads the
// repository key before the registry key, and no credHelpers entry matches a
// repository key, so a failing default credsStore ends the read before the
// registry key, the one Docker reads, selects the registry's own helper. A
// failed read is therefore retried with the registry key alone, unless its
// lookup has stopped waiting.
type dockerKeychain struct {
	warned sync.Map
}

func (k *dockerKeychain) Resolve(target authn.Resource) (authn.Authenticator, error) {
	return k.read(target, func() error { return nil })
}

// read reads target's credentials. ended reports whether the lookup has
// stopped waiting, which skips the read, or the retry with the registry key,
// that has not started yet. Once a check passes, the read counts as started:
// go-containerregistry then loads the configuration and may launch a helper
// without consulting the lookup, so the helper can start after ctx ends.
func (k *dockerKeychain) read(target authn.Resource, ended func() error) (authn.Authenticator, error) {
	if err := ended(); err != nil {
		return nil, apperrors.WrapCtxErr(err, apperrors.ErrCodeTimeout,
			"read registry credentials for "+target.RegistryStr())
	}
	auth, err := authn.DefaultKeychain.Resolve(target)
	if err != nil && target.String() != target.RegistryStr() && ended() == nil {
		auth, err = authn.DefaultKeychain.Resolve(registryResource(target.RegistryStr()))
	}
	if err != nil {
		// The error is left out: a failing credential helper's error carries
		// what the helper wrote to stdout, which can be a credential.
		if _, seen := k.warned.LoadOrStore(target.RegistryStr(), true); !seen {
			slog.Warn("failed to read registry credentials, looking up the registry anonymously",
				"registry", target.RegistryStr(),
				"cause", "the Docker configuration does not parse or a credential helper failed")
		}
		return authn.Anonymous, nil
	}
	return auth, nil
}

// registryResource is an authn.Resource that names a registry alone.
type registryResource string

func (r registryResource) String() string { return string(r) }

func (r registryResource) RegistryStr() string { return string(r) }

// credentialReads admits one credential read at a time across the process.
// authn.DefaultKeychain already holds a process-wide lock while it reads, so
// the slot costs no parallelism. It is released when the read returns, not
// when its caller stops waiting, so a hung credential helper leaves at most
// one read running and no reads queued behind it.
var credentialReads = make(chan struct{}, 1)

// ResolveContext resolves target as Resolve does but returns once ctx ends,
// and starts no read once ctx has ended, even when it holds credentialReads
// by then. A credential helper cannot be interrupted, so a read that started
// before ctx ended, as read defines started, keeps running until the helper
// exits, and its result is dropped.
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
// ref has both.
func parseImageReference(ref string) (reference.Named, error) {
	named, err := reference.ParseDockerRef(ref)
	if err != nil {
		return nil, apperrors.Wrap(apperrors.ErrCodeInvalidRequest,
			fmt.Sprintf("invalid image reference %q", ref), err)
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
	// and token instead of authenticating again.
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
	if err != nil && head.answered.Load() && (headUnsupported || !refused && !unreached) && ctx.Err() == nil {
		// The registry answered the HEAD but does not serve HEAD, or answered
		// it without a usable digest, content type or length. A GET returns
		// the manifest itself, which is then digested. A failure before the
		// HEAD was answered, such as a malformed token response, would only
		// repeat in the GET.
		var got *remote.Descriptor
		if got, err = puller.Get(ctx, tag); err == nil {
			if err = checkManifestBody(got); err == nil {
				desc = &got.Descriptor
			}
		}
	}
	if err != nil {
		return "", classifyImageLookupError(ctx, tag, key, err)
	}
	if desc.Digest.Algorithm != string(digest.SHA256) {
		return "", apperrors.New(apperrors.ErrCodeUnavailable,
			fmt.Sprintf("resolve image %s: registry returned a %s digest, not sha256", key, desc.Digest.Algorithm))
	}
	if _, ok := imageManifestMediaType(desc.MediaType); !ok {
		return "", apperrors.New(apperrors.ErrCodeUnavailable,
			fmt.Sprintf("resolve image %s: registry answered with %q, not an image manifest or index", key, desc.MediaType))
	}
	return desc.Digest.String(), nil
}

// registryTag returns the go-containerregistry tag for named, built from the
// registry, repository and tag that distribution/reference parsed. Reparsing
// named's string with go-containerregistry would reject registries that
// distribution/reference accepts, such as an uppercase single-label host.
func registryTag(named reference.NamedTagged, plainHTTP []string) (name.Tag, error) {
	domain := reference.Domain(named)
	registry, err := name.NewRegistry(domain)
	if err == nil && slices.Contains(plainHTTP, registry.RegistryStr()) {
		// With name.Insecure, go-containerregistry v0.22.1 starts plain HTTP
		// 300ms after HTTPS, or as soon as HTTPS fails.
		registry, err = name.NewRegistry(domain, name.Insecure)
	}
	if err != nil {
		return name.Tag{}, err
	}
	return registry.Repo(reference.Path(named)).Tag(named.Tag()), nil
}

// imageManifestMediaType returns the media type a Content-Type header names
// and whether it is an image manifest or index. Parameters such as charset are
// ignored, malformed ones included, because only the type itself is checked.
func imageManifestMediaType(contentType types.MediaType) (types.MediaType, bool) {
	mediaType, _, err := mime.ParseMediaType(string(contentType))
	if err != nil && !stderrors.Is(err, mime.ErrInvalidMediaParameter) {
		return "", false
	}
	return types.MediaType(mediaType), isImageManifestMediaType(mediaType)
}

// checkManifestBody fails when a fetched manifest is not the image manifest or
// index its content type names, such as an error page served with a manifest
// content type, whose digest would pin nothing pullable. The body must be one
// JSON value with schemaVersion 2, any mediaType it declares must match the
// content type, and it must carry the fields that kind requires: config and
// layers for a manifest, manifests for an index, and a digest in each of an
// index's manifests. Empty layers or manifests arrays are accepted. A content
// type that names neither kind is left to lookup's own check.
func checkManifestBody(got *remote.Descriptor) error {
	mediaType, ok := imageManifestMediaType(got.MediaType)
	if !ok {
		return nil
	}
	notThat := fmt.Sprintf("registry served a body that is not the %s its content type names", mediaType)
	// go-containerregistry's parsers decode only the first JSON value, so
	// trailing data would otherwise pass while still changing the digest.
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
			}
		}
	}
	switch {
	case err != nil:
		return apperrors.Wrap(apperrors.ErrCodeUnavailable, notThat, err)
	case schemaVersion != 2:
		return apperrors.New(apperrors.ErrCodeUnavailable,
			fmt.Sprintf("%s: schemaVersion %d, not 2", notThat, schemaVersion))
	case declared != "" && declared != mediaType:
		return apperrors.New(apperrors.ErrCodeUnavailable, fmt.Sprintf("%s: it declares %s", notThat, declared))
	case missing != "":
		return apperrors.New(apperrors.ErrCodeUnavailable, fmt.Sprintf("%s: it has no %s", notThat, missing))
	}
	return nil
}

// httpsOnly refuses a plain HTTP request to a host that WithPlainHTTPHosts
// did not name. go-containerregistry otherwise reaches loopback, .localhost
// and private network registries over plain HTTP on its own.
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
// but a 401. A 401 is a challenge that starts a token refresh, and only the
// HEAD sent after that refresh succeeds is an answer.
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

// boundedRedirects refuses a request reached through more than
// defaults.ImageLookupMaxRedirects redirects, and a POST redirected to another
// host. go-containerregistry gives its manifest client a CheckRedirect that has
// no hop limit, which replaces net/http's default limit. Its only POST is the
// OAuth token request, whose body holds the stored identity token. net/http
// resends that body after a 307 or 308, and go-containerregistry's token
// redirect check accepts any public HTTPS host.
//
// A redirect to another host given as a private, loopback, link-local or
// unspecified IP address is refused. That is the rule go-containerregistry
// applies to its manifest and token redirects, and its ping client has no
// redirect check at all.
//
// A redirected request is also sent without the Referer header net/http gives
// it, which quotes the previous URL with its query, such as a signed storage
// URL's signature.
//
// A redirect whose Location does not parse as a URL is answered with an error
// that leaves the Location out. net/http's own error quotes it twice, query
// included, and only an absolute URL's query is removed from lookup errors.
type boundedRedirects struct {
	next http.RoundTripper
}

func (t boundedRedirects) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Response != nil && req.Header.Get("Referer") != "" {
		req = req.Clone(req.Context())
		req.Header.Del("Referer")
	}
	hops, first := 0, req
	for ; first.Response != nil && first.Response.Request != nil; first = first.Response.Request {
		if hops++; hops > defaults.ImageLookupMaxRedirects {
			return nil, apperrors.New(apperrors.ErrCodeUnavailable,
				fmt.Sprintf("stopped after %d redirects", defaults.ImageLookupMaxRedirects))
		}
	}
	if req.Method == http.MethodPost && !strings.EqualFold(req.URL.Host, first.URL.Host) {
		return nil, apperrors.New(apperrors.ErrCodeUnavailable,
			fmt.Sprintf("refusing to resend a POST to %s, which %s redirected it to", req.URL.Host, first.URL.Host))
	}
	if host := req.URL.Hostname(); req.Response != nil && !strings.EqualFold(host, first.URL.Hostname()) &&
		isPrivateAddress(host) {

		return nil, apperrors.New(apperrors.ErrCodeUnavailable,
			fmt.Sprintf("refusing a redirect from %s to the private address %s", first.URL.Hostname(), host))
	}
	resp, err := t.next.RoundTrip(req)
	if err != nil || !isFollowedRedirect(resp.StatusCode) {
		return resp, err
	}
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

// isPrivateAddress reports whether host is an IP address, in any form the Go
// dialer accepts, that is private, loopback, link-local or unspecified.
func isPrivateAddress(host string) bool {
	host, _, _ = strings.Cut(host, "%")
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	return addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsUnspecified()
}

// boundedBodies fails a registry response whose body grows past
// defaults.ImageManifestMaxBytes, so a lookup never holds more than that much
// of a manifest it only digests. It bounds every response, not only those to
// manifest paths, because a manifest request can be redirected to any path.
//
// An error response's body instead ends after
// defaults.ImageLookupErrorBodyMaxBytes. go-containerregistry reports an error
// body longer than that as a plain error without the status, so a 429 or 503
// with a large page would be neither retried nor classified by its status.
type boundedBodies struct {
	next http.RoundTripper
}

func (t boundedBodies) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	switch {
	case err != nil:
	case resp.StatusCode >= http.StatusBadRequest:
		resp.Body = truncatedBody{
			Reader: io.LimitReader(resp.Body, defaults.ImageLookupErrorBodyMaxBytes), Closer: resp.Body}
	default:
		resp.Body = &boundedBody{ReadCloser: resp.Body}
	}
	return resp, err
}

type truncatedBody struct {
	io.Reader
	io.Closer
}

type boundedBody struct {
	io.ReadCloser
	read int64
}

// Read reads at most one byte past the cap from the body, to tell a body of
// exactly the cap from a longer one, and never returns that byte.
func (b *boundedBody) Read(p []byte) (int, error) {
	const limit = defaults.ImageManifestMaxBytes
	if b.read > limit {
		return 0, errResponseTooLarge()
	}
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

// classifyImageLookupError maps a failed lookup of tag, written ref, onto an
// error code. ctx is the lookup's own context, so a lookup that ran past its
// timeout is reported as a timeout whatever error the transport surfaced,
// keeping that error's text so the step that stalled stays named. A 404 means
// the tag is missing only when it answered the manifest request for tag, not
// the ping or token exchange before it. The code is read from err, but the
// returned error carries safeLookupCause(tag, err) in its place.
func classifyImageLookupError(ctx context.Context, tag name.Tag, ref string, err error) error {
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

// safeLookupCause returns the cause a lookup error carries for err, as text
// that wraps nothing. go-containerregistry's *transport.Error keeps the failed
// request, whose header or body can hold a credential, and quotes the
// response, which for a token request can hold one too. It is replaced with
// the request's method, its URL without the query, the status and, for tag's
// manifest request only, the registry's error codes that registryErrorCodes
// lists. The registry's messages are left out. Any other error keeps its text,
// with any token response it quotes cut off and the query and fragment of any
// URL in it removed, because go-containerregistry quotes token request and
// realm URLs in several of its errors.
func safeLookupCause(tag name.Tag, err error) error {
	response, ok := stderrors.AsType[*transport.Error](err)
	if !ok {
		return stderrors.New(urlQuery.ReplaceAllString(withoutTokenResponse(err.Error()), "$1"))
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

// urlQuery matches a URL's query and fragment, keeping the part before them
// as its first group.
var urlQuery = regexp.MustCompile(`(\b[a-zA-Z][a-zA-Z0-9+.-]*://[^\s"'?#]*)[?#][^\s"']*`)

// noTokenInResponse begins go-containerregistry v0.22.1's error for a token
// response that parses but carries no token. The error goes on to quote the
// whole response, which can hold a refresh token.
const noTokenInResponse = "no token in bearer response"

// withoutTokenResponse returns text with any token response it quotes cut
// off, keeping the text before it, such as the token request's URL.
func withoutTokenResponse(text string) string {
	i := strings.Index(text, noTokenInResponse)
	if i < 0 {
		return text
	}
	return text[:i+len(noTokenInResponse)] + " (response withheld: it can carry a credential)"
}

// askedForManifest reports whether req, or the request whose redirects led to
// it, was the HEAD or GET of tag's manifest at its registry. The manifest URL
// has no query, so a token request to a realm at the same path, which carries
// scope and service parameters, does not match.
func askedForManifest(req *http.Request, tag name.Tag) bool {
	for req != nil && req.Response != nil && req.Response.Request != nil {
		req = req.Response.Request
	}
	if req == nil || req.URL == nil || (req.Method != http.MethodHead && req.Method != http.MethodGet) {
		return false
	}
	return req.URL.Host == tag.RegistryStr() &&
		req.URL.Path == "/v2/"+tag.RepositoryStr()+"/manifests/"+tag.TagStr() &&
		req.URL.RawQuery == ""
}
