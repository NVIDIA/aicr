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

// Package argocdhelm generates a Helm chart app-of-apps for Argo CD with
// dynamic install-time values.
//
// # How it works
//
// Rather than reimplementing Argo CD Application generation, this deployer
// delegates to the upstream argocd deployer (pkg/bundler/deployer/argocd) to
// produce per-component Applications in the uniform NNN-<name>/ layout, then
// wraps that output as a Helm chart:
//
//  1. Run argocd.Generate to a temp directory. Output is the NNN-<name>/
//     folder layout (Chart.yaml + templates/, or upstream.env, plus
//     application.yaml inside each folder).
//  2. Walk the NNN-<name>/ folders. For each:
//     - Copy the folder's content (excluding application.yaml) into the
//     bundle so path-based Argo Applications can resolve their `path:`
//     references at deploy time.
//     - Transform application.yaml into a Helm chart template under
//     templates/<name>.yaml. Branches on the Application's input shape:
//     - spec.sources (multi-source upstream-helm): flip to single-source +
//     helm.values that merges static .Files.Get values, the sizing row
//     deployer.sizing.nodeCount selects, and dynamic .Values.<key>
//     overrides, in that order.
//     - spec.source (single-source path-based, e.g. manifest-only or
//     kustomize-wrapped): inject helm.values exposing just dynamic
//     .Values.<key>; the wrapped chart's own values.yaml is the static
//     layer.
//  3. Build a root values.yaml with ONLY dynamic paths (recipe defaults when
//     available, empty strings otherwise). Static values stay in chart files,
//     and so does a null at or below a dynamic path, which Helm drops from a
//     root values.yaml.
//  4. Write Chart.yaml + templates/ + values.yaml as a valid Helm chart,
//     plus static/ when any component contributes a values file to it,
//     sizing/ when a component is sized at install, provenance.yaml when a
//     chart is vendored, and templates/aicr-profile-lock.yaml when the
//     recipe carries a selected profile. That template fails the install if
//     a value is supplied for a profile-owned path, so the lock survives
//     helm install/upgrade rather than holding only at bundle generation.
//     Likewise templates/aicr-driver-ownership-lock.yaml, emitted for any
//     bundle that ships a GPU Operator or DRA driver component, fails the
//     install if a value is supplied for a GPU driver-ownership path, which
//     only bundle-time checks verify.
//
// This approach means changes to the Argo CD deployer (new component types,
// sync policies, etc.) automatically flow through without duplication.
//
// # When this deployer is used
//
// The bundler routes here when --deployer argocd-helm is specified.
// The --dynamic flag is optional — it pre-populates specific paths in the
// root values.yaml, but all other values are overridable regardless.
// Profile-owned and driver-ownership paths are the exception: the lock
// templates above reject install-time values for them.
//
// # Deployment requires a chart-source backend (git or OCI)
//
// The canonical deploy path is to publish the bundle to an OCI Helm
// registry (or a git repo Argo can read) and then run `helm install` on
// the published chart. The bundle works end-to-end with
// `helm install ./bundle` only when the recipe contains pure-Helm
// components — multi-source Argo Applications fetch their charts from
// public Helm repos, so no published bundle is needed for those.
//
// Recipes that include manifest-only or mixed-component raw manifests
// produce path-based child Applications whose source is `path:
// NNN-<name>` against the published bundle URL. Argo's repo-server runs
// inside the cluster and only pulls from remote sources (git/OCI/Helm);
// there is no local-filesystem source type for Applications. Pushing
// the bundle to a chart-source backend is therefore mandatory for those
// recipes — that's the build-once-deploy-many architecture from
// ADR-025 / #516.
//
// A bundle with vendored charts must be published too. Its parent
// Application is rendered with `helm template` and applied with kubectl, and
// Argo CD creates the children from it. Helm records the whole chart in the
// release Secret, and the vendored archives can exceed the size of a Secret.
package argocdhelm

import (
	"cmp"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"gopkg.in/yaml.v3"

	"aicr.run/pkg/bundler/bundleinfo"
	"aicr.run/pkg/bundler/checksum"
	bundlercfg "aicr.run/pkg/bundler/config"
	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/bundler/deployer/argocd"
	"aicr.run/pkg/bundler/deployer/localformat"
	"aicr.run/pkg/component"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/header"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/serializer"
	"aicr.run/pkg/valuepath"
)

const (
	// yamlStringTag is the YAML resolved-tag for explicit scalar strings, used
	// when emitting nodes that must serialize as quoted strings (e.g. Helm
	// template placeholders that would otherwise be misparsed).
	yamlStringTag = "!!str"

	// profileLockTemplateName is reserved only when a profiled recipe emits
	// the deployer-owned install-time guard of the same name.
	profileLockTemplateName = "aicr-profile-lock"

	profileLockTemplateHeader = "{{- /* AICR profile install-time ownership guard. */ -}}\n"

	driverOwnershipLockTemplateName = "aicr-driver-ownership-lock"

	driverOwnershipLockTemplateHeader = "{{- /* AICR driver-ownership install-time guard. */ -}}\n"
)

// guardTemplate identifies one deployer-owned fail-closed template under
// templates/. The header marks a file as AICR-generated, so regeneration
// replaces or removes only its own output; label names it in errors.
type guardTemplate struct {
	name   string
	header string
	label  string
}

var (
	profileLockTemplate = guardTemplate{
		name: profileLockTemplateName, header: profileLockTemplateHeader,
		label: "profile lock template",
	}
	driverOwnershipLockTemplate = guardTemplate{
		name: driverOwnershipLockTemplateName, header: driverOwnershipLockTemplateHeader,
		label: "driver-ownership lock template",
	}
)

// Bundle-root file/directory names used by both the chart writer and the
// released-layout index: fileChart is this deployer's Entrypoint, and
// dirTemplates is where writeChartYAML's sibling per-folder templates land,
// including each transformed folder's <name>.yaml.
const (
	fileChart    = "Chart.yaml"
	dirTemplates = "templates"
)

// DefaultChartName is the Helm chart name used when ChartName is not set
// (typically when --output is a local directory). When --output is an OCI
// reference, the chart name is derived from the last path segment of the
// repository (e.g. "oci://ghcr.io/org/my-bundle:v1" → "my-bundle") so the
// parent Application's rendered source — `repoURL/<chart>:<tag>` for
// native OCI, `repoURL + source.chart` for HTTPS Helm repos — points at
// the actual chart artifact.
const DefaultChartName = "aicr-bundle"

// DefaultAppName is the parent Argo Application's `metadata.name` written
// into the chart when Generator.AppName is empty. Two AICR bundles
// installed into the same Argo CD namespace must carry distinct names —
// see issue #1011. The constant value is also referenced from the chart's
// rendered Helm template (`{{ .Values.appName | default "aicr-stack" }}`)
// so an operator who installs without --set appName still gets a working
// Application, just one that collides with any other bundle using the
// default.
const DefaultAppName = "aicr-stack"

// rootValuesAppNameKey is the .Values key that the parent Application
// template reads to assemble its metadata.name. Centralized so the
// constant name flows consistently into the rendered template, the
// root values.yaml, and any documentation that references it.
const rootValuesAppNameKey = "appName"

// rootValuesRepoURLKey and rootValuesTargetRevisionKey are surfaced in
// the root values.yaml with empty defaults so `helm show values`
// documents them. The parent App template's {{ required }} directive
// still enforces non-empty at render time — empty strings here only
// affect documentation surface, not runtime behavior.
const (
	rootValuesRepoURLKey        = "repoURL"
	rootValuesTargetRevisionKey = "targetRevision"
)

// rootValuesDeployerKey is the .Values map that carries deployer-level
// Argo Application options (namePrefix, destinationServer, project,
// includeRootApp) and deployer.sizing.nodeCount, the GPU node count install-time
// sizing selects a row with.
// Reserved: the component registry must not use "deployer" as a
// component name or override key (guard test in pkg/recipe). See #1625.
const rootValuesDeployerKey = "deployer"

const (
	deployerSizingKey         = "sizing"
	sizingDir                 = "sizing"
	annotationSizingNodeCount = header.Domain + "/sizing-node-count"
	annotationSizingTier      = header.Domain + "/sizing-tier"
	tierSentinel              = "__aicr_sizing_tier__"
)

// SizingRow is one tier of a component's install-time sizing: the values
// merged over its static values when deployer.sizing.nodeCount is at most MaxNodes
// and above the previous row's MaxNodes. Empty Values change nothing.
type SizingRow struct {
	MaxNodes int
	Values   map[string]any
}

// compile-time interface check
var _ deployer.Deployer = (*Generator)(nil)

// Generator creates Helm chart app-of-apps bundles by transforming flat Argo CD output.
// Configure it with the required fields, then call Generate.
type Generator struct {
	RecipeResult     *recipe.RecipeResult
	ComponentValues  map[string]map[string]any
	Version          string
	RepoURL          string
	TargetRevision   string
	IncludeChecksums bool

	// ChartName is the Helm chart name written into Chart.yaml and used
	// by the parent Application template — appended to `source.repoURL`
	// for `oci://` repoURLs (native OCI), or emitted as `source.chart`
	// alongside repoURL for HTTPS Helm repos. When empty, defaults to
	// DefaultChartName ("aicr-bundle"). When the bundle is published to
	// an OCI registry at a non-default artifact name, callers MUST set
	// this to the registry's last path segment (e.g. "my-bundle" for
	// "oci://ghcr.io/org/my-bundle:v1") — otherwise the assembled
	// `<parent namespace>/<chart>:<tag>` resolves to an artifact that
	// does not exist in the registry. See issue #1019.
	ChartName string

	// BundleChartVersion is the strict SemVer written into Chart.yaml when set.
	// Empty preserves the normalized recipe-version default. OCI callers pass
	// the semantic form decoded from the raw Distribution tag, never the raw tag.
	BundleChartVersion string

	// AppName overrides the parent Argo Application's `metadata.name`.
	// When empty, the rendered chart falls back to DefaultAppName
	// ("aicr-stack") via `{{ .Values.appName | default ... }}`. When set,
	// the value is written into the bundle's root values.yaml so it is
	// the chart's default at install time; operators can still override
	// it at install time through Helm's `--set appName=...`. This
	// is the multi-bundle collision fix — see issue #1011.
	AppName string

	// OCIParentNamespace is the OCI registry + repository path with the
	// chart-name segment stripped. When set, written as the default repoURL
	// in the bundle's root values.yaml so deploying from the push-target
	// registry requires no --set flags. Empty for local-directory output. See #1342.
	OCIParentNamespace string

	// NamePrefix is prepended to every child Application metadata.name.
	// The parent Application name is covered by AppName. Written into
	// the bundle's root values.yaml as an install-time default; operators
	// override with Helm's `--set deployer.namePrefix=...`.
	// Composed names are validated as DNS-1123 subdomains at generation
	// time. See #1625.
	NamePrefix string

	// DestinationServer overrides spec.destination.server on child
	// Applications only; empty falls back to
	// argocd.DefaultDestinationServer. Written into the bundle's root
	// values.yaml as an install-time default; operators override with
	// Helm's `--set deployer.destinationServer=...`. The parent
	// stays on the control-plane cluster — Application CRs are reconciled
	// only from the cluster running Argo CD. See #1625.
	DestinationServer string

	// Project overrides spec.project on child Applications only; empty
	// falls back to argocd.DefaultProject. Written into the bundle's root
	// values.yaml as an install-time default; operators override with
	// Helm's `--set deployer.project=...`. The parent stays in
	// "default" — a project able to create Applications in the Argo CD
	// namespace is effectively admin. See #1625.
	Project string

	// CascadeDelete adds argocd.ResourcesFinalizer to the parent and
	// every child Application. Baked at bundle time — finalizers is a
	// list field that cannot round-trip as a `.Values.deployer.*`
	// template expression, so it is intentionally NOT install-time
	// overridable. See #1628.
	CascadeDelete bool

	// SyncRetry sets spec.syncPolicy.retry on every child Application, and
	// replaces the registry argocd.syncRetry defaults that apply when it is
	// nil (see argocd.Generator.SyncRetry). Baked at bundle time like
	// CascadeDelete, not an install-time value. See #3264.
	SyncRetry *bundlercfg.SyncRetry

	// DynamicValues maps component names to their dynamic value paths.
	DynamicValues map[string][]string

	// DataFiles lists additional file paths (relative to output dir) to include
	// in checksum generation. Used for external data files copied into the bundle.
	DataFiles []string

	// ComponentPreManifests maps component name → manifest path → rendered
	// bytes for manifests that apply BEFORE each component's primary chart.
	// Forwarded to the delegated argocd.Generator. Populated from
	// ComponentRef.PreManifestFiles.
	ComponentPreManifests map[string]map[string][]byte

	// ComponentPostManifests maps component name → manifest path → rendered
	// bytes for manifests that apply AFTER each component's primary chart.
	// Forwarded to the delegated argocd.Generator so manifest-only and mixed
	// components are wrapped as local Helm charts in the underlying NNN-folder
	// layout. Without this, the delegated argocd output would silently skip
	// manifestFiles (today's broken behavior for manifest-only components).
	ComponentPostManifests map[string]map[string][]byte

	// ComponentReadiness maps component name to manifest path to rendered bytes
	// for the per-component readiness gate. Forwarded to the delegated
	// argocd.Generator, which emits it as a folder after the component's
	// primary chart so the child Application inherits the next sync-wave.
	// Populated by the bundler from readiness.yaml only when --readiness-hooks
	// is set.
	ComponentReadiness map[string]map[string][]byte

	// SizingRows maps a component sized at install time to its rows,
	// ordered by MaxNodes. Each is written to sizing/<name>.yaml, and
	// the child template merges the row deployer.sizing.nodeCount selects
	// between the static and root-chart values (ADR-030).
	SizingRows map[string][]SizingRow

	// SizingNodeCount is the default deployer.sizing.nodeCount in the root
	// values.yaml: the bundle's --nodes with --size-memory, otherwise 0.
	SizingNodeCount int

	// VendorCharts pulls upstream Helm chart bytes into the bundle at
	// bundle time so the resulting artifact is air-gap deployable.
	// Forwarded to the delegated argocd.Generator. Off by default.
	VendorCharts bool

	// Puller is forwarded to the delegated argocd.Generator; see its field.
	Puller localformat.ChartPuller

	// Serial forces the delegated argocd.Generator to assign linear
	// per-folder sync-waves instead of the dependency-depth bands. Forwarded
	// verbatim. The sync-wave annotation survives the transform from
	// application.yaml to chart template. Off by default. Wired from --serial.
	// See argocd.Generator.Serial.
	Serial bool

	// UpgradeNotice is upgrade.WriteNotice output, inserted verbatim before the
	// first deployment heading of README.md. Empty adds nothing.
	UpgradeNotice string
}

// Generate creates a Helm chart app-of-apps by:
//  1. Delegating to the flat Argo CD deployer for proven Application generation
//  2. Transforming the output into a Helm chart with {{ .Values }} references
func (g *Generator) Generate(ctx context.Context, outputDir string) (*deployer.Output, error) {
	start := time.Now()

	if g.RecipeResult == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "RecipeResult is required")
	}
	if err := ValidateDriverOwnership(ctx, g.RecipeResult, g.DynamicValues, g.VendorCharts, outputDir); err != nil {
		return nil, err
	}
	if err := g.validateVendoredProfilePaths(); err != nil {
		return nil, err
	}
	if g.BundleChartVersion != "" {
		if _, err := semver.StrictNewVersion(g.BundleChartVersion); err != nil {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("bundle chart version %q is not strict semantic versioning", g.BundleChartVersion), err)
		}
	}

	if err := g.validateOptions(); err != nil {
		return nil, err
	}

	// Step 1: Generate flat Argo CD output to a temp directory
	tmpDir, err := os.MkdirTemp("", "argocdhelm-*")
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to create temp directory", err)
	}
	defer os.RemoveAll(tmpDir)

	// When no explicit --target-revision (or OCI tag from -o oci://...:<tag>)
	// is set, default to the chart version. helm push uses Chart.yaml's
	// version as the OCI tag, so this default keeps the bundle's children
	// and parent Application referencing the same tag a subsequent
	// `helm push` would produce — without that, child Apps would point at
	// "main" (the upstream argocd deployer's git-shaped default) and fail
	// to resolve against the published chart.
	targetRevision := g.targetRevision()

	argocdGen := &argocd.Generator{
		RecipeResult:           g.RecipeResult,
		ComponentValues:        g.ComponentValues,
		Version:                g.Version,
		RepoURL:                g.RepoURL,
		TargetRevision:         targetRevision,
		IncludeChecksums:       false, // we generate our own checksums
		ComponentPreManifests:  g.ComponentPreManifests,
		ComponentPostManifests: g.ComponentPostManifests,
		ComponentReadiness:     g.ComponentReadiness,
		DynamicValues:          g.DynamicValues,
		// The delegate leaves the dynamic paths out of each values.yaml.
		// writeStaticValuesAndBuildStubs puts them in the root values.yaml, and
		// writeVendoredStaticValues puts their nulls back.
		AllowDynamicValueSplit: true,
		VendorCharts:           g.VendorCharts,
		Puller:                 g.Puller,
		Serial:                 g.Serial,
		// Forward the effective parent name so the inner generator's
		// parent-collision check tests against THIS deployer's parent
		// ("aicr-stack" or --app-name), not argocd's own "nvidia-stack"
		// default. The inner app-of-apps.yaml is discarded, so the only
		// observable effect is a correct collision baseline.
		AppName: cmp.Or(g.AppName, DefaultAppName),
		// The inner generator checks every child name, with the baked
		// NamePrefix default composed in, against AppName. transformApplication
		// rebuilds metadata.name from a `.Values.deployer.namePrefix`
		// expression, so the baked prefix does not reach the chart. The
		// rendered template guard covers install-time overrides.
		NamePrefix: g.NamePrefix,
		// Child finalizers and syncPolicy.retry survive the YAML round-trip
		// in transformApplication untouched. DestinationServer and Project
		// are left unset because the transform rewrites them into
		// `.Values.deployer.*` expressions.
		CascadeDelete: g.CascadeDelete,
		SyncRetry:     g.SyncRetry,
	}

	baseOut, genErr := argocdGen.Generate(ctx, tmpDir)
	if genErr != nil {
		// PropagateOrWrap keeps the delegate's code, so a chart digest
		// mismatch reports CONFLICT here as it does under the argocd deployer.
		return nil, errors.PropagateOrWrap(genErr, errors.ErrCodeInternal, "failed to generate base Argo CD output")
	}

	// Step 2: Create Helm chart output structure
	if mkdirErr := os.MkdirAll(outputDir, 0755); mkdirErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to create output directory", mkdirErr)
	}

	output := &deployer.Output{Files: make([]string, 0)}
	output.Entrypoint = fileChart
	// AppName alone: this chart is URL-portable, so the repo URL and the
	// target revision are rewritten into `.Values` directives rather than
	// baked, and the root values.yaml writes both keys empty. The parent
	// Application's metadata.name is the one coordinate the chart fixes.
	output.Source = deployer.Source{AppName: cmp.Or(g.AppName, DefaultAppName)}

	// Write Chart.yaml
	chartName := g.chartName()
	chartPath, chartSize, err := writeChartYAML(outputDir, chartName, g.chartVersion())
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to write Chart.yaml", err)
	}
	output.Files = append(output.Files, chartPath)
	output.TotalSize += chartSize

	// Step 3: Write static values as chart files, the root values.yaml,
	// and the install-time values.schema.json gate.
	rootDefaults, valuesErr := g.writeValuesFiles(outputDir, output)
	if valuesErr != nil {
		return nil, valuesErr
	}

	// Step 4: Walk the NNN-<name>/ folders the argocd deployer produced.
	// For each folder, copy its non-Application content into outputDir so
	// path-based Argo Applications can resolve `path: NNN-<name>` against
	// the bundle, then transform that folder's application.yaml into a
	// Helm chart template under templates/<name>.yaml.
	templatesDir, err := deployer.SafeJoin(outputDir, dirTemplates)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to resolve templates directory", err)
	}
	if mkdirErr := os.MkdirAll(templatesDir, 0755); mkdirErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to create templates directory", mkdirErr)
	}
	if lockErr := g.writeLockTemplates(templatesDir, output, rootDefaults, tmpDir, baseOut.Releases); lockErr != nil {
		return nil, lockErr
	}

	if processErr := g.processFolders(ctx, tmpDir, outputDir, templatesDir, output); processErr != nil {
		return nil, processErr
	}

	// Step 4b: Emit the parent Argo Application as a Helm template under
	// templates/aicr-stack.yaml. Its source.repoURL and source.targetRevision
	// are set from .Values at install time, which makes the bundle
	// URL-portable: the same artifact bytes work for any registry the user
	// chooses to push to. See writeParentApplicationTemplate for rationale.
	parentPath, parentSize, parentErr := g.writeParentApplicationTemplate(templatesDir)
	if parentErr != nil {
		return nil, parentErr
	}
	output.Files = append(output.Files, parentPath)
	output.TotalSize += parentSize

	// Step 5: Generate README
	readmePath, readmeSize, err := g.writeReadme(outputDir)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to write README", err)
	}
	output.Files = append(output.Files, readmePath)
	output.TotalSize += readmeSize

	// Include external data files in the file list (for checksums).
	if err := output.AddDataFiles(outputDir, g.DataFiles); err != nil {
		return nil, err
	}

	// Written before checksums.txt so the audit file is itself checksummed.
	if err := localformat.WriteAndRecordProvenance(ctx, outputDir, argocdGen.VendorRecords(), output); err != nil {
		return nil, err
	}

	// Generate checksums and finalize output
	if err := g.finalizeOutput(ctx, output, outputDir, start); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to finalize output", err)
	}

	slog.Debug("argocd helm chart generated",
		"components", len(g.RecipeResult.ComponentRefs),
		"dynamic_components", len(g.DynamicValues),
		"files", len(output.Files),
		"size_bytes", output.TotalSize,
	)

	return output, nil
}

// ValidateDriverOwnership rejects generation the driver-ownership lock would
// break, without writing to outputDir: a dynamic path that intersects a
// guarded path, whose stub in the root values.yaml the lock would reject on
// every render, and stale artifacts of a guarded component the bundle omits.
// Generate runs it against its own outputDir, so a caller that generates into
// a staging directory must also run it against the real output directory.
func ValidateDriverOwnership(
	ctx context.Context, result *recipe.RecipeResult, dynamicValues map[string][]string,
	vendorCharts bool, outputDir string,
) error {

	if result == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "RecipeResult is required")
	}
	if err := validateDriverOwnershipDynamicPaths(result, dynamicValues, vendorCharts); err != nil {
		return err
	}
	return validateDriverOwnershipOutput(ctx, result, outputDir)
}

// validateDriverOwnershipDynamicPaths matches each guarded path equal to,
// above or below a dynamic path. A vendored chart forwards values under its
// dependency, the ref's EffectiveChart, so that form is matched too.
func validateDriverOwnershipDynamicPaths(result *recipe.RecipeResult, dynamicValues map[string][]string, vendorCharts bool) error {
	for _, guard := range driverOwnershipGuards(result) {
		prefixes := slices.Compact([]string{"", vendoredPathPrefix(result, guard.component, vendorCharts)})
		for _, dynamicPath := range dynamicValues[guard.component] {
			for _, prefix := range prefixes {
				for _, guardedPath := range guard.paths {
					if !recipe.PathsIntersect(dynamicPath, prefix+guardedPath) {
						continue
					}
					overrideKey, err := resolveOverrideKey(guard.component, result.DataProvider())
					if err != nil {
						return err
					}
					return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
						"install-time path %s.%s intersects driver-ownership path %s.%s%s, which the "+
							"argocd-helm driver-ownership lock would reject on every render; %s",
						guard.component, dynamicPath, guard.component, prefix, guardedPath,
						driverOwnershipRemedy(result, guard.component, overrideKey, guardedPath)))
				}
			}
		}
	}
	return nil
}

// vendoredPathPrefix returns the prefix of the value paths a component's
// wrapper chart forwards to its vendored chart, or "" when the component is
// absent or its chart is not vendored.
func vendoredPathPrefix(result *recipe.RecipeResult, component string, vendorCharts bool) string {
	ref := result.GetComponentRef(component)
	if ref == nil || !vendorCharts ||
		!localformat.ShouldVendor(localformat.Component{Repository: ref.Source, Tag: ref.Tag, Path: ref.Path}) {

		return ""
	}
	return ref.EffectiveChart() + "."
}

// validateVendoredProfilePaths rejects a dynamic path that intersects a
// profile-owned path under a vendored chart's dependency name. The profile
// lock would reject its stub in the root values.yaml on every render.
func (g *Generator) validateVendoredProfilePaths() error {
	lockSet := g.RecipeResult.EffectiveLockSet()
	for _, name := range slices.Sorted(maps.Keys(g.DynamicValues)) {
		prefix := vendoredPathPrefix(g.RecipeResult, name, g.VendorCharts)
		if prefix == "" {
			continue
		}
		for _, dynamicPath := range g.DynamicValues[name] {
			for _, lockedPath := range lockSet[name] {
				if recipe.PathsIntersect(dynamicPath, prefix+lockedPath) {
					return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
						"install-time path %s.%s intersects profile-owned path %s.%s%s",
						name, dynamicPath, name, prefix, lockedPath))
				}
			}
		}
	}
	return nil
}

// driverOwnershipRemedy names where a guarded path is set instead. A path the
// selected profile owns cannot take a bundle-time --set, so it points at the
// recipe-time profile selection.
func driverOwnershipRemedy(result *recipe.RecipeResult, component, overrideKey, path string) string {
	if result.OwnsProfilePath(component, path) {
		profile := result.Metadata.SelectedProfile
		return fmt.Sprintf("the selected profile %s=%s owns it, so choose the profile value at "+
			"recipe time (aicr recipe --profile %s=...)", profile.Name, profile.Value, profile.Name)
	}
	return fmt.Sprintf("set driver ownership at bundle time (aicr bundle --set %s:%s=...) so "+
		"bundle-time ownership checks apply", overrideKey, path)
}

// validateDriverOwnershipOutput prevents regeneration from dropping a guard
// while stale component artifacts remain in the chart, even without checksums.
// It only reads outputDir, so the caller can choose a fresh directory without
// losing the previous bundle or foreign files.
func validateDriverOwnershipOutput(ctx context.Context, result *recipe.RecipeResult, outputDir string) error {
	for _, dir := range []string{"", dirTemplates, "static"} {
		if dir == "static" {
			if err := checkStaticPath(filepath.Join(outputDir, dir)); err != nil {
				return err
			}
		}
		entries, err := os.ReadDir(filepath.Join(outputDir, dir))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return errors.Wrap(errors.ErrCodeInternal, "failed to inspect prior driver-ownership output", err)
		}
		for _, entry := range entries {
			if ctx.Err() != nil {
				return errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "inspecting prior driver-ownership output")
			}
			name := entry.Name()
			if dir == "" {
				var numbered bool
				name, numbered = stripNNNPrefix(name)
				if !numbered {
					continue
				}
			} else {
				name = strings.TrimSuffix(name, ".yaml")
			}
			for _, family := range bundlercfg.DriverOwnershipFamilies() {
				for _, componentName := range family.ComponentNames {
					if result.GetComponentRef(componentName) != nil {
						continue
					}
					if slices.Contains(bundleinfo.ComponentReleaseNames(componentName), name) {
						return errors.New(errors.ErrCodeInvalidRequest,
							fmt.Sprintf("prior driver-ownership artifact %q belongs to component %q, which this bundle omits; generate into a fresh output directory", filepath.Join(outputDir, dir, entry.Name()), componentName))
					}
				}
			}
		}
	}
	return nil
}

// writeLockTemplates writes the deployer-owned guards. srcDir and releases are
// the delegated argocd output, read for the vendored wrapper dependencies.
func (g *Generator) writeLockTemplates(
	templatesDir string, output *deployer.Output, rootDefaults map[string]any,
	srcDir string, releases []deployer.Release,
) error {

	subcharts, err := vendoredSubcharts(srcDir, releases)
	if err != nil {
		return err
	}
	for _, writeLock := range []func(string) (string, int64, error){
		func(dir string) (string, int64, error) {
			return g.writeProfileLockTemplate(dir, rootDefaults, subcharts)
		},
		func(dir string) (string, int64, error) {
			return g.writeDriverOwnershipLockTemplate(dir, rootDefaults, subcharts)
		},
	} {
		lockPath, lockSize, lockErr := writeLock(templatesDir)
		if lockErr != nil {
			return lockErr
		}
		if lockPath != "" {
			output.Files = append(output.Files, lockPath)
			output.TotalSize += lockSize
		}
	}
	return nil
}

// validateOptions rejects deployer options and install-time sizing the
// chart could not render, before anything is written.
func (g *Generator) validateOptions() error {
	// Defense-in-depth: validate AppName at the deployer boundary so a
	// direct library caller (bypassing CLI/API validation) cannot ship a
	// chart whose rendered Application would be rejected by apiserver
	// admission. Empty resolves to DefaultAppName via the template's
	// `.Values.appName | default` fallback at render time.
	if err := bundlercfg.ValidateAppName(g.AppName); err != nil {
		return err
	}
	if err := bundlercfg.ValidateNamePrefix(g.NamePrefix); err != nil {
		return err
	}
	if err := bundlercfg.ValidateDestinationServer(g.DestinationServer); err != nil {
		return err
	}
	// ValidateProject (not ValidateAppName) is load-bearing: it mirrors
	// IsDNS1123Subdomain exactly, matching the install-time
	// values.schema.json pattern, so a baked Project default can never
	// make the generated bundle fail its own schema at install time.
	if err := bundlercfg.ValidateProject(g.Project); err != nil {
		return err
	}
	return g.validateSizing()
}

// writeProfileLockTemplate emits a Helm-render-time guard for profiled
// bundles. ArgoCD-Helm deliberately exposes component values through the
// parent chart's .Values; the guard rejects any install-time key whose path
// equals, contains, or is contained by a profile-owned path. Key existence is
// used throughout, so false, null, empty maps, and empty lists cannot bypass
// the lock, and an ancestor rootDefaults populates must stay present, so a
// null cannot erase it either. Unprofiled bundles emit no profile guard.
// subcharts is the result of vendoredSubcharts.
func (g *Generator) writeProfileLockTemplate(templatesDir string, rootDefaults map[string]any, subcharts map[string]string) (string, int64, error) {
	if g.RecipeResult == nil || g.RecipeResult.Metadata.SelectedProfile == nil {
		return writeGuardTemplate(templatesDir, profileLockTemplate, "", false)
	}

	// The guard is derived from the EFFECTIVE lock set — declared
	// ownedPaths plus the recomputed #1327 closure — so an
	// advertisement-owning profile also guards the closure's
	// allocation-policy selector paths at install time (ADR-015).
	lockSet := g.RecipeResult.EffectiveLockSet()
	components := make([]string, 0, len(lockSet))
	for component, paths := range lockSet {
		// A component the profile references as optional and the bundle
		// omits has no Application to guard.
		if !slices.Contains(paths, bundlercfg.ComponentEnabledKey) {
			if ref := g.RecipeResult.GetComponentRef(component); ref == nil || !ref.IsEnabled() {
				continue
			}
		}
		components = append(components, component)
	}
	sort.Strings(components)

	var buf strings.Builder
	buf.WriteString(profileLockTemplateHeader)
	for componentIndex, componentName := range components {
		overrideKey, err := resolveOverrideKey(componentName, g.RecipeResult.DataProvider())
		if err != nil {
			return "", 0, err
		}
		for pathIndex, lockedPath := range lockSet[componentName] {
			writeValueGuards(
				&buf,
				overrideKey, subcharts[componentName], lockedPath,
				"aicrProfile", fmt.Sprintf("%d_%d", componentIndex, pathIndex),
				"install-time value intersects profile-owned path "+componentName+"."+lockedPath,
				rootDefaults,
			)
		}
	}
	return writeGuardTemplate(templatesDir, profileLockTemplate, buf.String(), true)
}

// driverOwnershipGuards keys on ref presence, as Generate emits an Application
// for every ref, disabled or not. The bundler passes its post-filter refs, so
// components removed by the bundlers filter or disabled are not present.
func driverOwnershipGuards(result *recipe.RecipeResult) []driverOwnershipGuard {
	if result == nil {
		return nil
	}
	var guards []driverOwnershipGuard
	for _, family := range bundlercfg.DriverOwnershipFamilies() {
		for _, name := range family.ComponentNames {
			if result.GetComponentRef(name) != nil {
				guards = append(guards, driverOwnershipGuard{component: name, paths: family.Paths})
			}
		}
	}
	return guards
}

// driverOwnershipGuard is one component and the driver-ownership paths of its
// family that install-time values may not touch.
type driverOwnershipGuard struct {
	component string
	paths     []string
}

// writeDriverOwnershipLockTemplate preserves the bundle-time ownership
// verdict against install-time edits, independently of profile selection.
// subcharts is the result of vendoredSubcharts.
func (g *Generator) writeDriverOwnershipLockTemplate(templatesDir string, rootDefaults map[string]any, subcharts map[string]string) (string, int64, error) {
	guards := driverOwnershipGuards(g.RecipeResult)
	if len(guards) == 0 {
		return writeGuardTemplate(templatesDir, driverOwnershipLockTemplate, "", false)
	}

	var buf strings.Builder
	buf.WriteString(driverOwnershipLockTemplateHeader)
	for componentIndex, guard := range guards {
		overrideKey, err := resolveOverrideKey(guard.component, g.RecipeResult.DataProvider())
		if err != nil {
			return "", 0, err
		}
		for pathIndex, guardedPath := range guard.paths {
			failMessage := fmt.Sprintf("install-time value intersects driver-ownership path %s.%s; %s",
				guard.component, guardedPath,
				driverOwnershipRemedy(g.RecipeResult, guard.component, overrideKey, guardedPath))
			writeValueGuards(
				&buf,
				overrideKey, subcharts[guard.component], guardedPath,
				"aicrDriver", fmt.Sprintf("%d_%d", componentIndex, pathIndex),
				failMessage,
				rootDefaults,
			)
		}
	}
	return writeGuardTemplate(templatesDir, driverOwnershipLockTemplate, buf.String(), true)
}

// vendoredSubcharts maps each component whose primary folder is a
// --vendor-charts wrapper to the vendoredSubchart of that folder.
func vendoredSubcharts(srcDir string, releases []deployer.Release) (map[string]string, error) {
	subcharts := make(map[string]string)
	for _, release := range releases {
		if release.Name != release.Component {
			continue
		}
		subchart, err := vendoredSubchart(srcDir, release.Path)
		if err != nil {
			return nil, err
		}
		if subchart != "" {
			subcharts[release.Component] = subchart
		}
	}
	return subcharts, nil
}

// vendoredSubchart returns the dependency name that the --vendor-charts
// wrapper chart in folder forwards values under, or "" when folder is not a
// wrapper. It reads the name from the wrapper Chart.yaml the delegated
// generator wrote, because a chart need not be named after its component
// (nvidia-dra-driver-gpu vendors dra-driver-nvidia-gpu). A folder with no
// Chart.yaml (upstream Helm) or no dependency (local chart) is not vendored.
func vendoredSubchart(srcDir, folder string) (string, error) {
	chartPath, err := deployer.SafeJoin(srcDir, filepath.Join(folder, fileChart))
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(chartPath)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", errors.Wrap(errors.ErrCodeInternal,
			fmt.Sprintf("failed to read %s in %s", fileChart, folder), err)
	}
	var chart struct {
		Dependencies []struct {
			Name string `yaml:"name"`
		} `yaml:"dependencies"`
	}
	if parseErr := yaml.Unmarshal(data, &chart); parseErr != nil {
		return "", errors.Wrap(errors.ErrCodeInternal,
			fmt.Sprintf("failed to parse %s in %s", fileChart, folder), parseErr)
	}
	if len(chart.Dependencies) == 0 {
		return "", nil
	}
	return chart.Dependencies[0].Name, nil
}

// reservedTemplateNames lists the deployer-owned templates this generation
// emits, which no component template may reuse. The driver-ownership lock is
// reserved only when the bundle ships a component of a bundlercfg
// driver-ownership family.
func (g *Generator) reservedTemplateNames() []string {
	var reserved []string
	if g.RecipeResult != nil && g.RecipeResult.Metadata.SelectedProfile != nil {
		reserved = append(reserved, profileLockTemplateName)
	}
	if len(driverOwnershipGuards(g.RecipeResult)) > 0 {
		reserved = append(reserved, driverOwnershipLockTemplateName)
	}
	return reserved
}

// writeGuardTemplate writes content as tmpl when emit is set, refusing to
// overwrite a file the deployer did not generate. When emit is unset it
// removes a stale generated file left by a prior generation. An unrelated
// preexisting file with the same name is left untouched, so a bundle that
// emits no guard retains its legacy collision behavior.
func writeGuardTemplate(templatesDir string, tmpl guardTemplate, content string, emit bool) (string, int64, error) {
	outputPath, err := deployer.SafeJoin(templatesDir, tmpl.name+".yaml")
	if err != nil {
		return "", 0, errors.Wrap(errors.ErrCodeInternal,
			fmt.Sprintf("failed to resolve %s path", tmpl.label), err)
	}
	exists, generated, err := inspectGuardTemplate(outputPath, tmpl)
	if err != nil {
		return "", 0, err
	}
	if !emit {
		if exists && generated {
			if rmErr := os.Remove(outputPath); rmErr != nil {
				return "", 0, errors.Wrap(errors.ErrCodeInternal,
					fmt.Sprintf("failed to remove stale %s", tmpl.label), rmErr)
			}
		}
		return "", 0, nil
	}
	if exists && !generated {
		return "", 0, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("refusing to overwrite non-AICR %s %q", tmpl.label, outputPath))
	}
	if err := os.WriteFile(outputPath, []byte(content), 0600); err != nil {
		return "", 0, errors.Wrap(errors.ErrCodeInternal,
			fmt.Sprintf("failed to write %s", tmpl.label), err)
	}
	return outputPath, int64(len(content)), nil
}

func inspectGuardTemplate(outputPath string, tmpl guardTemplate) (bool, bool, error) {
	file, err := os.Open(outputPath)
	if os.IsNotExist(err) {
		return false, false, nil
	}
	if err != nil {
		return false, false, errors.Wrap(errors.ErrCodeInternal,
			fmt.Sprintf("failed to inspect %s", tmpl.label), err)
	}
	generated, inspectErr := hasGeneratedGuardHeader(file, tmpl.header)
	closeErr := file.Close()
	if inspectErr != nil {
		return false, false, errors.Wrap(errors.ErrCodeInternal,
			fmt.Sprintf("failed to inspect %s", tmpl.label), inspectErr)
	}
	if closeErr != nil {
		return false, false, errors.Wrap(errors.ErrCodeInternal,
			fmt.Sprintf("failed to close %s", tmpl.label), closeErr)
	}
	return true, generated, nil
}

func hasGeneratedGuardHeader(reader io.Reader, header string) (bool, error) {
	prefix := make([]byte, len(header))
	n, err := io.ReadFull(reader, prefix)
	if err != nil {
		if stderrors.Is(err, io.EOF) || stderrors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		return false, err
	}
	return n == len(prefix) && string(prefix) == header, nil
}

// writeValueGuards guards path under a component's override key, and for a
// vendored component under its subchart name as well, since an install-time
// value reaches the chart from either place. subchart is "" when the
// component's chart is not vendored.
func writeValueGuards(
	buf *strings.Builder,
	overrideKey, subchart, path string,
	varPrefix, varSuffix string,
	failMessage string,
	defaults map[string]any,
) {

	segments := strings.Split(path, ".")
	writePathGuard(buf, ".Values", append([]string{overrideKey}, segments...),
		varPrefix+varSuffix, failMessage, defaults)
	if subchart != "" {
		writePathGuard(buf, ".Values", append([]string{overrideKey, subchart}, segments...),
			varPrefix+"Vendored"+varSuffix, failMessage, defaults)
	}
}

// writePathGuard rejects a guarded leaf or a non-map ancestor. An ancestor
// present in defaults must remain present: Helm coalescing erases null values
// against defaults before templates see them, so disappearance is a violation.
func writePathGuard(
	buf *strings.Builder,
	parent string,
	segments []string,
	varPrefix string,
	failMessage string,
	defaults map[string]any,
) {

	if len(segments) == 0 {
		return
	}
	key := segments[0]
	fmt.Fprintf(buf, "{{- if hasKey %s %q -}}\n", parent, key)
	if len(segments) == 1 {
		fmt.Fprintf(buf, "{{- fail %q -}}\n", failMessage)
		buf.WriteString("{{- end -}}\n")
		return
	}

	current := fmt.Sprintf("$%s_%d", varPrefix, len(segments))
	fmt.Fprintf(buf, "{{- %s := index %s %q -}}\n", current, parent, key)
	fmt.Fprintf(buf, "{{- if kindIs \"map\" %s -}}\n", current)
	childDefaults, _ := defaults[key].(map[string]any)
	writePathGuard(buf, current, segments[1:], varPrefix, failMessage, childDefaults)
	buf.WriteString("{{- else -}}\n")
	fmt.Fprintf(buf, "{{- fail %q -}}\n", failMessage)
	buf.WriteString("{{- end -}}\n")
	if _, required := defaults[key]; required {
		buf.WriteString("{{- else -}}\n")
		fmt.Fprintf(buf, "{{- fail %q -}}\n", failMessage)
	}
	buf.WriteString("{{- end -}}\n")
}

// writeValuesFiles writes the chart's value surfaces: per-component
// static/<name>.yaml files, the root values.yaml (with appName, repoURL,
// targetRevision, and deployer defaults injected), and values.schema.json.
// Each written file is appended to output.Files/TotalSize. The returned root
// defaults let the profile and driver-ownership guards detect null-coalesced
// ancestors.
func (g *Generator) writeValuesFiles(outputDir string, output *deployer.Output) (map[string]any, error) {
	// PropagateOrWrap rather than Wrap: writeStaticValuesAndBuildStubs now
	// reports a non-directory at the static path as ErrCodeInvalidRequest, and
	// re-coding that as INTERNAL would present a bad --output path as a server
	// fault — and over the API would withhold the cause from the response,
	// since 5xx bodies omit it.
	staticFiles, staticSize, dynamicOnlyValues, err := g.writeStaticValuesAndBuildStubs(outputDir)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to write static values")
	}
	output.Files = append(output.Files, staticFiles...)
	output.TotalSize += staticSize

	// Inject appName at the root of values.yaml when the caller chose a
	// non-default name. The parent App template reads `.Values.appName`
	// with the DefaultAppName fallback, so omitting the key on default
	// bundles keeps values.yaml empty when no other dynamic values exist.
	// Helm's `--set appName=...` at install time still overrides this.
	if g.AppName != "" {
		dynamicOnlyValues[rootValuesAppNameKey] = g.AppName
	}

	// Bake the OCI parent namespace as the repoURL default when the bundle was
	// pushed to a registry — `helm show values` and a plain `helm install` both
	// work without --set flags. For local output, OCIParentNamespace is "" and
	// the {{ required }} safety-net is unchanged. See #1342.
	dynamicOnlyValues[rootValuesRepoURLKey] = g.OCIParentNamespace
	dynamicOnlyValues[rootValuesTargetRevisionKey] = ""

	dynamicOnlyValues[rootValuesDeployerKey] = g.deployerValues()

	valuesPath, valuesSize, err := writeRootValuesFile(dynamicOnlyValues, outputDir, len(g.SizingRows) > 0)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to write root values.yaml", err)
	}
	output.Files = append(output.Files, valuesPath)
	output.TotalSize += valuesSize

	schemaPath, schemaSize, err := writeValuesSchema(outputDir)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to write values.schema.json", err)
	}
	output.Files = append(output.Files, schemaPath)
	output.TotalSize += schemaSize
	return dynamicOnlyValues, nil
}

// deployerValues builds the root values.yaml `deployer:` map. Baked
// values become the chart's install-time defaults; every key is
// overridable with Helm's `--set deployer.<key>=...`. cascadeDelete
// is intentionally absent — finalizers is a list field that cannot be
// round-tripped as a template expression, so it is bundle-time only.
func (g *Generator) deployerValues() map[string]any {
	destinationServer := g.DestinationServer
	if destinationServer == "" {
		destinationServer = argocd.DefaultDestinationServer
	}
	project := g.Project
	if project == "" {
		project = argocd.DefaultProject
	}
	return map[string]any{
		"namePrefix":        g.NamePrefix,
		"destinationServer": destinationServer,
		"project":           project,
		// includeRootApp gates the parent app-of-apps template. Baked true
		// so `helm show values` documents the default; consumers that bring
		// their own root Application (e.g. a controller pointing an Argo
		// Application at the published chart) set it to false to render
		// children-only and avoid two parents fighting over the same child
		// Applications. See #1723.
		"includeRootApp":  true,
		deployerSizingKey: map[string]any{"nodeCount": g.SizingNodeCount},
	}
}

// finalizeOutput generates checksums (if requested) and sets deployment metadata.
func (g *Generator) finalizeOutput(ctx context.Context, output *deployer.Output, outputDir string, start time.Time) error {
	if g.IncludeChecksums {
		if err := checksum.WriteChecksums(ctx, outputDir, output); err != nil {
			return err
		}
	}
	output.Duration = time.Since(start)
	if g.VendorCharts {
		output.DeploymentSteps = []string{
			fmt.Sprintf("cd %s", outputDir),
			"helm package . --destination /tmp/",
			fmt.Sprintf("helm push /tmp/%s-%s.tgz oci://<your-registry>/<path>", g.chartName(), g.chartVersion()),
			"helm template . --namespace argocd --show-only templates/aicr-stack.yaml --set repoURL=oci://<your-registry>/<path> | kubectl apply --server-side -f -",
		}
	} else {
		output.DeploymentSteps = []string{
			fmt.Sprintf("cd %s", outputDir),
			fmt.Sprintf("helm install %s .", g.chartName()),
		}
	}
	return nil
}

// writeStaticValuesAndBuildStubs writes static/<name>.yaml for each component
// that resolves to a remote Helm chart, and builds the dynamic-only stubs map
// for the root values.yaml. When no component qualifies, static/ is not
// created and a stale one from an earlier run is removed.
func (g *Generator) writeStaticValuesAndBuildStubs(outputDir string) ([]string, int64, map[string]any, error) {
	staticDir, err := deployer.SafeJoin(outputDir, "static")
	if err != nil {
		return nil, 0, nil, err
	}

	sizingRowsDir, err := deployer.SafeJoin(outputDir, sizingDir)
	if err != nil {
		return nil, 0, nil, err
	}
	// Checked before the loop: a component without rows removes its stale
	// rows file, and that must not reach through a symlink at sizing/.
	if err := checkStaticPath(sizingRowsDir); err != nil {
		return nil, 0, nil, err
	}
	sizingDirReady := false

	var files []string
	var totalSize int64
	dynamicOnlyValues := make(map[string]any)

	// static/ is created lazily, immediately before the first component
	// values file is written. A recipe whose components all render as local
	// charts (type Helm with no upstream Source, as the OCP overlays do)
	// skips every iteration below, and an unconditional MkdirAll would then
	// leave an empty directory that the bundle inventory validator rejects
	// as unexpected. See issue #1942.
	staticDirReady := false
	ensureStaticDir := func() error {
		if staticDirReady {
			return nil
		}
		if err := checkStaticPath(staticDir); err != nil {
			return err
		}
		if mkdirErr := os.MkdirAll(staticDir, 0755); mkdirErr != nil {
			return errors.Wrap(errors.ErrCodeInternal, "failed to create static directory", mkdirErr)
		}
		staticDirReady = true
		return nil
	}

	for _, ref := range g.RecipeResult.ComponentRefs {
		// Skip non-Helm components (Kustomize, manifest-only) and local
		// charts (Helm with empty Source — values are baked at bundle time).
		// --dynamic for those components used to be silently dropped (#1949):
		// the request looked successful but the root values.yaml carried no
		// stub, so install-time overrides had nowhere to land.
		// HasExternalChart is the canonical classifier (Helm, case-insensitive,
		// with a non-empty Source); a bare Type!=Kustomize check would treat
		// an uncanonicalized "kustomize" ref as a chart and keep the silent drop.
		isHelmChart := ref.HasExternalChart()
		if !isHelmChart {
			if paths, ok := g.DynamicValues[ref.Name]; ok && len(paths) > 0 {
				return nil, 0, nil, errors.New(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("--dynamic is not supported for component %q under --deployer argocd-helm: it resolves to a local chart or non-Helm source with no install-time values surface", ref.Name))
			}
			continue
		}

		// Defense-in-depth: argocd.Generator runs first and validates names,
		// but validate here too so this function is safe on its own terms.
		if !deployer.IsSafePathComponent(ref.Name) {
			return nil, 0, nil, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("invalid component name %q: must not contain path separators or parent directory references", ref.Name))
		}

		// The stubs are the component's entry in the root values.yaml. When a
		// dynamic path exists in the component's values, its default is
		// preserved so users see what value to override. When it doesn't exist,
		// an empty string stub is created, unless that would replace a default
		// or a deeper path that doesn't exist is stubbed beneath it.
		staticValues, stubs, missing := g.splitDynamicValues(ref.Name)
		if _, hasDynamic := g.DynamicValues[ref.Name]; hasDynamic {
			overrideKey, keyErr := resolveOverrideKey(ref.Name, g.RecipeResult.DataProvider())
			if keyErr != nil {
				return nil, 0, nil, keyErr
			}
			for _, path := range missing {
				switch stub, named := valuepath.Get(stubs, path); {
				case !named:
					slog.Warn("dynamic path not found in component values; no placeholder, it lies under a dynamic value that is not a map",
						"component", ref.Name, "path", path)
				case stub == "":
					slog.Warn("dynamic path not found in component values; introducing empty placeholder",
						"component", ref.Name, "path", path)
				}
			}
			dynamicOnlyValues[overrideKey] = stubs
		}

		if dirErr := ensureStaticDir(); dirErr != nil {
			return nil, 0, nil, dirErr
		}
		staticPath, staticSize, staticErr := deployer.WriteValuesFile(staticValues, staticDir, ref.Name+".yaml")
		if staticErr != nil {
			return nil, 0, nil, errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("failed to write static values for %s", ref.Name), staticErr)
		}
		files = append(files, staticPath)
		totalSize += staticSize

		if rows := g.SizingRows[ref.Name]; len(rows) > 0 {
			if !sizingDirReady {
				if mkdirErr := os.MkdirAll(sizingRowsDir, 0755); mkdirErr != nil {
					return nil, 0, nil, errors.Wrap(errors.ErrCodeInternal, "failed to create sizing directory", mkdirErr)
				}
				sizingDirReady = true
			}
			sizingPath, sizingSize, sizingErr := deployer.WriteValuesFile(sizingRowsDocument(rows), sizingRowsDir, ref.Name+".yaml")
			if sizingErr != nil {
				return nil, 0, nil, errors.Wrap(errors.ErrCodeInternal,
					fmt.Sprintf("failed to write sizing rows for %s", ref.Name), sizingErr)
			}
			files = append(files, sizingPath)
			totalSize += sizingSize
		} else if rmErr := os.Remove(filepath.Join(sizingRowsDir, ref.Name+".yaml")); rmErr != nil && !os.IsNotExist(rmErr) {
			return nil, 0, nil, errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("failed to remove stale sizing rows for %s", ref.Name), rmErr)
		}
	}

	// A Generator called directly can write into a reused output directory,
	// where an empty static/ from an earlier run fails validateExactTree.
	if !staticDirReady {
		if err := removeStaleStaticDir(staticDir); err != nil {
			return nil, 0, nil, err
		}
	}
	if !sizingDirReady {
		if err := removeStaleStaticDir(sizingRowsDir); err != nil {
			return nil, 0, nil, err
		}
	}

	return files, totalSize, dynamicOnlyValues, nil
}

// splitDynamicValues splits the values of the named component as
// component.SplitDynamicValues does, and also keeps every null in static.
// Helm drops a null from the root values.yaml, which holds the chart's own
// defaults. A value set at install still wins over the null in static, but a
// null set at install above it does not remove it.
func (g *Generator) splitDynamicValues(name string) (static, stubs map[string]any, missing []string) {
	values := g.ComponentValues[name]
	static, stubs, missing = component.SplitDynamicValues(values, g.DynamicValues[name])
	keepNulls(static, values)
	return static, stubs, missing
}

// keepNulls sets every null in src at the same path in dst. dst must be a copy
// of src with some paths removed. Nulls inside a list are left out, because
// Helm does not drop those.
func keepNulls(dst, src map[string]any) {
	for key, value := range src {
		switch value := value.(type) {
		case nil:
			dst[key] = nil
		case map[string]any:
			kept, ok := dst[key].(map[string]any)
			if !ok {
				kept = make(map[string]any)
			}
			if keepNulls(kept, value); len(kept) > 0 {
				dst[key] = kept
			}
		}
	}
}

// writeVendoredStaticValues rewrites the values.yaml of folder in srcDir from
// splitDynamicValues when folder is a --vendor-charts wrapper of a component
// with dynamic paths, and does nothing otherwise.
func (g *Generator) writeVendoredStaticValues(srcDir, folder, name string) error {
	if len(g.DynamicValues[name]) == 0 {
		return nil
	}
	subchart, err := vendoredSubchart(srcDir, folder)
	if err != nil || subchart == "" {
		return err
	}
	static, _, _ := g.splitDynamicValues(name)
	_, _, err = deployer.WriteValuesFile(
		localformat.NestUnderSubchart(static, subchart), srcDir, filepath.Join(folder, "values.yaml"))
	return err
}

// checkStaticPath rejects anything occupying the static path that is not a
// plain directory. Both the create and the remove path call it, so a
// pre-existing file or symlink produces the same ErrCodeInvalidRequest
// regardless of whether the recipe happens to contribute static values —
// otherwise the identical user error would surface as INVALID_REQUEST for an
// all-local recipe and INTERNAL (from MkdirAll's ENOTDIR) for any recipe with
// an upstream chart.
//
// The check matters most before removal, since os.Remove unlinks regular files
// as readily as it removes empty directories. Lstat rather than Stat
// additionally rejects a symlink here.
//
// The guarantee stops there. This is a check-then-act on a path, so a symlink
// planted between this call and the MkdirAll or Remove that follows is not
// caught. Closing that would require openat-based operations throughout, and
// it buys nothing in a supported configuration: it takes a local process with
// write access to --output, and anything with that access can already rewrite
// the finished bundle and its checksums.
func checkStaticPath(staticDir string) error {
	info, statErr := os.Lstat(staticDir)
	switch {
	case os.IsNotExist(statErr):
		return nil
	case statErr != nil:
		return errors.Wrap(errors.ErrCodeInternal,
			"failed to inspect static directory", statErr)
	case info.Mode()&os.ModeSymlink != 0:
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("output path %q is a symbolic link", staticDir))
	case !info.IsDir():
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("output path %q exists and is not a directory", staticDir))
	}
	return nil
}

// removeStaleStaticDir clears a static/ left behind by an earlier run when the
// current generation contributed no files to it.
//
// Emptiness is checked explicitly rather than inferred from an os.Remove
// errno, which keeps the intent readable and avoids platform-specific error
// values. A populated static/ is kept: its contents are reported by
// validateExactTree as unexpected output, though only when checksums are
// enabled, since that validator runs inside the IncludeChecksums path. With
// checksums off a stale static/ survives into the bundle, which is unchanged
// from before this fix — a reused --output was never cleared, so stale files
// of any kind already persisted.
//
// Anything that blocks removal of an empty directory fails generation rather
// than being logged and ignored: leaving it behind either trips that same
// validator or, when checksums are disabled, ships the bundle this fix exists
// to prevent.
func removeStaleStaticDir(staticDir string) error {
	if err := checkStaticPath(staticDir); err != nil {
		return err
	}

	entries, readErr := os.ReadDir(staticDir)
	if readErr != nil {
		if os.IsNotExist(readErr) {
			return nil
		}
		return errors.Wrap(errors.ErrCodeInternal,
			"failed to inspect static directory", readErr)
	}
	if len(entries) > 0 {
		slog.Warn("keeping populated static directory from an earlier run",
			"path", staticDir, "entries", len(entries))
		return nil
	}

	if rmErr := os.Remove(staticDir); rmErr != nil && !os.IsNotExist(rmErr) {
		return errors.Wrap(errors.ErrCodeInternal,
			fmt.Sprintf("failed to remove empty static directory %q", staticDir), rmErr)
	}
	return nil
}

// valuesSchemaProperty, valuesSchemaDeployerProps, valuesSchemaDeployer,
// valuesSchemaRootProps, and valuesSchema model the values.schema.json
// document with fixed struct field order — the output feeds checksums.txt
// and must be byte-deterministic across runs, so map[string]any (whose
// encoding/json key order depends on sorting, and whose shape invites
// accidental nondeterminism) is deliberately avoided.
type valuesSchemaProperty struct {
	Type      string `json:"type"`
	Pattern   string `json:"pattern,omitempty"`
	MaxLength int    `json:"maxLength,omitempty"`
	Minimum   *int   `json:"minimum,omitempty"`
}

type valuesSchemaSizingProps struct {
	NodeCount valuesSchemaProperty `json:"nodeCount"`
}

type valuesSchemaSizing struct {
	Type                 string                  `json:"type"`
	AdditionalProperties bool                    `json:"additionalProperties"`
	Properties           valuesSchemaSizingProps `json:"properties"`
}

type valuesSchemaDeployerProps struct {
	NamePrefix        valuesSchemaProperty `json:"namePrefix"`
	DestinationServer valuesSchemaProperty `json:"destinationServer"`
	Project           valuesSchemaProperty `json:"project"`
	IncludeRootApp    valuesSchemaProperty `json:"includeRootApp"`
	Sizing            valuesSchemaSizing   `json:"sizing"`
}

type valuesSchemaDeployer struct {
	Type                 string                    `json:"type"`
	AdditionalProperties bool                      `json:"additionalProperties"`
	Properties           valuesSchemaDeployerProps `json:"properties"`
}

type valuesSchemaRootProps struct {
	Deployer valuesSchemaDeployer `json:"deployer"`
}

type valuesSchema struct {
	Schema     string                `json:"$schema"`
	Type       string                `json:"type"`
	Properties valuesSchemaRootProps `json:"properties"`
}

// writeValuesSchema emits values.schema.json constraining the deployer.*
// install-time inputs. Helm validates coalesced values against this schema
// on install/upgrade/template/lint, so a typo like
// `--set deployer.destinationSever=...` fails loudly instead of silently
// falling back to the in-cluster default (fail-closed at install time,
// mirroring the bundle-time allowlist in pkg/bundler/config). Only the
// deployer key is constrained: root-level additionalProperties must stay
// open for per-component override maps (gpuoperator: ...). cascadeDelete
// is deliberately omitted — it is bundle-time only, so an install-time
// `--set deployer.cascadeDelete=...` fails this schema by design.
func writeValuesSchema(outputDir string) (string, int64, error) {
	const (
		schemaTypeString = "string"
		schemaTypeObject = "object"
	)
	schemaPath, err := deployer.SafeJoin(outputDir, "values.schema.json")
	if err != nil {
		return "", 0, err
	}
	schema := valuesSchema{
		Schema: "http://json-schema.org/draft-07/schema#",
		Type:   schemaTypeObject,
		Properties: valuesSchemaRootProps{
			Deployer: valuesSchemaDeployer{
				Type:                 schemaTypeObject,
				AdditionalProperties: false,
				Properties: valuesSchemaDeployerProps{
					NamePrefix: valuesSchemaProperty{
						Type:    schemaTypeString,
						Pattern: `^$|^[a-z0-9][a-z0-9-]*$`,
					},
					DestinationServer: valuesSchemaProperty{
						Type: schemaTypeString,
						// `@` is forbidden to match the bundle-time Go
						// validator, which rejects embedded credentials
						// (https://u:p@host). The first character after
						// https:// must not be `:` or `/` so a hostname-less
						// URL (https://:6443, https:///path) fails closed,
						// matching ValidateHTTPSURL's Hostname() check.
						// The `^$|` alternative allows an explicit-empty
						// install-time value: the child template's
						// `| default` fallback then renders the baked
						// in-cluster default.
						Pattern: `^$|^https://[^'"\s@:/][^'"\s@]*$`,
					},
					Project: valuesSchemaProperty{
						Type: schemaTypeString,
						// Mirrors IsDNS1123Subdomain exactly (total length
						// capped at 253 via maxLength; per-label caps are
						// deliberately NOT enforced because Kubernetes
						// object names don't enforce them — a 64+-char
						// label is a legal AppProject name). The `^$|`
						// alternative allows an explicit-empty install-time
						// value to reset to the baked default via the child
						// template's `| default` fallback.
						Pattern:   `^$|^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`,
						MaxLength: 253,
					},
					// Boolean, not string: `--set deployer.includeRootApp=false`
					// arrives as a bool, while a quoted string "false" fails
					// this schema loudly instead of rendering as truthy in
					// the parent template's dig lookup.
					IncludeRootApp: valuesSchemaProperty{
						Type: "boolean",
					},
					// An integer type makes Helm reject a fractional or
					// string count before the child templates' int64
					// conversion could truncate it.
					Sizing: valuesSchemaSizing{
						Type:                 schemaTypeObject,
						AdditionalProperties: false,
						Properties: valuesSchemaSizingProps{
							NodeCount: valuesSchemaProperty{Type: "integer", Minimum: new(0)},
						},
					},
				},
			},
		},
	}
	data, err := json.MarshalIndent(schema, "", "  ")
	if err != nil {
		return "", 0, errors.Wrap(errors.ErrCodeInternal, "failed to marshal values schema", err)
	}
	data = append(data, '\n')
	if writeErr := os.WriteFile(schemaPath, data, 0600); writeErr != nil {
		return "", 0, errors.Wrap(errors.ErrCodeInternal, "failed to write values.schema.json", writeErr)
	}
	return schemaPath, int64(len(data)), nil
}

// rootValuesInstallHeader documents the install-time inputs surfaced
// in the bundle's root values.yaml. The empty defaults below let
// `helm show values` list the keys; the parent App template's
// {{ required }} directive enforces non-empty at render time. See
// issue #1020.
const rootValuesInstallHeader = `# Generated by AICR
#
# Install-time inputs (argocd-helm bundles):
#
#   repoURL          Parent OCI namespace or Helm chart repo URL — WITHOUT
#                    the chart name. The parent App template appends
#                    .Chart.Name itself to assemble the full reference.
#                    Pre-filled when pushed to an OCI registry; override
#                    with --set repoURL=oci://mirror when mirroring.
#                    Example: --set repoURL=oci://ghcr.io/nvidia
#
#   targetRevision   Chart version / OCI artifact tag.
#                    Defaults to .Chart.Version when unset at install time.
#                    Example: --set targetRevision=v1.0.0
#
#   deployer.namePrefix          Prefix prepended to every child Application
#                                name (multi-tenant collision avoidance).
#   deployer.destinationServer   Target cluster API URL for child
#                                Applications (default in-cluster).
#   deployer.project             Argo CD project for child Applications.
#   deployer.includeRootApp      Render the parent app-of-apps Application
#                                (default true). Set false when an external
#                                root Application already points at this
#                                chart, so only children render and the two
#                                roots do not fight over the same apps.
#
`

// rootValuesSizingHeader documents deployer.sizing.nodeCount; it is written
// only when a component in the bundle is sized at install.
const rootValuesSizingHeader = `#   deployer.sizing.nodeCount    GPU nodes the target cluster will reach
#                                before its next upgrade; a count too low
#                                risks OOM kills. Lowers the memory of
#                                controllers that publish a sizing table to
#                                the tier for that count (ADR-030); 0, or a
#                                count above every tier, keeps the bundle's
#                                values. Defaults to 0, or to the bundle's
#                                --nodes when it was built with
#                                --size-memory. Root-chart values for a
#                                component still win, and a request set here
#                                above the selected limit fails at sync, not
#                                at install.
#
`

// rootValuesInstallFooter closes the root values.yaml header.
const rootValuesInstallFooter = `#   deployer.cascadeDelete is intentionally NOT an install-time value —
#   it is bundle-time only (aicr bundle --argocd-cascade-delete);
#   helm --set deployer.cascadeDelete=... fails the values schema. Child
#   sync retry is bundle-time only too (aicr bundle --argocd-sync-retry-*).
#
---
`

// writeRootValuesFile writes the bundle's root values.yaml with a
// documentation header that explains the required install-time inputs.
// Parallels deployer.WriteValuesFile, with a richer header tailored to
// the argocd-helm contract.
func writeRootValuesFile(values map[string]any, outputDir string, sized bool) (string, int64, error) {
	outputPath, err := deployer.SafeJoin(outputDir, "values.yaml")
	if err != nil {
		return "", 0, err
	}

	var buf strings.Builder
	buf.WriteString(rootValuesInstallHeader)
	if sized {
		buf.WriteString(rootValuesSizingHeader)
	}
	buf.WriteString(rootValuesInstallFooter)

	if len(values) > 0 {
		// Deterministic marshal so values.yaml feeding checksums.txt
		// (and the bundle attestation) is byte-stable across runs.
		yamlBytes, err := serializer.MarshalYAMLDeterministic(values)
		if err != nil {
			return "", 0, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to marshal values")
		}
		buf.Write(yamlBytes)
	}

	content := buf.String()
	if err := os.WriteFile(outputPath, []byte(content), 0600); err != nil {
		return "", 0, errors.Wrap(errors.ErrCodeInternal, "failed to write values file", err)
	}

	return outputPath, int64(len(content)), nil
}

// parentAppTemplate is the Helm template body for the parent Argo
// Application. It lives inside the chart's templates/ directory so that
// the user supplies repoURL and targetRevision at install time via
// --set, making the bundle URL-portable (same artifact bytes work for
// any registry the user chooses).
//
// The parent App's helm.valuesObject forwards .Values through, so when
// Argo subsequently renders the chart from OCI it sees the same per-
// cluster overrides the user passed at install time — keeping the
// dynamic-values story working end-to-end.
//
// # Two render shapes, dispatched on repoURL scheme
//
// Argo CD has two distinct code paths for chart sources, and the parent
// Application must declare the shape that matches the user-supplied
// repoURL — they are NOT interchangeable:
//
//   - **Native OCI** (`oci://...`): the artifact at `repoURL:<tag>` is
//     fetched and unpacked, then `path` is resolved inside the unpacked
//     tree. `source.chart` is ignored. The template appends
//     `.Chart.Name` to repoURL so the resolved reference is the actual
//     OCI artifact (`oci://<namespace>/<chart>:<tag>`), and sets
//     `path: "."` so the chart renders from the artifact root.
//     User guide: https://argo-cd.readthedocs.io/en/stable/user-guide/oci/
//
//   - **Helm chart repository** (https://, http://, ChartMuseum,
//     GitHub Pages, etc.): the Helm repo at `repoURL` is queried for
//     the chart named in `source.chart`. The template emits the
//     classic `repoURL + chart` pair (no `path`).
//     User guide: https://argo-cd.readthedocs.io/en/stable/user-guide/helm/
//
// PR #1047 attempted a single-shape fix on the OCI path; that broke
// the Helm-repo path. PR #1019 conflated the two with a hardcoded
// chart name. Branching on the scheme here keeps both modes working.
//
// `.Chart.Name` resolves to the bundle chart's name in Chart.yaml,
// which the generator sets from `--output oci://reg/path/<name>` (or
// falls back to DefaultChartName "aicr-bundle"). In both shapes,
// callers MUST omit the chart name from `--set repoURL`; the template
// always assembles the full reference itself.
//
// The whole template is gated on `deployer.includeRootApp` (default true;
// `dig` rather than `default` because `default` would coerce an explicit
// `false` back to true). A consumer that supplies its OWN root Application
// pointing at the published chart — e.g. a CAPI addon provider — sets
// `deployer: {includeRootApp: false}` in that Application's
// `helm.valuesObject` to render children-only. Without the gate the chart
// renders this parent alongside the external root; both then own the same
// child Applications and the parent's automated prune+selfHeal fights the
// external root indefinitely. See issue #1723.
//
// # Rendering its own Application
//
// Argo CD renders this chart from the parent, so the output includes the
// parent. An Application that applies itself tracks itself, and its cascade
// delete then never finishes, because Argo CD waits for every tracked object
// that is terminating. The Skip hook makes Argo CD leave the parent out of
// the apply. Argo CD uses the Application's name as the Helm release name, so
// the annotation renders only when the two match, and an install under any
// other release name gets a plain parent.
const parentAppTemplate = `{{- if dig "includeRootApp" true (.Values.deployer | default dict) -}}
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
{{- if eq .Release.Name (.Values.appName | default "aicr-stack" | toString) }}
  annotations:
    argocd.argoproj.io/hook: Skip
{{- end }}
  name: {{ .Values.appName | default "aicr-stack" | quote }}
  namespace: argocd
spec:
  project: default
  source:
{{- $repoURL := required "repoURL is required: pass --set repoURL=<parent namespace> (e.g., oci://<registry>/<path> or https://charts.example.com) — do NOT include the chart name; this template assembles the full reference itself" .Values.repoURL | trimSuffix "/" }}
{{- if hasPrefix "oci://" $repoURL }}
    repoURL: {{ printf "%s/%s" $repoURL .Chart.Name | quote }}
    targetRevision: {{ .Values.targetRevision | default .Chart.Version | quote }}
    path: "."
{{- else }}
    repoURL: {{ $repoURL | quote }}
    chart: {{ .Chart.Name | quote }}
    targetRevision: {{ .Values.targetRevision | default .Chart.Version | quote }}
{{- end }}
    helm:
      valuesObject:
{{ toYaml .Values | indent 8 }}
  destination:
    server: https://kubernetes.default.svc
    namespace: argocd
  syncPolicy:
    automated:
      prune: true
      selfHeal: true
    syncOptions:
      - CreateNamespace=true
      # ServerSideApply: required for charts whose CRDs exceed kubectl's
      # 262144-byte client-side annotation cap. See application.yaml.tmpl
      # in the upstream argocd deployer for the full rationale.
      - ServerSideApply=true
{{- end }}
`

// writeParentApplicationTemplate writes the parent Application as a chart
// template. Helm renders it at install time with the user's --set values,
// avoiding the chicken-and-egg of baking the publish location into a
// bundle artifact.
//
// User flow:
//
//	# generate (URL-agnostic — no --repo / --target-revision needed)
//	aicr bundle -r recipe.yaml --deployer argocd-helm -o ./bundle
//	helm package ./bundle -d /tmp/
//	helm push /tmp/aicr-bundle-*.tgz oci://ghcr.io/myorg
//
//	# install — --set repoURL is the PARENT NAMESPACE (no chart name).
//	# Both the parent App template and the path-based child templates
//	# append `/<chart-name>` themselves so Argo CD's native-OCI lookup
//	# resolves at `oci://<namespace>/<chart-name>:<tag>`. Including the
//	# chart name in --set repoURL would double-suffix everything. See
//	# issues #1018 / #1034 and PR #1047 (the regression).
//	helm install aicr-bundle oci://ghcr.io/myorg/aicr-bundle --version <tag> \
//	  -n argocd \
//	  --set repoURL=oci://ghcr.io/myorg \
//	  --set targetRevision=<tag>
//
// The user could also `kubectl apply` the rendered parent App directly
// without invoking the chart's templating against the cluster — `helm
// template` against the bundle yields the parent + 14 children that can
// be applied without installing the chart.
func (g *Generator) writeParentApplicationTemplate(templatesDir string) (string, int64, error) {
	destPath, joinErr := deployer.SafeJoin(templatesDir, "aicr-stack.yaml")
	if joinErr != nil {
		return "", 0, joinErr
	}
	content := parentAppTemplate
	if g.CascadeDelete {
		content = strings.Replace(content,
			"  namespace: argocd\nspec:",
			"  namespace: argocd\n  finalizers:\n    - "+argocd.ResourcesFinalizer+"\nspec:", 1)
		// strings.Replace no-ops silently if the anchor string is ever
		// refactored out of parentAppTemplate — fail loudly instead of
		// shipping a bundle that ignores --argocd-cascade-delete.
		if !strings.Contains(content, argocd.ResourcesFinalizer) {
			return "", 0, errors.New(errors.ErrCodeInternal,
				"failed to inject finalizer into parent Application template")
		}
	}
	if writeErr := os.WriteFile(destPath, []byte(content), 0600); writeErr != nil {
		return "", 0, errors.Wrap(errors.ErrCodeInternal,
			"failed to write parent Application template", writeErr)
	}
	return destPath, int64(len(content)), nil
}

// processFolders iterates the NNN-<name>/ folders the delegated argocd
// deployer wrote to tmpDir, copies each folder's non-Application content
// into outputDir (so path-based Argo Applications can resolve their `path:`
// references), and transforms each folder's application.yaml into a Helm
// chart template under templatesDir. Output's Files/TotalSize are updated
// in place. Extracted from Generate to keep that function under the funlen
// threshold; the loop body is too long to inline cleanly.
//
// Release order is os.ReadDir's lexical sort, and it equals deployment order
// only because the NNN- prefix is zero-padded to three digits — the same
// bound localformat enforces when it refuses to emit more than 999 folders.
// Widening that prefix without padding to the new width silently reorders
// this index.
func (g *Generator) processFolders(ctx context.Context, tmpDir, outputDir, templatesDir string, output *deployer.Output) error {
	folderEntries, readErr := os.ReadDir(tmpDir)
	if readErr != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to list argocd output", readErr)
	}
	reservedTemplates := g.reservedTemplateNames()
	for _, e := range folderEntries {
		select {
		case <-ctx.Done():
			return errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "writing argocd-helm bundle folders")
		default:
		}
		if !e.IsDir() || !isNNNFolder(e.Name()) {
			continue
		}
		folderName := e.Name()
		folderComponent, ok := stripNNNPrefix(folderName)
		if !ok {
			continue
		}

		// Components emit synthetic `-pre`, `-post`, and `-readiness` folders
		// that bracket the primary upstream-helm folder. None of these
		// suffixed folders is a registered component on its own — all inherit
		// overrides from the parent (e.g., 006-gpu-operator-pre,
		// 010-gpu-operator-post, and 011-gpu-operator-readiness all flow from
		// gpu-operator). Resolve the parent before looking up the override
		// key; if no suffix matches a registered component, keep the original
		// name and let resolveOverrideKey surface the registry miss.
		//
		// Symmetry note: an earlier version handled only `-post`, then `-pre`
		// (PreManifestFiles, e.g. the gke-cos OS overlay's gpu-driver toolkit
		// prereq). `-readiness` (--readiness-hooks, see #904) joins them:
		// without the matching strip, resolveOverrideKey was called with
		// "gpu-operator-readiness" and failed `component %q not found in
		// registry` at bundle time.
		parentComponent := folderComponent
		for _, suffix := range []string{"-pre", "-post", "-readiness"} {
			if base, ok := strings.CutSuffix(folderComponent, suffix); ok {
				if findComponentByName(g.RecipeResult.ComponentRefs, base) {
					parentComponent = base
					break
				}
			}
		}

		if valuesErr := g.writeVendoredStaticValues(tmpDir, folderName, folderComponent); valuesErr != nil {
			return valuesErr
		}

		// Copy NNN-<name>/ content into the bundle so path-based Argo
		// Applications can resolve their `path:` references at deploy time.
		// Skip:
		//   - application.yaml: transformed below into a chart template.
		//   - install.sh, upstream.env: helm-deployer orchestration files
		//     (rendered by localformat for the `--deployer helm` use case).
		//     Argo's repo-server never invokes them — keeping them in the
		//     OCI bundle just bloats the image.
		copiedFiles, copySize, copyErr := copyFolderContent(tmpDir, outputDir, folderName,
			"application.yaml", "install.sh", "upstream.env")
		if copyErr != nil {
			return copyErr
		}
		output.Files = append(output.Files, copiedFiles...)
		output.TotalSize += copySize

		output.Releases = append(output.Releases, deployer.Release{
			Name:      folderComponent,
			Component: parentComponent,
			Namespace: namespaceForComponent(g.RecipeResult.ComponentRefs, parentComponent),
			Path:      folderName,
			// The chart declares each release as a template, not as a
			// per-folder application.yaml — that file is stripped by
			// copyFolderContent and transformed into templates/<name>.yaml.
			Manifest: path.Join(dirTemplates, folderComponent+".yaml"),
		})

		overrideKey, keyErr := resolveOverrideKey(parentComponent, g.RecipeResult.DataProvider())
		if keyErr != nil {
			return keyErr
		}
		sized := folderComponent == parentComponent && len(g.SizingRows[parentComponent]) > 0
		tmplPath, tmplSize, transformErr := transformApplication(
			tmpDir, templatesDir, folderName, folderComponent, overrideKey, reservedTemplates, sized,
		)
		if transformErr != nil {
			return transformErr
		}
		output.Files = append(output.Files, tmplPath)
		output.TotalSize += tmplSize
	}
	return nil
}

// transformApplication reads NNN-<folder>/application.yaml from srcDir, parses
// it as structured YAML, and rewrites it as a Helm chart template under
// templatesDir/<componentName>.yaml. The transformation branches on the input
// Application shape produced by the upstream argocd deployer:
//
//   - spec.sources (multi-source upstream-helm): flip to single-source +
//     helm.values that merges static values (.Files.Get) and dynamic overrides
//     (.Values.<overrideKey>).
//   - spec.source (single-source path-based): inject helm.values that exposes
//     just the dynamic .Values.<overrideKey> overrides, nested under the
//     dependency name when the path is a --vendor-charts wrapper. The chart
//     at the path provides its own values.yaml as the static layer.
func transformApplication(
	srcDir, templatesDir, folderName, componentName, overrideKey string,
	reservedTemplates []string,
	sized bool,
) (string, int64, error) {

	if !deployer.IsSafePathComponent(componentName) {
		return "", 0, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("invalid component name %q: must not contain path separators or parent directory references", componentName))
	}
	if !deployer.IsSafePathComponent(folderName) {
		return "", 0, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("invalid folder name %q: must not contain path separators or parent directory references", folderName))
	}
	if slices.Contains(reservedTemplates, componentName) {
		return "", 0, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("component %q template collides with a deployer-owned template", componentName))
	}
	componentDir, joinErr := deployer.SafeJoin(srcDir, folderName)
	if joinErr != nil {
		return "", 0, joinErr
	}
	srcPath, joinErr := deployer.SafeJoin(componentDir, "application.yaml")
	if joinErr != nil {
		return "", 0, joinErr
	}
	content, err := os.ReadFile(srcPath)
	if err != nil {
		return "", 0, errors.Wrap(errors.ErrCodeInternal,
			fmt.Sprintf("failed to read application.yaml for %s", componentName), err)
	}

	// Parse as structured YAML to avoid fragile regex/string manipulation.
	var app map[string]any
	if unmarshalErr := yaml.Unmarshal(content, &app); unmarshalErr != nil {
		return "", 0, errors.Wrap(errors.ErrCodeInternal,
			fmt.Sprintf("failed to parse application.yaml for %s", componentName), unmarshalErr)
	}

	spec, ok := app["spec"].(map[string]any)
	if !ok {
		return "", 0, errors.New(errors.ErrCodeInternal,
			fmt.Sprintf("application manifest for %s missing 'spec'", componentName))
	}

	// Detect input shape and apply the matching transformation.
	switch {
	case spec["sources"] != nil:
		if transformErr := convertToSingleSourceWithValues(app, componentName, overrideKey, sized); transformErr != nil {
			return "", 0, errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("failed to transform multi-source application for %s", componentName), transformErr)
		}
	case spec["source"] != nil:
		if sized {
			return "", 0, errors.New(errors.ErrCodeInternal,
				fmt.Sprintf("component %s has install-time sizing rows but renders as a path-based Application", componentName))
		}
		subchart, subchartErr := vendoredSubchart(srcDir, folderName)
		if subchartErr != nil {
			return "", 0, subchartErr
		}
		if transformErr := injectValuesIntoSingleSource(app, overrideKey, subchart); transformErr != nil {
			return "", 0, errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("failed to inject values into single-source application for %s", componentName), transformErr)
		}
	default:
		return "", 0, errors.New(errors.ErrCodeInternal,
			fmt.Sprintf("application manifest for %s has neither 'spec.source' nor 'spec.sources'", componentName))
	}

	if deployerErr := applyDeployerTemplates(app, componentName); deployerErr != nil {
		return "", 0, deployerErr
	}
	if sized {
		if annotateErr := addSizingAnnotations(app); annotateErr != nil {
			return "", 0, annotateErr
		}
	}

	// helm.values is a *yaml.Node with LiteralStyle, so yaml.Marshal emits
	// the raw Helm template as a block scalar that Helm evaluates at render
	// time (rather than a quoted YAML string).
	out, marshalErr := yaml.Marshal(app)
	if marshalErr != nil {
		return "", 0, errors.Wrap(errors.ErrCodeInternal,
			fmt.Sprintf("failed to marshal transformed application for %s", componentName), marshalErr)
	}
	if sized {
		if out, err = renderSizingTierAnnotation(out); err != nil {
			return "", 0, err
		}
		out = append([]byte(sizingSelector(componentName)), out...)
	}
	out = append([]byte(childNameGuard(componentName)+sizingCountGuard()), out...)

	destPath, pathErr := deployer.SafeJoin(templatesDir, componentName+".yaml")
	if pathErr != nil {
		return "", 0, pathErr
	}

	if writeErr := os.WriteFile(destPath, out, 0600); writeErr != nil {
		return "", 0, errors.Wrap(errors.ErrCodeInternal,
			fmt.Sprintf("failed to write template for %s", componentName), writeErr)
	}
	return destPath, int64(len(out)), nil
}

// childNameGuard returns the Helm template guard block prepended to every
// child Application template. The delegated argocd.Generator checks child
// names with the baked NamePrefix at bundle time, but install-time `--set
// deployer.namePrefix=...` bypasses that check. These guards fail `helm
// template`/`helm install` when the composed child name exceeds Helm's
// release-name cap (Argo CD uses the Application name as the Helm release
// name) or collides with the parent Application's name. The guard lines
// are Helm template control flow that renders to nothing; Helm template
// files need not be valid YAML pre-render. The appName fallback MUST
// mirror parentAppTemplate's `.Values.appName | default "aicr-stack"`.
// The `toString` coercion is load-bearing: a plain `--set appName=true`
// (or `=123`) arrives as a bool/int64 through Helm's type inference, and
// `eq` fails with "incompatible types for comparison" against the string
// $childName. The parent template survives the same input because it
// pipes through `quote`; the guard must coerce likewise.
func childNameGuard(componentName string) string {
	return fmt.Sprintf(
		`{{- $childName := printf "%%s%%s" ((.Values.deployer | default dict).namePrefix | default "") %q -}}
{{- if gt (len $childName) %d }}{{ fail (printf "deployer.namePrefix produces child Application name %%q (%%d chars): child Application names are capped at %d characters because Argo CD derives the Helm release name from the Application name for Helm-rendered children" $childName (len $childName)) }}{{ end -}}
{{- if eq $childName (.Values.appName | default %q | toString) }}{{ fail (printf "child Application name %%q collides with the parent Application name: choose a different deployer.namePrefix or appName" $childName) }}{{ end -}}
`, componentName, argocd.HelmReleaseNameMaxLen, argocd.HelmReleaseNameMaxLen, DefaultAppName)
}

// applyDeployerTemplates rewrites the child Application fields covered by
// the deployer: option vocabulary into install-time Helm expressions. The
// sprig `default` calls are nil-safety only — real defaults ship in the
// chart's root values.yaml deployer: map, which Helm merges under any
// install-time --set. metadata.finalizers (cascadeDelete) is NOT
// rewritten: it survives the YAML round-trip as baked bundle-time state.
func applyDeployerTemplates(app map[string]any, childName string) error {
	metadata, ok := app["metadata"].(map[string]any)
	if !ok {
		return errors.New(errors.ErrCodeInternal, "application manifest missing 'metadata'")
	}
	metadata["name"] = &yaml.Node{
		Kind:  yaml.ScalarNode,
		Tag:   yamlStringTag,
		Style: yaml.SingleQuotedStyle,
		Value: fmt.Sprintf(`{{ (.Values.deployer | default dict).namePrefix | default "" }}%s`, childName),
	}

	spec, ok := app["spec"].(map[string]any)
	if !ok {
		return errors.New(errors.ErrCodeInternal, "application manifest missing 'spec'")
	}
	spec["project"] = &yaml.Node{
		Kind:  yaml.ScalarNode,
		Tag:   yamlStringTag,
		Style: yaml.SingleQuotedStyle,
		Value: fmt.Sprintf(`{{ (.Values.deployer | default dict).project | default %q }}`, argocd.DefaultProject),
	}
	destination, ok := spec["destination"].(map[string]any)
	if !ok {
		return errors.New(errors.ErrCodeInternal, "application manifest missing 'spec.destination'")
	}
	destination["server"] = &yaml.Node{
		Kind:  yaml.ScalarNode,
		Tag:   yamlStringTag,
		Style: yaml.SingleQuotedStyle,
		Value: fmt.Sprintf(`{{ (.Values.deployer | default dict).destinationServer | default %q }}`, argocd.DefaultDestinationServer),
	}
	return nil
}

// injectValuesIntoSingleSource adds a helm.values block to an existing
// single-source path-based Application AND rewrites the source's repoURL
// and targetRevision to Helm template directives so the rendered child
// Application picks up the user's install-time --set repoURL/.Values.
// This is what makes the bundle URL-portable: the published chart bytes
// don't bake in the publish location; the same bytes work for any
// registry the user pushes to.
//
// The path field stays baked (it's the NNN-<name>/ folder name inside
// the bundle, which is structural, not URL-dependent).
//
// # Publication backends and the path field
//
// Argo CD has two distinct chart-source code paths:
//
//   - **Helm chart repository** (HTTPS / HTTP, ChartMuseum, GitHub
//     Pages, etc.): repoURL is the registry, `source.chart` names the
//     chart. The parent App template emits this shape when repoURL
//     does not start with `oci://`. Pure-Helm bundles (no manifest-
//     only or mixed components) can deploy from this mode. User guide:
//     https://argo-cd.readthedocs.io/en/stable/user-guide/helm/
//
//   - **Native OCI** (`oci://...`): the artifact at
//     `repoURL:<targetRevision>` is fetched and unpacked, then `path`
//     is resolved inside the unpacked tree. `source.chart` is silently
//     ignored. The parent App template appends `.Chart.Name` to
//     repoURL and sets `path: "."` so the chart renders from the
//     artifact root; path-based child Applications resolve
//     `NNN-<name>/` subdirectories inside the same artifact bytes.
//     Bundles with manifest-only or mixed components REQUIRE this
//     mode (the path-based source type is only meaningful under
//     native OCI). User guide:
//     https://argo-cd.readthedocs.io/en/stable/user-guide/oci/
//
// Argo CD supports this multi-source-per-artifact pattern in the OCI
// case because the Application spec — not the registry-level repo
// configuration — determines how a
// given source is interpreted. (Generic OCI source support has been in
// Argo CD since v2.13; older versions, or registries configured solely
// as Helm chart repos with no OCI passthrough, will not work — that is
// a deployment-time concern documented in the package doc, not a
// generation-time bug.)
//
// Mirrors the missing-fields validation in convertToSingleSourceWithValues:
// if the upstream argocd template ever regresses to emitting an empty path
// or repoURL, the bundle should fail loudly here rather than produce a
// template that kubectl will reject at install time with cryptic schema
// errors.
func injectValuesIntoSingleSource(app map[string]any, overrideKey, subchart string) error {
	spec, ok := app["spec"].(map[string]any)
	if !ok {
		return errors.New(errors.ErrCodeInternal, "application manifest missing 'spec'")
	}
	source, ok := spec["source"].(map[string]any)
	if !ok {
		return errors.New(errors.ErrCodeInternal, "application manifest missing 'spec.source'")
	}

	repoURL, _ := source["repoURL"].(string)
	path, _ := source["path"].(string)
	if repoURL == "" || path == "" {
		var missing []string
		if repoURL == "" {
			missing = append(missing, "repoURL")
		}
		if path == "" {
			missing = append(missing, "path")
		}
		return errors.New(errors.ErrCodeInternal,
			fmt.Sprintf("path-based source missing fields: %s", strings.Join(missing, ", ")))
	}

	// Replace baked-in repoURL and targetRevision with Helm template
	// directives. Use SingleQuotedStyle so yaml.Marshal emits the value
	// in single quotes — that's the only YAML scalar style that doesn't
	// require escaping the embedded double quotes inside `required "..."`,
	// which would corrupt Helm's parsing of the template.
	//
	// Path-based child Applications have no `chart` field — Argo CD's
	// native OCI source uses `repoURL` directly as the full artifact
	// reference and then resolves `path` inside it. We therefore append
	// .Chart.Name here ourselves so the rendered value is
	// `<parent namespace>/<chart name>` (e.g. `oci://reg/org/my-bundle`),
	// matching the artifact `helm push` published the bundle as.
	//
	// The parent App template (parentAppTemplate above) uses the same
	// append-`.Chart.Name`-here shape — both parent and child rely on
	// Argo CD's native-OCI semantics, where `source.chart` is ignored
	// for `oci://` repoURLs. Without the append, --set repoURL=<parent
	// namespace> (the contract every other site in this file documents)
	// produces a child source pointing at `oci://reg/org:tag` — an
	// artifact that does not exist — and the child Application fails
	// to sync. See issue #1034 and PR #1047 / #1048 (parent-side
	// regression that proved the same contract applies to the parent).
	source["repoURL"] = &yaml.Node{
		Kind:  yaml.ScalarNode,
		Tag:   yamlStringTag,
		Style: yaml.SingleQuotedStyle,
		Value: `{{ required "repoURL is required: pass --set repoURL=<parent namespace> (e.g., oci://<registry>/<path>) — do NOT include the chart name; this template appends .Chart.Name to assemble the full OCI artifact reference" .Values.repoURL | trimSuffix "/" }}/{{ .Chart.Name }}`,
	}
	source["targetRevision"] = &yaml.Node{
		Kind:  yaml.ScalarNode,
		Tag:   yamlStringTag,
		Style: yaml.SingleQuotedStyle,
		Value: `{{ .Values.targetRevision | default .Chart.Version }}`,
	}

	// Same column math as convertToSingleSourceWithValues — see the comment
	// there. yaml.Marshal renders `values:` at column 12, so nindent must be
	// >= 13 for content to stay inside the literal block scalar; 16 reads
	// cleanly aligned.
	valuesTmpl := fmt.Sprintf(
		`{{- $dynamic := index .Values %q | default dict -}}`+"\n"+
			`{{- toYaml $dynamic | nindent 16 }}`,
		overrideKey)
	if subchart != "" {
		// Helm forwards only the values under the dependency name to a
		// subchart. A user can also pass that form, <overrideKey>.<subchart>,
		// and it wins over the bundle's default for the same path. The copy
		// keeps the merge from changing .Values, which the parent Application
		// passes on whole.
		valuesTmpl = fmt.Sprintf(
			`{{- $dynamic := index .Values %[1]q | default dict | mustDeepCopy -}}`+"\n"+
				`{{- $nested := index $dynamic %[2]q | default dict -}}`+"\n"+
				`{{- dict %[2]q (mustMergeOverwrite (omit $dynamic %[2]q) $nested) | toYaml | nindent 16 }}`,
			overrideKey, subchart)
	}

	helm, _ := source["helm"].(map[string]any)
	if helm == nil {
		helm = map[string]any{}
	}
	helm["values"] = &yaml.Node{
		Kind:  yaml.ScalarNode,
		Tag:   yamlStringTag,
		Style: yaml.LiteralStyle,
		Value: valuesTmpl,
	}
	source["helm"] = helm
	return nil
}

// isNNNFolder reports whether name matches the NNN-<rest> shape.
func isNNNFolder(name string) bool {
	if len(name) < 4 || name[3] != '-' {
		return false
	}
	for i := range 3 {
		if name[i] < '0' || name[i] > '9' {
			return false
		}
	}
	return true
}

// stripNNNPrefix returns the component name from an NNN-<name> folder, or
// (_, false) if the folder name does not match the prefix shape.
func stripNNNPrefix(name string) (string, bool) {
	if !isNNNFolder(name) {
		return "", false
	}
	return name[4:], true
}

// findComponentByName reports whether refs contains a ComponentRef with
// the given name. Used to distinguish a literal "<name>-post" component
// from a mixed-component injected `-post` folder.
//
// This heuristic is safe because pkg/bundler/deployer/localformat rejects
// at write time any recipe that would create a collision: if a mixed
// component "<name>" (Helm + manifests) is declared alongside a separately-
// declared "<name>-post" component, localformat.Write returns an error
// before any folder is emitted (see the collision-detection block in
// localformat/writer.go that scans `declared[c.Name+"-post"]`). So when
// argocdhelm sees an NNN-<name>-post folder, exactly one of these holds:
//
//   - A real component named "<name>-post" was declared (no `<name>` parent
//     in refs) — heuristic falls through, parentComponent stays unchanged.
//   - It's an injected -post folder for the mixed component "<name>" — the
//     parent IS in refs, heuristic correctly redirects to "<name>"'s key.
//
// Both cannot hold simultaneously. If the localformat collision check is
// ever loosened, this heuristic will silently route the wrong overrides;
// the localformat check is therefore load-bearing for this code path.
func findComponentByName(refs []recipe.ComponentRef, name string) bool {
	for _, r := range refs {
		if r.Name == name {
			return true
		}
	}
	return false
}

// namespaceForComponent returns the target namespace declared for name in the
// recipe, or empty when the component is not declared. Injected -pre / -post
// / -readiness folders resolve through their parent, so callers pass the
// parent.
func namespaceForComponent(refs []recipe.ComponentRef, name string) string {
	for i := range refs {
		if refs[i].Name == name {
			return refs[i].Namespace
		}
	}
	return ""
}

// copyFolderContent copies srcDir/folderName/* into outputDir/folderName/,
// excluding any file whose basename is in skip. Used to relocate the argocd
// deployer's NNN-folders into the argocdhelm bundle so path-based Argo
// Applications can resolve their `path: NNN-<name>` references at deploy
// time. Returns the absolute paths of files written and their total bytes.
func copyFolderContent(srcDir, outputDir, folderName string, skip ...string) ([]string, int64, error) {
	skipSet := make(map[string]struct{}, len(skip))
	for _, s := range skip {
		skipSet[s] = struct{}{}
	}
	srcFolder, joinErr := deployer.SafeJoin(srcDir, folderName)
	if joinErr != nil {
		return nil, 0, joinErr
	}
	dstFolder, joinErr := deployer.SafeJoin(outputDir, folderName)
	if joinErr != nil {
		return nil, 0, joinErr
	}
	if err := os.MkdirAll(dstFolder, 0755); err != nil {
		return nil, 0, errors.Wrap(errors.ErrCodeInternal,
			fmt.Sprintf("failed to create folder %s", folderName), err)
	}

	var files []string
	var total int64
	walkErr := filepath.Walk(srcFolder, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == srcFolder {
			return nil
		}
		rel, relErr := filepath.Rel(srcFolder, path)
		if relErr != nil {
			return relErr
		}
		dst, joinErr := deployer.SafeJoin(dstFolder, rel)
		if joinErr != nil {
			return joinErr
		}
		if info.IsDir() {
			//nolint:gosec // G122 -- dst is from SafeJoin (clamped to dstFolder); srcFolder is a freshly created os.MkdirTemp dir under our control with no symlinks.
			return os.MkdirAll(dst, info.Mode())
		}
		if _, skipped := skipSet[filepath.Base(path)]; skipped {
			return nil
		}
		//nolint:gosec // G122 -- path is rooted at srcFolder, a freshly created os.MkdirTemp dir we just wrote (no symlinks). filepath.Clean defends against any defense-in-depth concerns.
		data, readErr := os.ReadFile(filepath.Clean(path))
		if readErr != nil {
			return errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("failed to read %s", path), readErr)
		}
		//nolint:gosec // G703 -- dst is from SafeJoin, not user-controlled.
		if writeErr := os.WriteFile(dst, data, info.Mode().Perm()); writeErr != nil {
			return errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("failed to write %s", dst), writeErr)
		}
		files = append(files, dst)
		total += int64(len(data))
		return nil
	})
	if walkErr != nil {
		return nil, 0, errors.Wrap(errors.ErrCodeInternal,
			fmt.Sprintf("failed to copy folder %s", folderName), walkErr)
	}
	return files, total, nil
}

// convertToSingleSourceWithValues mutates an Argo CD Application map,
// replacing the multi-source "sources" block with a single "source" that
// loads static values from a chart file and merges dynamic overrides.
//
// All Helm components use the merge pattern — every value is overridable at
// install time via --set, not just paths declared with --dynamic. Profile-owned
// and driver-ownership paths are rejected by the lock templates, not here.
func convertToSingleSourceWithValues(app map[string]any, componentName, overrideKey string, sized bool) error {
	spec, ok := app["spec"].(map[string]any)
	if !ok {
		return errors.New(errors.ErrCodeInternal, "application manifest missing 'spec'")
	}

	sources, ok := spec["sources"].([]any)
	if !ok || len(sources) == 0 {
		return errors.New(errors.ErrCodeInternal, "application manifest missing 'spec.sources'")
	}

	// First source entry has the chart reference
	firstSource, ok := sources[0].(map[string]any)
	if !ok {
		return errors.New(errors.ErrCodeInternal, "first source entry is not a map")
	}

	repoURL, _ := firstSource["repoURL"].(string)
	chart, _ := firstSource["chart"].(string)
	targetRevision, _ := firstSource["targetRevision"].(string)

	if repoURL == "" || chart == "" || targetRevision == "" {
		var missing []string
		if repoURL == "" {
			missing = append(missing, "repoURL")
		}
		if chart == "" {
			missing = append(missing, "chart")
		}
		if targetRevision == "" {
			missing = append(missing, "targetRevision")
		}
		return errors.New(errors.ErrCodeInternal,
			fmt.Sprintf("first source entry missing fields: %s", strings.Join(missing, ", ")))
	}

	// Build the Helm template expression for values.
	// Argo CD's spec.source.helm.values is a string field containing YAML text.
	// This template merges static values (from chart files) with dynamic overrides
	// (from .Values) at Helm render time.
	//
	// nindent must exceed the column of the `values:` key so the merged content
	// stays inside the literal block scalar. yaml.Marshal renders this manifest
	// with 4-space indent, placing `values:` at column 12 (spec=0, source=4,
	// helm=8, values=12). nindent 16 indents content to column 16 — safely
	// inside the block. Smaller values (e.g. 8) cause toYaml output to land as
	// siblings of `helm:` and break Application schema validation.
	merge := "$static $dynamic"
	if sized {
		// $aicrSizingRow is set by sizingSelector at the top of the file.
		merge = "$static $aicrSizingRow $dynamic"
	}
	valuesTmpl := fmt.Sprintf(
		`{{- $static := (.Files.Get "static/%s.yaml") | fromYaml | default dict -}}`+"\n"+
			`{{- $dynamic := index .Values %q | default dict -}}`+"\n"+
			`{{- mustMergeOverwrite %s | toYaml | nindent 16 }}`,
		componentName, overrideKey, merge)

	// Replace multi-source with single source + values. The values template is
	// wrapped in a yaml.Node with LiteralStyle so yaml.Marshal emits it as a
	// block scalar rather than a quoted string — Helm evaluates the raw
	// template text at render time.
	spec["source"] = map[string]any{
		"repoURL":        repoURL,
		"chart":          chart,
		"targetRevision": targetRevision,
		"helm": map[string]any{
			"values": &yaml.Node{
				Kind:  yaml.ScalarNode,
				Tag:   yamlStringTag,
				Style: yaml.LiteralStyle,
				Value: valuesTmpl,
			},
		},
	}
	delete(spec, "sources")

	return nil
}

func writeChartYAML(outputDir, name, version string) (string, int64, error) {
	chartPath, err := deployer.SafeJoin(outputDir, fileChart)
	if err != nil {
		return "", 0, err
	}

	// Quote name and version so OCI artifact paths whose last segment is
	// a YAML reserved scalar ("null", "true", "false", "yes", "no",
	// "123", etc.) round-trip as strings instead of getting reinterpreted
	// by Helm's YAML parser as the underlying scalar type and producing
	// a chart with an empty Metadata.Name (or a type-mismatch error).
	// fmt %q emits a Go-quoted string that is also valid YAML for all
	// printable ASCII; OCI artifact path segments are constrained to
	// that charset by the docker reference grammar. See issue #1034.
	var buf strings.Builder
	buf.WriteString("apiVersion: v2\n")
	fmt.Fprintf(&buf, "name: %q\n", name)
	buf.WriteString("description: AICR deployment bundle with dynamic install-time values\n")
	buf.WriteString("type: application\n")
	fmt.Fprintf(&buf, "version: %q\n", version)

	content := buf.String()
	if writeErr := os.WriteFile(chartPath, []byte(content), 0600); writeErr != nil {
		return "", 0, errors.Wrap(errors.ErrCodeInternal, "failed to write Chart.yaml", writeErr)
	}
	return chartPath, int64(len(content)), nil
}

// chartName returns the Helm chart name for this Generator, applying the
// "aicr-bundle" default when ChartName is unset. Centralized so the value
// flows consistently into Chart.yaml, the README, and the finalize step.
func (g *Generator) chartName() string {
	if g.ChartName == "" {
		return DefaultChartName
	}
	return g.ChartName
}

// chartVersion is the version written into the bundle chart's Chart.yaml and,
// by default, used as its Argo CD targetRevision and OCI tag.
//
// The explicit BundleChartVersion override is already validated as strict
// SemVer at Generate time. The recipe-derived fallback goes through
// NormalizeChartVersion rather than NormalizeVersionWithDefault because
// `metadata.version` carries the AICR build version verbatim — including the
// "dev" of an unstamped build, which Helm rejects for `version:`, making the
// whole generated bundle chart unloadable.
//
// The source stays `metadata.version` — the build that generated the RECIPE —
// deliberately, and does NOT match the per-component wrapper charts inside the
// same bundle, which localformat stamps from the build that ran `bundle`
// (ADR-021 Decision 7). The two differ whenever a recipe is generated once and
// bundled later by a newer binary. This value also defaults the Argo CD
// targetRevision and the OCI push tag, so it tracks the configuration the
// chart encodes rather than the tool run that serialized it. The root chart
// carries no aicr.run/generated-by annotation, so nothing reads it as the
// wrapper-provenance signal.
func (g *Generator) chartVersion() string {
	if g.BundleChartVersion != "" {
		return g.BundleChartVersion
	}
	return deployer.NormalizeChartVersion(g.RecipeResult.Metadata.Version)
}

func (g *Generator) targetRevision() string {
	if g.TargetRevision != "" {
		return g.TargetRevision
	}
	return g.chartVersion()
}

func (g *Generator) writeReadme(outputDir string) (string, int64, error) {
	readmePath, err := deployer.SafeJoin(outputDir, "README.md")
	if err != nil {
		return "", 0, err
	}

	chartName := g.chartName()
	dynamicSetFlags, flagsErr := buildDynamicSetFlags(g.DynamicValues, g.RecipeResult.DataProvider())
	if flagsErr != nil {
		return "", 0, flagsErr
	}

	var buf strings.Builder
	buf.WriteString("# Argo CD Helm Chart Deployment Bundle\n\n")
	buf.WriteString("This bundle is a Helm chart whose templates generate one Argo CD\n")
	buf.WriteString("Application per component plus a parent Application that manages\n")
	buf.WriteString("the chart deployment as a whole. The bundle's `repoURL` defaults\n")
	buf.WriteString("to the registry it was pushed to; override with `--set\n")
	buf.WriteString("repoURL=oci://mirror` when deploying from a different registry.\n\n")
	buf.WriteString(g.UpgradeNotice)

	buf.WriteString("## Prerequisites\n\n")
	buf.WriteString("Argo CD waits for one sync wave to become healthy before it starts the\n")
	buf.WriteString("next only when both of these are true:\n\n")
	buf.WriteString("- The `argocd-cm` ConfigMap holds AICR's health check for\n")
	buf.WriteString("  `Application` objects.\n")
	buf.WriteString("- Only the parent Application was applied, or your own root Application\n")
	buf.WriteString("  deploys this chart. `helm install` and `helm upgrade` create or change\n")
	buf.WriteString("  every child Application at once, so the waves order nothing.\n\n")
	buf.WriteString("For the health check and the commands, see\n")
	buf.WriteString("[Sync Waves and Child Health](https://github.com/NVIDIA/aicr/blob/main/docs/user/cli-reference.md#sync-waves-and-child-health).\n\n")

	buf.WriteString("## Deploy\n\n")
	buf.WriteString("`<your-registry>/<path>` below is the **parent namespace** you\n")
	buf.WriteString("publish into. The chart name (`")
	buf.WriteString(chartName)
	buf.WriteString("`) is appended by Helm at\n")
	buf.WriteString("push time and by the parent Application at sync time — do NOT\n")
	buf.WriteString("include the chart name in `--set repoURL` or it will be appended\n")
	buf.WriteString("twice and the parent Application will fail to resolve.\n\n")
	buf.WriteString("```bash\n")
	registry := "your chart registry (any HTTPS OCI / Helm chart repo)"
	if g.VendorCharts {
		registry = "your OCI registry"
	}
	fmt.Fprintf(&buf, "# 1. Publish to %s.\n", registry)
	buf.WriteString("helm package . --destination /tmp/\n")
	fmt.Fprintf(&buf, "helm push /tmp/%s-*.tgz oci://<your-registry>/<path>\n\n", chartName)
	if g.VendorCharts {
		writeVendoredInstallReadme(&buf, chartName, dynamicSetFlags)
	} else {
		writeInstallReadme(&buf, chartName, dynamicSetFlags)
	}

	buf.WriteString("\n## Deployer Options\n\n")
	buf.WriteString("Child Application deployer options are install-time overridable:\n\n")
	buf.WriteString("- `--set deployer.namePrefix=<prefix>` — prefix prepended to every\n")
	buf.WriteString("  child Application name (multi-tenant collision avoidance).\n")
	buf.WriteString("- `--set deployer.destinationServer=<url>` — target cluster API URL\n")
	buf.WriteString("  for child Applications (default in-cluster).\n")
	buf.WriteString("- `--set deployer.project=<project>` — Argo CD project for child\n" +
		"  Applications.\n" +
		"- `--set deployer.includeRootApp=false` — render children-only,\n" +
		"  omitting the parent app-of-apps Application. Use when an external\n" +
		"  root Application (e.g. created by a controller) already points at\n" +
		"  this chart; two roots owning the same children fight via automated\n" +
		"  prune/selfHeal.\n\n")
	buf.WriteString("`cascadeDelete` is bundle-time only (finalizers cannot round-trip as\n" +
		"a template expression): `aicr bundle --argocd-cascade-delete`. Child\n" +
		"sync retry is bundle-time only too: `aicr bundle --argocd-sync-retry-limit`.\n")

	g.writeSizingReadme(&buf)

	if len(g.DynamicValues) > 0 {
		buf.WriteString("\n## Dynamic Values\n\n")
		compNames := make([]string, 0, len(g.DynamicValues))
		for name := range g.DynamicValues {
			compNames = append(compNames, name)
		}
		sort.Strings(compNames)
		for _, name := range compNames {
			overrideKey, keyErr := resolveOverrideKey(name, g.RecipeResult.DataProvider())
			if keyErr != nil {
				return "", 0, keyErr
			}
			for _, path := range g.DynamicValues[name] {
				fmt.Fprintf(&buf, "- `%s.%s`\n", overrideKey, path)
			}
		}
	}

	content := buf.String()
	if writeErr := os.WriteFile(readmePath, []byte(content), 0600); writeErr != nil {
		return "", 0, errors.Wrap(errors.ErrCodeInternal, "failed to write README.md", writeErr)
	}
	return readmePath, int64(len(content)), nil
}

// writeInstallReadme writes the Deploy steps that follow publishing a bundle
// whose charts Argo CD fetches from their own repositories. It closes the
// code block that the publish step opens.
func writeInstallReadme(buf *strings.Builder, chartName string, dynamicSetFlags []string) {
	buf.WriteString("# 2. Install from the published chart — supply repoURL (the\n")
	buf.WriteString("#    parent namespace, NOT including the chart name) and\n")
	buf.WriteString("#    targetRevision so the parent Application and path-based child\n")
	buf.WriteString("#    Applications can pull from the registry you pushed to.\n")
	fmt.Fprintf(buf, "helm install %s oci://<your-registry>/<path>/%s \\\n", chartName, chartName)
	buf.WriteString("  --version <chart-version> -n argocd \\\n")
	buf.WriteString("  --set repoURL=oci://<your-registry>/<path> \\\n")
	buf.WriteString("  --set targetRevision=<chart-version>\n")
	buf.WriteString("```\n\n")

	buf.WriteString("`helm install` against this local directory works only when the\n")
	buf.WriteString("recipe contains pure-Helm components — child Applications whose\n")
	buf.WriteString("source is path-based (manifest-only, mixed `-post`) need Argo's\n")
	buf.WriteString("repo-server to fetch from a remote, so the chart must be published\n")
	buf.WriteString("first for those cases.\n\n")
	fmt.Fprintf(buf, "```bash\n# Local install (pure-Helm-only recipes)\nhelm install %s . -n argocd \\\n  --set repoURL=oci://<your-registry>/<path> \\\n  --set targetRevision=<chart-version>", chartName)
	if len(dynamicSetFlags) > 0 {
		buf.WriteString(" \\\n  " + strings.Join(dynamicSetFlags, " \\\n  "))
	}
	buf.WriteString("\n```\n")
}

// writeVendoredInstallReadme writes the Deploy steps that follow publishing a
// bundle that carries its chart archives. It closes the code block that the
// publish step opens.
func writeVendoredInstallReadme(buf *strings.Builder, chartName string, dynamicSetFlags []string) {
	buf.WriteString("# 2. Render the parent Application and apply it. Argo CD creates the\n")
	buf.WriteString("#    others from it. Supply repoURL (the parent namespace, NOT\n")
	buf.WriteString("#    including the chart name) and targetRevision so they can pull\n")
	buf.WriteString("#    from the registry you pushed to.\n")
	fmt.Fprintf(buf, "helm template oci://<your-registry>/<path>/%s \\\n", chartName)
	buf.WriteString("  --version <chart-version> -n argocd \\\n")
	buf.WriteString("  --show-only templates/aicr-stack.yaml \\\n")
	buf.WriteString("  --set repoURL=oci://<your-registry>/<path> \\\n")
	buf.WriteString("  --set targetRevision=<chart-version> \\\n")
	for _, flag := range dynamicSetFlags {
		buf.WriteString("  " + flag + " \\\n")
	}
	buf.WriteString("  | kubectl apply --server-side -f -\n")
	buf.WriteString("```\n\n")
	buf.WriteString("Do not run `helm install` on this bundle. Helm stores the whole chart\n" +
		"in the Secret that records a release, and the vendored chart archives\n" +
		"can exceed the size a Secret may have, which fails the install.\n\n")
	buf.WriteString("An existing Application with the same name as one of the bundle's can\n" +
		"be overwritten, so check `kubectl get applications -n argocd` before\n" +
		"the first apply.\n\n")
	buf.WriteString("There is no Helm release, so `helm list`, `helm upgrade` and\n" +
		"`helm uninstall` do not cover this bundle:\n\n")
	buf.WriteString("- **Status:** `kubectl get applications -n argocd`.\n" +
		"- **Upgrade:** build the new version and publish it. Keep the\n" +
		"  `aicr bundle` settings of this one, such as `--app-name` and\n" +
		"  `--argocd-name-prefix`, because they become the new chart's\n" +
		"  defaults. Then run step 2 with `kubectl replace -f -` in place of\n" +
		"  `kubectl apply --server-side -f -`. Set `--version` and\n" +
		"  `targetRevision` to the new version, and pass again every other\n" +
		"  value the running bundle was given, because the new render keeps\n" +
		"  nothing from the old one.\n" +
		"  `kubectl apply` can conflict with Argo CD here, or keep a value you\n" +
		"  no longer pass. The parent deletes the Application of a component\n" +
		"  the new version drops. The component itself can keep running. In a\n" +
		"  script, run `set -o pipefail` first, because `kubectl replace` exits\n" +
		"  0 when it receives nothing.\n" +
		"- **Uninstall:** see \"Bundle Uninstall\" in the AICR CLI reference.\n")
}

func buildDynamicSetFlags(dynamicValues map[string][]string, provider recipe.DataProvider) ([]string, error) {
	if len(dynamicValues) == 0 {
		return nil, nil
	}
	var flags []string
	compNames := make([]string, 0, len(dynamicValues))
	for name := range dynamicValues {
		compNames = append(compNames, name)
	}
	sort.Strings(compNames)
	for _, name := range compNames {
		overrideKey, keyErr := resolveOverrideKey(name, provider)
		if keyErr != nil {
			return nil, keyErr
		}
		for _, path := range dynamicValues[name] {
			flags = append(flags, fmt.Sprintf("--set %s.%s=VALUE", overrideKey, path))
		}
	}
	return flags, nil
}

// resolveOverrideKey returns the valueOverrideKey for a component (e.g., "gpuOperator"
// for "gpu-operator"). Returns an error if the registry is unavailable or the component
// has no override keys — using the wrong key would produce a broken chart.
//
// provider is the recipe-bound DataProvider whose registry is consulted;
// nil falls back to the deprecated process-global registry for callers
// that pre-date per-recipe binding.
func resolveOverrideKey(componentName string, provider recipe.DataProvider) (string, error) {
	registry, err := recipe.GetComponentRegistryFor(provider)
	if err != nil {
		return "", errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to load component registry for override key resolution")
	}
	comp := registry.Get(componentName)
	if comp == nil {
		return "", errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("component %q not found in registry", componentName))
	}
	if len(comp.ValueOverrideKeys) == 0 {
		return "", errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("component %q has no valueOverrideKeys in registry", componentName))
	}
	return comp.ValueOverrideKeys[0], nil
}
