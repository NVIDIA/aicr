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

package server

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"aicr.run/pkg/bundler"
	"aicr.run/pkg/bundler/attestation"
	bundlercfg "aicr.run/pkg/bundler/config"
	"aicr.run/pkg/bundler/result"
	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/deprecation"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/header"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/serializer"
	"gopkg.in/yaml.v3"
)

// attesterBuilder constructs an Attester from resolve options. Injectable so
// tests can assert signing wiring without a real KMS/Fulcio backend. Defaults
// to attestation.ResolveAttester (eager: the keyless token is already in hand
// from the token-file read, so no deferred resolution is needed).
type attesterBuilder func(context.Context, attestation.ResolveOptions) (attestation.Attester, error)

var bundleZipResponseHeaders = []string{
	"Content-Type",
	"Content-Disposition",
	"X-Bundle-Files",
	"X-Bundle-Size",
	"X-Bundle-Duration",
}

type streamZipFunc func(context.Context, http.ResponseWriter, string, *result.Output) error

// bundleHandler backs the /v1/bundle endpoint with an
// aicr.Client. The v1 handler reproduces
// pkg/bundler.(*DefaultBundler).HandleBundles exactly — same method gate, body
// decode, allowlist check, query-param parsing, and zip response — swapping
// the direct bundler.New + Make for the Client facade (AdoptRecipe +
// MakeBundle). Its headers and status codes match the legacy handler;
// error-body detail strings may differ where the facade wraps decode errors. The handler accepts
// strict v1beta2 profile recipes.
type bundleHandler struct {
	client    *aicr.Client
	streamZip streamZipFunc
	// allowLists is held for exact error-message parity on rejection: the
	// handler runs an explicit pre-check (matching the legacy handler's
	// "Recipe criteria value not allowed" message) before bundling. The
	// Client's MakeBundle enforcement remains a backstop.
	allowLists *aicr.AllowLists
	// signing holds the operator-configured server signing identity. When nil
	// or disabled, an attest=true request is rejected with 400. No field here
	// ever comes from a request.
	signing *signingConfig
	// newAttester builds an Attester from resolve options. Injectable for tests.
	newAttester attesterBuilder
	// allowVendorCharts gates the vendor-charts=true query parameter. Off by
	// default; the vendor path performs server-side helm pull against a
	// caller-supplied URL, so exposing it requires operator opt-in via
	// defaults.EnvAllowVendorCharts. See issue #2118.
	allowVendorCharts bool
}

// newBundleHandler constructs a bundleHandler bound to the given client,
// allowlists, and server signing identity. allowVendorCharts opts the server
// into honoring vendor-charts=true — see defaults.EnvAllowVendorCharts.
func newBundleHandler(client *aicr.Client, allowLists *aicr.AllowLists, signing *signingConfig, allowVendorCharts bool) *bundleHandler {
	return &bundleHandler{
		client:            client,
		allowLists:        allowLists,
		streamZip:         bundler.StreamZipResponseContext,
		signing:           signing,
		newAttester:       attestation.ResolveAttester,
		allowVendorCharts: allowVendorCharts,
	}
}

// HandleBundles processes bundle generation requests. It accepts a POST
// request with a JSON body containing the recipe (RecipeResult) and the same
// query parameters as the legacy pkg/bundler handler (bundlers, set, dynamic,
// deployer, node selectors/tolerations, repo, workload-gate, workload-selector,
// nodes, vendor-charts, app-name). The response is a zip archive of the bundle.
func (h *bundleHandler) HandleBundles(w http.ResponseWriter, r *http.Request) {
	h.handleBundles(w, r)
}

func decodeBundleRecipe(
	input io.Reader,
	contentType string,
) (recipe.RecipeResult, error) {

	var result recipe.RecipeResult
	bodyData, err := io.ReadAll(input)
	if err != nil {
		return result, aicrerrors.PropagateOrWrap(
			err, aicrerrors.ErrCodeInvalidRequest, "failed to read bundle recipe")
	}
	format, err := strictBodyFormat(contentType)
	if err != nil {
		return result, err
	}
	// Check the wire kind before strict decoding. A Snapshot or RecipeMetadata
	// body fails strict decoding on its unknown fields, which reports a field
	// name rather than the actual mistake — posting the wrong artifact. The
	// legacy handler named the kind because it decoded loosely first; this
	// preserves that message without giving up strict decoding.
	if kind, ok := peekArtifactKind(bodyData, format); ok &&
		kind != "" && kind != recipe.RecipeResultKind {

		return result, aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
			fmt.Sprintf("recipe artifact has kind %q, expected %q",
				kind, recipe.RecipeResultKind))
	}

	decoded, err := recipe.DecodeRecipeResult(bodyData, format)
	if err != nil {
		return result, aicrerrors.PropagateOrWrap(
			err, aicrerrors.ErrCodeInvalidRequest, "failed to decode bundle recipe")
	}
	return *decoded, nil
}

// peekArtifactKind reads only the kind discriminator, tolerating anything else
// in the document. ok is false when the body does not parse at all, leaving the
// strict decoder to produce the parse error.
func peekArtifactKind(bodyData []byte, format serializer.Format) (string, bool) {
	var probe struct {
		Kind string `json:"kind" yaml:"kind"`
	}
	switch format {
	case serializer.FormatJSON:
		if json.Unmarshal(bodyData, &probe) != nil {
			return "", false
		}
	case serializer.FormatYAML:
		if yaml.Unmarshal(bodyData, &probe) != nil {
			return "", false
		}
	case serializer.FormatTable:
		// Not a request body format; strictBodyFormat never returns it.
		return "", false
	default:
		return "", false
	}
	return probe.Kind, true
}

func (h *bundleHandler) handleBundles(w http.ResponseWriter, r *http.Request) {
	logger := slog.With("requestID", RequestIDFromContext(r.Context()))

	if bundleRequestRejected(w, r) {
		return
	}

	// Add request-scoped timeout (matches the legacy handler's bundle timeout).
	ctx, cancel := context.WithTimeout(r.Context(), defaults.BundleHandlerTimeout)
	defer cancel()

	// Parse all query parameters into a bundler config via the exported
	// boundary so this handler stays byte-identical to the legacy one.
	bundleConfig, err := bundler.ParseBundleConfig(r)
	if err != nil {
		WriteErrorFromErr(w, r, err, "Invalid query parameters", nil)
		return
	}
	markDeprecatedOverrides(w, h.client, bundleConfig)

	if h.vendorChartsRejected(w, r, bundleConfig) {
		return
	}

	// Opt-in signing (?attest=true), parsed and validated up front so a bad
	// value or an unconfigured server is rejected before any bundle work.
	attestRequested, handled := h.resolveAttestRequest(w, r)
	if handled {
		return
	}

	// Parse request body directly as RecipeResult. Bound the body to defend
	// against memory exhaustion (same cap as the legacy handler).
	recipeResult, err := decodeBundleRecipe(
		http.MaxBytesReader(w, r.Body, defaults.MaxBundlePOSTBytes),
		r.Header.Get("Content-Type"),
	)

	if err != nil {
		if maxBytesErr, ok := stderrors.AsType[*http.MaxBytesError](err); ok {
			logger.Warn("bundle POST body exceeded size limit",
				"limit", defaults.MaxBundlePOSTBytes,
				"received", maxBytesErr.Limit,
			)
			WriteError(w, r, http.StatusRequestEntityTooLarge, aicrerrors.ErrCodeInvalidRequest,
				"Request body exceeds maximum allowed size", false, map[string]any{
					keyLimitBytes: defaults.MaxBundlePOSTBytes,
				})
			return
		}
		WriteError(w, r, http.StatusBadRequest, aicrerrors.ErrCodeInvalidRequest,
			"Invalid request body", false, map[string]any{
				keyError: err.Error(),
			})
		return
	}
	if postedRecipeRejected(w, r, &recipeResult) {
		return
	}

	// Validate recipe criteria against allowlists (if configured). Explicit
	// pre-check preserves the legacy user-facing message; the Client's
	// MakeBundle enforcement remains a backstop.
	if h.allowLists != nil && recipeResult.Criteria != nil {
		if validateErr := validateAgainstAllowLists(h.allowLists, recipeResult.Criteria); validateErr != nil {
			WriteErrorFromErr(w, r, validateErr, "Recipe criteria value not allowed", nil)
			return
		}
	}

	logger.Debug("bundle request received",
		"components", len(recipeResult.ComponentRefs),
	)

	// Adopt the decoded recipe onto the Client (binds the Client's provider
	// + owner token) so MakeBundle accepts it and provider-scoped reads route
	// through the Client's recipe source.
	adopted, err := h.client.AdoptRecipe(ctx, &recipeResult)
	if err != nil {
		WriteErrorFromErr(w, r, err, "Failed to prepare recipe for bundling", nil)
		return
	}

	markCatalogMismatch(w, adopted)

	// Create the output directory only after the raw artifact gate succeeds.
	tempDir, err := os.MkdirTemp("", "aicr-bundle-*")
	if err != nil {
		WriteError(w, r, http.StatusInternalServerError, aicrerrors.ErrCodeInternal,
			"Failed to create temporary directory", true, nil)
		return
	}
	defer os.RemoveAll(tempDir) // Clean up on exit

	// Generate bundle through the facade. Set Timeout as a belt-and-
	// suspenders cap that matches the ctx deadline above — MakeBundle
	// defaults to uncapped (opt-in), so handlers must supply the REST
	// boundary explicitly. The outer ServerHandlerTimeout middleware is
	// now sized ≥ BundleHandlerTimeout so this 60s deadline runs to
	// completion instead of being silently clamped.
	// A split set is published create-only into an absent path, so it is
	// rendered as a child of the private temp directory; an ordinary bundle
	// keeps writing into the temp directory itself.
	outputDir := tempDir
	if bundleConfig.Split() {
		outputDir = filepath.Join(tempDir, "bundle")
	}

	bundleOpts := aicr.BundleOptions{
		Config:    bundleConfig,
		OutputDir: outputDir,
		Timeout:   defaults.BundleHandlerTimeout,
	}

	// Opt-in signing via ?attest=true. The server signs as itself using the
	// operator-configured identity (KMS or private-Sigstore keyless); no
	// identity material comes from the request. The "not configured" rejection
	// and the attest parse already ran above; here we build only the attester,
	// which reads the identity token fresh (SA tokens rotate) and so cannot be
	// hoisted out of the request path.
	if attestRequested {
		resolveOpts, buildErr := h.signing.resolveOptions()
		if buildErr != nil {
			logger.Error("failed to prepare signing options", "error", buildErr)
			WriteError(w, r, http.StatusInternalServerError, aicrerrors.ErrCodeInternal,
				"Failed to prepare signing", false, nil)
			return
		}
		attester, attErr := h.newAttester(ctx, resolveOpts)
		if attErr != nil {
			logger.Error("failed to construct attester", "error", attErr)
			WriteError(w, r, http.StatusInternalServerError, aicrerrors.ErrCodeInternal,
				"Failed to initialize signing", false, nil)
			return
		}

		// Enable attestation on this request's config (mirrors the CLI's
		// config.WithAttest) and embed the server's pre-verified binary
		// attestation as tool provenance. The bytes were verified ONCE at
		// startup and cached on the signing config.
		bundlercfg.WithAttest(true)(bundleConfig)
		bundleOpts.Attester = attester
		bundleOpts.BinaryAttestation = h.signing.binaryAttestation
	}

	output, err := h.client.MakeBundle(ctx, adopted, bundleOpts)
	if err != nil {
		WriteErrorFromErr(w, r, err, "Failed to generate bundle", nil)
		return
	}

	// Check for bundle errors. Per-bundler errors may include internal
	// detail (file paths, helm template stacks, network diagnostics).
	// Log the full payload server-side and surface only the failing
	// bundler component names to the client — enough to know *which*
	// component failed without leaking implementation detail on 5xx.
	if output.HasErrors() {
		failedBundlers := make([]string, 0, len(output.Errors))
		for _, be := range output.Errors {
			failedBundlers = append(failedBundlers, string(be.BundlerType))
			logger.Error("bundler reported error",
				"bundler", be.BundlerType,
				"error", be.Error)
		}
		WriteError(w, r, http.StatusInternalServerError, aicrerrors.ErrCodeInternal,
			"Bundle generation failed", true, map[string]any{
				"failedBundlers": failedBundlers,
			})
		return
	}

	h.writeZipResponse(ctx, w, r, outputDir, output)
}

// markDeprecatedOverrides attaches the deprecation response headers for every
// deprecated spelling among the request's value overrides: the legacy
// deployer spelling, and a set parameter that gives the tuning accelerator in
// its earlier spelling, under any key the component is registered with. The
// bundler accepts the latter and reads it as the current value.
func markDeprecatedOverrides(w http.ResponseWriter, client *aicr.Client, cfg *bundlercfg.Config) {
	markLegacyDeployerOverrides(w, cfg)
	if notice, deprecated := client.DeprecatedOverrideNotice(cfg.ValueOverrides()); deprecated {
		setDeprecationHeadersOnce(w, notice)
	}
}

// markDeprecatedRecipe attaches the deprecation response headers when the
// posted recipe carries a spelling from an earlier release. The bundle is
// written in the current spellings.
func markDeprecatedRecipe(w http.ResponseWriter, result *recipe.RecipeResult) {
	if notice, deprecated := result.DeprecatedNotice(); deprecated {
		setDeprecationHeadersOnce(w, notice)
	}
}

// setDeprecationHeadersOnce attaches the deprecation response headers for a
// notice unless its link is already there. A request can owe the same notice
// twice, for the recipe it posts and for a set override.
func setDeprecationHeadersOnce(w http.ResponseWriter, notice deprecation.Notice) {
	for _, link := range w.Header().Values("Link") {
		if strings.Contains(link, notice.URL()) {
			return
		}
	}
	deprecation.SetHTTPHeaders(w.Header(), notice)
}

// markLegacyDeployerOverrides attaches the deprecation response headers when
// the request uses the deprecated set=deployer:<key> spelling. Only that
// spelling is deprecated, not the operation or the set parameter, so the
// headers are conditional rather than a route-wide DeprecatedRoutes entry.
// Set before any body is written; the request may still fail validation, and
// the client should learn of the replacement either way.
func markLegacyDeployerOverrides(w http.ResponseWriter, cfg *bundlercfg.Config) {
	if notice, ok := cfg.LegacyDeployerNotice(); ok {
		deprecation.SetHTTPHeaders(w.Header(), notice)
	}
}

// markCatalogMismatch attaches the deprecation response headers when the
// posted recipe records a catalog other than the server's. Such a recipe is
// accepted through v1.x, so the headers tell the client what the server only
// logs.
func markCatalogMismatch(w http.ResponseWriter, adopted *aicr.RecipeResult) {
	if notice, ok := adopted.CatalogNotice(); ok {
		deprecation.SetHTTPHeaders(w.Header(), notice)
	}
}

// vendorChartsRejected fails-fast on vendor-charts=true when the server has
// not opted into that egress-triggering path. Kept as a small helper so the
// gate stays visible next to the other request-time gates and handleBundles
// remains readable. See issue #2118 and defaults.EnvAllowVendorCharts.
func (h *bundleHandler) vendorChartsRejected(w http.ResponseWriter, r *http.Request, cfg *bundlercfg.Config) bool {
	if !cfg.VendorCharts() || h.allowVendorCharts {
		return false
	}
	WriteError(w, r, http.StatusBadRequest, aicrerrors.ErrCodeInvalidRequest,
		"vendor-charts is not enabled on this server", false, map[string]any{
			keyParam: "vendor-charts",
		})
	return true
}

// postedRecipeRejected announces a posted recipe that carries a spelling
// from an earlier release, then reports whether its component references are
// rejected. The headers are set first, so the client learns of the
// replacement even when the request is then rejected.
func postedRecipeRejected(w http.ResponseWriter, r *http.Request, rec *recipe.RecipeResult) bool {
	markDeprecatedRecipe(w, rec)
	return componentRefsRejected(w, r, rec)
}

// componentRefsRejected fails fast on a recipe whose component refs this
// endpoint does not bundle: none at all, or a Kustomize component.
func componentRefsRejected(w http.ResponseWriter, r *http.Request, rec *recipe.RecipeResult) bool {
	if len(rec.ComponentRefs) == 0 {
		WriteError(w, r, http.StatusBadRequest, aicrerrors.ErrCodeInvalidRequest,
			"Recipe must contain at least one component reference", false, nil)
		return true
	}
	return kustomizeComponentsRejected(w, r, rec)
}

// kustomizeComponentsRejected fails fast on a recipe that carries a Kustomize
// component. A Kustomize component is built where the bundle is made, from a
// git clone of its source or from a local directory. Here that is the server:
// the published image ships no git, and a local path names a directory on the
// server, where the client's kustomization is not present. The aicr CLI
// builds these components on the caller's machine instead.
//
// A ref is matched by its tag or path as well as by its type, because that is
// how the deployers classify one. The check reads the recipe as posted, before
// the bundler selects components, so it also matches a ref that is disabled or
// that the bundlers and set parameters would leave out.
func kustomizeComponentsRejected(w http.ResponseWriter, r *http.Request, rec *recipe.RecipeResult) bool {
	var names []string
	for i := range rec.ComponentRefs {
		ref := &rec.ComponentRefs[i]
		if strings.EqualFold(string(ref.Type), string(recipe.ComponentTypeKustomize)) ||
			ref.Tag != "" || ref.Path != "" {

			names = append(names, ref.Name)
		}
	}
	if len(names) == 0 {
		return false
	}
	WriteError(w, r, http.StatusBadRequest, aicrerrors.ErrCodeInvalidRequest,
		"Kustomize components (type Kustomize, or a component that sets tag or path) are not "+
			"built by the API server; bundle this recipe with the aicr CLI", false, map[string]any{
			keyComponents: names,
		})
	return true
}

func bundleRequestRejected(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		WriteError(w, r, http.StatusMethodNotAllowed, aicrerrors.ErrCodeMethodNotAllowed,
			"Method not allowed", false, map[string]any{
				keyMethod: r.Method,
			})
		return true
	}

	if err := validateBundleQueryParameters(r); err != nil {
		WriteErrorFromErr(w, r, err, "Invalid query parameters", nil)
		return true
	}
	return false
}

func validateBundleQueryParameters(r *http.Request) error {
	allowed := bundler.SupportedBundleQueryParameters()
	allowed["attest"] = struct{}{}
	return validateStrictQueryParameters(r, allowed)
}

func decodeRecipeResultRequest(body io.Reader, result *recipe.RecipeResult) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest,
			"failed to read request body", err)
	}
	var artifactHeader struct {
		APIVersion string `json:"apiVersion"`
	}
	if err := json.NewDecoder(bytes.NewReader(data)).Decode(&artifactHeader); err != nil {
		return aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest,
			"failed to inspect request apiVersion", err)
	}

	decoder := json.NewDecoder(bytes.NewReader(data))
	if header.IsSupportedProfileAPIVersion(artifactHeader.APIVersion) {
		decoder.DisallowUnknownFields()
	}
	if err := decoder.Decode(result); err != nil {
		return aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest,
			"failed to decode RecipeResult", err)
	}
	if err := decoder.Decode(&struct{}{}); !stderrors.Is(err, io.EOF) {
		if err == nil {
			return aicrerrors.New(aicrerrors.ErrCodeInvalidRequest,
				"request body must contain exactly one RecipeResult")
		}
		return aicrerrors.Wrap(aicrerrors.ErrCodeInvalidRequest,
			"failed to validate trailing request content", err)
	}
	return nil
}

// resolveAttestRequest parses the ?attest query parameter and validates it
// against the server's static signing config. It returns attestRequested and a
// handled flag: when handled is true the function has already written the HTTP
// response (a 400) and the caller must return without further processing.
//
// Absent/empty attest means no signing. A present-but-unparseable value is a
// client error (a typo must not silently ship an unsigned bundle) — mirrors
// parseTLogUpload / getSetEnabledOverride. The "not configured" rejection is
// hoisted here so it fails fast: it depends only on the query param and static
// server config, never on request-body or bundle work.
func (h *bundleHandler) resolveAttestRequest(w http.ResponseWriter, r *http.Request) (attestRequested, handled bool) {
	if v := r.URL.Query().Get("attest"); v != "" {
		parsed, perr := strconv.ParseBool(v)
		if perr != nil {
			WriteError(w, r, http.StatusBadRequest, aicrerrors.ErrCodeInvalidRequest,
				"Invalid attest parameter (want true or false)", false, map[string]any{
					keyError: v,
				})
			return false, true
		}
		attestRequested = parsed
	}

	if attestRequested && (h.signing == nil || !h.signing.enabled) {
		WriteError(w, r, http.StatusBadRequest, aicrerrors.ErrCodeInvalidRequest,
			"Server is not configured for attestation", false, nil)
		return false, true
	}

	return attestRequested, false
}

func (h *bundleHandler) writeZipResponse(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	dir string,
	output *result.Output,
) {

	response := newResponseWriter(w)
	if err := h.streamZip(ctx, response, dir, output); err != nil {
		slog.ErrorContext(ctx, "failed to stream zip response",
			"requestID", RequestIDFromContext(ctx),
			"error", err,
		)
		if response.written {
			return
		}
		for _, header := range bundleZipResponseHeaders {
			w.Header().Del(header)
		}

		publicErr := aicrerrors.New(
			aicrerrors.ErrCodeInternal, "Failed to archive generated bundle")
		if stderrors.Is(err, aicrerrors.New(aicrerrors.ErrCodeTimeout, "")) {
			publicErr = aicrerrors.New(aicrerrors.ErrCodeTimeout, "Bundle archive timed out")
		}
		WriteErrorFromErr(w, r, publicErr, "Failed to archive generated bundle", nil)
	}
}
