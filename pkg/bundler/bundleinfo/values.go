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

package bundleinfo

import (
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
)

// valuesFileName is the values file six of the seven deployers write per
// release; clusterValuesFileName is the one helm, helmfile, terraform and
// fleet layer over it, in the order install.sh applies them (`-f values.yaml
// -f cluster-values.yaml`). The second carries install-time values and is
// usually empty.
const (
	valuesFileName        = "values.yaml"
	clusterValuesFileName = "cluster-values.yaml"

	// chartFileName is the wrapper chart a --vendor-charts bundle writes
	// beside those two. Its dependency names the subchart the values are
	// nested under.
	chartFileName = "Chart.yaml"

	// helmOpKind is the Fleet resource --fleet-mode helmop writes, one
	// document per release in a manifest the releases share. Its values are
	// inlined under spec.helm.values.
	helmOpKind = "HelmOp"
)

// injectedSuffixes name a release the bundler injected around a component
// rather than the component's own chart. Such a release carries its PARENT in
// Component, so counting its values would attribute them to a chart that never
// saw them.
var injectedSuffixes = []string{"-pre", "-post", "-readiness"}

// ComponentReleaseNames returns the Helm release names a bundle can install
// for component, its own and each one injected around it.
func ComponentReleaseNames(component string) []string {
	names := make([]string, 0, len(injectedSuffixes)+1)
	names = append(names, component)
	for _, suffix := range injectedSuffixes {
		names = append(names, component+suffix)
	}
	return names
}

// ReadReleaseValues returns the merged Helm values each release in dir was
// built with, keyed by component name.
//
// The values are read back rather than re-derived because a resolved recipe
// records valuesFile as a PATH, resolved against whichever binary reads it.
// Re-resolving would therefore read today's file for an artifact built months
// ago, so two artifacts would compare the same current values twice and a
// change between them would be invisible. What the bundle wrote is the only
// faithful record of what it installed.
//
// Locations come from bundle-info.yaml's releases, so this reads paths the
// bundle recorded about itself. That is not the deployer-layout fingerprinting
// upgrade-check refuses to do: nothing here guesses a filename from the shape
// of the directory. Six deployers write <path>/values.yaml, and helm,
// helmfile, terraform and fleet layer cluster-values.yaml over it; flux
// inlines the same values under spec.values in the HelmRelease named by
// <manifest>, and fleet's HelmOp mode under spec.helm.values in the matching
// HelmOp of <manifest>.
//
// A release with neither is rejected, not omitted. Every deployer writes one
// or the other for every release — the local-format writers emit values.yaml
// for both folder kinds unconditionally, and flux records a HelmRelease for
// each — so its absence means the bundle was copied incompletely. Omitting it
// would read as "this component was never deployed", which inheritance takes
// as a first deploy and lets the current default rename the running objects.
// An injected -pre, -post or -readiness release is skipped before any of
// this, because it is not its component's chart.
//
// Fails closed everywhere Read does, and for the same reason: the bundle
// arrived from an OCI registry or a GitOps clone. The error code tells a caller
// which kind of "cannot say" it got: ErrCodeNotFound for a bundle predating
// bundle-info.yaml, ErrCodeUnavailable for a well-formed one whose values are
// not all stated where this reads, and ErrCodeInvalidRequest for one that is
// incomplete or malformed.
func ReadReleaseValues(ctx context.Context, dir string) (map[string]map[string]any, error) {
	info, err := Read(ctx, dir)
	if err != nil {
		return nil, err
	}

	out := make(map[string]map[string]any, len(info.Layout.Releases))
	for i := range info.Layout.Releases {
		if ctxErr := contextError(ctx); ctxErr != nil {
			return nil, ctxErr
		}
		r := &info.Layout.Releases[i]
		if isInjectedRelease(r) {
			continue
		}
		values, valErr := releaseValues(dir, info, r)
		if valErr != nil {
			return nil, valErr
		}
		out[r.Component] = values
	}
	return out, nil
}

// isInjectedRelease reports whether r is a wrapper the bundler placed around
// its component rather than the component's own chart.
func isInjectedRelease(r *Release) bool {
	for _, suffix := range injectedSuffixes {
		if r.Name == r.Component+suffix {
			return true
		}
	}
	return false
}

// releaseValues reads one release's merged values, preferring the values-file
// layout over the inlined one, except for a HelmOp (see readHelmOpValues).
//
// The preference is not arbitrary. Argo writes BOTH a values.yaml and an
// Application that references it through spec.source.helm.valueFiles, so the
// file is the live document there and the manifest merely points at it.
// Reading the manifest first would work for flux and silently read a pointer
// for Argo.
//
// Un-nesting runs after whichever layout supplied the values, not inside one of
// them: flux nests vendored values under the subchart key inside spec.values
// exactly as the other deployers do inside values.yaml.
func releaseValues(dir string, info *BundleInfo, r *Release) (map[string]any, error) {
	if isHelmOpRelease(info, r) {
		// --fleet-mode helmop refuses --vendor-charts, so there is nothing
		// to un-nest.
		return readHelmOpValues(dir, r)
	}
	vendored := info.Build.Settings.VendorCharts

	values, found, err := readValuesFile(dir, r.Path, valuesFileName)
	if err != nil {
		return nil, err
	}
	if found {
		cluster, clusterFound, clusterErr := readValuesFile(dir, r.Path, clusterValuesFileName)
		if clusterErr != nil {
			return nil, clusterErr
		}
		if clusterFound {
			// Merged before un-nesting: both files nest under the same key,
			// so the two orders agree, and merging first keeps one code path.
			mergeValues(values, cluster)
		}
	} else {
		if r.Manifest == "" {
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"release %q records no manifest and has no %s under %s, but every deployer writes one "+
					"or the other; the bundle is incomplete", r.Name, valuesFileName, r.Path))
		}
		if values, err = readManifestValues(dir, r.Manifest); err != nil {
			return nil, err
		}
	}
	if !vendored {
		return values, nil
	}
	return unnestVendoredValues(dir, r, values)
}

// unnestVendoredValues strips the subchart key a vendored bundle wraps its
// values in.
//
// --vendor-charts emits a wrapper chart per component and nests the values one
// level under the vendored chart's name, because Helm forwards a wrapper's
// values to a subchart only under that name. Read verbatim, every value path
// would therefore be one level too deep — "gpu-operator.fullnameOverride"
// where a resolved recipe says "fullnameOverride" — and comparing the two
// would report the real name as dropped and a phantom one as added.
//
// The key is read from the wrapper's own Chart.yaml dependency rather than
// guessed from the component name: the two differ whenever a component's chart
// is not named after it. A release with no wrapper dependency is not a
// vendored folder (an injected local-helm folder is not), so its values are
// already flat and are returned unchanged.
func unnestVendoredValues(dir string, r *Release, values map[string]any) (map[string]any, error) {
	subchart, err := vendoredSubchartName(dir, r.Path)
	if err != nil {
		return nil, err
	}
	if subchart == "" {
		return values, nil
	}
	nested, wrapped := values[subchart].(map[string]any)
	if !wrapped {
		// Nothing was nested under it, which is what an empty values file
		// produces: nestUnderSubchart emits no key at all for one.
		return values, nil
	}
	return nested, nil
}

// vendoredSubchartName returns the chart a vendored wrapper forwards its
// values to, or "" when the folder carries no wrapper Chart.yaml.
func vendoredSubchartName(dir, relDir string) (string, error) {
	data, found, err := readBounded(dir, filepath.Join(relDir, chartFileName))
	if err != nil || !found {
		return "", err
	}
	var chart struct {
		Dependencies []struct {
			Name string `yaml:"name"`
		} `yaml:"dependencies"`
	}
	if unmarshalErr := yaml.Unmarshal(data, &chart); unmarshalErr != nil {
		return "", errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("failed to parse %s in %s", chartFileName, relDir), unmarshalErr)
	}
	if len(chart.Dependencies) == 0 {
		return "", nil
	}
	return chart.Dependencies[0].Name, nil
}

// readValuesFile reads dir/relDir/name, reporting whether it existed. Absence
// is a state rather than a failure: three of the six layouts write no
// cluster-values.yaml, and flux writes no values.yaml at all.
func readValuesFile(dir, relDir, name string) (map[string]any, bool, error) {
	data, found, err := readBounded(dir, filepath.Join(relDir, name))
	if err != nil || !found {
		return nil, found, err
	}
	var values map[string]any
	if unmarshalErr := yaml.Unmarshal(data, &values); unmarshalErr != nil {
		return nil, false, errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("failed to parse %s in %s", name, relDir), unmarshalErr)
	}
	if values == nil {
		// An AICR-generated cluster-values.yaml is a header and a document
		// separator with nothing under it, which decodes to nil.
		values = make(map[string]any)
	}
	return values, true, nil
}

// ReadHelmReleaseValues returns spec.values of the HelmRelease (flux) at
// manifest, a path inside the bundle at dir, failing as ReadReleaseValues
// does for one: ErrCodeInvalidRequest for a missing or malformed manifest,
// and ErrCodeUnavailable for one that also takes values through
// spec.valuesFrom, which a ConfigMap completes at install time.
func ReadHelmReleaseValues(dir, manifest string) (map[string]any, error) {
	return readManifestValues(dir, manifest)
}

// readManifestValues pulls spec.values out of the HelmRelease (flux) the
// record names. Only that one path is read: the manifest is a deployer
// resource whose remaining fields this package has no business interpreting.
//
// A manifest the record names but the bundle lacks is an error, never an empty
// result. The two are different facts — an existing HelmRelease with no
// spec.values states that the release pinned nothing, while a missing one
// states nothing at all — and collapsing them lets inheritance write a null
// that deletes a deployed fullnameOverride.
//
// A HelmRelease that also takes values through spec.valuesFrom is
// ErrCodeUnavailable, a different failure from an incomplete bundle: flux puts
// --dynamic paths in a ConfigMap referenced there, so spec.values is only part
// of what the release installed with, and a name key among the missing part
// would read as unset. The bundle is well-formed; its names just are not all
// stated where this reads.
func readManifestValues(dir, manifest string) (map[string]any, error) {
	data, found, err := readBounded(dir, manifest)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s names %s, which is missing from the bundle; the bundle is incomplete",
			FileName, manifest))
	}
	var doc struct {
		Spec struct {
			Values     map[string]any `yaml:"values"`
			ValuesFrom []any          `yaml:"valuesFrom"`
		} `yaml:"spec"`
	}
	if unmarshalErr := yaml.Unmarshal(data, &doc); unmarshalErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("failed to parse %s", manifest), unmarshalErr)
	}
	if len(doc.Spec.ValuesFrom) > 0 {
		return nil, errors.New(errors.ErrCodeUnavailable, fmt.Sprintf(
			"%s takes values through spec.valuesFrom, where flux puts --dynamic paths, so the "+
				"object names it installed with are not all stated in the bundle", manifest))
	}
	if doc.Spec.Values == nil {
		return map[string]any{}, nil
	}
	return doc.Spec.Values, nil
}

// isHelmOpRelease reports whether r is a release of a --fleet-mode helmop
// bundle. The bundle says so itself: such a bundle records deployer fleet and
// names helmops.yaml as both its entrypoint and every release's manifest. The
// manifest's contents are not consulted, because argocd-helm records a Go
// template there that is not YAML, and a manifest that merely looks like a
// HelmOp must not override another deployer's values.yaml.
func isHelmOpRelease(info *BundleInfo, r *Release) bool {
	return info.Build.Deployer == string(config.DeployerFleet) &&
		r.Manifest != "" && r.Manifest == info.Layout.Entrypoint
}

// readHelmOpValues returns spec.helm.values of the HelmOp in r's manifest
// whose releaseName is r.Name.
//
// A HelmOp bundle still leaves values.yaml and cluster-values.yaml in each
// release folder, but Fleet never reads them: it installs the values inlined
// in the HelmOp, and that is the document the bundle README tells a user to
// edit. Unlike Argo's Application, which only points at values.yaml, the
// manifest is the live document here, so the folder files are never read.
// Reading them instead would hand inheritance the pre-edit values.
//
// Called only for a release isHelmOpRelease vouches for, so it fails closed: a
// missing manifest, one with no HelmOp, or one with none or two for r is an
// incomplete bundle, not a release that pinned nothing. A HelmOp that also
// takes values from spec.helm.valuesFrom, spec.helm.templateValues or a
// per-target helm block installs with values the manifest does not state, so
// it is reported as unreadable rather than read partially, like flux's
// valuesFrom.
func readHelmOpValues(dir string, r *Release) (map[string]any, error) {
	data, found, err := readBounded(dir, r.Manifest)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s names %s, which is missing from the bundle; the bundle is incomplete",
			FileName, r.Manifest))
	}

	sawHelmOp := false
	var values map[string]any
	matched := false
	dec := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var doc struct {
			Kind string `yaml:"kind"`
			Spec struct {
				Helm struct {
					ReleaseName    string         `yaml:"releaseName"`
					Values         map[string]any `yaml:"values"`
					ValuesFrom     []any          `yaml:"valuesFrom"`
					TemplateValues map[string]any `yaml:"templateValues"`
				} `yaml:"helm"`
				Targets []struct {
					Helm map[string]any `yaml:"helm"`
				} `yaml:"targets"`
			} `yaml:"spec"`
		}
		if decErr := dec.Decode(&doc); decErr != nil {
			if stderrors.Is(decErr, io.EOF) {
				break
			}
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("failed to parse %s", r.Manifest), decErr)
		}
		if doc.Kind != helmOpKind {
			continue
		}
		sawHelmOp = true
		if doc.Spec.Helm.ReleaseName != r.Name {
			continue
		}
		if matched {
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"%s holds more than one HelmOp for release %q; the bundle is malformed", r.Manifest, r.Name))
		}
		matched = true
		if source := unstatedHelmOpValues(doc.Spec.Helm.ValuesFrom, doc.Spec.Helm.TemplateValues, len(doc.Spec.Targets),
			func(i int) bool { return doc.Spec.Targets[i].Helm != nil }); source != "" {
			return nil, errors.New(errors.ErrCodeUnavailable, fmt.Sprintf(
				"the HelmOp for release %q in %s takes values through %s, so the object names it "+
					"installed with are not all stated in the bundle", r.Name, r.Manifest, source))
		}
		values = doc.Spec.Helm.Values
	}
	if !sawHelmOp {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s holds no HelmOp, but %s records a --fleet-mode helmop bundle; the bundle is incomplete",
			r.Manifest, FileName))
	}
	if !matched {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s holds no HelmOp for release %q; the bundle is incomplete", r.Manifest, r.Name))
	}
	if values == nil {
		return map[string]any{}, nil
	}
	return values, nil
}

// unstatedHelmOpValues names the first HelmOp field that supplies values the
// manifest does not state, or returns "" when there is none.
func unstatedHelmOpValues(valuesFrom []any, templateValues map[string]any, targets int, targetHasHelm func(int) bool) string {
	switch {
	case len(valuesFrom) > 0:
		return "spec.helm.valuesFrom"
	case len(templateValues) > 0:
		return "spec.helm.templateValues"
	}
	for i := 0; i < targets; i++ {
		if targetHasHelm(i) {
			return fmt.Sprintf("spec.targets[%d].helm", i)
		}
	}
	return ""
}

// readBounded opens dir/rel under the same guards as Read: lexically joined,
// regular files only, size-capped, and with no component below dir followed
// through a symlink.
//
// SafeJoin is lexical and O_NOFOLLOW guards only the final component, so a
// release directory that is itself a symlink — which git and OCI both preserve
// — would otherwise redirect the read outside the bundle. Each directory is
// therefore checked before the open. That narrows the window rather than
// closing it: a swap between the check and the open is not defended, which is
// acceptable for a bundle the caller already chose to read.
func readBounded(dir, rel string) ([]byte, bool, error) {
	path, joinErr := deployer.SafeJoin(dir, rel)
	if joinErr != nil {
		return nil, false, errors.PropagateOrWrap(joinErr, errors.ErrCodeInvalidRequest,
			"unsafe bundle values path")
	}
	if linkErr := rejectSymlinkedParents(dir, rel); linkErr != nil {
		return nil, false, linkErr
	}

	f, err := os.OpenFile( //nolint:gosec // path validated by SafeJoin
		path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if stderrors.Is(err, syscall.ELOOP) {
			return nil, false, errors.Wrap(errors.ErrCodeInvalidRequest,
				"refusing to follow file symlink "+path, err)
		}
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, errors.Wrap(errors.ErrCodeInternal, "failed to open bundle values", err)
	}
	defer func() { _ = f.Close() }()

	opened, err := f.Stat()
	if err != nil {
		return nil, false, errors.Wrap(errors.ErrCodeInternal, "failed to inspect opened bundle values", err)
	}
	if !opened.Mode().IsRegular() {
		return nil, false, errors.New(errors.ErrCodeInvalidRequest, "bundle values is not a regular file: "+path)
	}

	data, err := io.ReadAll(io.LimitReader(f, defaults.MaxBundleValuesBytes+1))
	if err != nil {
		return nil, false, errors.Wrap(errors.ErrCodeInternal, "failed to read bundle values", err)
	}
	if int64(len(data)) > defaults.MaxBundleValuesBytes {
		return nil, false, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("%s exceeds the %d-byte limit", rel, defaults.MaxBundleValuesBytes))
	}
	return data, true, nil
}

// ReadFile reads the file at rel inside the bundle at dir, confined as every
// read of a bundle's content is: rel must be local to dir, no directory on
// the way may be a symlink, the file itself is not followed if it is one, and
// only a regular file within the size limit is read. It reports false when
// there is no such file.
func ReadFile(dir, rel string) ([]byte, bool, error) {
	return readBounded(dir, rel)
}

// rejectSymlinkedParents refuses rel when any directory between dir and its
// final component is a symlink. dir itself is the caller's choice and is not
// checked. A directory that does not exist is left for the open to report,
// so absence keeps meaning absence.
func rejectSymlinkedParents(dir, rel string) error {
	segments := strings.Split(filepath.ToSlash(filepath.Clean(rel)), "/")
	current := dir
	for _, segment := range segments[:len(segments)-1] {
		current = filepath.Join(current, segment)
		info, err := os.Lstat(current)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return errors.Wrap(errors.ErrCodeInternal, "failed to inspect bundle directory "+current, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return errors.New(errors.ErrCodeInvalidRequest, "refusing to follow directory symlink "+current)
		}
	}
	return nil
}

// mergeValues layers src over dst the way Helm coalesces a second -f file:
// maps merge key by key, everything else replaces, and an explicit null
// removes the key.
func mergeValues(dst, src map[string]any) {
	for key, srcVal := range src {
		if srcVal == nil {
			delete(dst, key)
			continue
		}
		if srcMap, srcOK := srcVal.(map[string]any); srcOK {
			if dstMap, dstOK := dst[key].(map[string]any); dstOK {
				mergeValues(dstMap, srcMap)
				continue
			}
		}
		dst[key] = srcVal
	}
}
