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
		got, err := RendersNoObjects(t.Context(), replace(installerManifest, "kind: [\n"), ref)
		if got {
			t.Errorf("RendersNoObjects() = true, want false with the error")
		}
		errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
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
		{name: "list nested in a list", content: "kind: List\nitems:\n- {kind: List, items: []}\n", wantErr: "is itself a list"},
		{name: "text directly after a marker", content: "kind: ConfigMap\n---kind: Secret\n", wantErr: "has text directly after its"},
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
