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

// Package recipe provides recipe building and matching functionality.
package recipe

import (
	"bytes"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"

	"aicr.run/pkg/artifact"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/digestform"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/header"
	"aicr.run/pkg/serializer"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/validation"
)

// RecipeMetadataKind is the kind value for RecipeMetadata resources.
const RecipeMetadataKind = "RecipeMetadata"

// RecipeResultKind is the kind value for RecipeResult resources.
const RecipeResultKind = "RecipeResult"

// RecipeResultAPIVersion is the API version stamped on a default resolved
// RecipeResult. RecipeResult is on the ADR-022 stable artifact track, so this
// aliases header.StableGroupVersion; the track's target is
// header.GroupVersionV1.
const RecipeResultAPIVersion = header.StableGroupVersion

// RecipeMetadataAPIVersion is the API version expected on an authored catalog
// RecipeMetadata or RecipeMixin. Those are on the ADR-022 authoring track, so
// this aliases header.AuthoringGroupVersion; the track's target is
// header.GroupVersionV1Beta1.
//
// This is deliberately a separate constant from RecipeResultAPIVersion. The two
// carried the same aicr.run/v1alpha2 through the reader-first release, which is
// what made a shared constant look adequate; ADR-022 sends the kinds to
// different targets, and since the v0.22 emitter switch they differ.
const RecipeMetadataAPIVersion = header.AuthoringGroupVersion

// ConfiguredRecipeResultAPIVersion is the strict RecipeResult schema used
// when typed desired-state configuration is present. It is on the ADR-022
// profile-bearing track; the track's target is header.GroupVersionV1Beta2.
const ConfiguredRecipeResultAPIVersion = header.ProfileGroupVersion

// GPUDriverState values recorded in RecipeResult.Metadata.GPUDriverState
// by snapshot-driven resolution (see pkg/client/v1 gpu_driver_state.go).
// An empty field means the snapshot carried no usable driver-loaded
// reading (or no snapshot was provided).
const (
	// GPUDriverStatePreinstalled: the sampled GPU node had the NVIDIA
	// kernel driver loaded when the snapshot was captured.
	GPUDriverStatePreinstalled = "preinstalled"

	// GPUDriverStateAbsent: the sampled GPU node had no NVIDIA kernel
	// driver loaded (e.g. an AKS `--gpu-driver none` pool before any
	// driver install).
	GPUDriverStateAbsent = "absent"
)

// MariaDBOperatorState values recorded in
// RecipeResult.Metadata.MariaDBOperatorState by snapshot-driven resolution
// for AICR-provided Slurm accounting.
const (
	MariaDBOperatorStateAbsent      = "absent"
	MariaDBOperatorStateAPIDetected = "api-detected"
	MariaDBOperatorStateCRsDetected = "crs-detected"
	MariaDBOperatorStateUnknown     = "unknown"
)

// RDMANamespaceMode values recorded in RecipeResult.Metadata.RDMANamespaceMode
// by snapshot-driven resolution, from the RDMA subsystem's network namespace
// mode on the snapshot's node (ib_core netns_mode).
const (
	RDMANamespaceModeExclusive = "exclusive"
	RDMANamespaceModeShared    = "shared"
	RDMANamespaceModeUnknown   = "unknown"
)

// DefaultStorageClassState values recorded in
// RecipeResult.Metadata.DefaultStorageClassState by snapshot-driven
// resolution of a recipe containing the nvsentinel-mongodb component.
const (
	DefaultStorageClassStatePresent  = "present"
	DefaultStorageClassStateMultiple = "multiple"
	DefaultStorageClassStateAbsent   = "absent"
	DefaultStorageClassStateUnknown  = "unknown"
)

// PerconaOperatorState values recorded in
// RecipeResult.Metadata.PerconaOperatorState by snapshot-driven resolution
// of a recipe containing the nvsentinel-mongodb component.
// PerconaOperatorStateAICROwned means the only PerconaServerMongoDB found is
// AICR's own nvsentinel/nvsentinel-mongodb; PerconaOperatorStateOperatorDetected
// means no foreign CR exists but a Percona operator pod AICR did not install
// runs: outside the nvsentinel namespace, or there under another Helm release.
const (
	PerconaOperatorStateAbsent           = "absent"
	PerconaOperatorStateAPIDetected      = "api-detected"
	PerconaOperatorStateAICROwned        = "aicr-owned"
	PerconaOperatorStateOperatorDetected = "operator-detected"
	PerconaOperatorStateCRsDetected      = "crs-detected"
	PerconaOperatorStateUnknown          = "unknown"
)

// ComponentType represents the type of component deployment.
type ComponentType string

// ComponentType constants for supported deployment types.
const (
	ComponentTypeHelm      ComponentType = "Helm"
	ComponentTypeKustomize ComponentType = "Kustomize"
)

// Constraint represents a deployment constraint/assumption.
type Constraint struct {
	// Name is the constraint identifier (e.g., "k8s", "worker-os").
	Name string `json:"name" yaml:"name"`

	// Value is the constraint expression (e.g., ">= 1.30", "ubuntu").
	Value string `json:"value" yaml:"value"`

	// Severity indicates the constraint severity ("error" or "warning").
	Severity string `json:"severity,omitempty" yaml:"severity,omitempty"`

	// Remediation provides actionable guidance for fixing failed constraints.
	Remediation string `json:"remediation,omitempty" yaml:"remediation,omitempty"`

	// Unit specifies the unit for numeric constraints (e.g., "GB/s").
	Unit string `json:"unit,omitempty" yaml:"unit,omitempty"`
}

// ComponentRef represents a reference to a deployable component.
type ComponentRef struct {
	// Name is the unique identifier for this component.
	Name string `json:"name" yaml:"name"`

	// Namespace is the Kubernetes namespace for deploying this component.
	Namespace string `json:"namespace,omitempty" yaml:"namespace,omitempty"`

	// Chart is the Helm chart name (e.g., "gpu-operator").
	Chart string `json:"chart,omitempty" yaml:"chart,omitempty"`

	// Type is the deployment type (Helm, Kustomize).
	Type ComponentType `json:"type" yaml:"type"`

	// Source is the chart repository URL or OCI reference (for Helm), or the
	// git repository URL (for Kustomize).
	Source string `json:"source" yaml:"source"`

	// Version is the chart/component version (for Helm).
	Version string `json:"version,omitempty" yaml:"version,omitempty"`

	// ArchiveDigest is the sha256:<hex> of the chart archive (the .tgz, for
	// OCI charts too) that Source, Chart and Version name: the registry
	// entry's helm.defaultDigest, for a ref that keeps the entry's chart pin.
	// Overlays and mixins cannot set it. Readers accept it a release before
	// AICR generates it (ADR-022 §3): one that contradicts the registry's
	// digest for the same archive is rejected (see PinnedArchiveDigest), a
	// vendored chart is verified against it, and a bundle's recipe.yaml
	// carries it as given.
	ArchiveDigest string `json:"archiveDigest,omitempty" yaml:"archiveDigest,omitempty" schema:"emitted"`

	// Tag is the git tag, branch or commit ID (for Kustomize).
	Tag string `json:"tag,omitempty" yaml:"tag,omitempty"`

	// ValuesFile is the path to the values file (relative to data directory).
	ValuesFile string `json:"valuesFile,omitempty" yaml:"valuesFile,omitempty"`

	// Overrides contains inline values that override those from ValuesFile.
	// Merge order: base values → ValuesFile → Overrides (highest precedence).
	Overrides map[string]any `json:"overrides,omitempty" yaml:"overrides,omitempty"`

	// Patches is a list of patch files (intended for Kustomize). NOT CURRENTLY
	// APPLIED by any deployer — an enabled ref that declares patches is rejected
	// by ValidateCoherence (disabled refs are skipped) rather than silently
	// producing an unpatched bundle. See #1588 (implement application or drop
	// the field).
	Patches []string `json:"patches,omitempty" yaml:"patches,omitempty"`

	// DependencyRefs is a list of component names this component depends on.
	DependencyRefs []string `json:"dependencyRefs,omitempty" yaml:"dependencyRefs,omitempty"`

	// ManifestFiles lists manifest files to include in the component bundle.
	// Paths are relative to the data directory.
	// Example: ["components/network-operator/manifests/nic-cluster-policy-aks.yaml"]
	ManifestFiles []string `json:"manifestFiles,omitempty" yaml:"manifestFiles,omitempty"`

	// PreManifestFiles lists manifest files that must be bundled and applied
	// BEFORE the component's primary chart. Paths are relative to the data
	// directory; ".." segments are rejected at load time (external data
	// directories enforce a path-traversal check during file registration,
	// and embed.FS refuses any read that resolves outside its root), so a
	// recipe cannot read arbitrary files outside the embedded/external data
	// root. Used for resources the chart depends on (e.g. a Namespace with
	// PSS labels that the chart's pods need to land in). Bundler emits
	// these as a "<name>-pre" local-helm folder at sync-wave N-1 (Argo) or
	// install step N-1 (Helm); the primary chart lands at wave N; existing
	// ManifestFiles still land at wave N+1 as before.
	PreManifestFiles []string `json:"preManifestFiles,omitempty" yaml:"preManifestFiles,omitempty"`

	// Path is the path within the repository to the kustomization (for Kustomize).
	Path string `json:"path,omitempty" yaml:"path,omitempty"`

	// Cleanup indicates whether to uninstall this component after validation.
	// Used for validation infrastructure components (e.g., nccl-doctor).
	Cleanup bool `json:"cleanup,omitempty" yaml:"cleanup,omitempty"`

	// ExpectedResources lists Kubernetes resources that should exist after deployment.
	// Used by deployment phase validation to verify component health.
	ExpectedResources []ExpectedResource `json:"expectedResources,omitempty" yaml:"expectedResources,omitempty"`

	// HealthCheckAsserts contains raw Chainsaw-style assert YAML loaded from the
	// registry's healthCheck.assertFile via the DataProvider. When non-empty, the
	// expected-resources check runs Chainsaw CLI to evaluate assertions instead of
	// the default auto-discovery + typed replica checks.
	HealthCheckAsserts string `json:"healthCheckAsserts,omitempty" yaml:"healthCheckAsserts,omitempty"`

	// HealthCheckSkip suppresses hydration of the registry-declared
	// healthCheck.assertFile for this component. Set by a leaf overlay (or an
	// external --data overlay) as the rollback path for a regressing upstream
	// check: when true, ApplyRegistryDefaults leaves HealthCheckAsserts empty
	// even if the registry declares an assertFile for this component. Merge
	// semantics mirror Cleanup — set-if-true; descendants can opt in but not
	// opt out without re-declaring the assert content inline via
	// HealthCheckAsserts.
	HealthCheckSkip bool `json:"healthCheckSkip,omitempty" yaml:"healthCheckSkip,omitempty"`

	// InferenceGateway declares this component as the recipe's inference
	// gateway. ApplyRegistryDefaults fills each field the ref leaves empty
	// from the registry entry.
	InferenceGateway *InferenceGatewayConfig `json:"inferenceGateway,omitempty" yaml:"inferenceGateway,omitempty"`
}

// IsEnabled returns whether this component is enabled for deployment.
// A component is disabled when its Overrides map contains enabled: false or
// install: false. The install gate keeps a component in the resolved recipe
// inventory while suppressing it before any deployer, mirror, BOM, or health
// path sees it. Components without either gate are enabled by default.
func (c ComponentRef) IsEnabled() bool {
	for _, key := range []string{componentEnabledOverrideKey, componentInstallOverrideKey} {
		v, ok := c.Overrides[key]
		if !ok {
			continue
		}
		enabled, ok := v.(bool)
		if !ok {
			slog.Warn("component deployment gate is not a bool, treating component as enabled",
				"component", c.Name, "key", key, "value", v)
			continue
		}
		if !enabled {
			return false
		}
	}
	return true
}

// ApplyRegistryDefaults fills in ComponentRef fields from ComponentConfig defaults.
// This applies registry defaults for fields that are not already set in the ComponentRef.
func (ref *ComponentRef) ApplyRegistryDefaults(config *ComponentConfig) {
	if config == nil {
		return
	}

	// Set type from config if not already set
	if ref.Type == "" {
		ref.Type = config.GetType()
	}

	switch ref.Type {
	case ComponentTypeHelm:
		// Apply Helm defaults
		if ref.Source == "" && config.Helm.DefaultRepository != "" {
			ref.Source = config.Helm.DefaultRepository
		}
		if ref.Version == "" && config.Helm.DefaultVersion != "" {
			ref.Version = config.Helm.DefaultVersion
		}
		if ref.Namespace == "" && config.Helm.DefaultNamespace != "" {
			ref.Namespace = config.Helm.DefaultNamespace
		}
		if ref.Chart == "" && config.Helm.DefaultChart != "" {
			ref.Chart = registryChartName(config.Helm.DefaultChart)
		}
	case ComponentTypeKustomize:
		// Apply Kustomize defaults
		if ref.Source == "" && config.Kustomize.DefaultSource != "" {
			ref.Source = config.Kustomize.DefaultSource
		}
		if ref.Tag == "" && config.Kustomize.DefaultTag != "" {
			ref.Tag = config.Kustomize.DefaultTag
		}
		if ref.Path == "" && config.Kustomize.DefaultPath != "" {
			ref.Path = config.Kustomize.DefaultPath
		}
	}

	// ManifestFiles: default from the registry only when the resolved ref
	// carries none. Clone (not alias) so per-ref mutations cannot leak
	// into the shared registry config (see slice-aliasing overlay-merge
	// anti-pattern in CLAUDE.md).
	if len(ref.ManifestFiles) == 0 && len(config.ManifestFiles) > 0 {
		ref.ManifestFiles = currentRegistryManifests(config.Name, config.ManifestFiles)
	}

	ref.InferenceGateway = ref.InferenceGateway.withDefaults(config.InferenceGateway)

	// healthCheck.assertFile hydration is NOT performed in this method.
	// ApplyRegistryDefaults runs per-ref against a registry config and has no
	// DataProvider in scope, but assertFile content lives on disk (or in an
	// external --data overlay) and must be loaded through the provider that
	// produced this result. Hydration is performed by hydrateHealthCheckAsserts
	// in metadata_store.go after the per-ref defaults pass, where the bound
	// DataProvider is available. See issue #1219.
}

// ApplyInheritedIdentity overwrites each ref's deployment identity with the one
// a prior recipe resolved for the same component, so an AICR upgrade does not
// silently relocate or replace a running component when a registry default
// moves. The identity is the namespace, chart, source, kustomize path and the
// manifest and pre-manifest file sets. Version, tag, values and overrides are
// configuration and stay as resolved. A component the prior recipe does not
// name keeps its defaults. It is a first deploy as far as that artifact knows.
//
// A field the prior recipe leaves empty is not inherited, so an artifact that
// never carried it does not blank the default, and a manifest the current
// registry adds is not dropped. A non-empty manifest or pre-manifest file set is
// restored whole, so an entry the registry dropped is kept.
// A component whose deployment type differs from the prior one keeps only the
// namespace, since no chart, source, path or manifest set carries across a Helm
// and Kustomize flip. upgrade-check reports the type move.
//
// Runs after ApplyRegistryDefaults rather than inside it, because that method is
// exported and called from four packages.
// A prior artifact is operator-supplied input that no loader validates, and
// this assignment lands after the current recipe has already been validated.
// Deployers interpolate the namespace into generated install scripts, so a
// value carrying shell metacharacters would reach a shell the operator runs,
// and the file set and path select files to read. Every inherited value is
// therefore checked before it is copied, and one bad value on a component the
// current recipe also names rejects the whole artifact rather than being
// skipped, and refs is left unmodified. A silently ignored pin is the
// relocation this function exists to prevent. A prior component absent from
// the current recipe is never copied, so it is not validated.
func ApplyInheritedIdentity(refs []ComponentRef, prior []ComponentRef) error {
	return ApplyInheritedIdentityWithMode(refs, prior, InheritAll)
}

// InheritMode selects which deployment identity fields a prior artifact supplies.
type InheritMode string

const (
	InheritAll       InheritMode = "all"
	InheritNamespace InheritMode = "namespace"
)

// ParseInheritMode parses an explicit inheritance selection.
func ParseInheritMode(value string) (InheritMode, error) {
	mode := InheritMode(value)
	switch mode {
	case InheritAll, InheritNamespace:
		return mode, nil
	default:
		return "", errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("invalid inherit mode %q: must be all or namespace", value))
	}
}

// ApplyInheritedIdentityWithMode preserves the selected identity fields and
// retargets health checks to inherited namespaces. Unselected fields stay as
// resolved. An invalid inherited value leaves refs unmodified.
func ApplyInheritedIdentityWithMode(refs []ComponentRef, prior []ComponentRef, mode InheritMode) error {
	if _, err := ParseInheritMode(string(mode)); err != nil {
		return err
	}
	if len(prior) == 0 {
		return nil
	}
	// Mutated on a copy and published only on success, so a bad value on a
	// later component leaves refs exactly as the caller passed them in.
	work := slices.Clone(refs)
	pinned := make(map[string]ComponentRef, len(prior))
	for _, p := range prior {
		if mode == InheritNamespace {
			p = ComponentRef{Name: p.Name, Namespace: p.Namespace}
		}
		pinned[p.Name] = p
	}
	for i := range work {
		p, ok := pinned[work[i].Name]
		if !ok {
			continue
		}
		if err := validateInheritedIdentity(p); err != nil {
			return err
		}
		if p.Namespace != "" && p.Namespace != work[i].Namespace {
			// Rebind before assigning, so a ref changes both fields or neither.
			// Assigning first would leave the new namespace beside assertions
			// still naming the old one on the error path, and the guard above
			// would then skip the ref on a retry, stranding the stale YAML.
			// The health check is static, loaded verbatim from the registry's
			// assertFile, so its namespaces name wherever the registry currently
			// puts the component. Leaving them behind would fail validation
			// against a deployment this function just correctly preserved.
			if err := rebindHealthCheckNamespace(&work[i], work[i].Namespace, p.Namespace); err != nil {
				return err
			}
			work[i].Namespace = p.Namespace
		}
		if p.Type != "" && work[i].Type != "" && p.Type != work[i].Type {
			continue
		}
		if p.Chart != "" {
			work[i].Chart = p.Chart
		}
		if p.Source != "" {
			work[i].Source = p.Source
		}
		if p.Path != "" {
			work[i].Path = p.Path
		}
		if len(p.ManifestFiles) > 0 {
			work[i].ManifestFiles = slices.Clone(p.ManifestFiles)
		}
		if len(p.PreManifestFiles) > 0 {
			work[i].PreManifestFiles = slices.Clone(p.PreManifestFiles)
		}
	}
	copy(refs, work)
	return nil
}

// validateInheritedIdentity rejects a prior ref whose identity fields could not
// have come from a resolved recipe.
func validateInheritedIdentity(p ComponentRef) error {
	bad := func(field, value, isNot, why string) error {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"inherited %s %q for component %q is not %s: %s", field, value, p.Name, isNot, why))
	}
	if p.Namespace != "" {
		// A namespace is a DNS-1123 label, not a subdomain, so no dots and 63 chars.
		if errs := validation.IsDNS1123Label(p.Namespace); len(errs) > 0 {
			return bad("namespace", p.Namespace, "a valid Kubernetes namespace", strings.Join(errs, "; "))
		}
	}
	if p.Chart != "" {
		// Helm's chart best practices require chart names to be DNS-1123 labels.
		if errs := validation.IsDNS1123Label(p.Chart); len(errs) > 0 {
			return bad("chart", p.Chart, "a valid chart name", strings.Join(errs, "; "))
		}
	}
	if p.Source != "" && strings.ContainsFunc(p.Source, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return bad("source", p.Source, "a valid source", "contains whitespace or control characters")
	}
	if p.Path != "" && !filepath.IsLocal(p.Path) {
		return bad("path", p.Path, "a valid path", "must be a relative path inside the source")
	}
	for _, f := range p.ManifestFiles {
		if !filepath.IsLocal(f) {
			return bad("manifest file", f, "a valid path", "must be a relative path inside the data root")
		}
	}
	for _, f := range p.PreManifestFiles {
		if !filepath.IsLocal(f) {
			return bad("pre-manifest file", f, "a valid path", "must be a relative path inside the data root")
		}
	}
	return nil
}

// rebindHealthCheckNamespace retargets a component's health-check assertions
// from one namespace to another.
//
// Only values equal to `from` are rewritten. A check may legitimately assert
// against a namespace the component does not live in (kube-system, a CRD's
// owner), and rewriting every namespace it mentions would break those.
func rebindHealthCheckNamespace(ref *ComponentRef, from, to string) error {
	if from == "" {
		return nil
	}
	rebound, err := rewriteHealthCheck(ref.Name, ref.HealthCheckAsserts, "its namespace", func(doc any) bool {
		return retargetNamespace(doc, from, to)
	})
	if err != nil {
		return err
	}
	ref.HealthCheckAsserts = rebound
	return nil
}

// rewriteHealthCheck returns asserts with rewrite applied to each document, or
// asserts itself when rewrite reports no change. inheriting describes what
// component is inheriting, for error messages.
func rewriteHealthCheck(component, asserts, inheriting string, rewrite func(doc any) bool) (string, error) {
	if strings.TrimSpace(asserts) == "" {
		return asserts, nil
	}
	// Decoded as a stream, not a single value. Nothing restricts this field to
	// one document, and yaml.Unmarshal reads only the first: re-serializing
	// that alone would silently drop every later assertion, leaving a check
	// that passes without verifying what it claims to.
	docs, err := decodeHealthCheck(asserts)
	if err != nil {
		return "", errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"failed to parse health check for component %q while inheriting %s", component, inheriting), err)
	}
	changed := false
	for _, doc := range docs {
		if rewrite(doc) {
			changed = true
		}
	}
	if !changed {
		return asserts, nil
	}
	out, err := encodeHealthCheck(docs)
	if err != nil {
		return "", errors.PropagateOrWrap(err, errors.ErrCodeInternal, fmt.Sprintf(
			"failed to serialize health check for component %q after inheriting %s", component, inheriting))
	}
	return out, nil
}

// encodeHealthCheck serializes docs as one YAML stream.
func encodeHealthCheck(docs []any) (string, error) {
	var out bytes.Buffer
	for i, doc := range docs {
		data, err := serializer.MarshalYAMLDeterministic(doc)
		if err != nil {
			return "", err
		}
		if i > 0 {
			out.WriteString("---\n")
		}
		out.Write(data)
	}
	return out.String(), nil
}

// decodeHealthCheck decodes each non-empty document in asserts.
func decodeHealthCheck(asserts string) ([]any, error) {
	dec := yaml.NewDecoder(strings.NewReader(asserts))
	var docs []any
	for {
		var doc any
		err := dec.Decode(&doc)
		if stderrors.Is(err, io.EOF) {
			return docs, nil
		}
		if err != nil {
			return nil, err
		}
		if doc != nil {
			docs = append(docs, doc)
		}
	}
}

// retargetNamespace walks a decoded document rewriting every `namespace: from`
// to `namespace: to`, and reports whether anything changed. Walking rather than
// reaching for a fixed path because the assertion shape is chainsaw's, not
// ours, and a path that assumed spec.steps[].try[].assert would silently miss
// a namespace nested anywhere else.
func retargetNamespace(node any, from, to string) bool {
	return walkStrings(node, healthCheckDepth, func(path []string, s string) (string, bool) {
		return to, path[len(path)-1] == "namespace" && s == from
	})
}

// healthCheckDepth leaves a health-check walk unbounded, which is safe because
// yaml.v3 rejects an alias that contains itself.
const healthCheckDepth = math.MaxInt

// walkStrings calls visit with the path to each string under node, replaces the
// string when visit reports true, and reports whether any was replaced. A list
// element's path segment is "[i]". A container deeper than maxDepth segments is
// not walked.
func walkStrings(node any, maxDepth int, visit func(path []string, s string) (string, bool)) bool {
	var walk func(node any, path []string) bool
	walk = func(node any, path []string) bool {
		if len(path) > maxDepth {
			return false
		}
		changed := false
		step := func(segment string, v any, set func(string)) {
			// Cloned so sibling paths never share a backing array.
			child := append(slices.Clone(path), segment)
			if s, isString := v.(string); isString {
				if replacement, replace := visit(child, s); replace {
					set(replacement)
					changed = true
				}
				return
			}
			if walk(v, child) {
				changed = true
			}
		}
		switch n := node.(type) {
		case map[string]any:
			for k, v := range n {
				step(k, v, func(s string) { n[k] = s })
			}
		case []any:
			for i, v := range n {
				step(fmt.Sprintf("[%d]", i), v, func(s string) { n[i] = s })
			}
		}
		return changed
	}
	return walk(node, nil)
}

// coherenceProblem reports why a resolved ComponentRef's deployment-shape
// fields are internally inconsistent, or "" if the ref is coherent. The rules
// mirror what the deployers enforce so an incoherent ref is rejected at
// resolution rather than silently deploying as a different type (or producing
// a signed attestation whose metadata does not match what deploys):
//
//   - the field-classifying deployers (localformat, and the Helm/Helmfile/ArgoCD
//     generators built on it) do not trust the declared Type — localformat
//     classifies any ref carrying a Tag or Path as Kustomize (see
//     pkg/bundler/deployer/localformat classify/write). The Flux generator
//     differs: it switches on the declared Type. So a Helm ref carrying a
//     tag/path builds as Kustomize under the field-classifiers but as Helm
//     under Flux — the same ref deploys differently by deployer — which is why
//     a Helm ref must not carry Kustomize fields. (An explicitly Kustomize ref,
//     conversely, is rejected outright by the Helm-only Flux generator — see
//     #1588.);
//   - a Kustomize ref needs a Path to build from;
//   - a Tag is only meaningful with a Source (a git repository);
//   - a Kustomize ref's source, path and tag are each well formed (see
//     KustomizeFieldProblem);
//   - a Helm ref that is not manifest-only must pin a chart version — an
//     empty version reaches Helm as "latest" through the helmfile/flux/argocd
//     deployers (see #1615);
//   - no deployer applies ComponentRef.Patches, so a ref that declares patch
//     files is rejected rather than silently producing an unpatched bundle
//     (see #1588);
//   - an archiveDigest is a well-formed sha256 digest on a Helm ref with a
//     chart source, the only ref that names a chart archive; and
//   - neither source nor chart carries a credential (see
//     URLCarriesCredential), since the deployers write both into the bundle.
//
// Keep these in lockstep with the localformat rules, except the last, which
// localformat does not check.
func (ref *ComponentRef) coherenceProblem() string {
	// Patches are unsupported for every deployment type: the field is carried
	// through resolution but no deployer applies it (localformat's Component has
	// no patches field). Fail closed on any type rather than drop it silently.
	if len(ref.Patches) > 0 {
		return fmt.Sprintf("component %q declares patches, but no deployer applies patch files; "+
			"remove `patches` (removing it does not change the generated bundle). See #1588.", ref.Name)
	}

	if p := credentialProblem(ref); p != "" {
		return p
	}

	if ref.ArchiveDigest != "" {
		if !digestform.IsSHA256(ref.ArchiveDigest) {
			return fmt.Sprintf("component %q has archiveDigest %q; it must be sha256:<64 lowercase hex>, "+
				"the SHA-256 of the chart archive", ref.Name, ref.ArchiveDigest)
		}
		if !strings.EqualFold(string(ref.Type), string(ComponentTypeHelm)) || ref.Source == "" {
			return fmt.Sprintf("component %q sets archiveDigest but names no chart archive; "+
				"only a Helm ref with a chart source carries one", ref.Name)
		}
	}

	hasTag, hasPath := ref.Tag != "", ref.Path != ""
	// Match the type case-insensitively: the resolver and the OpenAPI examples
	// use the canonical ComponentType ("Helm"/"Kustomize"), but lowercase is
	// accepted as backward-compatible input from hand-authored recipes or older
	// clients, and the field-classifying deployers key off tag/path (while Flux
	// switches on Type) — so "helm" and "Helm" must be treated the same.
	switch {
	case strings.EqualFold(string(ref.Type), string(ComponentTypeHelm)):
		if hasTag || hasPath {
			return fmt.Sprintf("component %q is Helm but carries Kustomize field(s) (tag=%q, path=%q); "+
				"the field-classifying deployers would treat it as Kustomize while the Type-switching Flux "+
				"deployer would treat it as Helm, so the same ref deploys differently — remove the tag/path, "+
				"or convert it into a coherent Kustomize ref (which needs a path, and a source if it sets a tag)",
				ref.Name, ref.Tag, ref.Path)
		}
		// Chart/source values carrying ANY surrounding whitespace (including
		// whitespace-only values) are rejected outright rather than trimmed:
		// the deployers consume these fields RAW — flux's manifest-only
		// detection and OCI classification, localformat's classifier, the
		// HelmRepository URL — so a padded value would validate as one shape
		// here and deploy as another (or as a broken URL) there.
		if ref.Chart != strings.TrimSpace(ref.Chart) {
			return fmt.Sprintf("Helm component %q has a chart name with surrounding "+
				"whitespace (%q); set the exact chart name or omit the field (see #1615)",
				ref.Name, ref.Chart)
		}
		if ref.Source != strings.TrimSpace(ref.Source) {
			return fmt.Sprintf("Helm component %q has a source with surrounding "+
				"whitespace (%q); set the exact repository or omit the field (see #1615)",
				ref.Name, ref.Source)
		}
		// Any SET version must be well-formed, whatever the primary shape:
		// a padded value is rejected for the same reason as padded
		// chart/source values — the deployers consume the field RAW.
		// NormalizeVersion only strips a "v" prefix, so " 1.0.0" lands
		// verbatim in a Flux HelmRelease (a broken semver range) and in
		// helm --version arguments; and even a MANIFEST-ONLY ref propagates
		// its version into the rendered chart's .Chart.Version
		// (localformat's renderInputFor → helm.sh/chart labels), so a
		// padded value ships an invalid label value. Whitespace-only
		// versions are padded values too and are caught here.
		if ref.Version != strings.TrimSpace(ref.Version) {
			return fmt.Sprintf("Helm component %q has a chart version with surrounding "+
				"whitespace (%q); set the exact chart version (see #1615)",
				ref.Name, ref.Version)
		}
		// A bare "v" is rejected for every output kind and shape (see
		// IsEffectiveChartVersion, the shared rule): Flux/Argo CD normalize
		// it to empty for non-OCI outputs (unpinned/latest), vendored
		// wrappers and manifest-only rendering substitute a fabricated
		// default (NormalizeVersionWithDefault), and Helm/Helmfile/
		// non-vendored-OCI preserve it — one recipe, output-dependent chart
		// identities. Longer values keep their leading "v" ("v1.0.0" is
		// fine everywhere). An UNSET version is judged per shape below.
		if ref.Version != "" && !IsEffectiveChartVersion(ref.Version) {
			return fmt.Sprintf("Helm component %q has chart version %q, which Flux/Argo CD "+
				"normalize to empty for non-OCI outputs and vendored wrappers replace with a "+
				"fabricated default; set a full chart version (see #1615)", ref.Name, ref.Version)
		}
		// A Helm ref needs a deployable primary: an external chart (a source
		// repository; the chart name falls back to the component name in the
		// deployers when unset) or local primary manifest files. A chart name
		// WITHOUT a source is not deployable — Flux skips HelmRepository
		// creation for an empty source and localformat's chart pull rejects a
		// missing repository. Pre-manifests are auxiliary to a primary
		// release and qualify nothing on their own. The raw comparisons below
		// match the deployers'; whitespace-only values were rejected above.
		hasChart := ref.Chart != ""
		hasSource := ref.Source != ""
		switch {
		case hasSource:
			// External chart: it must pin an EFFECTIVE version. The
			// localformat deployer hard-fails on an empty one, but
			// helmfile/flux/argocd emit it verbatim and Helm resolves
			// "latest" at install time — a silent stale-default failure
			// (#1615). Unreachable for embedded-registry resolution
			// (bom-pinning-check pins every Helm chart), but an external
			// --data registry can omit defaultVersion, and loaded/adopted
			// RecipeResults never run ApplyRegistryDefaults at all.
			// Well-formedness (padding, bare "v") was checked above; here
			// only PRESENCE remains.
			if ref.Version == "" {
				return fmt.Sprintf("Helm component %q has no chart version; set version: on the "+
					"componentRef — criteria-resolved recipes may inherit it from helm.defaultVersion "+
					"in the component registry (see #1615)", ref.Name)
			}
		case hasChart:
			return fmt.Sprintf("Helm component %q has a chart name (%q) but no source repository; "+
				"the deployers have no repository to pull from — set source:, or remove the chart "+
				"for a manifest-only component (see #1615)", ref.Name, ref.Chart)
		case len(ref.ManifestFiles) == 0:
			return fmt.Sprintf("Helm component %q has no deployable primary (no source, no chart, "+
				"and no primary manifestFiles; preManifestFiles alone are auxiliary to a primary "+
				"release) — add a chart source or primary manifest files (see #1615)", ref.Name)
		}
	case strings.EqualFold(string(ref.Type), string(ComponentTypeKustomize)):
		if !hasPath {
			return fmt.Sprintf("component %q is Kustomize but has no path; a path is required to build from", ref.Name)
		}
		if hasTag && ref.Source == "" {
			return fmt.Sprintf("component %q is Kustomize with tag %q but no source; a tag is only "+
				"meaningful with a git source", ref.Name, ref.Tag)
		}
		if p := KustomizeFieldProblem(ref.Source, ref.Path, ref.Tag); p != "" {
			return fmt.Sprintf("Kustomize component %q has %s", ref.Name, p)
		}
		// A Kustomize ref wraps a single primary source; the deployers reject a
		// ref that also carries post-manifests (ManifestFiles). PreManifestFiles
		// are pre-injected separately and remain supported.
		if len(ref.ManifestFiles) > 0 {
			return fmt.Sprintf("component %q is Kustomize but also declares manifestFiles; a component may "+
				"declare either Kustomize (tag/path) or raw manifest files, not both", ref.Name)
		}
	default:
		// After ApplyRegistryDefaults every registry-backed ref has a supported
		// Type; an empty or unknown Type here means an externally-supplied ref
		// the registry did not populate. The field-classifying deployers key off
		// tag/path (ignoring this field) while Flux switches on it, so an
		// unsupported Type would deploy ambiguously or be rejected — fail closed
		// rather than silently accept it.
		return fmt.Sprintf("component %q has unsupported type %q; expected %q or %q",
			ref.Name, ref.Type, ComponentTypeHelm, ComponentTypeKustomize)
	}
	return ""
}

// KustomizeFieldProblem reports why the source, path and tag of a Kustomize
// component do not name a kustomization to build, or "" when they do. The
// deployers join the three into one build target (source//path?ref=tag) that
// kustomize takes apart again, so each must stay inside its own part of that
// target:
//
//   - source is a git repository URL in a form kustomize clones (see
//     splitKustomizeSource). Its value is left out of the problem text,
//     because a repository URL can carry credentials;
//   - path carries no control character. With a source it is a path that
//     stays inside the repository (a leading "/" is ignored, as kustomize
//     ignores it) and carries no "?", and no "_git/" unless the source has
//     one, because kustomize ends the repository at the first "_git/".
//     Without a source it is a local directory;
//   - tag is a git ref name or commit ID (see git-check-ref-format) that does
//     not begin with "-" or "+", which git fetch reads as an option and as a
//     forced update.
//
// Empty values are not judged here; which of the three a component must set
// is a ComponentRef coherence rule.
func KustomizeFieldProblem(source, path, tag string) string {
	repoPath, problem := splitKustomizeSource(source)
	if problem != "" {
		return problem
	}
	if strings.ContainsFunc(path, unicode.IsControl) {
		return fmt.Sprintf("path %q, which contains a control character", path)
	}
	if source != "" && path != "" {
		if strings.Contains(path, "?") {
			return fmt.Sprintf("path %q, which contains \"?\"; set the git ref in tag", path)
		}
		if rel := strings.TrimLeft(path, "/"); rel != "" && !filepath.IsLocal(filepath.FromSlash(rel)) {
			return fmt.Sprintf("path %q, which does not stay inside the repository", path)
		}
		if strings.Contains(path, kustomizeGitRootMarker) && !strings.Contains(repoPath, kustomizeGitRootMarker) {
			return fmt.Sprintf("path %q, which contains %q; kustomize ends the repository there",
				path, kustomizeGitRootMarker)
		}
	}
	if !isKustomizeTag(tag) {
		return fmt.Sprintf("tag %q, which is not a git ref name or commit ID", tag)
	}
	return ""
}

// credentialProblem reports why ref's source or chart carries a credential, or
// "" if neither does. The problem never quotes the value. A tag or path makes
// ref Kustomize whatever its type, as it does in localformat.
func credentialProblem(ref *ComponentRef) string {
	kustomize := strings.EqualFold(string(ref.Type), string(ComponentTypeKustomize)) || ref.Tag != "" || ref.Path != ""
	switch {
	case kustomize && URLCarriesCredential(ref.Source):
		return fmt.Sprintf("Kustomize component %q has a source with a \"?\", or an \"@\" that is not a plain ssh login "+
			"such as git@host:org/repo, so the source is refused and not shown, since it can carry a credential. "+
			"Remove the user name, password and query from the URL, set the git ref in tag, and clone over ssh "+
			"with a key or give git the credential through a credential helper", ref.Name)
	case URLCarriesCredential(ref.Source) || URLCarriesCredential(ref.Chart):
		return fmt.Sprintf("component %q has a chart repository URL (source) or a chart with a \"?\", or an \"@\" that "+
			"can carry a credential, so it is refused and not shown. Remove the user name, password and query from it. "+
			"To vendor the chart from a private https repository, set %s, %s and %s where the bundle is made. "+
			"Otherwise give the credential to the deployer, or serve the chart from an OCI registry that helm is "+
			"logged in to", ref.Name, defaults.EnvHelmRepositoryUsername, defaults.EnvHelmRepositoryPassword,
			defaults.EnvHelmRepositoryHost)
	default:
		return ""
	}
}

// URLCarriesCredential reports whether raw, a git or chart repository URL, can
// carry a credential. A "?" counts, since a query can hold a token. Any "@" counts
// except a single one that ends a plain ssh login name, as in
// ssh://git@host/org/repo or git@host:org/repo, since ssh never sends that
// name as a secret. The name may not be empty or hold ":" or "/". A leading
// "git::" is ignored.
func URLCarriesCredential(raw string) bool {
	if strings.Contains(raw, "?") {
		return true
	}
	login, rest, found := strings.Cut(raw, "@")
	if !found {
		return false
	}
	login, _ = cutPrefixFold(login, "git::")
	login, _ = cutPrefixFold(login, "ssh://")
	return login == "" || strings.ContainsAny(login, ":/") || strings.Contains(rest, "@")
}

// kustomizeGitRootMarker is the path element kustomize reads as the parent of
// the repository root (the Azure DevOps URL layout), ahead of the "//" the
// deployers put between source and path.
const kustomizeGitRootMarker = "_git/"

// splitKustomizeSource returns the part of a Kustomize source that follows its
// host, or the reason kustomize would not clone the source as a git
// repository. It follows the URL forms kustomize accepts
// (sigs.k8s.io/kustomize/api/internal/git, NewRepoSpecFromURL): a build target
// in any other form is read as a local directory. An empty source is not a
// problem.
func splitKustomizeSource(source string) (repoPath, problem string) {
	if source == "" {
		return "", ""
	}
	if strings.HasPrefix(source, "-") || strings.Contains(source, "?") ||
		strings.ContainsFunc(source, isSpaceOrControl) {

		return "", "a source that is not a git repository URL: it must not begin with \"-\" " +
			"or contain whitespace, a control character or \"?\""
	}

	const notClonable = "a source that kustomize does not read as a git repository: use an https, " +
		"http, ssh or file URL, user@host:path, or github.com/org/repo, and name the repository after the host"
	rest, _ := cutPrefixFold(source, "git::")
	scheme := ""
	for _, prefix := range []string{"ssh://", "https://", "http://", "file://"} {
		if after, found := cutPrefixFold(rest, prefix); found {
			scheme, rest = prefix, after
			break
		}
	}
	if strings.Contains(rest, "//") {
		return "", "a source with \"//\" after its scheme, where kustomize would end the repository"
	}
	// A file URL has no host: all of it is the repository.
	repoPath = rest
	if scheme != "file://" {
		host, after, found := cutKustomizeHost(rest, scheme == "")
		if !found {
			return "", notClonable
		}
		// What kustomize takes for the host can be a user and password with
		// nothing after them, or only a port.
		if name := host[strings.LastIndex(host, "@")+1:]; name == "" || name[0] == ':' {
			return "", "a source with no host name"
		}
		repoPath = after
	}
	if strings.Trim(repoPath, "/") == "" {
		return "", notClonable
	}
	if _, after, found := strings.Cut(repoPath, kustomizeGitRootMarker); found {
		if repo := strings.TrimSuffix(after, "/"); repo == "" || strings.Contains(repo, "/") {
			return "", fmt.Sprintf("a source with more than the repository name after %q, "+
				"where kustomize ends the repository", kustomizeGitRootMarker)
		}
	}
	return repoPath, ""
}

// cutKustomizeHost returns the host of a Kustomize source whose scheme, if
// any, is already removed, and what follows it. It reports false when
// kustomize finds no host there.
func cutKustomizeHost(rest string, noScheme bool) (host, after string, found bool) {
	hostAndPath := rest
	if user := kustomizeSCPUser.FindString(rest); user != "" {
		hostAndPath = rest[len(user):]
	}
	// Without a scheme kustomize accepts user@host:path, and github.com with
	// or without a user, and ends the host at a ":" that comes before any "/".
	sep := strings.Index(hostAndPath, "/")
	if noScheme {
		lower := strings.ToLower(hostAndPath)
		if hostAndPath == rest && !strings.HasPrefix(lower, "github.com/") && !strings.HasPrefix(lower, "github.com:") {
			return "", "", false
		}
		if colon := strings.Index(hostAndPath, ":"); sep < 0 || (colon > 0 && colon < sep) {
			sep = colon
		}
	}
	if sep <= 0 {
		return "", "", false
	}
	return hostAndPath[:sep], hostAndPath[sep+1:], true
}

// kustomizeSCPUser matches the user name kustomize requires before the host
// of a user@host:path source.
var kustomizeSCPUser = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9-]*@`)

// cutPrefixFold is strings.CutPrefix for an ASCII lowercase prefix, ignoring
// the case of s.
func cutPrefixFold(s, prefix string) (string, bool) {
	if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
		return s[len(prefix):], true
	}
	return s, false
}

// isKustomizeTag reports whether tag is empty or a name git accepts as a ref
// (git-check-ref-format --allow-onelevel) and git fetch reads as that ref
// alone.
func isKustomizeTag(tag string) bool {
	if tag == "" {
		return true
	}
	if tag == "@" || strings.HasPrefix(tag, "-") || strings.HasPrefix(tag, "+") ||
		strings.HasSuffix(tag, ".") || strings.Contains(tag, "..") || strings.Contains(tag, "@{") ||
		strings.ContainsAny(tag, "~^:?*[\\") || strings.ContainsFunc(tag, isSpaceOrControl) {

		return false
	}
	for part := range strings.SplitSeq(tag, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

func isSpaceOrControl(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsControl(r)
}

// IsManifestOnlyHelm reports whether a Helm-typed ref ships only local
// primary manifest files with no external chart — e.g.
// nodewright-customizations, whose registry entry declares an empty
// helm.defaultRepository and no defaultVersion. Such refs are typed Helm (the
// ComponentConfig.GetType default) but have no chart version to pin: the
// deployers render their manifests into a local chart directory instead of
// pulling an upstream chart.
//
// PreManifestFiles do NOT qualify: pre-manifests are auxiliary resources
// injected ahead of a primary release (every real pre-manifest-carrying ref
// resolves with a chart from the registry), so a ref whose only content is
// pre-manifests has no deployable primary — it is a husk, not a manifest-only
// component. Both the coherence check and pkg/health's chart_pinned dimension
// key off this predicate.
func (ref *ComponentRef) IsManifestOnlyHelm() bool {
	// Raw comparisons match the deployers' manifest-only detection (flux) and
	// classifier (localformat); whitespace-only chart/source values are
	// rejected by the coherence check, so they never reach consumers. The
	// Type guard keeps the exported name honest: a Kustomize ref with
	// manifests and blank chart/source is not a manifest-only HELM ref.
	return strings.EqualFold(string(ref.Type), string(ComponentTypeHelm)) &&
		ref.Chart == "" && ref.Source == "" && len(ref.ManifestFiles) > 0
}

// HasExternalChart reports whether a Helm-typed ref references an external
// chart: a source repository, optionally with an explicit chart name. Non-Helm
// refs and refs whose only chart signal is a chart name (nothing to pull
// from — coherence rejects that shape) do not qualify.
func (ref *ComponentRef) HasExternalChart() bool {
	return strings.EqualFold(string(ref.Type), string(ComponentTypeHelm)) && ref.Source != ""
}

// EffectiveChart returns the chart name a Helm-typed ref deploys: the
// explicit Chart, falling back to the component name when unset (a
// source-only ref). Every ComponentRef consumer derives the chart through
// this method — the flux, argocd, helmfile, helm, and terraform deployers, pkg/mirror,
// and the facade/query/BOM projections. (localformat keeps an equivalent
// fallback on its own Component type, which is constructed from
// EffectiveChart-derived inputs but also serves direct callers.)
func (ref *ComponentRef) EffectiveChart() string {
	if ref.Chart != "" {
		return ref.Chart
	}
	return ref.Name
}

// IsEffectiveChartVersion reports whether version still pins an actual chart
// version once the deployers' normalization is applied: non-empty after
// trimming, and not a bare "v". Flux and Argo CD strip the leading "v" for
// non-OCI outputs (deployer.NormalizeVersion) and treat the empty remainder
// as unpinned; Helm/Helmfile and non-vendored OCI outputs preserve the value;
// vendored wrappers substitute a fabricated default
// (deployer.NormalizeVersionWithDefault). A bare "v" is rejected uniformly so
// one recipe cannot carry output-dependent chart identities. The coherence
// check and pkg/health's chart_pinned dimension share this rule.
func IsEffectiveChartVersion(version string) bool {
	v := strings.TrimSpace(version)
	return v != "" && strings.TrimPrefix(v, "v") != ""
}

// canonicalizeComponentTypes normalizes each ref's case-insensitively-matched
// Type to the canonical ComponentType constant ("helm" -> "Helm"), so registry
// defaulting (which switches on the exact constant) and the deployers (Flux
// rejects a lowercase "helm", ArgoCD-Helm mis-handles a lowercase "kustomize")
// all see a consistent value. Unknown types are left unchanged for the
// coherence check to reject. Call this at every boundary that produces a
// RecipeResult, before defaulting and before returning the result.
func canonicalizeComponentTypes(refs []ComponentRef) {
	for i := range refs {
		switch {
		case strings.EqualFold(string(refs[i].Type), string(ComponentTypeHelm)):
			refs[i].Type = ComponentTypeHelm
		case strings.EqualFold(string(refs[i].Type), string(ComponentTypeKustomize)):
			refs[i].Type = ComponentTypeKustomize
		}
	}
}

// backfillComponentTypes sets ref.Type from the registry component's type for
// each ENABLED ref that has no explicit type, using this result's bound
// DataProvider's registry. It mirrors what ApplyRegistryDefaults does on the
// resolve path, so a hand-authored or hydrated recipe that omits `type` is not
// rejected by ValidateCoherence. The deployers derive the type from the ref's
// fields, so such a recipe is valid. PrepareAndValidate calls it, since the
// load and adopt boundaries do not run ApplyRegistryDefaults. Disabled refs are
// ignored (they are excluded from the bundle, and ValidateCoherence checks them
// only for a source or chart that carries a credential, so a disabled type-less
// stub must not trigger a registry load), and the registry is not consulted at
// all when no enabled ref needs a type. Non-registry components are left
// untouched (their empty type still fails closed).
func (r *RecipeResult) backfillComponentTypes() error {
	if r == nil {
		return nil
	}
	// Only touch the registry if an ENABLED ref actually needs a type. This
	// avoids a spurious registry load (and its potential error) for the common
	// case where every ref already declares a type. It matters most for a
	// disabled legacy stub with an empty type. ValidateCoherence checks a
	// disabled ref only for a source or chart that carries a credential, so
	// back-filling one must not be able to fail the whole recipe on a registry
	// error when no enabled ref needs it.
	needsBackfill := false
	for i := range r.ComponentRefs {
		if r.ComponentRefs[i].Type == "" && r.ComponentRefs[i].IsEnabled() {
			needsBackfill = true
			break
		}
	}
	if !needsBackfill {
		return nil
	}
	// A type-less ref needs the registry to resolve its type; propagate a
	// load/parse/timeout failure as-is rather than swallowing it and letting
	// ValidateCoherence report a misleading, non-retryable "unsupported type".
	registry, err := GetComponentRegistryFor(r.provider)
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to load component registry to back-fill component types")
	}
	for i := range r.ComponentRefs {
		if r.ComponentRefs[i].Type != "" || !r.ComponentRefs[i].IsEnabled() {
			continue
		}
		if cfg := registry.Get(r.ComponentRefs[i].Name); cfg != nil {
			r.ComponentRefs[i].Type = cfg.GetType()
		}
	}
	return nil
}

// NormalizeKind canonicalizes the artifact kind of an externally-supplied
// RecipeResult so the artifact this build emits is always stamped with the
// canonical kind, whatever legacy shape the caller sent. It is applied at the
// ingest boundary that adopts a decoded RecipeResult (client adoptRecipe,
// reached by POST /v1/bundle, POST /v2/bundle, and Client.AdoptRecipe) —
// never on the resolve path, which stamps the header itself.
//
// Accept liberally, emit canonically:
//   - an absent or empty kind (legacy artifacts predating the discriminator)
//     and the legacy "Recipe" value this API contract published from v0.14.0
//     through v0.18.0 are rewritten to RecipeResultKind;
//   - RecipeResultKind passes through unchanged;
//   - any other value is rejected with ErrCodeInvalidRequest.
//
// Without the rewrite a legacy kind survived into the generated bundle's
// recipe.yaml (Kind has no omitempty), and LoadFromFileWithProvider rejects
// "Recipe" — so a bundle generated from such a body could not be fed back
// through "aicr bundle -r" or "aicr validate -r". Rejecting an unknown kind
// matches DecodeRecipeResult (the strict v2 decode path) and the kind values
// LoadFromFileWithProvider accepts for a hydrated artifact, so no boundary
// silently emits an artifact it would not read back. (The file loader also
// accepts RecipeMetadata, but as an overlay to hydrate rather than as a
// RecipeResult; that input shape has no analog on this boundary.) Only Kind is
// normalized: APIVersion is validated against the kind/schema-scoped read
// window and never rewritten. See ADR-022 and issue #1953.
func (r *RecipeResult) NormalizeKind() error {
	if r == nil {
		return nil
	}
	legacyKind := header.KindRecipe.String()
	switch r.Kind {
	case "", RecipeResultKind, legacyKind:
		r.Kind = RecipeResultKind
		return nil
	default:
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("recipe has kind %q, but %q is required; an absent kind and the legacy %q value are accepted and normalized",
				r.Kind, RecipeResultKind, legacyKind))
	}
}

// PrepareAndValidate normalizes a RecipeResult's component refs and rejects
// incoherent ones, in this order:
//
//  1. Validate the profile contract.
//  2. Normalize and validate the scale checks.
//  3. Reject refs named with the reserved deployer override key, enabled or
//     disabled.
//  4. Reject duplicate non-empty ref names.
//  5. Back-fill missing types on enabled refs from the registry.
//  6. Canonicalize the type casing.
//  7. Validate coherence, which checks disabled refs only for a source or chart
//     that carries a credential.
//  8. Reject an enabled ref's archiveDigest that contradicts its registry
//     entry's.
//
// Boundaries that take a RecipeResult without running ApplyRegistryDefaults,
// such as file load (LoadFromFileWithProvider) and external adoption (client
// adoptRecipe), call this single method so these gates cannot drift or be
// partially applied. For example, validating before canonicalizing would reject
// legitimate lowercase types, and skipping the back-fill would reject type-less
// registry refs. The resolve path (finalizeRecipeResult) instead back-fills via
// ApplyRegistryDefaults and canonicalizes before defaulting, so it calls
// ValidateCoherence directly.
func (r *RecipeResult) PrepareAndValidate() error {
	if r == nil {
		return nil
	}
	if err := r.ValidateProfileContract(); err != nil {
		return err
	}
	r.normalizeScale()
	if err := r.validateScaleStructure(); err != nil {
		return err
	}
	// Fail closed on the reserved deployer key before registry back-fill and
	// for ALL refs including disabled ones: registry loads are guarded
	// (see loadComponentRegistryFor), but a hand-authored recipe passed
	// to `aicr bundle -r` or POST /v1/bundle can carry a componentRef
	// named "deployer", which would make `--set deployer:*` ambiguous
	// between component Helm values and deployer-level Argo options. A
	// disabled ref must be rejected too — `--set deployer:enabled=...`
	// style toggles would still collide with the reserved prefix. See #1625.
	for i := range r.ComponentRefs {
		if r.ComponentRefs[i].Name == ReservedDeployerKey {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("recipe component %q uses the reserved deployer override key as its name; %q is reserved for --set deployer:<key> Argo deployer options", r.ComponentRefs[i].Name, ReservedDeployerKey))
		}
	}
	// Reject duplicate component-ref names (enabled or disabled) BEFORE
	// registry back-fill. See validateRefNames for the rationale.
	if err := validateRefNames(r.ComponentRefs); err != nil {
		return err
	}
	if err := r.backfillComponentTypes(); err != nil {
		return err
	}
	canonicalizeComponentTypes(r.ComponentRefs)
	if err := r.ValidateCoherence(); err != nil {
		return err
	}
	return r.validateArchiveDigests()
}

// validateArchiveDigests rejects an enabled ref whose archiveDigest
// contradicts the helm.defaultDigest its registry entry pins for the same
// chart archive (see PinnedArchiveDigest). The registry is read only when an
// enabled ref carries a digest.
func (r *RecipeResult) validateArchiveDigests() error {
	var registry *ComponentRegistry
	for i := range r.ComponentRefs {
		ref := r.ComponentRefs[i]
		if ref.ArchiveDigest == "" || !ref.IsEnabled() {
			continue
		}
		if registry == nil {
			loaded, err := GetComponentRegistryFor(r.provider)
			if err != nil {
				return errors.PropagateOrWrap(err, errors.ErrCodeInternal,
					"failed to load component registry to check archive digests")
			}
			registry = loaded
		}
		if _, err := PinnedArchiveDigest(ref, registry.Get(ref.Name)); err != nil {
			return err
		}
	}
	return nil
}

// validateRefNames rejects duplicate non-empty component-ref names (enabled
// or disabled). Component names key value materialization, override
// routing, validation, filtering, and deployment ordering throughout the
// bundler/validations/deployer paths, all of which assume a unique
// name -> ref mapping. AICR-generated recipes never produce duplicates, but
// a hand-authored or externally-adopted recipe can, and a disabled
// duplicate must not be allowed to silently mask an enabled ref of the same
// name (or vice versa) — so ALL refs participate in the check, not just
// enabled ones. Empty names are exempt: they are never used as a lookup
// key. Shared between PrepareAndValidate (the file-load, adopt, and
// bundle/validate -r / POST /v1/bundle boundary) and finalizeRecipeResult
// (the criteria-resolve boundary), so both fail closed on the same
// recipes. See #1874.
func validateRefNames(refs []ComponentRef) error {
	seen := make(map[string]int, len(refs))
	for i := range refs {
		name := refs[i].Name
		if name == "" {
			continue
		}
		if first, ok := seen[name]; ok {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("recipe has duplicate component ref name %q (refs %d and %d)", name, first, i))
		}
		seen[name] = i
	}
	return nil
}

// ValidateCoherence rejects enabled ComponentRefs whose deployment-shape fields
// are internally inconsistent (see coherenceProblem), aggregating every
// offender into one ErrCodeInvalidRequest so the author sees all problems at
// once. A disabled ref is checked only for a source or chart that carries a
// credential. It is excluded from the bundle, so its shape never reaches a
// deployer.
//
// It is invoked at every boundary that produces a RecipeResult — criteria
// resolution (finalizeRecipeResult), file load (LoadFromFileWithProvider), and
// external adoption (client adoptRecipe / POST /v1/bundle) — so an incoherent
// ref cannot slip in via a hand-authored or decoded hydrated recipe.
func (r *RecipeResult) ValidateCoherence() error {
	if r == nil {
		return nil
	}
	if !header.IsSupportedRecipeResultAPIVersion(r.APIVersion) {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("RecipeResult apiVersion %q is not supported%s; expected %q or %q",
				r.APIVersion, header.RetirementNoteWithAbsent(r.APIVersion),
				header.GroupVersionV1, header.GroupVersionV1Beta2))
	}
	if err := r.validateAccountingConfiguration(); err != nil {
		return err
	}
	if err := r.validateGKEConfiguration(); err != nil {
		return err
	}
	var problems []string
	for i := range r.ComponentRefs {
		ref := &r.ComponentRefs[i]
		// A disabled ref stays in recipe output, and a profile-gated one in the
		// bundle's recipe.yaml, so its source and chart are checked too.
		problem := credentialProblem(ref)
		if ref.IsEnabled() {
			problem = ref.coherenceProblem()
		}
		if problem != "" {
			problems = append(problems, problem)
		}
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return errors.New(errors.ErrCodeInvalidRequest,
		"recipe has incoherent component ref(s): "+strings.Join(problems, "; "))
}

// ExpectedResource represents a Kubernetes resource that should exist after deployment.
type ExpectedResource struct {
	// Kind is the resource kind (e.g., "Deployment", "DaemonSet").
	Kind string `json:"kind" yaml:"kind"`

	// Name is the resource name.
	Name string `json:"name" yaml:"name"`

	// Namespace is the resource namespace (optional for cluster-scoped resources).
	Namespace string `json:"namespace,omitempty" yaml:"namespace,omitempty"`
}

// RecipeMetadataSpec contains the specification for a recipe.
type RecipeMetadataSpec struct {
	// Base is the name of the parent recipe to inherit from.
	// If empty, the recipe inherits from "base" (the root base.yaml).
	// This enables multi-level inheritance chains like:
	//   base → eks → eks-training → h100-eks-training
	Base string `json:"base,omitempty" yaml:"base,omitempty"`

	// Criteria defines when this recipe/overlay applies.
	// Only present in overlay files, not in base.
	Criteria *Criteria `json:"criteria,omitempty" yaml:"criteria,omitempty"`

	// Mixins is a list of mixin names to compose into this overlay.
	// Mixins are loaded from recipes/mixins/ and carry only constraints,
	// componentRefs, and requiredComponents (see [RecipeMixin]). This field
	// is loader metadata and is stripped from the materialized recipe result.
	Mixins []string `json:"mixins,omitempty" yaml:"mixins,omitempty"`

	// Constraints are deployment assumptions/requirements.
	Constraints []Constraint `json:"constraints,omitempty" yaml:"constraints,omitempty"`

	// ComponentRefs is the list of components to deploy.
	ComponentRefs []ComponentRef `json:"componentRefs,omitempty" yaml:"componentRefs,omitempty"`

	// Validation defines multi-phase validation configuration.
	// Presence of a phase implies it is enabled.
	Validation *ValidationConfig `json:"validation,omitempty" yaml:"validation,omitempty"`

	// Profile declares one overlay-scoped configuration choice. It is resolved
	// after overlay and mixin composition and is never copied into a hydrated
	// RecipeResult; only metadata.selectedProfile and the selected effects are.
	Profile *ProfileDeclaration `json:"profile,omitempty" yaml:"profile,omitempty"`
}

// RecipeMixinKind is the kind value for mixin files.
const RecipeMixinKind = "RecipeMixin"

// RecipeMixin represents a composable fragment that carries only constraints,
// componentRefs and the components it requires. Mixins live in
// recipes/mixins/ and are referenced by overlay spec.mixins fields.
type RecipeMixin struct {
	Kind       string `json:"kind" yaml:"kind"`
	APIVersion string `json:"apiVersion" yaml:"apiVersion"`
	Metadata   struct {
		Name string `json:"name" yaml:"name"`
	} `json:"metadata" yaml:"metadata"`
	Spec struct {
		Constraints   []Constraint   `json:"constraints,omitempty" yaml:"constraints,omitempty"`
		ComponentRefs []ComponentRef `json:"componentRefs,omitempty" yaml:"componentRefs,omitempty"`
		// RequiredComponents names components the recipe must already
		// include, from its inheritance chain or an earlier mixin, for the
		// mixin to apply.
		RequiredComponents []string `json:"requiredComponents,omitempty" yaml:"requiredComponents,omitempty"`
	} `json:"spec" yaml:"spec"`
}

// RecipeMetadataHeader contains the Kubernetes-style header fields.
type RecipeMetadataHeader struct {
	// Kind is always "RecipeMetadata".
	Kind string `json:"kind" yaml:"kind"`

	// APIVersion is the API version (e.g., "aicr.run/v1beta1").
	APIVersion string `json:"apiVersion" yaml:"apiVersion"`

	// Metadata contains the name and other metadata.
	Metadata struct {
		Name string `json:"name" yaml:"name"`
	} `json:"metadata" yaml:"metadata"`
}

// RecipeMetadata represents a recipe definition (base or overlay).
type RecipeMetadata struct {
	RecipeMetadataHeader `json:",inline" yaml:",inline"`

	// Spec contains the recipe specification.
	Spec RecipeMetadataSpec `json:"spec" yaml:"spec"`

	// renamedFrom is the metadata.name the file declared, when loading read
	// it as the current name of an overlay renamed with its accelerator.
	renamedFrom string
}

// ConstraintWarning represents a warning about an overlay that matched criteria
// but was excluded due to failing constraint validation against the snapshot.
type ConstraintWarning struct {
	// Overlay is the name of the overlay that was excluded.
	Overlay string `json:"overlay" yaml:"overlay"`

	// Constraint is the name of the constraint that failed.
	Constraint string `json:"constraint" yaml:"constraint"`

	// Expected is the expected constraint value.
	Expected string `json:"expected" yaml:"expected"`

	// Actual is the actual value from the snapshot (if found).
	Actual string `json:"actual,omitempty" yaml:"actual,omitempty"`

	// Reason explains why the constraint evaluation resulted in exclusion.
	Reason string `json:"reason" yaml:"reason"`
}

// ExcludedOverlayReason indicates why a matching overlay was dropped.
type ExcludedOverlayReason string

const (
	// ExcludedOverlayReasonConstraintFailed is used when an overlay's own or
	// inherited constraints fail pre-merge evaluation.
	ExcludedOverlayReasonConstraintFailed ExcludedOverlayReason = "constraint-failed"
	// ExcludedOverlayReasonMixinConstraintFailed is used when a candidate chain
	// is excluded during post-compose mixin constraint evaluation.
	ExcludedOverlayReasonMixinConstraintFailed ExcludedOverlayReason = "mixin-constraint-failed"
)

const excludedOverlayYAMLStringTag = "!!str"

// ExcludedOverlay records a matching overlay that was excluded from the final
// recipe result, along with a machine-readable reason.
type ExcludedOverlay struct {
	// Name is the excluded overlay name.
	Name string `json:"name" yaml:"name"`

	// Reason identifies why the overlay was excluded.
	Reason ExcludedOverlayReason `json:"reason,omitempty" yaml:"reason,omitempty"`
}

// UnmarshalYAML accepts both the legacy scalar string form:
//   - excludedOverlays: ["overlay-name"]
//
// and the current object form:
//   - excludedOverlays: [{name: overlay-name, reason: constraint-failed}]
func (e *ExcludedOverlay) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		if node.ShortTag() != excludedOverlayYAMLStringTag {
			return errors.New(errors.ErrCodeInvalidRequest,
				"excluded overlay scalar must be a string")
		}
		e.Name = node.Value
		e.Reason = ""
		return nil
	}

	type rawExcludedOverlay ExcludedOverlay
	var raw rawExcludedOverlay
	if err := node.Decode(&raw); err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "failed to decode excluded overlay", err)
	}
	if raw.Name == "" {
		return errors.New(errors.ErrCodeInvalidRequest,
			"excluded overlay object requires a non-empty name")
	}
	*e = ExcludedOverlay(raw)
	return nil
}

// UnmarshalJSON accepts both the legacy string form and the current object form.
func (e *ExcludedOverlay) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return errors.New(errors.ErrCodeInvalidRequest,
			"excluded overlay must be a string or object")
	}

	var name string
	if err := json.Unmarshal(data, &name); err == nil {
		e.Name = name
		e.Reason = ""
		return nil
	}

	type rawExcludedOverlay ExcludedOverlay
	var raw rawExcludedOverlay
	if err := json.Unmarshal(data, &raw); err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "failed to decode excluded overlay JSON", err)
	}
	if raw.Name == "" {
		return errors.New(errors.ErrCodeInvalidRequest,
			"excluded overlay object requires a non-empty name")
	}
	*e = ExcludedOverlay(raw)
	return nil
}

// RecipeResultMetadata is the metadata block of a RecipeResult. Named
// (rather than an anonymous struct field) so tests and external
// constructors can build it without re-declaring the full field list —
// which silently breaks on every field addition.
type RecipeResultMetadata struct {
	// Artifacts records the release inputs required to execute this recipe.
	Artifacts *artifact.Provenance `json:"artifacts,omitempty" yaml:"artifacts,omitempty"`
	// Catalog identifies the catalog the recipe was resolved from.
	Catalog *CatalogIdentity `json:"catalog,omitempty" yaml:"catalog,omitempty"`
	// Version is the recipe version (CLI version that generated this recipe).
	Version string `json:"version,omitempty" yaml:"version,omitempty"`

	// AppliedOverlays lists the overlay names in order of application.
	AppliedOverlays []string `json:"appliedOverlays,omitempty" yaml:"appliedOverlays,omitempty"`

	// ExcludedOverlays lists overlays that matched criteria but were excluded
	// from the final recipe, along with the machine-readable exclusion reason.
	// Only populated when a snapshot is provided during recipe generation.
	ExcludedOverlays []ExcludedOverlay `json:"excludedOverlays,omitempty" yaml:"excludedOverlays,omitempty"`

	// ConstraintWarnings contains details about why specific overlays were excluded.
	// Helps users understand why certain environment-specific configurations
	// were not applied and what would need to change to include them.
	ConstraintWarnings []ConstraintWarning `json:"constraintWarnings,omitempty" yaml:"constraintWarnings,omitempty"`

	// GPUDriverState records the snapshot-observed NVIDIA kernel driver
	// state on the sampled GPU node (GPUDriverStatePreinstalled or
	// GPUDriverStateAbsent). Only populated when the recipe was resolved
	// from a snapshot whose GPU hardware measurement carries a usable
	// driver-loaded reading; empty means unknown. Consumed by the
	// bundle-time CheckDriverOwnershipCoherence validation to enforce
	// driver-ownership coherence once --set overrides are known.
	GPUDriverState string `json:"gpuDriverState,omitempty" yaml:"gpuDriverState,omitempty"`

	// SelectedProfile records the generation-time configuration choice and
	// its declaration-wide lock surface.
	SelectedProfile *SelectedProfile `json:"selectedProfile,omitempty" yaml:"selectedProfile,omitempty"`

	// MariaDBOperatorState records official MariaDB Operator API/CR conflict
	// evidence from the snapshot used to resolve AICR-provided Slurm
	// accounting. Consumed by the bundle-time
	// CheckMariaDBOperatorOwnershipCoherence validation.
	MariaDBOperatorState string `json:"mariaDBOperatorState,omitempty" yaml:"mariaDBOperatorState,omitempty"`

	// DefaultStorageClassState records the snapshot's default StorageClass
	// evidence for a recipe containing nvsentinel-mongodb, whose volumes
	// name no class. Consumed by the bundle-time
	// CheckNVSentinelDatastorePrerequisites validation.
	DefaultStorageClassState string `json:"defaultStorageClassState,omitempty" yaml:"defaultStorageClassState,omitempty"`

	// PerconaOperatorState records Percona Operator for MongoDB API, CR, and
	// operator-pod conflict evidence for a recipe containing
	// nvsentinel-mongodb. Consumed by the bundle-time
	// CheckNVSentinelDatastorePrerequisites validation.
	PerconaOperatorState string `json:"perconaOperatorState,omitempty" yaml:"perconaOperatorState,omitempty"`

	// RDMANamespaceMode records the RDMA subsystem's network namespace mode
	// observed in the snapshot. Consumed by the bundle-time
	// CheckRDMANamespaceModeCoherent validation.
	RDMANamespaceMode string `json:"rdmaNamespaceMode,omitempty" yaml:"rdmaNamespaceMode,omitempty"`
}

// RecipeResult represents the final merged recipe output.
type RecipeResult struct {
	// Kind is always "RecipeResult".
	Kind string `json:"kind" yaml:"kind"`

	// APIVersion is the API version.
	APIVersion string `json:"apiVersion" yaml:"apiVersion"`

	// Metadata contains result metadata.
	Metadata RecipeResultMetadata `json:"metadata" yaml:"metadata"`

	// Criteria is the input criteria used to generate this result.
	Criteria *Criteria `json:"criteria" yaml:"criteria"`

	// Configuration records typed desired-state choices that affect rendering
	// and validation without participating in catalog matching.
	Configuration *RecipeConfiguration `json:"configuration,omitempty" yaml:"configuration,omitempty"`

	// Constraints is the merged list of constraints.
	Constraints []Constraint `json:"constraints,omitempty" yaml:"constraints,omitempty"`

	// ComponentRefs is the merged list of components.
	ComponentRefs []ComponentRef `json:"componentRefs" yaml:"componentRefs"`

	// DeploymentOrder is the topologically sorted component names for deployment.
	// Components should be deployed in this order to satisfy dependencies.
	DeploymentOrder []string `json:"deploymentOrder" yaml:"deploymentOrder"`

	// Validation defines multi-phase validation configuration.
	// Inherited from recipe metadata during merging.
	Validation *ValidationConfig `json:"validation,omitempty" yaml:"validation,omitempty"`

	// provider is the DataProvider that produced this result. Threaded
	// through finalizeRecipeResult from the originating MetadataStore so
	// downstream consumers (e.g., GetValuesForComponent in Task 6) can
	// route file lookups through the same provider — preserving per-tenant
	// isolation. Stamped by finalizeRecipeResult for every resolver-built
	// result (defaultEmbeddedProvider for default/unbound builds); nil only
	// for results constructed outside the builder path (e.g. decoded from
	// an external source before BindDataProvider binds one).
	provider DataProvider

	// owner identifies the *Builder that produced this RecipeResult.
	// Stamped by Builder.buildWithStore (covers BuildFromCriteria and
	// BuildFromCriteriaWithEvaluator) using the Builder's pointer
	// identity — zero-cost, naturally unique, and unforgeable from
	// outside the package because the field is unexported.
	//
	// Consumers that hold a *Builder reference can call AssertOwnedBy
	// to refuse a RecipeResult produced by a different Builder before
	// reading values via GetValuesForComponent. This pushes the
	// cross-provider safety guard down from the aicr facade (where it
	// only protected facade callers) to the layer where the bug
	// actually lives — protecting direct pkg/recipe.Builder importers
	// the same way.
	//
	// Nil when the result was constructed outside Builder (e.g.,
	// LoadFromFile decoding a pre-hydrated RecipeResult file).
	// AssertOwnedBy treats nil owner as "no provenance" and rejects;
	// callers that legitimately load results externally should rebind
	// via BindDataProvider and consume read-only without going through
	// ownership-checked entry points.
	owner *Builder

	// resolvedValues pins per-component effective Helm values for the
	// duration of one operation, keyed by component name. Set only by
	// WithResolvedValues (which returns a shallow copy — a builder-produced
	// result is never pinned in place); nil on every other result, in which
	// case GetValuesForComponent* resolves through the DataProvider as
	// before. See WithResolvedValues for why read-once matters.
	resolvedValues map[string]map[string]any

	// declaredComponents carries the recipe's PRE-filter component union
	// for the duration of one operation. Set only by
	// WithDeclaredComponents (shallow copy, like resolvedValues); nil on
	// every other result, in which case DeclaredComponentRefs falls back
	// to ComponentRefs. The bundler filters ComponentRefs (recipe
	// enabled=false, --set enabled=false, the bundlers filter) before
	// running component validations, so a cross-component gate that
	// needs another component's declaration as EVIDENCE — not as output
	// — would otherwise lose it: a bundlers=nvsentinel subset bundle
	// dropped the gpu-operator ref whose driver.enabled=false is exactly
	// what the NVSentinel gates key on. See DeclaredComponentRefs.
	declaredComponents []ComponentRef
}

// DataProvider returns the DataProvider that produced this result. A
// default/unbound build returns defaultEmbeddedProvider; nil is returned
// only for a nil receiver or a result constructed outside the normal
// builder path (e.g. decoded from an external source before
// BindDataProvider). Nil-safe on the receiver so call sites can chain
// freely off a possibly-nil result.
func (r *RecipeResult) DataProvider() DataProvider {
	if r == nil {
		return nil
	}
	return r.provider
}

// Owner returns the *Builder that produced this RecipeResult, or nil when
// the result was constructed outside the Builder path (e.g., a recipe file
// loaded via LoadFromFile that was never re-built locally). Nil-safe on
// the receiver. Returned identity is for comparison only; callers should
// not mutate the Builder.
func (r *RecipeResult) Owner() *Builder {
	if r == nil {
		return nil
	}
	return r.owner
}

// AssertOwnedBy returns nil when this RecipeResult was produced by b, and
// ErrCodeInvalidRequest otherwise. The check uses pointer identity on the
// unexported owner field stamped by Builder.buildWithStore at build time.
//
// Use this from consumer entry points that hold a *Builder reference and
// want to refuse a RecipeResult produced elsewhere before reading values
// (e.g., calling GetValuesForComponent). Two Builders with different
// DataProviders would otherwise mix component refs from one provider with
// file reads from the other — the same bug class the facade-level
// assertOwns in pkg/client/v1 protects against, but enforced at the layer
// where the data lives so external pkg/recipe.Builder importers are
// covered too.
//
// A nil receiver returns nil (vacuously owned by anything) so the helper
// composes with chained nil-checks. A nil b argument returns
// ErrCodeInvalidRequest — callers must pass the Builder they want to
// assert against.
//
// A nil owner on a non-nil result is rejected: the result has no provenance
// and cannot prove it belongs to b. Callers that load results externally
// (e.g., recipe YAML from disk) and want to consume them must rebuild via
// Builder or skip the owner-checked entry points; BindDataProvider + the
// non-checked accessors remain available for that path.
func (r *RecipeResult) AssertOwnedBy(b *Builder) error {
	if r == nil {
		return nil
	}
	if b == nil {
		return errors.New(errors.ErrCodeInvalidRequest,
			"AssertOwnedBy requires a non-nil *Builder")
	}
	if r.owner == nil {
		return errors.NewWithContext(errors.ErrCodeInvalidRequest,
			"RecipeResult has no owner (constructed outside Builder); cross-builder operations are not permitted",
			map[string]any{
				"expectedOwner": fmt.Sprintf("%p", b),
				"actualOwner":   "<nil>",
			})
	}
	if r.owner != b {
		return errors.NewWithContext(errors.ErrCodeInvalidRequest,
			"RecipeResult was produced by a different Builder; cross-builder operations are not permitted",
			map[string]any{
				"expectedOwner": fmt.Sprintf("%p", b),
				"actualOwner":   fmt.Sprintf("%p", r.owner),
			})
	}
	return nil
}

// BindDataProvider sets the DataProvider on a RecipeResult so downstream
// value/manifest/data-file reads route through dp rather than the embedded
// default. It is the exported binder the aicr.Client facade uses to adopt a
// RecipeResult decoded from an external source (e.g. a /v1/bundle POST body)
// onto the Client's own provider — the in-process equivalent of the
// rec.provider = dp binding loader.go performs for an already-hydrated file.
// Nil-safe on the receiver. The assignment is unconditional: passing a nil
// dp clears any existing binding — including the defaultEmbeddedProvider
// stamped on every builder-built result — after which DataProvider()
// returns nil and reads fall back to the embedded catalog. Pass a real
// provider; nil is only sensible for restoring a decoded result's pre-bind
// state.
func (r *RecipeResult) BindDataProvider(dp DataProvider) {
	if r == nil {
		return
	}
	r.provider = dp
}

// DeepCopy returns an independent copy of r with all exported fields
// deep-copied: the nested Metadata slices, Criteria, Constraints,
// ComponentRefs (including their map/slice fields), DeploymentOrder, and
// Validation config. The unexported provider is intentionally NOT copied —
// it is left nil so the caller can rebind it (e.g. the aicr.Client facade
// adopts a recipe by deep-copying first, then BindDataProvider on the copy,
// so binding never mutates caller-owned state). Nil-safe on the receiver.
//
// Used by the facade's AdoptRecipe path: a caller may reuse one *RecipeResult
// across multiple Clients, and binding a Client's provider must not leak into
// the caller's pointer or contaminate a sibling Client's binding.
func (r *RecipeResult) DeepCopy() *RecipeResult {
	if r == nil {
		return nil
	}
	out := &RecipeResult{
		Kind:       r.Kind,
		APIVersion: r.APIVersion,
		// provider intentionally left nil: BindDataProvider sets it on the copy.
		// owner intentionally left nil: the copy has no producer Builder, so
		// AssertOwnedBy rejects it. The facade's AdoptRecipe path rebinds
		// the provider but does not rebind owner — adopted recipes can be
		// read but not consumed via ownership-checked entry points.
		// resolvedValues intentionally left nil: a pinned snapshot scopes one
		// operation's read-once view, so an independent copy resolves fresh.
	}

	// Metadata's provenance, profile-owned paths and slices are copied
	// independently of the caller's record.
	out.Metadata.Version = r.Metadata.Version
	out.Metadata.Artifacts = r.Metadata.Artifacts.Clone()
	out.Metadata.Catalog = r.Metadata.Catalog.Clone()
	out.Metadata.GPUDriverState = r.Metadata.GPUDriverState
	out.Metadata.MariaDBOperatorState = r.Metadata.MariaDBOperatorState
	out.Metadata.DefaultStorageClassState = r.Metadata.DefaultStorageClassState
	out.Metadata.PerconaOperatorState = r.Metadata.PerconaOperatorState
	out.Metadata.RDMANamespaceMode = r.Metadata.RDMANamespaceMode
	if r.Metadata.SelectedProfile != nil {
		selected := *r.Metadata.SelectedProfile
		selected.OwnedPaths = cloneOwnedPaths(r.Metadata.SelectedProfile.OwnedPaths)
		out.Metadata.SelectedProfile = &selected
	}
	if r.Metadata.AppliedOverlays != nil {
		out.Metadata.AppliedOverlays = make([]string, len(r.Metadata.AppliedOverlays))
		copy(out.Metadata.AppliedOverlays, r.Metadata.AppliedOverlays)
	}
	if r.Metadata.ExcludedOverlays != nil {
		out.Metadata.ExcludedOverlays = make([]ExcludedOverlay, len(r.Metadata.ExcludedOverlays))
		copy(out.Metadata.ExcludedOverlays, r.Metadata.ExcludedOverlays)
	}
	if r.Metadata.ConstraintWarnings != nil {
		out.Metadata.ConstraintWarnings = make([]ConstraintWarning, len(r.Metadata.ConstraintWarnings))
		copy(out.Metadata.ConstraintWarnings, r.Metadata.ConstraintWarnings)
	}

	// Criteria is all-scalar, so a value copy behind a fresh pointer is a
	// full deep copy.
	if r.Criteria != nil {
		c := *r.Criteria
		out.Criteria = &c
	}

	if r.Configuration != nil {
		out.Configuration = &RecipeConfiguration{}
		if r.Configuration.Slurm != nil {
			out.Configuration.Slurm = &SlurmConfiguration{}
			if r.Configuration.Slurm.Accounting != nil {
				accounting := *r.Configuration.Slurm.Accounting
				out.Configuration.Slurm.Accounting = &accounting
			}
		}
		// Every pointer under RecipeConfiguration needs a clause here.
		// Omitting one does not alias it, it drops it: the copy keeps the
		// component overrides a selection applied while losing the record
		// explaining them, and Client.AdoptRecipe always deep-copies.
		if r.Configuration.GKE != nil {
			out.Configuration.GKE = &GKEConfiguration{
				TCPXOInterfaces: slices.Clone(r.Configuration.GKE.TCPXOInterfaces),
			}
		}
		if r.Configuration.RuntimeInventory != nil {
			runtimeInventory := *r.Configuration.RuntimeInventory
			out.Configuration.RuntimeInventory = &runtimeInventory
		}
	}

	if r.Constraints != nil {
		out.Constraints = make([]Constraint, len(r.Constraints))
		copy(out.Constraints, r.Constraints)
	}

	if r.ComponentRefs != nil {
		out.ComponentRefs = make([]ComponentRef, len(r.ComponentRefs))
		for i := range r.ComponentRefs {
			out.ComponentRefs[i] = cloneComponentRef(r.ComponentRefs[i])
		}
	}

	if r.DeploymentOrder != nil {
		out.DeploymentOrder = make([]string, len(r.DeploymentOrder))
		copy(out.DeploymentOrder, r.DeploymentOrder)
	}

	out.Validation = cloneValidationConfig(r.Validation)

	return out
}

// cloneComponentRef returns a deep copy of a ComponentRef, allocating
// independent backing storage for every map/slice field so a mutation
// through the copy can't reach the source.
func cloneComponentRef(ref ComponentRef) ComponentRef {
	out := ref // copies scalars and the (to-be-replaced) reference fields
	if ref.Overrides != nil {
		// serializer.DeepCopyAnyMap recurses into nested map[string]any/[]any
		// so a mutation through the copy can't reach the source's nested
		// values (a shallow key-copy would share those nested containers).
		out.Overrides = serializer.DeepCopyAnyMap(ref.Overrides)
	}
	if ref.Patches != nil {
		out.Patches = make([]string, len(ref.Patches))
		copy(out.Patches, ref.Patches)
	}
	if ref.DependencyRefs != nil {
		out.DependencyRefs = make([]string, len(ref.DependencyRefs))
		copy(out.DependencyRefs, ref.DependencyRefs)
	}
	if ref.ManifestFiles != nil {
		out.ManifestFiles = make([]string, len(ref.ManifestFiles))
		copy(out.ManifestFiles, ref.ManifestFiles)
	}
	if ref.PreManifestFiles != nil {
		out.PreManifestFiles = make([]string, len(ref.PreManifestFiles))
		copy(out.PreManifestFiles, ref.PreManifestFiles)
	}
	if ref.ExpectedResources != nil {
		out.ExpectedResources = make([]ExpectedResource, len(ref.ExpectedResources))
		copy(out.ExpectedResources, ref.ExpectedResources)
	}
	out.InferenceGateway = ref.InferenceGateway.clone()
	return out
}

// Merge merges another RecipeMetadataSpec into this one.
// The other spec takes precedence for conflicts.
func (s *RecipeMetadataSpec) Merge(other *RecipeMetadataSpec) {
	if other == nil {
		return
	}

	// Merge constraints - other takes precedence for same name
	constraintMap := make(map[string]Constraint)
	for _, c := range s.Constraints {
		constraintMap[c.Name] = c
	}
	for _, c := range other.Constraints {
		constraintMap[c.Name] = c
	}
	s.Constraints = make([]Constraint, 0, len(constraintMap))
	for _, c := range constraintMap {
		s.Constraints = append(s.Constraints, c)
	}
	// Sort constraints by name for deterministic output
	sort.Slice(s.Constraints, func(i, j int) bool {
		return s.Constraints[i].Name < s.Constraints[j].Name
	})

	// Merge componentRefs - overlay fields take precedence, but inherit missing from base.
	// Cloned on entry: s.ComponentRefs can itself alias a cached source (e.g.
	// initBaseMergedSpec copies s.Base.Spec.ComponentRefs by struct, which
	// doesn't deep-copy the Overrides map) -- mergeComponentRef's deepMergeMap
	// below writes into a matching base entry's Overrides in place, so without
	// this clone a later overlay/mixin contribution would corrupt that cache.
	componentMap := make(map[string]ComponentRef, len(s.ComponentRefs))
	for _, c := range s.ComponentRefs {
		componentMap[c.Name] = cloneComponentRef(c)
	}
	for _, overlay := range other.ComponentRefs {
		if base, exists := componentMap[overlay.Name]; exists {
			// Merge overlay into base - overlay takes precedence for non-empty fields
			componentMap[overlay.Name] = mergeComponentRef(base, overlay)
		} else {
			// New component from overlay. Clone it: overlay's map/slice
			// fields (e.g. Overrides) would otherwise alias the source --
			// for a mixin's ComponentRefs, that source is the process-wide
			// cached *RecipeMixin (store.Mixins), so a later merge into
			// this entry (e.g. a second mixin targeting the same
			// now-existing component) would mutate the cached mixin
			// definition itself.
			componentMap[overlay.Name] = cloneComponentRef(overlay)
		}
	}
	s.ComponentRefs = make([]ComponentRef, 0, len(componentMap))
	for _, c := range componentMap {
		s.ComponentRefs = append(s.ComponentRefs, c)
	}
	// Sort components by name for deterministic output
	sort.Slice(s.ComponentRefs, func(i, j int) bool {
		return s.ComponentRefs[i].Name < s.ComponentRefs[j].Name
	})

	// Merge validation config. Each phase merges field-by-field so leaf
	// overlays can add or override checks/constraints without restating the
	// entire inherited block. See issue #1000 for the rationale — the prior
	// per-phase pointer replace was the only list-shaped field with replace
	// semantics, and it silently dropped inherited checks when a descendant
	// declared its own phase block. Phase pointers are still cloned (not
	// aliased) when the destination's phase is nil so successive merges
	// cannot mutate the source's cached ValidationConfig.
	if other.Validation != nil {
		if s.Validation == nil {
			s.Validation = cloneValidationConfig(other.Validation)
		} else {
			s.Validation.Readiness = mergeValidationPhase(s.Validation.Readiness, other.Validation.Readiness)
			s.Validation.Deployment = mergeValidationPhase(s.Validation.Deployment, other.Validation.Deployment)
			s.Validation.Performance = mergeValidationPhase(s.Validation.Performance, other.Validation.Performance)
			s.Validation.Conformance = mergeValidationPhase(s.Validation.Conformance, other.Validation.Conformance)
			s.Validation.Scale = mergeScalePhase(s.Validation.Scale, other.Validation.Scale)
		}
	}

	// Accumulate mixins (deduplicated, preserving order).
	// Both leaf and intermediate overlays can declare mixins. When an
	// intermediate overlay (e.g., eks-inference) declares a mixin, it is
	// accumulated into all descendants during inheritance chain merging.
	if len(other.Mixins) > 0 {
		seen := make(map[string]bool)
		for _, m := range s.Mixins {
			seen[m] = true
		}
		for _, m := range other.Mixins {
			if !seen[m] {
				s.Mixins = append(s.Mixins, m)
				seen[m] = true
			}
		}
	}
}

// mergeComponentRef merges overlay into base, with overlay taking precedence
// for non-empty fields. Empty/zero fields in overlay inherit from base.
func mergeComponentRef(base, overlay ComponentRef) ComponentRef {
	result := base // Start with base values

	// Namespace: overlay takes precedence if set
	if overlay.Namespace != "" {
		result.Namespace = overlay.Namespace
	}

	// Chart: overlay takes precedence if set
	if overlay.Chart != "" {
		result.Chart = overlay.Chart
	}

	// Type: overlay takes precedence if set
	if overlay.Type != "" {
		result.Type = overlay.Type
	}

	// Source: overlay takes precedence if set
	if overlay.Source != "" {
		result.Source = overlay.Source
	}

	// Version: overlay takes precedence if set
	if overlay.Version != "" {
		result.Version = overlay.Version
	}

	// Tag: overlay takes precedence if set
	if overlay.Tag != "" {
		result.Tag = overlay.Tag
	}

	// ValuesFile: overlay takes precedence if set
	if overlay.ValuesFile != "" {
		result.ValuesFile = overlay.ValuesFile
	}

	// Overrides: deep-merge maps, overlay takes precedence
	if len(overlay.Overrides) > 0 {
		if result.Overrides == nil {
			result.Overrides = make(map[string]any)
		}
		deepMergeMap(result.Overrides, overlay.Overrides)
	}

	// Patches: overlay replaces if set
	if len(overlay.Patches) > 0 {
		result.Patches = overlay.Patches
	}

	// DependencyRefs: additive merge (base + overlay, deduplicated)
	if len(overlay.DependencyRefs) > 0 {
		seen := make(map[string]bool)
		for _, d := range result.DependencyRefs {
			seen[d] = true
		}
		for _, d := range overlay.DependencyRefs {
			if !seen[d] {
				result.DependencyRefs = append(result.DependencyRefs, d)
				seen[d] = true
			}
		}
	}

	// ManifestFiles: additive merge (base + overlay, deduplicated)
	if len(overlay.ManifestFiles) > 0 {
		seen := make(map[string]bool)
		for _, f := range result.ManifestFiles {
			seen[f] = true
		}
		for _, f := range overlay.ManifestFiles {
			if !seen[f] {
				result.ManifestFiles = append(result.ManifestFiles, f)
				seen[f] = true
			}
		}
	}

	// PreManifestFiles: additive merge (base + overlay, deduplicated)
	if len(overlay.PreManifestFiles) > 0 {
		seen := make(map[string]bool)
		for _, f := range result.PreManifestFiles {
			seen[f] = true
		}
		for _, f := range overlay.PreManifestFiles {
			if !seen[f] {
				result.PreManifestFiles = append(result.PreManifestFiles, f)
				seen[f] = true
			}
		}
	}

	// Path: overlay takes precedence if set (for Kustomize)
	if overlay.Path != "" {
		result.Path = overlay.Path
	}

	// Cleanup: overlay takes precedence if true
	if overlay.Cleanup {
		result.Cleanup = overlay.Cleanup
	}

	// ExpectedResources: overlay replaces if set
	if len(overlay.ExpectedResources) > 0 {
		result.ExpectedResources = overlay.ExpectedResources
	}

	// HealthCheckAsserts: overlay takes precedence if set
	if overlay.HealthCheckAsserts != "" {
		result.HealthCheckAsserts = overlay.HealthCheckAsserts
	}

	// HealthCheckSkip: overlay takes precedence if true (set-if-true,
	// mirroring Cleanup). A descendant cannot opt back in to hydration
	// once an ancestor has opted out; the explicit re-enable path is to
	// declare HealthCheckAsserts inline in the descendant overlay.
	if overlay.HealthCheckSkip {
		result.HealthCheckSkip = true
	}

	// InferenceGateway: overlay replaces if set
	if overlay.InferenceGateway != nil {
		result.InferenceGateway = overlay.InferenceGateway.clone()
	}

	return result
}

// ValidateDependencies checks the enabled deployment graph, reporting all
// missing dependencies and any cycle together. Declared disabled dependencies
// are treated as provided externally; disabled components' own edges are ignored.
func (s *RecipeMetadataSpec) ValidateDependencies() error {
	_, err := s.TopologicalLevels()
	return err
}

// TopologicalLevels returns components grouped into dependency-depth tiers
// (Kahn-style, level-by-level). Level i contains exactly the components
// whose longest dependency path from a root is i. All components within
// a level are mutually independent (no edges among them), so a deployer
// can install/diff them in parallel.
//
// Within each level, names are sorted alphabetically for determinism.
//
// Error semantics match TopologicalSort and ValidateDependencies: missing
// dependencies are named in recipe order, one per line, alongside any cycle.
// Both conditions return ErrCodeInvalidRequest.
func (s *RecipeMetadataSpec) TopologicalLevels() ([][]string, error) {
	return ComponentRefsTopologicalLevels(s.ComponentRefs)
}

// buildDependencyGraph constructs the dependency graph shared by
// TopologicalSort and ComponentRefsTopologicalLevels. It centralizes the
// enabled-filtering and external-satisfaction semantics so the two traversals
// (flat Kahn sort vs. level-grouped BFS) stay in lock-step - the duplication
// this removes is exactly what caused the double-fix in #1465 (see #1466).
//
// Only enabled components are nodes. A dependency edge pointing at a declared-
// but-disabled component is treated as already satisfied (the dependency is
// assumed provided externally, e.g. a CSP-managed cert-manager) and excluded
// from the in-degree count. An edge from an enabled component to an undeclared
// component is collected once in recipe order and excluded from the graph,
// so callers can still detect a genuine cycle and report both conditions.
//
// Returns the per-node in-degree, the reverse adjacency (dependency name → the
// components that depend on it), the number of enabled nodes, and missing-edge
// diagnostics. Callers compare their processed count against enabledCount to
// detect cycles (a node whose in-degree never drains to zero is never emitted).
func buildDependencyGraph(refs []ComponentRef) (inDegree map[string]int, dependents map[string][]string, enabledCount int, missing []string) {
	declared, enabled := componentSets(refs)

	inDegree = make(map[string]int, len(enabled))
	dependents = make(map[string][]string, len(enabled))
	seenMissing := make(map[[2]string]struct{})
	for _, c := range refs {
		if _, ok := enabled[c.Name]; !ok {
			continue
		}
		degree := 0
		for _, dep := range c.DependencyRefs {
			if _, ok := declared[dep]; !ok {
				edge := [2]string{c.Name, dep}
				if _, seen := seenMissing[edge]; !seen {
					seenMissing[edge] = struct{}{}
					missing = append(missing, fmt.Sprintf(
						"component %q depends on %q, which is not present in this recipe", c.Name, dep))
				}
				continue
			}
			if _, ok := enabled[dep]; !ok {
				continue
			}
			degree++
			dependents[dep] = append(dependents[dep], c.Name)
		}
		inDegree[c.Name] = degree
	}
	return inDegree, dependents, len(enabled), missing
}

func dependencyGraphError(missing []string, hasCycle bool) error {
	problems := slices.Clone(missing)
	if len(missing) > 0 {
		problems = append(problems,
			"(a dependency provided outside the recipe must remain declared with enabled: false)")
	}
	if hasCycle {
		problems = append(problems, "circular dependencies exist")
	}
	if len(problems) == 0 {
		return nil
	}
	return errors.New(errors.ErrCodeInvalidRequest, strings.Join(problems, "\n"))
}

// ComponentRefsTopologicalLevels is the free-function form of
// RecipeMetadataSpec.TopologicalLevels - operates on a bare
// []ComponentRef slice. Callers that have refs but not a full
// RecipeMetadataSpec (e.g., the bundler post-resolution) use this.
func ComponentRefsTopologicalLevels(refs []ComponentRef) ([][]string, error) {
	inDegree, dependents, enabledCount, missing := buildDependencyGraph(refs)

	// Seed level 0: components with no incoming edges.
	current := make([]string, 0, len(inDegree))
	for name, degree := range inDegree {
		if degree == 0 {
			current = append(current, name)
		}
	}
	sort.Strings(current)

	var levels [][]string
	processed := 0
	for len(current) > 0 {
		levels = append(levels, append([]string(nil), current...))
		processed += len(current)

		next := make([]string, 0)
		for _, node := range current {
			for _, dependent := range dependents[node] {
				inDegree[dependent]--
				if inDegree[dependent] == 0 {
					next = append(next, dependent)
				}
			}
		}
		sort.Strings(next)
		current = next
	}

	if err := dependencyGraphError(missing, processed != enabledCount); err != nil {
		return nil, err
	}
	return levels, nil
}

// TopologicalSort returns components in dependency order (dependencies first).
// Components with no dependencies come first, then components that depend only
// on already-listed components, etc.
func (s *RecipeMetadataSpec) TopologicalSort() ([]string, error) {
	inDegree, dependents, enabledCount, missing := buildDependencyGraph(s.ComponentRefs)

	// Kahn's algorithm
	// https://www.geeksforgeeks.org/dsa/topological-sorting-indegree-based-solution/
	queue := make([]string, 0, len(inDegree))
	for name, degree := range inDegree {
		if degree == 0 {
			queue = append(queue, name)
		}
	}
	// Sort queue for deterministic output
	sort.Strings(queue)

	result := make([]string, 0, enabledCount)
	for len(queue) > 0 {
		node := queue[0]
		queue = queue[1:]
		result = append(result, node)

		for _, dependent := range dependents[node] {
			inDegree[dependent]--
			if inDegree[dependent] == 0 {
				queue = append(queue, dependent)
			}
		}
		sort.Strings(queue)
	}

	if err := dependencyGraphError(missing, len(result) != enabledCount); err != nil {
		return nil, err
	}

	return result, nil
}

// componentSets returns two sets over refs: every declared component name,
// and the subset whose IsEnabled() reports true. Components disabled via
// overrides.enabled=false or overrides.install=false are excluded from
// ordering: they are assumed to be provided externally (for example a CSP-managed cert-manager on
// OKE), so dependency edges pointing at them are treated as already satisfied
// rather than being reported as missing dependencies. This mirrors the
// bundler, which filters disabled components before generating deployment
// artifacts. The declared set lets callers distinguish a disabled component
// (skip the edge) from an undeclared one (still an error).
func componentSets(refs []ComponentRef) (declared, enabled map[string]struct{}) {
	declared = make(map[string]struct{}, len(refs))
	enabled = make(map[string]struct{}, len(refs))
	for _, c := range refs {
		declared[c.Name] = struct{}{}
		if c.IsEnabled() {
			enabled[c.Name] = struct{}{}
		}
	}
	return declared, enabled
}

// deepMergeMap copies all key-value pairs from src into dst. For keys whose
// values are nested maps in both src and dst, the merge recurses so that
// inner maps are not shared by reference between the two trees.
//
// Non-map values (scalars, slices) are deep-copied via serializer.DeepCopyAny
// so that dst never aliases src's []any values. Without this, a downstream
// mutation at an index of a toleration/env/args list would leak back into
// the cached source map.
func deepMergeMap(dst, src map[string]any) {
	for k, sv := range src {
		svMap, svIsMap := sv.(map[string]any)
		if !svIsMap {
			dst[k] = serializer.DeepCopyAny(sv)
			continue
		}
		dvMap, dvIsMap := dst[k].(map[string]any)
		if !dvIsMap {
			dst[k] = serializer.DeepCopyAnyMap(svMap)
			continue
		}
		deepMergeMap(dvMap, svMap)
	}
}
