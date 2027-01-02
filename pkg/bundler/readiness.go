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

package bundler

import (
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/bundler/deployer/flux"
	"aicr.run/pkg/bundler/gatemanifest"
	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/valuepath"
	"sigs.k8s.io/yaml"
)

// readinessFileName is the per-component convention file (a chainsaw Test)
// that, when present and --readiness-hooks is set, drives emission of a
// standalone readiness gate chart. See #904.
const readinessFileName = "readiness.yaml"

// networkOperatorComponentName is the ref name of the Helm-deployed
// network-operator component whose gate asserts a NicClusterPolicy CR.
// The pinned upstream chart (26.7.0) does not template NCP even with
// deployCR=true, so overlays that do not attach one explicitly (kind,
// Talos base) have nothing to gate on — the readiness gate must skip
// itself in that case, or it will poll to --max-wait timeout on every
// deploy (#2337).
const networkOperatorComponentName = "network-operator"

const (
	networkOperatorOCPComponentName = "network-operator-ocp"
	gpuDriverEnabledValuePath       = "driver.enabled"
	gpuDriverRDMAEnabledValuePath   = "driver.rdma.enabled"
)

// peermemManagedOFEDPairs names the GPU/Network Operator component pairs that
// install the legacy nvidia-peermem path and its required OFED/DOCA stack.
// Presence in componentValues means both components survived recipe and
// bundle-time filtering; the NCP manifest probe below separately confirms that
// this recipe actually asks Network Operator to reconcile the fabric.
var peermemManagedOFEDPairs = []struct {
	gpuOperator     string
	networkOperator string
}{
	{gpuOperatorComponentName, networkOperatorComponentName},
	{"gpu-operator-ocp", networkOperatorOCPComponentName},
}

// ncpKindRE / ncpAPIVersionRE match a NicClusterPolicy top-level manifest
// via line-anchored regexes rather than YAML unmarshalling. Attached NCP
// manifests are Helm templates ({{ .Release.Service }} etc.), which
// strict YAML parsers reject; a probe just needs to detect presence.
// Both patterns are pinned to column 0 so nested list items or comments
// (which start with an indent or `#`) never trigger a false positive.
// The apiVersion pattern intentionally uses a group prefix so a future
// chart version that graduates NCP past v1alpha1 still matches without
// a code change. TestNCPRegexNearMiss pins these invariants so a future
// edit that drops (?m), the ^ anchor, or the AND between the two patterns
// fails a test rather than silently re-introducing the #2337 false-emit
// regression.
var (
	ncpKindRE       = regexp.MustCompile(`(?m)^kind:\s*NicClusterPolicy\s*$`)
	ncpAPIVersionRE = regexp.MustCompile(`(?m)^apiVersion:\s*mellanox\.com/`)
)

// defaultGateImageRepo is the image (without tag) that runs the readiness
// gate Job. It carries only the gate CLI — assertions run in-process through
// pkg/chainsaw; the embedded `chainsaw` binary this image used to ship was
// removed in #2038 as the sole source of its HIGH CVEs. Published through
// AICR's standard goreleaser pipeline alongside aicr/aicrd.
// Phase 1 builds this locally and `kind load`s it as :dev; Phase 2 publishes
// release-tagged images. The registry mirrors .settings.yaml build.image_registry.
const defaultGateImageRepo = "ghcr.io/nvidia/aicr-gate"

// readinessManifestKey is the single multi-document manifest path emitted into
// each readiness gate chart's templates/ directory. A single file keeps the
// ServiceAccount, RBAC, ConfigMap, and Job together and ordered.
const readinessManifestKey = "readiness.yaml"

// gateImage returns the fully-qualified gate image reference. The tag tracks
// the bundler version so a bundle pins the gate image to the AICR release that
// produced it; an empty/"dev" version resolves to the locally-built dev tag
// used by the Phase 1 Kind smoke test.
//
// The gate image is published ONLY on release tags (on-tag.yaml). Goreleaser
// snapshot builds stamp the binary with a `<version>-next` string (see
// .goreleaser.yaml snapshot.version_template) for which no image exists in
// ghcr, so those — like empty/"dev" — must fall back to the :dev tag rather
// than fabricating an unpublished `aicr-gate:vX.Y.Z-next` ref that would
// ImagePullBackOff. Mirrors the snapshot guard in pkg/cli and validator/catalog.
func (b *DefaultBundler) gateImage() string {
	tag := b.Config.Version()
	switch {
	case tag == "" || tag == "dev" || strings.Contains(tag, "-next"):
		tag = "dev" // preserve Phase-1 kind-smoke :dev; snapshots have no published image
	case !strings.HasPrefix(tag, "v"):
		tag = "v" + tag // release contract: 0.13.0 -> v0.13.0
	}
	return defaultGateImageRepo + ":" + tag
}

// wrapCtxErr renders ctx.Err() as a StructuredError whose ErrorCode and
// message distinguish explicit cancellation from deadline expiration
// while preserving the underlying context sentinel through Unwrap so
// upstream callers can still branch on stderrors.Is(err, context.Canceled)
// and stderrors.Is(err, context.DeadlineExceeded). Cancellation maps to
// ErrCodeCanceled (operator abort), deadline expiration to ErrCodeTimeout
// (time budget exhausted); the two are distinct exit paths in
// pkg/errors/exitcode.go. Callers should have already confirmed
// ctx.Err() != nil.
func wrapCtxErr(ctx context.Context, activity string) error {
	cause := ctx.Err()
	code := errors.ErrCodeCanceled
	verb := "cancelled"
	if stderrors.Is(cause, context.DeadlineExceeded) {
		code = errors.ErrCodeTimeout
		verb = "deadline exceeded"
	}
	return errors.Wrap(code,
		fmt.Sprintf("context %s while %s", verb, activity), cause)
}

// collectComponentReadiness gathers per-component readiness gate manifests,
// keyed by component name then manifest path (mirroring the pre/post manifest
// collectors so the localformat writer can treat readiness as another
// auxiliary injection phase).
//
// --readiness-hooks emits every component that ships a readiness.yaml. When
// that flag is off, a peermem GPU driver beside Network Operator OFED/DOCA
// still emits only the NicClusterPolicy gate those recipes require (#2499).
// Other component gates stay off. Callers can forward the result
// unconditionally.
//
// For each component that ships recipes/components/<name>/readiness.yaml, the
// gate manifests (ServiceAccount, read-only ClusterRole + binding, a ConfigMap
// carrying the chainsaw Test, and the gate Job) are synthesized with the
// resolved namespace templated via {{ .Release.Namespace }} — the same
// mechanism the pre/post manifests use — and the gate image baked in.
func (b *DefaultBundler) collectComponentReadiness(
	ctx context.Context,
	recipeResult *recipe.RecipeResult,
	componentValues map[string]map[string]any,
	dynamicValues map[string][]string,
) (map[string]map[string][]byte, error) {

	result := make(map[string]map[string][]byte)
	required, err := b.requiredPeermemReadinessComponents(ctx, recipeResult, componentValues, dynamicValues)
	if err != nil {
		return nil, err
	}
	if len(required) > 0 {
		if rejectErr := b.rejectUnsupportedRequiredReadiness(); rejectErr != nil {
			return nil, rejectErr
		}
	}
	emitAll := b.Config.ReadinessHooks()
	if !emitAll && len(required) == 0 {
		return result, nil
	}
	if componentValues == nil && recipeResult != nil {
		extracted, extractErr := b.extractComponentValues(ctx, recipeResult)
		if extractErr != nil {
			return nil, extractErr
		}
		componentValues = extracted
	}

	provider := recipeResult.DataProvider()
	image := b.gateImage()
	placement, err := gatemanifest.NewPlacement(gatemanifest.Scheduling{
		NodeSelector: b.Config.SystemNodeSelector(),
		Tolerations:  b.Config.SystemNodeTolerations(),
	})
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest,
			"invalid system node scheduling for readiness gates (set by --system-node-selector / "+
				"--system-node-toleration or scheduling.systemNodeSelector / scheduling.systemNodeTolerations)", err)
	}

	// The RDMA-fabric probe is only run when a network-operator ref is
	// encountered; keep the result cached so multi-component recipes
	// don't reload every ref's ManifestFiles per iteration.
	var (
		fabricProbed  bool
		fabricPresent bool
	)

	for _, ref := range recipeResult.ComponentRefs {
		if ctx.Err() != nil {
			return nil, wrapCtxErr(ctx, "collecting component readiness gates")
		}
		if !emitAll {
			if _, need := required[ref.Name]; !need {
				continue
			}
		}

		// The network-operator gate asserts a NicClusterPolicy the
		// pinned Helm chart does not create; skip when no ref attaches
		// one. Otherwise the gate polls to timeout on kind + Talos-base
		// recipes that include network-operator without an NCP (#2337).
		if ref.Name == networkOperatorComponentName {
			if !fabricProbed {
				present, err := recipeAttachesNicClusterPolicy(ctx, provider, recipeResult.ComponentRefs, b.ncpRenderForDeployer(componentValues, dynamicValues))
				if err != nil {
					return nil, err
				}
				fabricProbed = true
				fabricPresent = present
			}
			if !fabricPresent {
				slog.Info("skipping readiness gate for network-operator: recipe attaches no NicClusterPolicy CR",
					"component", ref.Name)
				continue
			}
		}

		path := fmt.Sprintf("components/%s/%s", ref.Name, readinessFileName)
		testYAML, err := recipe.GetManifestContentWithContext(ctx, provider, path)
		if err != nil {
			if stderrors.Is(err, fs.ErrNotExist) {
				if _, need := required[ref.Name]; need && !emitAll {
					return nil, errors.New(errors.ErrCodeInvalidRequest,
						fmt.Sprintf("component %s requires a NicClusterPolicy readiness gate, but %s is missing (#2499)",
							ref.Name, path))
				}
				continue // component ships no readiness gate; skip
			}
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				fmt.Sprintf("failed to load readiness gate %s for component %s", path, ref.Name))
		}

		if err = validateReadinessTestYAML(ref.Name, testYAML); err != nil {
			return nil, err
		}

		gatePlacement, reads, err := componentGate(provider, ref.Name, placement)
		if err != nil {
			return nil, err
		}
		if err = gatemanifest.CheckReads(ref.Name, testYAML, reads); err != nil {
			return nil, err
		}
		manifest, genErr := gatemanifest.Render(ref.Name, image, testYAML, b.Config.Deployer(), gatePlacement, reads)
		if genErr != nil {
			return nil, genErr
		}
		result[ref.Name] = map[string][]byte{readinessManifestKey: manifest}
	}

	return result, nil
}

// legacyReadinessReads are the reads the gate ClusterRole granted by component
// name before registry entries declared them. An entry of one of these names
// that declares none, such as a --data copy written before the field, keeps
// its read through v1.x with a deprecation notice.
var legacyReadinessReads = map[string]gatemanifest.APIRead{
	"network-operator":     {Group: "mellanox.com", Resources: []string{"nicclusterpolicies"}},
	"network-operator-ocp": {Group: "mellanox.com", Resources: []string{"nicclusterpolicies"}},
}

// componentGate returns the placement and declared reads of a component's
// readiness gate. The placement is bundle with each field the component's
// registry entry declares a primary system scheduling path for read from the
// component's values at install time. The reads are its registry entry's
// deploy.readinessReads, or its legacyReadinessReads when it declares none. A
// component not in the registry gets bundle.
func componentGate(provider recipe.DataProvider, componentName string, bundle gatemanifest.Placement) (gatemanifest.Placement, []gatemanifest.APIRead, error) {
	registry, err := recipe.GetComponentRegistryFor(provider)
	if err != nil {
		return gatemanifest.Placement{}, nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			fmt.Sprintf("failed to load component registry for readiness gate %s", componentName))
	}
	comp := registry.Get(componentName)
	var reads []gatemanifest.APIRead
	if comp != nil {
		for _, read := range comp.Deploy.ReadinessReads {
			reads = append(reads, gatemanifest.APIRead{Group: read.Group, Resources: slices.Clone(read.Resources)})
		}
	}
	if legacy, named := legacyReadinessReads[componentName]; named && len(reads) == 0 {
		reads = []gatemanifest.APIRead{{Group: legacy.Group, Resources: slices.Clone(legacy.Resources)}}
		warnDeprecated(deprecation.Notice{
			Subject:     "a " + componentName + " registry entry without deploy.readinessReads",
			Replacement: "deploy.readinessReads on the entry",
			RemovedIn:   "v2.0.0",
			Anchor:      "registry-entries-for-network-operator-without-deployreadinessreads",
		})
	}
	if comp == nil {
		return bundle, reads, nil
	}
	var paths gatemanifest.ValuesPaths
	if p := comp.GetSystemNodeSelectorPaths(); len(p) > 0 {
		paths.NodeSelector = p[0]
	}
	if p := comp.GetSystemTolerationPaths(); len(p) > 0 {
		paths.Tolerations = p[0]
	}
	placement, err := bundle.FromValues(paths)
	if err != nil {
		return gatemanifest.Placement{}, nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest,
			fmt.Sprintf("invalid registry scheduling path for readiness gate %s", componentName))
	}
	return placement, reads, nil
}

// requiredPeermemReadinessComponents returns the Network Operator components
// whose NicClusterPolicy readiness gate a peermem GPU driver requires (#2499).
// The dependencyRefs edge orders deployment units; the gate waits for
// NicClusterPolicy.status.state=ready before the GPU driver starts.
//
// Detection uses the final filtered component inventory and effective values,
// so it stays silent for DMA-BUF recipes, AKS azure-managed mode
// (driver.enabled=false), and subset bundles that intentionally leave either
// operator to an external deployment. The NCP manifest probe is the one
// readiness-gate emission uses, avoiding a required gate for kind/Talos
// recipes where Network Operator installs no OFED/DOCA policy; under Flux it
// also renders each manifest chart, so an NCP a deployed template includes
// from a partial counts.
func (b *DefaultBundler) requiredPeermemReadinessComponents(
	ctx context.Context,
	recipeResult *recipe.RecipeResult,
	componentValues map[string]map[string]any,
	dynamicValues map[string][]string,
) (map[string]struct{}, error) {

	required := make(map[string]struct{})
	if b.Config == nil || recipeResult == nil {
		return required, nil
	}
	if componentValues == nil {
		extracted, err := b.extractComponentValues(ctx, recipeResult)
		if err != nil {
			return nil, err
		}
		componentValues = extracted
	}

	render := b.ncpRenderForDeployer(componentValues, dynamicValues)
	for _, pair := range peermemManagedOFEDPairs {
		gpuValues, gpuPresent := componentValues[pair.gpuOperator]
		_, networkPresent := componentValues[pair.networkOperator]
		if !gpuPresent || !networkPresent ||
			!componentBoolValue(gpuValues, gpuDriverEnabledValuePath) ||
			!componentBoolValue(gpuValues, gpuDriverRDMAEnabledValuePath) {

			continue
		}

		ncpPresent, err := recipeAttachesNicClusterPolicy(ctx, recipeResult.DataProvider(),
			recipeResult.ComponentRefs, render)
		if err != nil {
			return nil, err
		}
		if !ncpPresent {
			continue
		}
		required[pair.networkOperator] = struct{}{}
	}
	return required, nil
}

// ncpRenderForDeployer returns the Flux chart render used to decide whether a
// NicClusterPolicy is actually deployed. Other deployers skip Helm partials,
// matching the manifests they install.
func (b *DefaultBundler) ncpRenderForDeployer(componentValues map[string]map[string]any, dynamicValues map[string][]string) *ncpChartRender {
	if b.Config == nil || b.Config.Deployer() != config.DeployerFlux {
		return nil
	}
	namespace := b.Config.FluxNamespace()
	if namespace == "" {
		namespace = config.DefaultFluxNamespace
	}
	return &ncpChartRender{
		values:       componentValues,
		dynamic:      dynamicValues,
		namespace:    namespace,
		chartVersion: deployer.NormalizeChartVersion(b.Config.Version()),
		oci:          b.Config.OCISourceName() != "",
	}
}

// rejectUnsupportedRequiredReadiness fails closed when a peermem recipe needs
// the NicClusterPolicy gate and the selected deployer cannot emit a local
// readiness chart. Fleet GitRepo can; Fleet HelmOp cannot, because a HelmOp
// needs a chart repository.
func (b *DefaultBundler) rejectUnsupportedRequiredReadiness() error {
	if b.Config.Deployer() != config.DeployerFleet {
		return nil
	}
	mode := b.Config.FleetMode()
	if mode == "" {
		mode = config.FleetModeGitRepo
	}
	if mode != config.FleetModeHelmOp {
		return nil
	}
	return errors.New(errors.ErrCodeInvalidRequest,
		"peermem GPU drivers require the NicClusterPolicy readiness gate, which --fleet-mode helmop cannot deploy because a HelmOp needs a chart repository; use --fleet-mode gitrepo or another deployer (#2499)")
}

func componentBoolValue(values map[string]any, valuePath string) bool {
	value, found := valuepath.Get(values, valuePath)
	if !found {
		return false
	}
	enabled, ok := value.(bool)
	return ok && enabled
}

// recipeAttachesNicClusterPolicy reports whether any component in the
// resolved recipe attaches a NicClusterPolicy CR via PreManifestFiles or
// ManifestFiles. The Helm network-operator gate depends on that CR: the
// pinned upstream chart does not template it, so a recipe that includes
// network-operator without attaching an NCP has nothing for the gate to
// assert on and the gate would poll to --max-wait timeout (#2337).
//
// Sibling predicate: pkg/validator/v1's DeclaresRDMAFabric encodes the
// same "does this recipe stand up an NCP?" question for the
// RDMA-fabric-readiness check, but decides via a filename substring
// (NICClusterPolicyManifestMarker) over a single
// ref's ManifestFiles rather than by scanning manifest content across
// every ref. Package layering blocks direct reuse, so the two functions
// have deliberately different names and must be kept in sync when a
// future overlay changes how an NCP is attached (a new marker filename,
// an attachment via PreManifestFiles, a differently-scoped ref). Update
// both — and their cross-reference comments — together.
//
// Iterates every ref because the NCP is usually attached by an
// overlay-owned ref (e.g., aks.yaml attaches
// components/network-operator/manifests/nic-cluster-policy-aks.yaml
// under the network-operator ref), not by a base component definition.
//
// A Helm partial deploys nothing by itself. Every deployer but Flux renders
// each manifest on its own at bundle time, so a partial's templates never
// reach the cluster; those callers pass a nil chart render, and the readiness
// gate, which Flux cannot request, always does. Flux packages the raw
// templates for helm-controller, so its caller passes the values Flux renders
// the chart with, and the chart is rendered the same way here.
func recipeAttachesNicClusterPolicy(ctx context.Context, provider recipe.DataProvider, refs []recipe.ComponentRef, render *ncpChartRender) (bool, error) {
	for _, ref := range refs {
		// Each list is packaged as its own chart, so a template includes
		// only partials from its own list.
		for _, pre := range []bool{true, false} {
			paths := ref.ManifestFiles
			if pre {
				paths = ref.PreManifestFiles
			}
			present, err := chartAttachesNicClusterPolicy(ctx, provider, ref, pre, paths, render)
			if err != nil || present {
				return present, err
			}
		}
	}
	return false, nil
}

// ncpChartRender is what Flux renders a component's manifest chart with: the
// component values, the value paths completed only at install time, the
// namespace a ref without one is released into, and the chart version. With
// an OCI source (oci) helm-controller appends the artifact digest to that
// version at reconcile time, so the chart is also rendered with a stand-in
// digest and counts if either render deploys an NCP.
type ncpChartRender struct {
	values       map[string]map[string]any
	dynamic      map[string][]string
	namespace    string
	chartVersion string
	oci          bool
}

// ociDigestStandIn stands in for the build metadata helm-controller sets on
// an OCI chart's version, 12 characters of the artifact digest, which is
// unknown until the artifact is built.
const ociDigestStandIn = "+000000000000"

// chartAttachesNicClusterPolicy reports whether the chart built from paths
// deploys a NicClusterPolicy (#4256). Without a render, partials and
// NOTES.txt are skipped and each deployed manifest's source is scanned. With
// one, the chart is rendered as helm-controller renders it, so a partial's
// NCP counts only when a deployed template that executes includes it. A chart
// that cannot be rendered at bundle time, because it uses a function the
// render lacks or values completed at install, counts if any of its files
// mentions a NicClusterPolicy: losing the warning is the costlier mistake.
func chartAttachesNicClusterPolicy(ctx context.Context, provider recipe.DataProvider, ref recipe.ComponentRef, pre bool, paths []string, render *ncpChartRender) (bool, error) {
	files := make(map[string][]byte, len(paths))
	for _, name := range paths {
		if ctx.Err() != nil {
			return false, wrapCtxErr(ctx, "probing NicClusterPolicy manifests")
		}
		if render == nil && (manifest.IsHelmNotes(name) || manifest.IsHelmPartial(name)) {
			continue
		}
		content, err := recipe.GetManifestContentWithContext(ctx, provider, name)
		if err != nil {
			return false, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				fmt.Sprintf("failed to read manifest %s while probing NicClusterPolicy", name))
		}
		if render == nil {
			present, scanErr := declaresNicClusterPolicy(ctx, name, string(content))
			if scanErr != nil || present {
				return present, scanErr
			}
			continue
		}
		// Keyed by the cleaned path Flux writes under templates/, which sets
		// the file's place in Helm's parse order.
		files[path.Clean(filepath.ToSlash(name))] = content
	}
	// A chart with no manifest Helm deploys, only partials and notes or
	// nothing at all, deploys nothing, whatever its values say.
	if render == nil || !slices.ContainsFunc(slices.Collect(maps.Keys(files)), helmDeploys) {
		return false, nil
	}
	if len(render.dynamic[ref.Name]) == 0 {
		namespace := ref.Namespace
		if namespace == "" {
			namespace = render.namespace
		}
		input := manifest.RenderInput{
			ComponentName: ref.Name,
			Namespace:     namespace,
			ChartName:     flux.ManifestChartName(ref, pre),
			ChartVersion:  render.chartVersion,
			Values:        render.values[ref.Name],
			SprigDefault:  true,
		}
		versions := []string{render.chartVersion}
		if render.oci {
			// helm-controller replaces any build metadata with the digest.
			base, _, _ := strings.Cut(render.chartVersion, "+")
			versions = append(versions, base+ociDigestStandIn)
		}
		present, err := renderedChartDeclaresNicClusterPolicy(ctx, files, input, versions)
		if err == nil {
			return present, nil
		}
		if ctx.Err() != nil {
			// A cancellation error, not the render's, which may quote values.
			return false, wrapCtxErr(ctx, "rendering manifest chart")
		}
		slog.Debug("manifest chart not rendered at bundle time; counting any NicClusterPolicy it mentions",
			"component", ref.Name, "error", err)
	}
	// A template can take the kind from a value, so the values count too.
	return slices.ContainsFunc(slices.Collect(maps.Values(files)), mentionsNicClusterPolicy) ||
		mentionsNicClusterPolicy([]byte(fmt.Sprint(render.values[ref.Name]))), nil
}

func helmDeploys(name string) bool {
	return !manifest.IsHelmPartial(name) && !manifest.IsHelmNotes(name)
}

// mentionsNicClusterPolicy is the check for a Flux chart the bundle cannot
// render: whether a template could deploy a policy is then unknown, and any
// mention in its files or its component values keeps the warning, whatever
// its layout. So does a kind the template computes, which a value completed
// only at install time may set to NicClusterPolicy.
func mentionsNicClusterPolicy(content []byte) bool {
	return bytes.Contains(content, []byte("NicClusterPolicy")) || templatedKindRE.Match(content)
}

// templatedKindRE matches a kind field whose value holds a template action,
// in block or flow style and wherever the field starts on its line.
var templatedKindRE = regexp.MustCompile(`\bkind["']?\s*:[^\n,}]*\{\{`)

// renderedChartDeclaresNicClusterPolicy renders files once per chart version
// and reports whether any render deploys a NicClusterPolicy.
func renderedChartDeclaresNicClusterPolicy(ctx context.Context, files map[string][]byte,
	input manifest.RenderInput, versions []string) (bool, error) {

	for _, version := range versions {
		if ctx.Err() != nil {
			return false, wrapCtxErr(ctx, "rendering manifest chart")
		}
		input.ChartVersion = version
		rendered, err := manifest.RenderChart(files, input)
		if err != nil {
			return false, err
		}
		for _, path := range slices.Sorted(maps.Keys(rendered)) {
			present, scanErr := renderedDeclaresNicClusterPolicy(ctx, path, rendered[path])
			if scanErr != nil || present {
				return present, scanErr
			}
		}
	}
	return false, nil
}

// renderedDeclaresNicClusterPolicy reports whether rendered YAML holds a
// NicClusterPolicy, read as manifest.ReadObjects reads it with
// manifest.WithYAMLRoundTrip so that quoting and layout do not matter and a
// list's items count, because Helm flattens a list before applying it. Output
// the reader rejects counts if it mentions a NicClusterPolicy. It returns an
// error only when ctx has ended.
func renderedDeclaresNicClusterPolicy(ctx context.Context, source string, content []byte) (bool, error) {
	objects, err := manifest.ReadObjects(content, manifest.WithYAMLRoundTrip())
	if ctx.Err() != nil {
		return false, wrapCtxErr(ctx, fmt.Sprintf("scanning docs in manifest %s", source))
	}
	if err != nil {
		return mentionsNicClusterPolicy(content), nil
	}
	return slices.ContainsFunc(objects, isNicClusterPolicy), nil
}

// isNicClusterPolicy reports whether obj is a NicClusterPolicy of the
// mellanox.com API group.
func isNicClusterPolicy(obj map[string]any) bool {
	apiVersion, _ := obj["apiVersion"].(string)
	return obj["kind"] == "NicClusterPolicy" && strings.HasPrefix(apiVersion, "mellanox.com/")
}

// declaresNicClusterPolicy reports whether a document in content is a
// NicClusterPolicy. Same-doc match is best-effort: the split on the canonical
// "\n---\n" separator that loadManifestFiles emits does not normalize CRLF,
// a leading `---` at byte 0, or a separator with trailing whitespace, in which
// case the two (?m) patterns fall back to whole-file matching. That is safe
// because every embedded NCP manifest is LF-terminated and no other embedded
// manifest ships an `apiVersion: mellanox.com/` line.
func declaresNicClusterPolicy(ctx context.Context, source, content string) (bool, error) {
	// Per-doc ctx check so a large multi-doc manifest cannot outlive a
	// mid-scan cancellation.
	for _, doc := range strings.Split(content, "\n---\n") {
		if ctx.Err() != nil {
			return false, wrapCtxErr(ctx, fmt.Sprintf("scanning docs in manifest %s", source))
		}
		if ncpKindRE.MatchString(doc) && ncpAPIVersionRE.MatchString(doc) {
			return true, nil
		}
	}
	return false, nil
}

// validateReadinessTestYAML fails fast when readiness.yaml is not a chainsaw Test.
func validateReadinessTestYAML(componentName string, testYAML []byte) error {
	var head struct {
		APIVersion string `yaml:"apiVersion"`
		Kind       string `yaml:"kind"`
	}
	if err := yaml.Unmarshal(testYAML, &head); err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("readiness gate for %s: invalid YAML", componentName), err)
	}
	if !strings.Contains(head.APIVersion, "chainsaw.kyverno.io") {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("readiness gate for %s: apiVersion must be chainsaw.kyverno.io/*, got %q",
				componentName, head.APIVersion))
	}
	if head.Kind != "Test" {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("readiness gate for %s: kind must be Test, got %q", componentName, head.Kind))
	}
	return nil
}
