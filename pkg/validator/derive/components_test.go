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

package derive

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
	v1 "aicr.run/pkg/validator/v1"
)

const (
	installerManifest = "components/gcp-driver-installer/manifests/nvidia-driver-installer.yaml"
	tuningManifest    = "components/nodewright-customizations/manifests/tuning-generic.yaml"
	aksPolicyManifest = "components/network-operator/manifests/nic-cluster-policy-aks.yaml"
)

func TestComponents(t *testing.T) {
	refs := []recipe.ComponentRef{
		{Name: "gpu-operator", ManifestFiles: []string{installerManifest}},
		{Name: gcpDriverInstallerComponent, ManifestFiles: []string{installerManifest}},
		{Name: draNodeLabelerComponent},
		{Name: nodewrightCustomizationsComponent, Namespace: "skyhook", ManifestFiles: []string{tuningManifest}},
		{Name: networkOperatorComponent, ManifestFiles: []string{aksPolicyManifest}},
	}

	got, err := Components(t.Context(), nil, refs)
	if err != nil {
		t.Fatalf("Components() error = %v", err)
	}

	if _, ok := got["gpu-operator"]; ok || len(got) != 4 {
		t.Errorf("Components() has entries %v, want only the four components the check derives from", keys(got))
	}
	if c := got[gcpDriverInstallerComponent]; !c.RendersNoObjects {
		t.Errorf("%s = %+v, want the default values to render no objects", gcpDriverInstallerComponent, c)
	}
	if c, ok := got[draNodeLabelerComponent]; !ok || c.RendersNoObjects {
		t.Errorf("%s = %+v, present %v; want an entry that keeps the assert for a ref without manifests", draNodeLabelerComponent, c, ok)
	}
	if c := got[nodewrightCustomizationsComponent]; !slices.Equal(c.NodewrightCRNames, []string{"tuning"}) {
		t.Errorf("%s CR names = %v, want [tuning]", nodewrightCustomizationsComponent, c.NodewrightCRNames)
	}
	if c := got[networkOperatorComponent]; len(c.RDMAFabricResources) == 0 {
		t.Errorf("%s = %+v, want the fabric resources of its NicClusterPolicy", networkOperatorComponent, c)
	}
}

func TestComponentsLeavesOutWhatTheCheckDoesNotEvaluate(t *testing.T) {
	tests := []struct {
		name string
		ref  recipe.ComponentRef
	}{
		{"disabled component", recipe.ComponentRef{Name: gcpDriverInstallerComponent,
			ManifestFiles: []string{"components/gcp-driver-installer/manifests/no-such-file.yaml"},
			Overrides:     map[string]any{"enabled": false}}},
		{"network-operator without a NicClusterPolicy", recipe.ComponentRef{Name: networkOperatorComponent,
			ManifestFiles: []string{"components/network-operator/manifests/talos-namespace.yaml"}}},
		{"component the check derives nothing from", recipe.ComponentRef{Name: "cert-manager"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Components(t.Context(), nil, []recipe.ComponentRef{tt.ref})
			if err != nil || len(got) != 0 {
				t.Errorf("Components() = %v, %v; want no entry and no error", got, err)
			}
		})
	}
}

// A result that cannot be derived is an error, never an absent entry that
// would read as nothing to check.
func TestComponentsFailsClosed(t *testing.T) {
	missing := "components/gcp-driver-installer/manifests/no-such-file.yaml"
	tests := []struct {
		name string
		ref  recipe.ComponentRef
	}{
		{"unreadable gated manifest", recipe.ComponentRef{Name: gcpDriverInstallerComponent, ManifestFiles: []string{missing}}},
		{"unreadable Nodewright manifest", recipe.ComponentRef{Name: nodewrightCustomizationsComponent, ManifestFiles: []string{missing}}},
		{"unreadable NicClusterPolicy", recipe.ComponentRef{Name: networkOperatorComponent,
			ManifestFiles: []string{"components/network-operator/manifests/nic-cluster-policy-missing.yaml"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Components(t.Context(), nil, []recipe.ComponentRef{tt.ref})
			errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
			if got != nil {
				t.Errorf("Components() = %v with an error, want nil", got)
			}
		})
	}

	t.Run("canceled context", func(t *testing.T) {
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := Components(canceled, nil, []recipe.ComponentRef{{Name: gcpDriverInstallerComponent, ManifestFiles: []string{installerManifest}}})
		errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)

		// A ref no derivation reads reaches only the loop's own guard.
		_, err = Components(canceled, nil, []recipe.ComponentRef{{Name: "cert-manager"}})
		errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
	})
}

// An operator's Ctrl-C during a derivation is reported as a cancellation,
// which the CLI maps to its own exit code, not as a timeout to retry.
func TestDerivationsReportCancellation(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	tests := map[string]func() error{
		"gated manifest": func() error {
			_, err := RendersNoObjects(canceled, nil, recipe.ComponentRef{Name: gcpDriverInstallerComponent, ManifestFiles: []string{installerManifest}})
			return err
		},
		"Nodewright manifest": func() error {
			_, err := NodewrightCRNames(canceled, nil, recipe.ComponentRef{Name: nodewrightCustomizationsComponent, ManifestFiles: []string{tuningManifest}})
			return err
		},
		"component manifest": func() error {
			_, err := RenderComponentManifest(canceled, nil, recipe.ComponentRef{Name: networkOperatorComponent}, aksPolicyManifest, "NicClusterPolicy")
			return err
		},
	}
	for name, derive := range tests {
		t.Run(name, func(t *testing.T) {
			errorstest.WantReportedCode(t, derive(), errors.ErrCodeCanceled)
		})
	}
}

// cancelingProvider cancels the caller's context during a read and fails the
// read, as a provider does when its context ends mid-read.
type cancelingProvider struct {
	recipe.DataProvider
	cancel context.CancelFunc
}

func (p *cancelingProvider) ReadFile(ctx context.Context, _ string) ([]byte, error) {
	p.cancel()
	return nil, ctx.Err()
}

// A read that fails because the context ended mid-derivation is reported as
// the interruption, not as a catalog that cannot be read.
func TestDerivationsReportCancellationDuringARead(t *testing.T) {
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	tests := map[string]func(context.Context, recipe.DataProvider) error{
		"gated manifest": func(ctx context.Context, dp recipe.DataProvider) error {
			_, err := RendersNoObjects(ctx, dp, recipe.ComponentRef{Name: gcpDriverInstallerComponent, ManifestFiles: []string{installerManifest}})
			return err
		},
		"Nodewright manifest": func(ctx context.Context, dp recipe.DataProvider) error {
			_, err := NodewrightCRNames(ctx, dp, recipe.ComponentRef{Name: nodewrightCustomizationsComponent, ManifestFiles: []string{tuningManifest}})
			return err
		},
		"component manifest": func(ctx context.Context, dp recipe.DataProvider) error {
			_, err := RenderComponentManifest(ctx, dp, recipe.ComponentRef{Name: networkOperatorComponent}, aksPolicyManifest, "NicClusterPolicy")
			return err
		},
	}
	for name, derive := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			errorstest.WantReportedCode(t, derive(ctx, &cancelingProvider{DataProvider: embedded, cancel: cancel}), errors.ErrCodeCanceled)
		})
	}
}

// replacingProvider serves content in place of one path of the wrapped
// provider, as a --data directory does over the embedded catalog.
type replacingProvider struct {
	recipe.DataProvider
	path    string
	content string
}

func (p *replacingProvider) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if path == p.path {
		return []byte(p.content), nil
	}
	return p.DataProvider.ReadFile(ctx, path)
}

// addingProvider serves files on top of another provider.
type addingProvider struct {
	recipe.DataProvider
	files map[string]string
}

func (p *addingProvider) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if content, ok := p.files[path]; ok {
		return []byte(content), nil
	}
	return p.DataProvider.ReadFile(ctx, path)
}

// Each derivation reads the provider it is given: a manifest the provider
// replaces changes the result the embedded catalog would give.
func TestDerivationsReadTheGivenProvider(t *testing.T) {
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	replace := func(path, content string) recipe.DataProvider {
		return &replacingProvider{DataProvider: embedded, path: path, content: content}
	}

	t.Run("gated manifest", func(t *testing.T) {
		ref := recipe.ComponentRef{Name: gcpDriverInstallerComponent, ManifestFiles: []string{installerManifest}}
		object := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: always-rendered\n"
		for _, tt := range []struct {
			name string
			dp   recipe.DataProvider
			want bool
		}{
			{"embedded", embedded, true},
			{"replaced", replace(installerManifest, object), false},
			// A list renders as one document but carries no objects.
			{"empty List", replace(installerManifest, "apiVersion: v1\nkind: List\nitems: []\n"), true},
			{"empty typed list", replace(installerManifest, "apiVersion: v1\nkind: ConfigMapList\nitems: []\n"), true},
			// Kubernetes decides list-ness by an items field, not the kind.
			{"List with null items", replace(installerManifest, "apiVersion: v1\nkind: List\nitems:\n"), true},
			{"empty items under another kind", replace(installerManifest, "apiVersion: example.com/v1\nkind: Bundle\nitems: []\n"), true},
			{"kind ending in List without items", replace(installerManifest,
				"apiVersion: example.com/v1\nkind: IPAllowList\nmetadata:\n  name: allow\n"), false},
			{"List with an object", replace(installerManifest,
				"apiVersion: v1\nkind: List\nitems:\n- apiVersion: v1\n  kind: ConfigMap\n  metadata:\n    name: listed\n"), false},
		} {
			got, err := RendersNoObjects(t.Context(), tt.dp, ref)
			if err != nil || got != tt.want {
				t.Errorf("%s: RendersNoObjects() = %v, %v; want %v", tt.name, got, err, tt.want)
			}
		}
	})

	// A render that does not decode is an error, never "renders nothing",
	// which would drop the component's health assertion.
	t.Run("gated manifest that does not decode", func(t *testing.T) {
		ref := recipe.ComponentRef{Name: gcpDriverInstallerComponent, ManifestFiles: []string{installerManifest}}
		for name, content := range map[string]string{
			"invalid YAML":               "kind: [\n",
			"scalar document":            "just a string\n",
			"items that are no sequence": "apiVersion: v1\nkind: List\nitems:\n  name: x\n",
		} {
			got, err := RendersNoObjects(t.Context(), replace(installerManifest, content), ref)
			if got {
				t.Errorf("%s: RendersNoObjects() = true, want false with the error", name)
			}
			errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
		}
	})

	t.Run("Nodewright manifest", func(t *testing.T) {
		ref := recipe.ComponentRef{Name: nodewrightCustomizationsComponent, Namespace: "skyhook", ManifestFiles: []string{tuningManifest}}
		renamed := "apiVersion: skyhook.nvidia.com/v1alpha1\nkind: Skyhook\nmetadata:\n  name: site-tuning\n"
		for _, tt := range []struct {
			name string
			dp   recipe.DataProvider
			want []string
		}{
			{"embedded", embedded, []string{"tuning"}},
			{"replaced", replace(tuningManifest, renamed), []string{"site-tuning"}},
		} {
			got, err := NodewrightCRNames(t.Context(), tt.dp, ref)
			if err != nil || !slices.Equal(got, tt.want) {
				t.Errorf("%s: NodewrightCRNames() = %v, %v; want %v", tt.name, got, err, tt.want)
			}
		}
	})

	t.Run("NicClusterPolicy manifest", func(t *testing.T) {
		ref := recipe.ComponentRef{Name: networkOperatorComponent, ManifestFiles: []string{aksPolicyManifest}}
		original, err := embedded.ReadFile(t.Context(), aksPolicyManifest)
		if err != nil {
			t.Fatal(err)
		}
		const shipped, renamed = "hca_shared_devices_a", "hca_site_devices"
		if !strings.Contains(string(original), shipped) {
			t.Fatalf("the AKS policy no longer names %s; update this test", shipped)
		}
		edited := replace(aksPolicyManifest, strings.ReplaceAll(string(original), shipped, renamed))
		for _, tt := range []struct {
			name string
			dp   recipe.DataProvider
			want string
		}{
			{"embedded", embedded, "rdma/" + shipped},
			{"replaced", edited, "rdma/" + renamed},
		} {
			got, err := RDMAFabricResources(t.Context(), tt.dp, ref, []recipe.ComponentRef{ref})
			if err != nil || !slices.Equal(got, []string{tt.want}) {
				t.Errorf("%s: RDMAFabricResources() = %v, %v; want [%s]", tt.name, got, err, tt.want)
			}
		}
	})
}

func keys(m map[string]v1.ComponentInputs) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// A component whose only manifest is a chart's notes deploys no object, so
// its gated assert is suppressed rather than failing on plain text.
func TestRendersNoObjectsIgnoresHelmNotes(t *testing.T) {
	dp := providertest.NewMap(map[string][]byte{
		"components/custom/manifests/NOTES.txt": []byte("Thank you for installing.\n"),
	})
	ref := recipe.ComponentRef{Name: "custom", Namespace: "apps",
		ManifestFiles: []string{"components/custom/manifests/NOTES.txt"}}
	got, err := RendersNoObjects(t.Context(), dp, ref)
	if err != nil || !got {
		t.Errorf("RendersNoObjects() = %v, %v; want true, nil", got, err)
	}
}

// TestDerivationsFailOnContentTheReaderRejects checks that content
// renderedObjects rejects fails every function that reads its objects, so it
// never reads as no object to check.
func TestDerivationsFailOnContentTheReaderRejects(t *testing.T) {
	const path = "components/custom/manifests/objects.yaml"
	tests := []struct {
		name    string
		content string
		wantErr string
	}{
		{"empty mapping", "{}\n", "names no kind"},
		{"null item in a generic List", "kind: List\nitems:\n- null\n", "has an item that names no kind"},
		{"list in a list", "kind: List\nitems:\n- {kind: List, items: []}\n", "is itself a list"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dp := providertest.NewMap(map[string][]byte{path: []byte(tt.content)})
			ref := recipe.ComponentRef{Name: "custom", Namespace: "apps", ManifestFiles: []string{path}}
			_, err := RendersNoObjects(t.Context(), dp, ref)
			errorstest.WantError(t, err, errors.ErrCodeInternal, tt.wantErr)
			_, err = NodewrightCRNames(t.Context(), dp, ref)
			errorstest.WantError(t, err, errors.ErrCodeInternal, tt.wantErr)
			_, err = SecondaryNetworks(t.Context(), dp, []recipe.ComponentRef{ref})
			errorstest.WantError(t, err, errors.ErrCodeInternal, tt.wantErr)
			_, err = nicClusterPolicyResources([]byte(tt.content))
			errorstest.WantError(t, err, errors.ErrCodeInternal, tt.wantErr)
			_, err = sriovNodePolicyResources([]byte(tt.content), SriovOperatorResourcePrefix)
			errorstest.WantError(t, err, errors.ErrCodeInternal, tt.wantErr)
		})
	}
}

// TestRenderedObjects checks that renderedObjects reads a document as the
// unstructured scheme decodes it, and fails on a list item that names no
// kind or is itself a list.
func TestRenderedObjects(t *testing.T) {
	t.Parallel()

	const (
		noKind     = "a rendered manifest document names no kind"
		itemNoKind = "a rendered list document has an item that names no kind"
		notDecoded = "failed to decode a rendered manifest document"
		nestedList = "a rendered list document has an item that is itself a list"
	)
	tests := []struct {
		name    string
		content string
		want    []map[string]any
		wantErr string
	}{
		{
			name:    "typed list item naming neither kind nor apiVersion takes the list's",
			content: "apiVersion: example.com/v1\nkind: NodeWrightList\nitems:\n- metadata: {name: a}\n",
			want: []map[string]any{{"apiVersion": "example.com/v1", "kind": "NodeWright",
				"metadata": map[string]any{"name": "a"}}},
		},
		{
			name:    "list item naming its own kind keeps it",
			content: "apiVersion: example.com/v1\nkind: NodeWrightList\nitems:\n- {kind: ConfigMap}\n",
			want:    []map[string]any{{"kind": "ConfigMap"}},
		},
		{
			name:    "list item naming only an apiVersion names no kind",
			content: "apiVersion: example.com/v1\nkind: NodeWrightList\nitems:\n- {apiVersion: v1}\n",
			wantErr: itemNoKind,
		},
		{
			name:    "list item whose kind is not a string beside an apiVersion names no kind",
			content: "apiVersion: example.com/v1\nkind: NodeWrightList\nitems:\n- {kind: 5, apiVersion: v1}\n",
			wantErr: itemNoKind,
		},
		{
			name:    "list item whose kind and apiVersion are not strings takes the list's",
			content: "apiVersion: example.com/v1\nkind: NodeWrightList\nitems:\n- {kind: true, apiVersion: 1}\n",
			want:    []map[string]any{{"apiVersion": "example.com/v1", "kind": "NodeWright"}},
		},
		{
			name:    "typed list whose apiVersion is not a string gives its items an empty one",
			content: "apiVersion: 1\nkind: NodeWrightList\nitems:\n- metadata: {name: a}\n",
			want: []map[string]any{{"apiVersion": "", "kind": "NodeWright",
				"metadata": map[string]any{"name": "a"}}},
		},
		{
			name:    "generic List item naming no kind",
			content: "apiVersion: v1\nkind: List\nitems:\n- metadata: {name: a}\n",
			wantErr: itemNoKind,
		},
		{
			name:    "null item in a typed list takes the list's kind and apiVersion",
			content: "apiVersion: example.com/v1\nkind: NodeWrightList\nitems:\n- null\n",
			want:    []map[string]any{{"apiVersion": "example.com/v1", "kind": "NodeWright"}},
		},
		{name: "null item in a generic List names no kind", content: "apiVersion: v1\nkind: List\nitems:\n- null\n", wantErr: itemNoKind},
		{
			name:    "JSON document",
			content: `{"kind": "List", "items": [{"kind": "NodeWright", "metadata": {"name": "a"}, "spec": {"n": 8}}]}`,
			want: []map[string]any{{"kind": "NodeWright", "metadata": map[string]any{"name": "a"},
				"spec": map[string]any{"n": int64(8)}}},
		},
		{name: "null items field lists nothing", content: "kind: List\nitems: null\n"},
		{name: "empty list", content: "kind: List\nitems: []\n"},
		{
			name:    "object with an items field is a list whatever its kind",
			content: "apiVersion: apps/v1\nkind: Deployment\nitems:\n- metadata: {name: a}\n",
			want: []map[string]any{{"apiVersion": "apps/v1", "kind": "Deployment",
				"metadata": map[string]any{"name": "a"}}},
		},
		{
			name:    "list kind without an items field is an object",
			content: "kind: NodeWrightList\nmetadata: {name: a}\n",
			want:    []map[string]any{{"kind": "NodeWrightList", "metadata": map[string]any{"name": "a"}}},
		},
		{
			name:    "list item whose items field is null is an object",
			content: "kind: List\nitems:\n- {kind: List, items: null}\n",
			want:    []map[string]any{{"kind": "List", "items": nil}},
		},
		{
			name:    "list item whose items field is not a sequence is an object",
			content: "kind: List\nitems:\n- {kind: List, items: {a: b}}\n",
			want:    []map[string]any{{"kind": "List", "items": map[string]any{"a": "b"}}},
		},
		{
			name:    "integers decode as int64 and dates as strings",
			content: "kind: X\nspec: {numVfs: 8, mtu: 1.5, date: 2026-12-08}\n",
			want: []map[string]any{{"kind": "X",
				"spec": map[string]any{"numVfs": int64(8), "mtu": 1.5, "date": "2026-12-08"}}},
		},
		{name: "empty, null and comment-only documents", content: "---\n# off\n---\nnull\n---\n"},
		{
			name:    "list nested in a list",
			content: "kind: List\nitems:\n- kind: List\n  items:\n  - {kind: NodeWright}\n",
			wantErr: nestedList,
		},
		{name: "empty list nested in a list", content: "kind: List\nitems:\n- {kind: List, items: []}\n", wantErr: nestedList},
		{
			name:    "typed list nested in a list",
			content: "kind: List\nitems:\n- kind: NodeWrightList\n  items:\n  - metadata: {name: a}\n",
			wantErr: nestedList,
		},
		{name: "items field that is not a sequence", content: "kind: List\nitems: {a: b}\n", wantErr: notDecoded},
		{name: "list item that is not an object", content: "kind: List\nitems:\n- 5\n", wantErr: notDecoded},
		{name: "document naming no kind", content: "metadata: {name: a}\n", wantErr: noKind},
		{name: "document whose kind is not a string", content: "kind: 5\nmetadata: {name: a}\n", wantErr: noKind},
		{
			name:    "document whose apiVersion does not parse",
			content: "apiVersion: a/b/c\nkind: ConfigMap\n",
			wantErr: "names no kind, or an apiVersion that does not parse",
		},
		{name: "empty mapping document", content: "{}\n", wantErr: noKind},
		{name: "document naming no kind after one that does", content: "kind: X\n---\n{}\n", wantErr: noKind},
		{name: "list naming no kind", content: "items:\n- {kind: NodeWright}\n", wantErr: noKind},
		{name: "scalar document", content: "just text\n", wantErr: notDecoded},
		{name: "invalid YAML", content: "kind: [unclosed\n", wantErr: "failed to parse a rendered manifest document"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := renderedObjects([]byte(tc.content))
			if tc.wantErr != "" {
				errorstest.WantError(t, err, errors.ErrCodeInternal, tc.wantErr)
				if got != nil {
					t.Errorf("objects = %v with an error, want none", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("renderedObjects() error = %v", err)
			}
			if (len(got) != 0 || len(tc.want) != 0) && !reflect.DeepEqual(got, tc.want) {
				t.Errorf("renderedObjects() = %#v, want %#v", got, tc.want)
			}
		})
	}
}
