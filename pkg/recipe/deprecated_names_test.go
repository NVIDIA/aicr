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

package recipe

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/deprecation"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/providertest"
)

// earlierAccelerator is the deprecated input spelling under test.
const earlierAccelerator = "vr200"

func TestParseAcceleratorAcceptsEarlierValue(t *testing.T) {
	reg := NewCriteriaRegistry()
	tests := []struct {
		name    string
		input   string
		want    CriteriaAcceleratorType
		wantErr bool
	}{
		{"current value", "vera-rubin-nvl72", CriteriaAcceleratorVeraRubinNVL72, false},
		{"earlier value", earlierAccelerator, CriteriaAcceleratorVeraRubinNVL72, false},
		{"earlier value, mixed case and padding", " VR200 ", CriteriaAcceleratorVeraRubinNVL72, false},
		{"a longer value sharing the prefix is not an alias", "vr2000", CriteriaAcceleratorAny, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := reg.ParseAccelerator(tt.input)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseAccelerator(%q) error = %v, wantErr %v", tt.input, err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("ParseAccelerator(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

// The earlier value is accepted but never listed: help text, completion and
// the generated schemas all read these lists.
func TestEarlierAcceleratorIsNotListed(t *testing.T) {
	if slices.Contains(GetCriteriaAcceleratorTypes(), earlierAccelerator) {
		t.Errorf("GetCriteriaAcceleratorTypes lists %q", earlierAccelerator)
	}
	store, err := LoadMetadataStoreFor(context.Background(), nil)
	if err != nil {
		t.Fatalf("LoadMetadataStoreFor: %v", err)
	}
	if len(store.Overlays) == 0 {
		t.Fatal("embedded catalog is empty; the checks below would pass vacuously")
	}
	if got := GetCriteriaRegistryFor(nil).AllAcceleratorTypes(); slices.Contains(got, earlierAccelerator) {
		t.Errorf("AllAcceleratorTypes lists %q: %v", earlierAccelerator, got)
	}
	for name, overlay := range store.Overlays {
		if _, renamed := CurrentRecipeName(name); renamed {
			t.Errorf("embedded overlay %q still carries the earlier name", name)
		}
		if overlay.Spec.Criteria != nil && string(overlay.Spec.Criteria.Accelerator) == earlierAccelerator {
			t.Errorf("embedded overlay %q still carries the earlier accelerator", name)
		}
	}
}

// An overlay written against an earlier release names the accelerator and
// its parent by the earlier spellings. It must join the store under the
// current ones, or it would neither match a query nor find its base.
func TestNormalizeDeprecatedOverlay(t *testing.T) {
	overlay := &RecipeMetadata{}
	overlay.Metadata.Name = "vr200-rke2-ubuntu-training-custom"
	overlay.Spec.Base = "vr200-rke2-ubuntu-training"
	overlay.Spec.Criteria = &Criteria{Service: CriteriaServiceRKE2, Accelerator: earlierAccelerator}

	normalizeDeprecatedOverlay(overlay, "custom.yaml")

	if got, want := overlay.Metadata.Name, "vera-rubin-nvl72-rke2-ubuntu-training-custom"; got != want {
		t.Errorf("metadata.name = %q, want %q", got, want)
	}
	if got, want := overlay.Spec.Base, "vera-rubin-nvl72-rke2-ubuntu-training"; got != want {
		t.Errorf("spec.base = %q, want %q", got, want)
	}
	if got := overlay.Spec.Criteria.Accelerator; got != CriteriaAcceleratorVeraRubinNVL72 {
		t.Errorf("criteria.accelerator = %q, want %q", got, CriteriaAcceleratorVeraRubinNVL72)
	}

	untouched := &RecipeMetadata{}
	untouched.Metadata.Name = "gb200-eks-ubuntu-training"
	untouched.Spec.Base = "eks"
	untouched.Spec.Criteria = &Criteria{Accelerator: CriteriaAcceleratorGB200}
	normalizeDeprecatedOverlay(untouched, "other.yaml")
	if untouched.Metadata.Name != "gb200-eks-ubuntu-training" || untouched.Spec.Base != "eks" ||
		untouched.Spec.Criteria.Accelerator != CriteriaAcceleratorGB200 {

		t.Errorf("an overlay with current names was rewritten: %+v", untouched)
	}
	normalizeDeprecatedOverlay(nil, "nil.yaml")
}

// A request spelled with the earlier value resolves the same recipe as the
// current value, and nothing in the result carries the earlier spelling.
func TestEarlierAcceleratorResolvesCurrentRecipe(t *testing.T) {
	reg := NewCriteriaRegistry()
	resolve := func(t *testing.T, accelerator string) *RecipeResult {
		t.Helper()
		parsed, err := reg.ParseAccelerator(accelerator)
		if err != nil {
			t.Fatalf("ParseAccelerator(%q): %v", accelerator, err)
		}
		criteria := NewCriteria()
		criteria.Service = CriteriaServiceRKE2
		criteria.Accelerator = parsed
		criteria.OS = CriteriaOSUbuntu
		criteria.Intent = CriteriaIntentTraining
		result, err := NewBuilder().BuildFromCriteria(context.Background(), criteria)
		if err != nil {
			t.Fatalf("BuildFromCriteria(%q): %v", accelerator, err)
		}
		return result
	}

	current := resolve(t, "vera-rubin-nvl72")
	earlier := resolve(t, earlierAccelerator)

	leaf := "vera-rubin-nvl72-rke2-ubuntu-training"
	if !slices.Contains(current.Metadata.AppliedOverlays, leaf) {
		t.Fatalf("current value applied %v, want it to include %q", current.Metadata.AppliedOverlays, leaf)
	}
	if !slices.Equal(earlier.Metadata.AppliedOverlays, current.Metadata.AppliedOverlays) {
		t.Errorf("earlier value applied %v, current value applied %v",
			earlier.Metadata.AppliedOverlays, current.Metadata.AppliedOverlays)
	}
	if earlier.Criteria.Accelerator != CriteriaAcceleratorVeraRubinNVL72 {
		t.Errorf("result criteria.accelerator = %q, want %q",
			earlier.Criteria.Accelerator, CriteriaAcceleratorVeraRubinNVL72)
	}
	for _, name := range earlier.Metadata.AppliedOverlays {
		if strings.HasPrefix(name, earlierAccelerator) {
			t.Errorf("result names overlay %q by the earlier spelling", name)
		}
	}
}

// A Go caller can build criteria from the deprecated constant and hand them
// straight to the builder, with no Parse function in between.
func TestBuilderAcceptsUnparsedEarlierAccelerator(t *testing.T) {
	criteria := NewCriteria()
	criteria.Service = CriteriaServiceRKE2
	criteria.Accelerator = CriteriaAcceleratorVR200
	criteria.OS = CriteriaOSUbuntu
	criteria.Intent = CriteriaIntentTraining

	result, err := NewBuilder().BuildFromCriteria(context.Background(), criteria)
	if err != nil {
		t.Fatalf("BuildFromCriteria with the deprecated constant: %v", err)
	}
	if !slices.Contains(result.Metadata.AppliedOverlays, "vera-rubin-nvl72-rke2-ubuntu-training") {
		t.Errorf("applied %v, want the Vera Rubin NVL72 training leaf", result.Metadata.AppliedOverlays)
	}
	if result.Criteria.Accelerator != CriteriaAcceleratorVeraRubinNVL72 {
		t.Errorf("result criteria.accelerator = %q, want %q", result.Criteria.Accelerator, CriteriaAcceleratorVeraRubinNVL72)
	}
}

func TestCriteriaNormalizeDeprecated(t *testing.T) {
	var nilCriteria *Criteria
	if _, deprecated := nilCriteria.NormalizeDeprecated(); deprecated {
		t.Error("nil criteria reported a deprecated value")
	}

	current := &Criteria{Accelerator: CriteriaAcceleratorH100}
	if _, deprecated := current.NormalizeDeprecated(); deprecated || current.Accelerator != CriteriaAcceleratorH100 {
		t.Errorf("current value was rewritten: %q, deprecated=%v", current.Accelerator, deprecated)
	}

	earlier := &Criteria{Accelerator: earlierAccelerator}
	notice, deprecated := earlier.NormalizeDeprecated()
	if !deprecated || earlier.Accelerator != CriteriaAcceleratorVeraRubinNVL72 {
		t.Fatalf("earlier value not rewritten: %q, deprecated=%v", earlier.Accelerator, deprecated)
	}
	if notice.RemovedIn != "v2.0.0" || !strings.Contains(notice.Replacement, "vera-rubin-nvl72") ||
		notice.Anchor != legacyAcceleratorAnchor {

		t.Errorf("notice = %+v, want removal in v2.0.0 naming the replacement and the docs entry", notice)
	}
}

// A --data directory written against an earlier release replaces an embedded
// leaf by shipping a file of the same name. The embedded file has since been
// renamed, so the external one must still win, not load beside it and lose.
func TestExternalOverlayNamedForEarlierValueReplacesEmbedded(t *testing.T) {
	ctx := context.Background()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	registry, err := embedded.ReadFile(ctx, RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	const leaf = "vera-rubin-nvl72-rke2-ubuntu-training"
	current, err := embedded.ReadFile(ctx, overlaysDir+leaf+".yaml")
	if err != nil {
		t.Fatalf("read embedded leaf: %v", err)
	}
	// Spell the file the way v1.4 shipped it, and move one constraint so the
	// external copy is distinguishable from the embedded one.
	const marker = ">= 9.99.0"
	earlier := strings.NewReplacer(
		"name: "+leaf, "name: vr200-rke2-ubuntu-training",
		"    accelerator: vera-rubin-nvl72\n", "    accelerator: "+earlierAccelerator+"\n",
	).Replace(string(current))
	lines := strings.Split(earlier, "\n")
	marked := false
	for i, line := range lines {
		if strings.Contains(line, "name: K8s.server.version") && i+1 < len(lines) {
			lines[i+1] = strings.Repeat(" ", len(lines[i+1])-len(strings.TrimLeft(lines[i+1], " "))) + `value: "` + marker + `"`
			marked = true
			break
		}
	}
	if !marked || !strings.Contains(earlier, "accelerator: "+earlierAccelerator) {
		t.Fatal("could not build the earlier-release overlay from the embedded leaf")
	}

	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: providertest.WriteDir(t, map[string][]byte{
			RegistryFileName: registry,
			overlaysDir + "vr200-rke2-ubuntu-training.yaml": []byte(strings.Join(lines, "\n")),
		}),
	})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	store, err := LoadMetadataStoreFor(ctx, provider)
	if err != nil {
		t.Fatalf("LoadMetadataStoreFor: %v", err)
	}

	if _, exists := store.Overlays["vr200-rke2-ubuntu-training"]; exists {
		t.Error("the overlay joined the store under its earlier name")
	}
	overlay, exists := store.GetRecipeByName(leaf)
	if !exists {
		t.Fatalf("overlay %q is missing from the store", leaf)
	}
	if got := store.OverlaySources[leaf]; got != CatalogSourceExternal {
		t.Errorf("overlay %q source = %q, want %q: the embedded file replaced the external one", leaf, got, CatalogSourceExternal)
	}
	found := false
	for _, constraint := range overlay.Spec.Constraints {
		if constraint.Name == "K8s.server.version" {
			found = true
			if constraint.Value != marker {
				t.Errorf("K8s.server.version = %q, want the external overlay's %q", constraint.Value, marker)
			}
		}
	}
	if !found {
		t.Error("the loaded overlay has no K8s.server.version constraint")
	}
}

func TestCurrentOverlayPath(t *testing.T) {
	tests := []struct {
		name        string
		path        string
		want        string
		wantRenamed bool
	}{
		{"earlier overlay file", "overlays/vr200-rke2-ubuntu-training.yaml", "overlays/vera-rubin-nvl72-rke2-ubuntu-training.yaml", true},
		{"current overlay file", "overlays/vera-rubin-nvl72-rke2-ubuntu-training.yaml", "overlays/vera-rubin-nvl72-rke2-ubuntu-training.yaml", false},
		{"another overlay", "overlays/gb200-eks-ubuntu-training.yaml", "overlays/gb200-eks-ubuntu-training.yaml", false},
		{"a file named for the bare value", "overlays/vr200.yaml", "overlays/vera-rubin-nvl72.yaml", true},
		{"a longer value sharing the prefix", "overlays/vr2000.yaml", "overlays/vr2000.yaml", false},
		{"outside overlays", "components/x/vr200-values.yaml", "components/x/vr200-values.yaml", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, renamed := currentOverlayPath(tt.path)
			if got != tt.want || renamed != tt.wantRenamed {
				t.Errorf("currentOverlayPath(%q) = %q, %v; want %q, %v", tt.path, got, renamed, tt.want, tt.wantRenamed)
			}
		})
	}
}

// Every renamed manifest still exists at its current path, and no longer at
// its earlier one, in the embedded catalog.
func TestRenamedManifestsExistAtCurrentPath(t *testing.T) {
	ctx := context.Background()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	if len(renamedManifests) == 0 {
		t.Fatal("no renamed manifests; this test would pass vacuously")
	}
	for earlier, current := range renamedManifests {
		if _, err := embedded.ReadFile(ctx, current); err != nil {
			t.Errorf("current path %s is not in the embedded catalog: %v", current, err)
		}
		// Read the filesystem itself: the provider falls back to the
		// current path for an earlier one.
		if _, err := GetEmbeddedFS().ReadFile(earlier); err == nil {
			t.Errorf("earlier path %s is still in the embedded catalog", earlier)
		}
	}
}

// A --data directory written against an earlier release replaces an embedded
// manifest by shipping a file at the path it had then. A recipe now names the
// manifest by its current path, and must still get the external copy.
func TestExternalManifestAtEarlierPathReplacesEmbedded(t *testing.T) {
	ctx := context.Background()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	registry, err := embedded.ReadFile(ctx, RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	const (
		earlier = "components/sriov-ib-networks/manifests/nvke-vr200.yaml"
		current = "components/sriov-ib-networks/manifests/nvke-vera-rubin-nvl72.yaml"
		marker  = "# site copy\n"
	)
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: providertest.WriteDir(t, map[string][]byte{
			RegistryFileName: registry,
			earlier:          []byte(marker),
		}),
	})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	got, err := provider.ReadFile(ctx, current)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", current, err)
	}
	if string(got) != marker {
		t.Errorf("ReadFile(%s) returned the embedded manifest, want the external copy", current)
	}
	if source := provider.Source(current); source != CatalogSourceExternal {
		t.Errorf("Source(%s) = %q, want %q", current, source, CatalogSourceExternal)
	}
	// A manifest that was not renamed still comes from the embedded catalog.
	const other = "components/network-operator/manifests/nic-cluster-policy-nvke-gb200.yaml"
	if source := provider.Source(other); source != CatalogSourceEmbedded {
		t.Errorf("Source(%s) = %q, want %q", other, source, CatalogSourceEmbedded)
	}
}

// An external catalog that carries one overlay under both spellings would
// otherwise keep whichever file the walk reached last.
func TestOverlayDefinedUnderBothSpellingsIsRejected(t *testing.T) {
	ctx := context.Background()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	registry, err := embedded.ReadFile(ctx, RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	overlay := func(name string) []byte {
		return []byte("kind: RecipeMetadata\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: " + name +
			"\nspec:\n  base: rke2\n  criteria:\n    service: rke2\n    accelerator: vera-rubin-nvl72\n    os: ubuntu\n    intent: training\n    platform: slurm\n")
	}
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: providertest.WriteDir(t, map[string][]byte{
			// File names of the site's own choosing: a pair named for the
			// two values is refused earlier, by the file names alone.
			RegistryFileName:            registry,
			overlaysDir + "site-a.yaml": overlay("vr200-site"),
			overlaysDir + "site-b.yaml": overlay("vera-rubin-nvl72-site"),
		}),
	})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	_, err = LoadMetadataStoreFor(ctx, provider)
	if err == nil {
		t.Fatal("a catalog defining one overlay under both spellings loaded without error")
	}
	for _, want := range []string{"site-a.yaml", "site-b.yaml", `"vera-rubin-nvl72-site"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}

// Callers share one criteria value between concurrent builds. The builder
// rewrites a deprecated value on its own copy: it neither changes the
// caller's value nor races with another build reading it.
func TestBuilderDoesNotModifySharedCriteria(t *testing.T) {
	shared := NewCriteria()
	shared.Service = CriteriaServiceRKE2
	shared.Accelerator = CriteriaAcceleratorVR200
	shared.OS = CriteriaOSUbuntu
	shared.Intent = CriteriaIntentTraining

	builder := NewBuilder()
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Go(func() {
			if _, err := builder.BuildFromCriteria(context.Background(), shared); err != nil {
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("BuildFromCriteria: %v", err)
	}
	if shared.Accelerator != CriteriaAcceleratorVR200 {
		t.Errorf("the caller's criteria.accelerator became %q", shared.Accelerator)
	}
}

// The captured catalog merges the external directory over the embedded one
// by path, so a file shipped under its earlier path has to stand for the
// current path.
func TestMergeCapturedCatalogEarlierPaths(t *testing.T) {
	const (
		earlierOverlay  = "overlays/vr200-rke2-ubuntu-training.yaml"
		currentOverlay  = "overlays/vera-rubin-nvl72-rke2-ubuntu-training.yaml"
		earlierManifest = "components/sriov-ib-networks/manifests/nvke-vr200.yaml"
		currentManifest = "components/sriov-ib-networks/manifests/nvke-vera-rubin-nvl72.yaml"
	)
	embedded := map[string][]byte{
		currentOverlay:  []byte("embedded overlay"),
		currentManifest: []byte("embedded manifest"),
	}

	t.Run("earlier paths replace the embedded files", func(t *testing.T) {
		external := map[string][]byte{
			earlierOverlay:  []byte("site overlay"),
			earlierManifest: []byte("site manifest"),
		}
		origins := map[string]string{}
		files, err := mergeCapturedCatalog(embedded, external, origins)
		if err != nil {
			t.Fatalf("mergeCapturedCatalog: %v", err)
		}
		for path, want := range map[string]string{currentOverlay: "site overlay", currentManifest: "site manifest"} {
			if got := string(files[path]); got != want {
				t.Errorf("%s = %q, want %q", path, got, want)
			}
			if origins[path] != sourceExternal {
				t.Errorf("%s origin = %q, want %q", path, origins[path], sourceExternal)
			}
		}
		for _, path := range []string{earlierOverlay, earlierManifest} {
			if _, present := files[path]; present {
				t.Errorf("%s is still in the merged catalog beside its current path", path)
			}
		}
		if len(external) != 2 {
			t.Errorf("the caller's external map was modified: %d entries", len(external))
		}
	})

	t.Run("a directory shipping both spellings keeps both", func(t *testing.T) {
		external := map[string][]byte{
			earlierOverlay: []byte("site overlay, earlier name"),
			currentOverlay: []byte("site overlay, current name"),
		}
		files, err := mergeCapturedCatalog(embedded, external, map[string]string{})
		if err != nil {
			t.Fatalf("mergeCapturedCatalog: %v", err)
		}
		if string(files[earlierOverlay]) != "site overlay, earlier name" || string(files[currentOverlay]) != "site overlay, current name" {
			t.Errorf("both external files should survive so the catalog load reports the duplicate: %q, %q",
				files[earlierOverlay], files[currentOverlay])
		}
	})
}

// The store's exported queries are reachable by a Go caller without the
// builder, so they accept the deprecated constant on their own and leave the
// caller's criteria as they were.
func TestStoreQueriesAcceptUnparsedEarlierAccelerator(t *testing.T) {
	ctx := context.Background()
	store, err := LoadMetadataStoreFor(ctx, nil)
	if err != nil {
		t.Fatalf("LoadMetadataStoreFor: %v", err)
	}
	criteria := func(accelerator CriteriaAcceleratorType) *Criteria {
		c := NewCriteria()
		c.Service = CriteriaServiceRKE2
		c.Accelerator = accelerator
		c.OS = CriteriaOSUbuntu
		c.Intent = CriteriaIntentTraining
		return c
	}
	earlier := criteria(CriteriaAcceleratorVR200)
	current := criteria(CriteriaAcceleratorVeraRubinNVL72)

	names := func(overlays []*RecipeMetadata) []string {
		out := make([]string, 0, len(overlays))
		for _, overlay := range overlays {
			out = append(out, overlay.Metadata.Name)
		}
		slices.Sort(out)
		return out
	}
	want := names(store.FindMatchingOverlays(current))
	if len(want) == 0 {
		t.Fatal("the current value matches no overlay; the comparison below would pass vacuously")
	}
	if got := names(store.FindMatchingOverlays(earlier)); !slices.Equal(got, want) {
		t.Errorf("FindMatchingOverlays(earlier) = %v, want %v", got, want)
	}

	result, err := store.BuildRecipeResult(ctx, earlier)
	if err != nil {
		t.Fatalf("BuildRecipeResult(earlier): %v", err)
	}
	if !slices.Contains(result.Metadata.AppliedOverlays, "vera-rubin-nvl72-rke2-ubuntu-training") {
		t.Errorf("BuildRecipeResult(earlier) applied %v", result.Metadata.AppliedOverlays)
	}

	passAll := func(Constraint) ConstraintEvalResult { return ConstraintEvalResult{Passed: true} }
	evaluated, err := store.BuildRecipeResultWithEvaluator(ctx, earlier, passAll)
	if err != nil {
		t.Fatalf("BuildRecipeResultWithEvaluator(earlier): %v", err)
	}
	if !slices.Contains(evaluated.Metadata.AppliedOverlays, "vera-rubin-nvl72-rke2-ubuntu-training") {
		t.Errorf("BuildRecipeResultWithEvaluator(earlier) applied %v", evaluated.Metadata.AppliedOverlays)
	}

	filter := &Criteria{Accelerator: CriteriaAcceleratorVR200}
	if got, wantCount := len(store.ListCatalog(filter)), len(store.ListCatalog(&Criteria{Accelerator: CriteriaAcceleratorVeraRubinNVL72})); got != wantCount || got == 0 {
		t.Errorf("ListCatalog(earlier) returned %d entries, want %d (non-zero)", got, wantCount)
	}

	if earlier.Accelerator != CriteriaAcceleratorVR200 || filter.Accelerator != CriteriaAcceleratorVR200 {
		t.Error("a store query changed the caller's criteria")
	}
}

// A manifest that was renamed is still read by the path it had before. That
// covers references that reach a provider without having been rewritten, such
// as a mixin or a recipe a Go caller decoded and adopted.
func TestRenamedManifestReadByEarlierPath(t *testing.T) {
	ctx := context.Background()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	for earlier, current := range renamedManifests {
		want, err := embedded.ReadFile(ctx, current)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", current, err)
		}
		got, err := embedded.ReadFile(ctx, earlier)
		if err != nil {
			t.Errorf("embedded ReadFile(%s): %v", earlier, err)
		} else if string(got) != string(want) {
			t.Errorf("embedded ReadFile(%s) did not return the renamed manifest", earlier)
		}
		captured := &ArtifactProvider{files: map[string][]byte{current: want}}
		if got, err := captured.ReadFile(ctx, earlier); err != nil || string(got) != string(want) {
			t.Errorf("captured ReadFile(%s) = %d bytes, %v; want the renamed manifest", earlier, len(got), err)
		}
		snapshot := &CatalogSnapshot{files: map[string][]byte{current: want}}
		if got, err := snapshot.ReadFile(ctx, earlier); err != nil || string(got) != string(want) {
			t.Errorf("snapshot ReadFile(%s) = %d bytes, %v; want the renamed manifest", earlier, len(got), err)
		}
	}
	if _, err := embedded.ReadFile(ctx, "components/sriov-ib-networks/manifests/no-such-file.yaml"); err == nil {
		t.Error("a path that was never a manifest was read")
	}
}

// An overlay renamed with its accelerator value is still found by the name it
// had before, the way a Go caller holding that name would look it up.
func TestGetRecipeByEarlierName(t *testing.T) {
	store, err := LoadMetadataStoreFor(context.Background(), nil)
	if err != nil {
		t.Fatalf("LoadMetadataStoreFor: %v", err)
	}
	current, ok := store.GetRecipeByName("vera-rubin-nvl72-rke2-ubuntu-training")
	if !ok {
		t.Fatal("the current name is not in the store")
	}
	earlier, ok := store.GetRecipeByName("vr200-rke2-ubuntu-training")
	if !ok || earlier != current {
		t.Errorf("GetRecipeByName(earlier name) = %v, %v; want the renamed overlay", earlier, ok)
	}
	if _, ok := store.GetRecipeByName("vr200-no-such-overlay"); ok {
		t.Error("an earlier-style name with no overlay behind it was found")
	}
}

// An overlay or mixin written against an earlier release names a manifest by
// its earlier path and sets the tuning accelerator to the earlier value. Both
// are rewritten when it loads: the first so a manifest named twice is not
// rendered twice, the second so a fresh recipe carries the current value.
func TestNormalizeDeprecatedComponentRefs(t *testing.T) {
	refs := []ComponentRef{
		{
			Name:          "network-operator",
			ManifestFiles: []string{"components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml"},
		},
		{
			Name:      nodewrightCustomizationsComponent,
			Overrides: map[string]any{"service": "rke2", "accelerator": earlierAccelerator},
		},
		{
			// The same key on another component is not the tuning accelerator.
			Name:      "some-other-component",
			Overrides: map[string]any{"accelerator": earlierAccelerator},
		},
		{Name: nodewrightCustomizationsComponent + "-none"},
	}
	normalizeDeprecatedComponentRefs(refs, "mixin.yaml")

	if got, want := refs[0].ManifestFiles[0], "components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"; got != want {
		t.Errorf("manifestFiles[0] = %q, want %q", got, want)
	}
	if got := refs[1].Overrides["accelerator"]; got != string(CriteriaAcceleratorVeraRubinNVL72) {
		t.Errorf("nodewright-customizations accelerator = %v, want the current value", got)
	}
	if got := refs[1].Overrides["service"]; got != "rke2" {
		t.Errorf("another override was changed: service = %v", got)
	}
	if got := refs[2].Overrides["accelerator"]; got != earlierAccelerator {
		t.Errorf("an unrelated component's override was rewritten to %v", got)
	}
}

// The external directory can ship a renamed manifest under either path, and a
// recipe can ask for it by either. Whichever it ships wins over the embedded
// copy, and in external-only mode a request for the other path still finds it.
func TestExternalManifestWinsUnderEitherSpelling(t *testing.T) {
	ctx := context.Background()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	registry, err := embedded.ReadFile(ctx, RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	const (
		earlier = "components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml"
		current = "components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"
		marker  = "# site copy\n"
	)
	for _, shipped := range []string{earlier, current} {
		for _, externalOnly := range []bool{false, true} {
			provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
				ExternalOnly: externalOnly,
				ExternalDir: providertest.WriteDir(t, map[string][]byte{
					RegistryFileName: registry,
					shipped:          []byte(marker),
				}),
			})
			if err != nil {
				t.Fatalf("NewLayeredDataProvider: %v", err)
			}
			for _, asked := range []string{earlier, current} {
				got, err := provider.ReadFile(ctx, asked)
				if err != nil {
					t.Errorf("shipped %s, externalOnly=%v: ReadFile(%s): %v", shipped, externalOnly, asked, err)
					continue
				}
				if string(got) != marker {
					t.Errorf("shipped %s, externalOnly=%v: ReadFile(%s) returned the embedded manifest", shipped, externalOnly, asked)
				}
			}
		}
	}
}

// A directory that ships one manifest under both its earlier and its current
// path is refused: the paths name one manifest, so which file a recipe read
// would depend on the spelling it carried.
func TestExternalManifestUnderBothPathsIsRejected(t *testing.T) {
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	registry, err := embedded.ReadFile(t.Context(), RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	const (
		earlier = "components/sriov-ib-networks/manifests/nvke-vr200.yaml"
		current = "components/sriov-ib-networks/manifests/nvke-vera-rubin-nvl72.yaml"
	)
	_, err = NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: providertest.WriteDir(t, map[string][]byte{
			RegistryFileName: registry,
			earlier:          []byte("# earlier\n"),
			current:          []byte("# current\n"),
		}),
	})
	if err == nil {
		t.Fatal("a directory shipping one manifest under both paths was accepted")
	}
	for _, want := range []string{earlier, current} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}

// An overlay written against an earlier release can name the earlier value
// in a profile declaration's tuning override and in a benchmark profile
// constraint. Both are rewritten at load, so a fresh recipe carries neither
// and a profile that owns the tuning accelerator agrees with the recipe.
func TestNormalizeDeprecatedOverlayProfileAndBenchmark(t *testing.T) {
	overlay := &RecipeMetadata{}
	overlay.Metadata.Name = "site-rke2-training"
	overlay.Spec.Criteria = &Criteria{Service: CriteriaServiceRKE2, Accelerator: CriteriaAcceleratorVeraRubinNVL72}
	overlay.Spec.Profile = &ProfileDeclaration{
		Name:    "tuning",
		Default: "on",
		Values: map[string]ProfileValue{
			"on": {ComponentRefs: []ProfileComponentRef{{
				Name:      nodewrightCustomizationsComponent,
				Overrides: map[string]any{"accelerator": earlierAccelerator},
			}}},
		},
	}
	overlay.Spec.Validation = &ValidationConfig{Performance: &ValidationPhase{Constraints: []Constraint{
		{Name: benchmarkProfileConstraint, Value: earlierAccelerator + "/rke2"},
		{Name: "nccl-all-reduce-bw", Value: ">= 600"},
	}}}

	normalizeDeprecatedOverlay(overlay, "site.yaml")

	if got := overlay.Spec.Profile.Values["on"].ComponentRefs[0].Overrides["accelerator"]; got != string(CriteriaAcceleratorVeraRubinNVL72) {
		t.Errorf("profile tuning accelerator = %v, want the current value", got)
	}
	constraints := overlay.Spec.Validation.Performance.Constraints
	if got, want := constraints[0].Value, "vera-rubin-nvl72/rke2"; got != want {
		t.Errorf("benchmark profile = %q, want %q", got, want)
	}
	if got := constraints[1].Value; got != ">= 600" {
		t.Errorf("another constraint was rewritten to %q", got)
	}
}

// ResolveTunedAccelerator rewrites only the tuning component's accelerator,
// and only a value whose profile name differs.
func TestResolveTunedAccelerator(t *testing.T) {
	tests := []struct {
		name      string
		component string
		values    map[string]any
		want      any
	}{
		{"Vera Rubin NVL72", nodewrightCustomizationsComponent, map[string]any{"accelerator": "vera-rubin-nvl72"}, "vr200"},
		{"the profile name itself", nodewrightCustomizationsComponent, map[string]any{"accelerator": "vr200"}, "vr200"},
		{"another accelerator", nodewrightCustomizationsComponent, map[string]any{"accelerator": "gb300"}, "gb300"},
		{"padded profile name from a values file", nodewrightCustomizationsComponent, map[string]any{"accelerator": " vr200 "}, "vr200"},
		{"padded current value", nodewrightCustomizationsComponent, map[string]any{"accelerator": " Vera-Rubin-NVL72 "}, "vr200"},
		{"not a string", nodewrightCustomizationsComponent, map[string]any{"accelerator": 7}, 7},
		{"another component", "gpu-operator", map[string]any{"accelerator": "vera-rubin-nvl72"}, "vera-rubin-nvl72"},
		{"no values", nodewrightCustomizationsComponent, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ResolveTunedAccelerator(tt.component, tt.values)
			if got := tt.values["accelerator"]; got != tt.want {
				t.Errorf("accelerator = %v, want %v", got, tt.want)
			}
		})
	}
}

// A value query returns what a caller deploys, so the tuning accelerator
// comes back as the profile name the tuning package publishes while the
// recipe's criteria keep the AICR value.
func TestHydrateResultTunedAccelerator(t *testing.T) {
	criteria := NewCriteria()
	criteria.Service = CriteriaServiceRKE2
	criteria.Accelerator = CriteriaAcceleratorVeraRubinNVL72
	criteria.OS = CriteriaOSUbuntu
	criteria.Intent = CriteriaIntentTraining
	result, err := NewBuilder().BuildFromCriteria(context.Background(), criteria)
	if err != nil {
		t.Fatalf("BuildFromCriteria: %v", err)
	}
	hydrated, err := HydrateResultWithContext(context.Background(), result)
	if err != nil {
		t.Fatalf("HydrateResultWithContext: %v", err)
	}
	components, ok := hydrated["components"].(map[string]any)
	if !ok {
		t.Fatalf("components is %T", hydrated["components"])
	}
	tuning, ok := components[nodewrightCustomizationsComponent].(map[string]any)
	if !ok {
		t.Fatalf("no %s component in the hydrated recipe", nodewrightCustomizationsComponent)
	}
	values, ok := tuning["values"].(map[string]any)
	if !ok {
		t.Fatalf("values is %T", tuning["values"])
	}
	if got := values["accelerator"]; got != "vr200" {
		t.Errorf("queried tuning accelerator = %v, want the profile name nvidia-tuned publishes", got)
	}
	if result.Criteria.Accelerator != CriteriaAcceleratorVeraRubinNVL72 {
		t.Errorf("the recipe's criteria changed to %q", result.Criteria.Accelerator)
	}
}

// A mixin in a --data directory that names a manifest by its earlier path is
// rewritten as the catalog loads, before component references merge.
func TestExternalMixinManifestPathIsRewrittenAtLoad(t *testing.T) {
	ctx := context.Background()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	registry, err := embedded.ReadFile(ctx, RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	const mixin = `kind: RecipeMixin
apiVersion: aicr.run/v1beta1
metadata:
  name: site-nic-policy
spec:
  componentRefs:
    - name: network-operator
      type: Helm
      manifestFiles:
        - components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml
`
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: providertest.WriteDir(t, map[string][]byte{
			RegistryFileName:              registry,
			"mixins/site-nic-policy.yaml": []byte(mixin),
		}),
	})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	store, err := LoadMetadataStoreFor(ctx, provider)
	if err != nil {
		t.Fatalf("LoadMetadataStoreFor: %v", err)
	}
	loaded, ok := store.Mixins["site-nic-policy"]
	if !ok {
		t.Fatal("the external mixin did not load")
	}
	if got, want := loaded.Spec.ComponentRefs[0].ManifestFiles[0], "components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"; got != want {
		t.Errorf("mixin manifestFiles[0] = %q, want %q", got, want)
	}
}

// An overlay file written against an earlier release and passed directly as a
// recipe is hydrated under the current names.
func TestLoadFromFileEarlierOverlay(t *testing.T) {
	const overlay = `kind: RecipeMetadata
apiVersion: aicr.run/v1beta1
metadata:
  name: vr200-rke2-ubuntu-training
spec:
  base: rke2-training
  criteria:
    service: rke2
    accelerator: vr200
    os: ubuntu
    intent: training
`
	path := filepath.Join(t.TempDir(), "overlay.yaml")
	if err := os.WriteFile(path, []byte(overlay), 0o600); err != nil {
		t.Fatalf("write overlay: %v", err)
	}
	result, err := LoadFromFileWithProvider(context.Background(), path, "", "test", nil)
	if err != nil {
		t.Fatalf("LoadFromFileWithProvider: %v", err)
	}
	if result.Criteria.Accelerator != CriteriaAcceleratorVeraRubinNVL72 {
		t.Errorf("criteria.accelerator = %q, want %q", result.Criteria.Accelerator, CriteriaAcceleratorVeraRubinNVL72)
	}
	if !slices.Contains(result.Metadata.AppliedOverlays, "vera-rubin-nvl72-rke2-ubuntu-training") {
		t.Errorf("applied %v, want the Vera Rubin NVL72 training leaf", result.Metadata.AppliedOverlays)
	}
}

// A value override can still spell the tuning accelerator the earlier way.
// It is brought to the current value for the profile locks, which compare
// what the recipe and its profile declare, and then turned into the value
// that is deployed. Both spellings end as the same deployed value.
func TestTunedAcceleratorAroundTheProfileLock(t *testing.T) {
	for _, given := range []string{"vr200", " VR200 ", "vera-rubin-nvl72"} {
		values := map[string]any{"accelerator": given}

		CanonicalTunedAccelerator(nodewrightCustomizationsComponent, values)
		if got := values["accelerator"]; got != string(CriteriaAcceleratorVeraRubinNVL72) {
			t.Errorf("given %q: value compared by the locks = %v, want the current AICR value", given, got)
		}
		ResolveTunedAccelerator(nodewrightCustomizationsComponent, values)
		if got := values["accelerator"]; got != "vr200" {
			t.Errorf("given %q: deployed value = %v, want the profile name nvidia-tuned publishes", given, got)
		}
	}

	other := map[string]any{"accelerator": "vr200"}
	CanonicalTunedAccelerator("gpu-operator", other)
	if other["accelerator"] != "vr200" {
		t.Errorf("another component's value was rewritten to %v", other["accelerator"])
	}
	unrelated := map[string]any{"accelerator": "gb300"}
	CanonicalTunedAccelerator(nodewrightCustomizationsComponent, unrelated)
	if unrelated["accelerator"] != "gb300" {
		t.Errorf("another accelerator was rewritten to %v", unrelated["accelerator"])
	}
}

// An overlay or mixin that names one renamed manifest by both paths named two
// files to the release it was written for. It is rejected, not reduced to
// one reference.
func TestRenamedManifestNamedTwiceInComponentRefs(t *testing.T) {
	const (
		earlier = "components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml"
		current = "components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"
		other   = "components/network-operator/manifests/other.yaml"
	)
	tests := []struct {
		name    string
		refs    []ComponentRef
		wantErr bool
	}{
		{"the earlier path only", []ComponentRef{{Name: "network-operator", ManifestFiles: []string{earlier, other}}}, false},
		{"the current path only", []ComponentRef{{Name: "network-operator", ManifestFiles: []string{current, other, other}}}, false},
		{"both paths in one list", []ComponentRef{{Name: "network-operator", ManifestFiles: []string{earlier, other, current}}}, true},
		{"both paths, one written with a leading ./", []ComponentRef{{Name: "network-operator", ManifestFiles: []string{"./" + earlier, current}}}, true},
		{"both paths across lists", []ComponentRef{{Name: "network-operator", ManifestFiles: []string{earlier}, PreManifestFiles: []string{current}}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := renamedManifestNamedTwice(tt.refs, "mixin.yaml")
			if (err != nil) != tt.wantErr {
				t.Fatalf("renamedManifestNamedTwice() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "mixin.yaml") {
				t.Errorf("error %q does not name its source", err)
			}
		})
	}
}

func TestCurrentRecipeName(t *testing.T) {
	tests := []struct {
		name        string
		given       string
		want        string
		wantRenamed bool
	}{
		{"leaf overlay", "vr200-rke2-ubuntu-training", "vera-rubin-nvl72-rke2-ubuntu-training", true},
		{"dashboard segment", "vr200-ubuntu", "vera-rubin-nvl72-ubuntu", true},
		{"accelerator alone", "vr200", "vera-rubin-nvl72", true},
		{"already current", "vera-rubin-nvl72-rke2-ubuntu-training", "vera-rubin-nvl72-rke2-ubuntu-training", false},
		{"another accelerator", "gb200-eks-ubuntu-training", "gb200-eks-ubuntu-training", false},
		{"prefix of a longer value", "vr2000-rke2", "vr2000-rke2", false},
		{"not a leading segment", "rke2-vr200", "rke2-vr200", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, renamed := CurrentRecipeName(tt.given)
			if got != tt.want || renamed != tt.wantRenamed {
				t.Errorf("CurrentRecipeName(%q) = %q, %v; want %q, %v", tt.given, got, renamed, tt.want, tt.wantRenamed)
			}
		})
	}
}

// earlierRecipe returns a recipe as an earlier release wrote it, with every
// kind of earlier spelling a recipe can carry.
func earlierRecipe() *RecipeResult {
	r := &RecipeResult{Criteria: &Criteria{Service: CriteriaServiceRKE2, Accelerator: earlierAccelerator}}
	r.Metadata.AppliedOverlays = []string{"base", "vr200-rke2-ubuntu-training"}
	r.Metadata.ExcludedOverlays = []ExcludedOverlay{{Name: "vr200-rke2-site-gate"}}
	r.Metadata.ConstraintWarnings = []ConstraintWarning{{Overlay: "vr200-rke2-site-gate", Constraint: "K8s.server.version"}}
	r.ComponentRefs = []ComponentRef{
		{
			Name:             "network-operator",
			ManifestFiles:    []string{"components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml", "components/network-operator/manifests/other.yaml"},
			PreManifestFiles: []string{"components/sriov-ib-networks/manifests/nvke-vr200.yaml"},
		},
		{Name: nodewrightCustomizationsComponent, Overrides: map[string]any{"service": "rke2", "accelerator": " vr200 "}},
		{Name: "another-component", Overrides: map[string]any{"accelerator": earlierAccelerator}},
	}
	r.Validation = &ValidationConfig{Performance: &ValidationPhase{Constraints: []Constraint{
		{Name: "nccl-all-reduce-bw", Value: ">= 600"},
		{Name: benchmarkProfileConstraint, Value: "vr200/rke2"},
	}}}
	return r
}

// A recipe an earlier release wrote is announced and left exactly as it was
// written. Its digest identifies that content, so nothing may be rewritten.
func TestDeprecatedNoticeLeavesTheRecipeAsWritten(t *testing.T) {
	loaded := earlierRecipe()
	before, err := yaml.Marshal(loaded)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	notice, deprecated := loaded.DeprecatedNotice()
	if !deprecated {
		t.Fatal("a recipe written by an earlier release was not announced")
	}
	if notice.RemovedIn != "v2.0.0" || !strings.Contains(notice.Replacement, "vera-rubin-nvl72") {
		t.Errorf("notice = %+v, want removal in v2.0.0 naming the replacement", notice)
	}
	after, err := yaml.Marshal(loaded)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(before) != string(after) {
		t.Errorf("DeprecatedNotice changed the recipe:\nbefore:\n%s\nafter:\n%s", before, after)
	}

	var nilRecipe *RecipeResult
	if _, deprecated := nilRecipe.DeprecatedNotice(); deprecated {
		t.Error("a nil recipe reported an earlier spelling")
	}
	current := &RecipeResult{Criteria: &Criteria{Accelerator: CriteriaAcceleratorVeraRubinNVL72}}
	current.Metadata.AppliedOverlays = []string{"base", "vera-rubin-nvl72-rke2-ubuntu-training"}
	if _, deprecated := current.DeprecatedNotice(); deprecated {
		t.Error("a recipe with current spellings was announced")
	}
}

// Each kind of earlier spelling is announced on its own, so a recipe migrated
// only in part is not consumed silently.
func TestDeprecatedNoticeFindsEachSpelling(t *testing.T) {
	current := func() *RecipeResult {
		return &RecipeResult{Criteria: &Criteria{Accelerator: CriteriaAcceleratorVeraRubinNVL72}}
	}
	tests := []struct {
		name string
		set  func(*RecipeResult)
		want string
	}{
		{"applied overlay", func(r *RecipeResult) { r.Metadata.AppliedOverlays = []string{"vr200-rke2-ubuntu-training"} }, "vr200-rke2-ubuntu-training"},
		{"excluded overlay", func(r *RecipeResult) { r.Metadata.ExcludedOverlays = []ExcludedOverlay{{Name: "vr200-rke2-site-gate"}} }, "vr200-rke2-site-gate"},
		{"constraint warning", func(r *RecipeResult) {
			r.Metadata.ConstraintWarnings = []ConstraintWarning{{Overlay: "vr200-rke2-site-gate"}}
		}, "vr200-rke2-site-gate"},
		{"manifest path", func(r *RecipeResult) {
			r.ComponentRefs = []ComponentRef{{Name: "x", ManifestFiles: []string{"components/sriov-ib-networks/manifests/nvke-vr200.yaml"}}}
		}, "nvke-vr200.yaml"},
		{"pre-manifest path", func(r *RecipeResult) {
			r.ComponentRefs = []ComponentRef{{Name: "x", PreManifestFiles: []string{"components/sriov-ib-networks/manifests/nvke-vr200.yaml"}}}
		}, "nvke-vr200.yaml"},
		{"tuning accelerator", func(r *RecipeResult) {
			r.ComponentRefs = []ComponentRef{{Name: nodewrightCustomizationsComponent, Overrides: map[string]any{"accelerator": " VR200 "}}}
		}, "vr200"},
		{"benchmark profile", func(r *RecipeResult) {
			r.Validation = &ValidationConfig{Performance: &ValidationPhase{Constraints: []Constraint{{Name: benchmarkProfileConstraint, Value: "vr200/rke2"}}}}
		}, "vr200/rke2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := current()
			tt.set(r)
			notice, deprecated := r.DeprecatedNotice()
			if !deprecated {
				t.Fatal("the earlier spelling was not announced")
			}
			// The subject does not quote the recipe. Notices are kept by
			// subject for the life of the process, and a recipe posted to
			// the server is written by whoever posts it.
			if strings.Contains(notice.Subject, tt.want) || strings.Contains(notice.Replacement, tt.want) {
				t.Errorf("the notice %q quotes %q from the recipe", notice.Message(), tt.want)
			}
			if earlier, found := r.earlierSpelling(); !found || !strings.Contains(earlier, tt.want) {
				t.Errorf("the earlier spelling found is %q, want %q", earlier, tt.want)
			}
			first, _ := current().withEarlierOverlay().DeprecatedNotice()
			if notice.Subject != first.Subject {
				t.Errorf("subject %q differs from %q for another spelling", notice.Subject, first.Subject)
			}
		})
	}
}

// withEarlierOverlay returns r with one overlay name from an earlier release.
func (r *RecipeResult) withEarlierOverlay() *RecipeResult {
	r.Metadata.AppliedOverlays = []string{"vr200-anything-" + r.Kind}
	return r
}

// A recipe used as the source of a new resolution is read with the current
// spellings throughout, since its values flow into a recipe AICR emits.
func TestRecipeResultNormalizeDeprecated(t *testing.T) {
	source := earlierRecipe()
	if !source.NormalizeDeprecated() {
		t.Fatal("the earlier spellings were not rewritten")
	}
	out, err := yaml.Marshal(source)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// The one earlier value left is the override of a component that is not
	// the tuning component, which is not an accelerator AICR knows about.
	if got := strings.Count(strings.ToLower(string(out)), "vr200"); got != 1 {
		t.Errorf("the normalized recipe still holds %d earlier spellings, want 1:\n%s", got, out)
	}
	if source.ComponentRefs[2].Overrides["accelerator"] != earlierAccelerator {
		t.Errorf("another component's override was rewritten: %v", source.ComponentRefs[2].Overrides["accelerator"])
	}
	if got := source.ComponentRefs[1].Overrides["accelerator"]; got != string(CriteriaAcceleratorVeraRubinNVL72) {
		t.Errorf("tuning accelerator = %q, want the current value", got)
	}
	if got := source.ComponentRefs[0].ManifestFiles[1]; got != "components/network-operator/manifests/other.yaml" {
		t.Errorf("an unrelated manifest path was rewritten to %q", got)
	}
	if source.NormalizeDeprecated() {
		t.Error("a recipe already normalized was reported as rewritten")
	}
	var nilRecipe *RecipeResult
	if nilRecipe.NormalizeDeprecated() {
		t.Error("a nil recipe reported an earlier spelling")
	}
}

// The allowlist is expressed in current values. Criteria from a recipe an
// earlier release wrote still carry the earlier one, and must be admitted
// without being changed.
func TestAllowListAdmitsEarlierCriteria(t *testing.T) {
	allow := &AllowLists{Accelerators: []CriteriaAcceleratorType{CriteriaAcceleratorVeraRubinNVL72}}
	earlier := &Criteria{Accelerator: CriteriaAcceleratorVR200}
	if err := allow.ValidateCriteria(earlier); err != nil {
		t.Errorf("criteria with the earlier value were rejected: %v", err)
	}
	if earlier.Accelerator != CriteriaAcceleratorVR200 {
		t.Errorf("the check changed the criteria to %q", earlier.Accelerator)
	}
	if err := allow.ValidateCriteria(&Criteria{Accelerator: CriteriaAcceleratorH100}); err == nil {
		t.Error("an accelerator outside the allowlist was admitted")
	}

	// An allowlist a Go caller built with the deprecated constant admits
	// both spellings too.
	earlierList := &AllowLists{Accelerators: []CriteriaAcceleratorType{CriteriaAcceleratorVR200}}
	for _, accelerator := range []CriteriaAcceleratorType{CriteriaAcceleratorVR200, CriteriaAcceleratorVeraRubinNVL72} {
		if err := earlierList.ValidateCriteria(&Criteria{Accelerator: accelerator}); err != nil {
			t.Errorf("an allowlist naming the earlier value rejected %q: %v", accelerator, err)
		}
	}
	if err := earlierList.ValidateCriteria(&Criteria{Accelerator: CriteriaAcceleratorH100}); err == nil {
		t.Error("an allowlist naming the earlier value admitted another accelerator")
	}
}

// A reference the catalog reads as a renamed manifest is one, however it is
// written: it is renamed, and it counts as a listing.
func TestRenamedManifestWrittenWithDotSlash(t *testing.T) {
	const (
		earlier = "components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml"
		current = "components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"
	)
	written := []string{"./" + earlier, "components//network-operator/manifests/../manifests/nic-cluster-policy-nvke-vr200.yaml"}
	for _, file := range written {
		if got := CurrentManifestPaths([]string{file}, nil); got[0] != current {
			t.Errorf("CurrentManifestPaths(%q) = %q, want %q", file, got[0], current)
		}
		refs := []ComponentRef{{Name: "network-operator", ManifestFiles: []string{file}}}
		if !listsManifest(refs, earlier) {
			t.Errorf("%q does not count as a listing of the manifest", file)
		}
		// The current path written the same way ends as the same string,
		// so a file that kept the earlier name and one already moved to
		// the current name list the manifest once when merged.
		moved := []ComponentRef{{Name: "network-operator",
			ManifestFiles: []string{strings.Replace(file, "nic-cluster-policy-nvke-vr200.yaml", "nic-cluster-policy-nvke-vera-rubin-nvl72.yaml", 1)}}}
		if rewritten := currentManifestPaths(moved); moved[0].ManifestFiles[0] != current || len(rewritten) != 0 {
			t.Errorf("currentManifestPaths left %q for the current path, rewrote %v", moved[0].ManifestFiles[0], rewritten)
		}
		if got := CurrentManifestPaths([]string{"./" + current}, nil); got[0] != current {
			t.Errorf("CurrentManifestPaths(./current) = %q, want %q", got[0], current)
		}
		merged := mergeComponentRef(
			ComponentRef{Name: "network-operator", ManifestFiles: []string{current}}, moved[0])
		if !slices.Equal(merged.ManifestFiles, []string{current}) {
			t.Errorf("merging the two spellings lists %v", merged.ManifestFiles)
		}
		// A saved recipe whose only earlier spelling is such a reference
		// is still recognized, announced and read in the current spellings.
		saved := &RecipeResult{
			Criteria:      &Criteria{Service: CriteriaServiceNVKE, Accelerator: CriteriaAcceleratorGB200},
			ComponentRefs: []ComponentRef{{Name: "network-operator", ManifestFiles: []string{file}}},
		}
		if _, deprecated := saved.DeprecatedNotice(); !deprecated {
			t.Errorf("a recipe listing %q is not recognized as carrying an earlier spelling", file)
		}
		if view := saved.InCurrentSpellings(); view.ComponentRefs[0].ManifestFiles[0] != current {
			t.Errorf("read in the current spellings, the recipe lists %q", view.ComponentRefs[0].ManifestFiles[0])
		}
		if rewritten := currentManifestPaths(refs); refs[0].ManifestFiles[0] != current || len(rewritten) != 1 {
			t.Errorf("currentManifestPaths left %q, rewrote %v", refs[0].ManifestFiles[0], rewritten)
		}
	}
}

func TestCurrentManifestPaths(t *testing.T) {
	given := []string{"components/sriov-ib-networks/manifests/nvke-vr200.yaml", "components/x/manifests/other.yaml"}
	got := CurrentManifestPaths(given, nil)
	want := []string{"components/sriov-ib-networks/manifests/nvke-vera-rubin-nvl72.yaml", "components/x/manifests/other.yaml"}
	if !slices.Equal(got, want) {
		t.Errorf("CurrentManifestPaths = %v, want %v", got, want)
	}
	if given[0] != "components/sriov-ib-networks/manifests/nvke-vr200.yaml" {
		t.Error("the input was modified")
	}
	if CurrentManifestPaths(nil, nil) != nil {
		t.Error("a nil list did not stay nil")
	}
}

// Validating one overlay file named for the earlier accelerator value against
// a captured catalog must not report the file as a duplicate of itself: the
// capture lists it under its current path. A second file that does declare
// the same name is still reported.
func TestValidateStaticOverlayNameEarlierFileInCapturedCatalog(t *testing.T) {
	const overlay = "kind: RecipeMetadata\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: vr200-site-training\n"
	header := RecipeMetadataHeader{Kind: RecipeMetadataKind}
	header.Metadata.Name = "vr200-site-training"

	tests := []struct {
		name      string
		onDisk    []string
		captured  []string
		wantError bool
	}{
		{
			name:     "only the earlier file",
			onDisk:   []string{"overlays/vr200-site-training.yaml"},
			captured: []string{"overlays/vera-rubin-nvl72-site-training.yaml"},
		},
		{
			name:      "both files",
			onDisk:    []string{"overlays/vr200-site-training.yaml", "overlays/vera-rubin-nvl72-site-training.yaml"},
			captured:  []string{"overlays/vr200-site-training.yaml", "overlays/vera-rubin-nvl72-site-training.yaml"},
			wantError: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dataDir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dataDir, "overlays"), 0o750); err != nil {
				t.Fatalf("setup: %v", err)
			}
			for _, file := range tt.onDisk {
				if err := os.WriteFile(filepath.Join(dataDir, file), []byte(overlay), 0o600); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
			files := map[string][]byte{}
			for _, file := range tt.captured {
				files[file] = []byte(overlay)
			}
			input := filepath.Join(dataDir, "overlays", "vr200-site-training.yaml")

			err := validateStaticOverlayName(t.Context(), &ArtifactProvider{files: files}, input, dataDir, header)
			if (err != nil) != tt.wantError {
				t.Errorf("validateStaticOverlayName() error = %v, wantError %v", err, tt.wantError)
			}

			t.Chdir(filepath.Dir(dataDir))
			relative := filepath.Base(dataDir)
			err = validateStaticOverlayName(t.Context(), &ArtifactProvider{files: files}, input, relative, header)
			if (err != nil) != tt.wantError {
				t.Errorf("validateStaticOverlayName() with a relative directory error = %v, wantError %v", err, tt.wantError)
			}
		})
	}
}

// A recipe saved by an earlier release, resolved with a site profile that
// owns the tuning accelerator, declares that value in its earlier spelling.
// The bundler compares the candidate in the current spelling, and the lock
// must still see the two as the value the profile set.
func TestProfileLockAcceptsEarlierTunedAccelerator(t *testing.T) {
	ctx := t.Context()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	registry, err := embedded.ReadFile(ctx, RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	const leafPath = overlaysDir + "vera-rubin-nvl72-rke2-ubuntu-training.yaml"
	leaf, err := embedded.ReadFile(ctx, leafPath)
	if err != nil {
		t.Fatalf("read embedded leaf: %v", err)
	}
	const profile = `  profile:
    name: tuningAccel
    description: Site tuning accelerator.
    default: site
    values:
      site:
        componentRefs:
          - name: nodewright-customizations
            overrides:
              accelerator: vera-rubin-nvl72

  componentRefs:
`
	profiled := strings.Replace(string(leaf), "        accelerator: vera-rubin-nvl72\n", "", 1)
	profiled = strings.Replace(profiled, "  componentRefs:\n", profile, 1)
	profiled = strings.Replace(profiled, "apiVersion: aicr.run/v1beta1\n", "apiVersion: aicr.run/v1beta2\n", 1)
	if !strings.Contains(profiled, "name: tuningAccel") || profiled == string(leaf) {
		t.Fatal("could not build the profiled overlay from the embedded leaf")
	}
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: providertest.WriteDir(t, map[string][]byte{
			RegistryFileName: registry,
			leafPath:         []byte(profiled),
		}),
	})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	result, err := NewBuilder(WithDataProvider(provider)).BuildFromCriteriaWithProfile(ctx, &Criteria{
		Service:     CriteriaServiceRKE2,
		Accelerator: CriteriaAcceleratorVeraRubinNVL72,
		OS:          CriteriaOSUbuntu,
		Intent:      CriteriaIntentTraining,
	}, "")
	if err != nil {
		t.Fatalf("BuildFromCriteriaWithProfile: %v", err)
	}
	if !slices.Contains(result.EffectiveLockSet()[nodewrightCustomizationsComponent], "accelerator") {
		t.Fatalf("the profile does not own the tuning accelerator: %v", result.EffectiveLockSet())
	}

	// The recipe as an earlier release wrote it.
	ref := result.GetComponentRef(nodewrightCustomizationsComponent)
	if ref == nil || ref.Overrides["accelerator"] != string(CriteriaAcceleratorVeraRubinNVL72) {
		t.Fatalf("the resolved recipe does not carry the profile's accelerator: %+v", ref)
	}
	ref.Overrides["accelerator"] = earlierAccelerator

	candidate := func(accelerator string) map[string]map[string]any {
		values := make(map[string]map[string]any)
		for component := range result.EffectiveLockSet() {
			hydrated, hErr := result.GetValuesForComponentWithContext(ctx, component)
			if hErr != nil {
				t.Fatalf("hydrate %s: %v", component, hErr)
			}
			values[component] = hydrated
		}
		values[nodewrightCustomizationsComponent]["accelerator"] = accelerator
		return values
	}
	if err := result.ValidateProfileLock(ctx, result.ComponentRefs, candidate(string(CriteriaAcceleratorVeraRubinNVL72)), nil); err != nil {
		t.Errorf("the lock rejected the saved recipe's own accelerator: %v", err)
	}
	// A caller that does not bring its candidate to the current spelling
	// hands the lock the saved value, which is left as the caller gave it.
	saved := candidate(earlierAccelerator)
	if err := result.ValidateProfileLock(ctx, result.ComponentRefs, saved, nil); err != nil {
		t.Errorf("the lock rejected the saved recipe's accelerator as saved: %v", err)
	}
	if got := saved[nodewrightCustomizationsComponent]["accelerator"]; got != earlierAccelerator {
		t.Errorf("the lock changed the caller's candidate to %v", got)
	}
	// The current value written another way is the same value.
	if err := result.ValidateProfileLock(ctx, result.ComponentRefs, candidate(" VERA-RUBIN-NVL72 "), nil); err != nil {
		t.Errorf("the lock rejected the current accelerator, padded and in upper case: %v", err)
	}
	if err := result.ValidateProfileLock(ctx, result.ComponentRefs, candidate("gb300"), nil); err == nil {
		t.Error("the lock accepted a different accelerator")
	}
}

// A captured catalog is walked in name order and keeps the file it reaches
// last. Renaming the stock overlay files moved them earlier in that order, so
// a site file that repeats a stock overlay's name and sorts between the two
// file names must keep losing to the stock overlay, and one that sorts after
// both must keep winning.
func TestRenamedStockOverlayKeepsItsPrecedence(t *testing.T) {
	ctx := t.Context()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	registry, err := embedded.ReadFile(ctx, RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	const stock = "vera-rubin-nvl72-rke2-ubuntu-training"
	site := []byte("kind: RecipeMetadata\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: vr200-rke2-ubuntu-training\n" +
		"spec:\n  base: rke2-training\n  criteria:\n    service: rke2\n    accelerator: vr200\n    os: ubuntu\n    intent: training\n")

	tests := []struct {
		name string
		file string
		want string
	}{
		{"between the current and the earlier file name", "virtualized-rke2.yaml", CatalogSourceEmbedded},
		{"after both file names", "zz-site.yaml", CatalogSourceExternal},
		{"before both file names", "aa-site.yaml", CatalogSourceEmbedded},
		// A captured catalog lists a site file named for the earlier value
		// under its current path, so both files moved.
		{"an earlier-named file before the stock file", "vr200-custom.yaml", CatalogSourceEmbedded},
		{"an earlier-named file after the stock file", "vr200-zzz.yaml", CatalogSourceExternal},
		// A site file its author gave the current prefix never had another
		// name, so it sorts where it always did, before the stock file's
		// earlier name.
		{"a current-named file", "vera-rubin-nvl72-zzz.yaml", CatalogSourceEmbedded},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			layered, err := NewLayeredDataProvider(ctx, embedded, LayeredProviderConfig{
				ExternalDir: providertest.WriteDir(t, map[string][]byte{
					RegistryFileName:      registry,
					overlaysDir + tt.file: site,
				}),
			})
			if err != nil {
				t.Fatalf("NewLayeredDataProvider: %v", err)
			}
			snapshot, err := NewCatalogSnapshot(ctx, layered)
			if err != nil {
				t.Fatalf("NewCatalogSnapshot: %v", err)
			}
			store, err := LoadMetadataStoreFor(ctx, snapshot)
			if err != nil {
				t.Fatalf("LoadMetadataStoreFor: %v", err)
			}
			if got := store.OverlaySources[stock]; got != tt.want {
				t.Errorf("overlay %s is held from the %s catalog, want %s", stock, got, tt.want)
			}
		})
	}
}

// Two site files that define one overlay, one under its earlier name, are
// rejected even when the stock file of that name is walked between them.
func TestSiteOverlaysUnderBothSpellingsAroundTheStockFile(t *testing.T) {
	ctx := t.Context()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	registry, err := embedded.ReadFile(ctx, RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	overlay := func(name string) []byte {
		return []byte("kind: RecipeMetadata\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: " + name +
			"\nspec:\n  base: rke2-training\n  criteria:\n    service: rke2\n    accelerator: vera-rubin-nvl72\n    os: ubuntu\n    intent: training\n")
	}
	layered, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: providertest.WriteDir(t, map[string][]byte{
			RegistryFileName:             registry,
			overlaysDir + "aa-site.yaml": overlay("vr200-rke2-ubuntu-training"),
			overlaysDir + "zz-site.yaml": overlay("vera-rubin-nvl72-rke2-ubuntu-training"),
		}),
	})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	snapshot, err := NewCatalogSnapshot(ctx, layered)
	if err != nil {
		t.Fatalf("NewCatalogSnapshot: %v", err)
	}
	_, err = LoadMetadataStoreFor(ctx, snapshot)
	if err == nil {
		t.Fatal("two site files defining one overlay under both spellings loaded without error")
	}
	for _, want := range []string{"aa-site.yaml", "zz-site.yaml"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}

// What AICR produces from a recipe saved by an earlier release carries the
// current spellings, and the saved recipe itself is left as it was written.
func TestInCurrentSpellingsLeavesTheRecipeAsWritten(t *testing.T) {
	saved := earlierRecipe()
	before, err := yaml.Marshal(saved)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	current := saved.InCurrentSpellings()
	if current == saved {
		t.Fatal("a recipe with earlier spellings was returned as it is")
	}
	if _, deprecated := current.DeprecatedNotice(); deprecated {
		t.Error("the copy still carries an earlier spelling")
	}
	if got := current.Metadata.AppliedOverlays[1]; got != "vera-rubin-nvl72-rke2-ubuntu-training" {
		t.Errorf("the copy names its leaf overlay %s", got)
	}
	after, err := yaml.Marshal(saved)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(before) != string(after) {
		t.Error("InCurrentSpellings changed the saved recipe")
	}
	if again := current.InCurrentSpellings(); again != current {
		t.Error("a recipe in the current spellings was copied")
	}

	hydrated, err := HydrateResultWithContext(t.Context(), saved)
	if err != nil {
		t.Fatalf("HydrateResultWithContext: %v", err)
	}
	accelerator, err := Select(hydrated, "criteria.accelerator")
	if err != nil {
		t.Fatalf("Select: %v", err)
	}
	if accelerator != string(CriteriaAcceleratorVeraRubinNVL72) {
		t.Errorf("a query on the saved recipe answers %v, want %s", accelerator, CriteriaAcceleratorVeraRubinNVL72)
	}
}

// A catalog from a release before the rename holds a renamed manifest under
// its earlier path only. A recipe in the current spellings asks for the
// current path, and the provider must still find the file.
func TestRenamedManifestReadByCurrentPathFromEarlierCatalog(t *testing.T) {
	for earlier, current := range renamedManifests {
		provider := &ArtifactProvider{files: map[string][]byte{earlier: []byte("kind: Earlier\n")}}
		got, err := provider.ReadFile(t.Context(), current)
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", current, err)
		}
		if string(got) != "kind: Earlier\n" {
			t.Errorf("ReadFile(%s) = %q, want the file at %s", current, got, earlier)
		}
		if other, ok := renamedCatalogFile(current); !ok || other != earlier {
			t.Errorf("renamedCatalogFile(%s) = %s, %v, want %s", current, other, ok, earlier)
		}
	}
}

// The summary of a recipe saved by an earlier release names it as a recipe
// resolved now would be named.
func TestBuildSummaryOfEarlierRecipe(t *testing.T) {
	summary, err := BuildSummary(earlierRecipe())
	if err != nil {
		t.Fatalf("BuildSummary: %v", err)
	}
	rendered, err := yaml.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, earlier := range []string{"accelerator: vr200", "vr200-rke2-ubuntu-training"} {
		if strings.Contains(string(rendered), earlier) {
			t.Errorf("the summary still carries %q:\n%s", earlier, rendered)
		}
	}
	if !strings.Contains(string(rendered), "vera-rubin-nvl72-rke2-ubuntu-training") {
		t.Errorf("the summary does not name the current leaf overlay:\n%s", rendered)
	}
}

// A saved recipe that names one renamed manifest by both paths named two
// files to the release that wrote it. Nothing is produced from it.
func TestRenamedManifestNamedTwice(t *testing.T) {
	saved := earlierRecipe()
	if err := saved.RenamedManifestNamedTwice(); err != nil {
		t.Fatalf("a recipe naming each manifest once was rejected: %v", err)
	}
	saved.ComponentRefs[0].ManifestFiles = append(saved.ComponentRefs[0].ManifestFiles,
		"components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml")
	err := saved.RenamedManifestNamedTwice()
	if err == nil {
		t.Fatal("a recipe naming one manifest by both paths was accepted")
	}
	for _, want := range []string{"nic-cluster-policy-nvke-vr200.yaml", "nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}

// A catalog captured with an artifact inventory lists a site overlay file
// named for the earlier value under its current path, as a plain snapshot
// does. It must also say what the site named the file, or the file is taken
// for one its author gave the current prefix and loses its place.
func TestArtifactCatalogKeepsEarlierNamedOverlayOrder(t *testing.T) {
	const stock = overlaysDir + "vera-rubin-nvl72-rke2-ubuntu-training.yaml"
	tests := []struct {
		name      string
		siteFile  string
		wantStock bool
	}{
		{"an earlier-named site file after the stock file", "vr200-zzz.yaml", false},
		{"a current-named site file", "vera-rubin-nvl72-zzz.yaml", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const listed = overlaysDir + "vera-rubin-nvl72-zzz.yaml"
			provider := &ArtifactProvider{
				external: map[string][]byte{overlaysDir + tt.siteFile: nil},
				origins:  map[string]string{listed: sourceExternal},
			}
			earlierNamed := earlierNamedExternalOverlays(provider)
			if got := keepsRenamedOverlay(provider, earlierNamed, stock, listed); got != tt.wantStock {
				t.Errorf("the stock overlay is kept = %v, want %v", got, tt.wantStock)
			}
		})
	}
}

// A site's registry written against an earlier release lists a renamed
// manifest by its earlier path as a component default. A recipe resolved now
// takes the current path from it, and the registry entry is left as it is.
func TestRegistryDefaultManifestIsRenamed(t *testing.T) {
	const (
		earlier = "components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml"
		current = "components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"
		other   = "components/network-operator/manifests/other.yaml"
	)
	config := &ComponentConfig{Name: "network-operator", ManifestFiles: []string{earlier, other}}
	got := currentRegistryManifests(config.Name, config.ManifestFiles)
	if want := []string{current, other}; !slices.Equal(got, want) {
		t.Errorf("currentRegistryManifests() = %v, want %v", got, want)
	}
	if config.ManifestFiles[0] != earlier {
		t.Errorf("the registry entry was changed: %v", config.ManifestFiles)
	}

	// An entry listing both paths lists one file once the earlier is renamed.
	both := currentRegistryManifests(config.Name, []string{earlier, other, current})
	if want := []string{current, other}; !slices.Equal(both, want) {
		t.Errorf("an entry listing both paths yields %v, want %v", both, want)
	}
	// Also when the current path is written another way.
	dotted := currentRegistryManifests(config.Name, []string{earlier, "./" + current, other})
	if want := []string{current, other}; !slices.Equal(dotted, want) {
		t.Errorf("an entry listing both paths, one with a leading ./, yields %v, want %v", dotted, want)
	}

	// Only an entry that names the earlier path is announced. The current
	// path with a leading ./ is not a deprecated spelling.
	tests := []struct {
		name        string
		files       []string
		wantEarlier []string
	}{
		{"the earlier path", []string{earlier, other}, []string{earlier}},
		{"the earlier path with a leading ./", []string{"./" + earlier}, []string{"./" + earlier}},
		{"the current path", []string{current, other}, nil},
		{"the current path with a leading ./", []string{"./" + current, other}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, announced := renamedRegistryManifests(tt.files)
			if !slices.Equal(announced, tt.wantEarlier) {
				t.Errorf("announced %v, want %v", announced, tt.wantEarlier)
			}
			if out[0] != current {
				t.Errorf("the manifest is listed as %q, want %q", out[0], current)
			}
		})
	}

	ref := ComponentRef{Name: "network-operator", Type: ComponentTypeHelm}
	ref.ApplyRegistryDefaults(config)
	if !slices.Equal(ref.ManifestFiles, []string{current, other}) {
		t.Errorf("a ref defaulted from the registry lists %v", ref.ManifestFiles)
	}
}

// A registry entry that lists one renamed manifest by both paths is refused
// only for a recipe that takes its default. A recipe without the component
// resolves as it did.
func TestUnusedRegistryEntryDoesNotBlockOtherRecipes(t *testing.T) {
	ctx := t.Context()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	stock, err := embedded.ReadFile(ctx, RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	registry := strings.Replace(string(stock), "  - name: network-operator\n",
		"  - name: network-operator\n    manifestFiles:\n"+
			"      - components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml\n"+
			"      - components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml\n", 1)
	if registry == string(stock) {
		t.Fatal("could not add the defaults to the registry")
	}
	layered, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: providertest.WriteDir(t, map[string][]byte{RegistryFileName: []byte(registry)}),
	})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	result, err := NewBuilder(WithDataProvider(layered)).BuildFromCriteria(ctx, &Criteria{
		Service: CriteriaServiceEKS, Accelerator: CriteriaAcceleratorH100,
		OS: CriteriaOSUbuntu, Intent: CriteriaIntentTraining,
	})
	if err != nil {
		t.Fatalf("resolving a recipe that does not use the entry: %v", err)
	}
	if result.GetComponentRef("network-operator") != nil {
		t.Fatal("the recipe was expected not to carry network-operator")
	}
}

// A site replaces a stock file by supplying a file at the same path, and may
// list it in an overlay of its own. That holds for a renamed manifest at its
// current path as it does for any other file: the recipe resolves and reads
// the site's file.
func TestSiteReplacesRenamedManifestAtItsCurrentPath(t *testing.T) {
	ctx := t.Context()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	registry, err := embedded.ReadFile(ctx, RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	const (
		manifest = "components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"
		siteFile = "kind: ConfigMap\napiVersion: v1\nmetadata:\n  name: site-policy\n"
		overlay  = "kind: RecipeMetadata\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: site-nvke\nspec:\n" +
			"  base: vera-rubin-nvl72-nvke-ubuntu-training-kubeflow\n  criteria:\n    service: nvke\n" +
			"    accelerator: vera-rubin-nvl72\n    os: ubuntu\n    intent: training\n    platform: kubeflow\n" +
			"  componentRefs:\n    - name: network-operator\n      type: Helm\n      manifestFiles:\n        - " + manifest + "\n"
	)
	layered, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: providertest.WriteDir(t, map[string][]byte{
			RegistryFileName:          registry,
			overlaysDir + "site.yaml": []byte(overlay),
			manifest:                  []byte(siteFile),
		}),
	})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	result, err := NewBuilder(WithDataProvider(layered)).BuildFromCriteria(ctx, &Criteria{
		Service: CriteriaServiceNVKE, Accelerator: CriteriaAcceleratorVeraRubinNVL72,
		OS: CriteriaOSUbuntu, Intent: CriteriaIntentTraining, Platform: CriteriaPlatformKubeflow,
	})
	if err != nil {
		t.Fatalf("resolving against a directory that replaces the manifest: %v", err)
	}
	ref := result.GetComponentRef("network-operator")
	if ref == nil || !slices.Contains(ref.ManifestFiles, manifest) {
		t.Fatalf("the recipe does not list the manifest: %+v", ref)
	}
	got, err := layered.ReadFile(ctx, manifest)
	if err != nil || string(got) != siteFile {
		t.Errorf("the manifest reads %q (%v), want the site's file", got, err)
	}
}

// observeDeprecations replaces the package's warning seam for the test and
// returns the notices warned since.
func observeDeprecations(t *testing.T) *[]deprecation.Notice {
	t.Helper()
	var seen []deprecation.Notice
	previous := warnDeprecated
	warnDeprecated = func(n deprecation.Notice) { seen = append(seen, n) }
	t.Cleanup(func() { warnDeprecated = previous })
	return &seen
}

// #4215 asks for a warning wherever the earlier value or an earlier name is
// used. Each input path warns, naming what was used, and the current
// spelling does not.
func TestEarlierSpellingsWarn(t *testing.T) {
	registry := GetCriteriaRegistryFor(NewEmbeddedDataProvider(GetEmbeddedFS(), ""))
	tests := []struct {
		name    string
		use     func(t *testing.T)
		subject string // what the one notice's subject must name; "" for none
	}{
		{"the earlier accelerator value is parsed", func(t *testing.T) {
			if got, err := registry.ParseAccelerator(" VR200 "); err != nil || got != CriteriaAcceleratorVeraRubinNVL72 {
				t.Fatalf("ParseAccelerator = %v, %v", got, err)
			}
		}, `accelerator "vr200"`},
		{"the current accelerator value is parsed", func(t *testing.T) {
			if _, err := registry.ParseAccelerator("vera-rubin-nvl72"); err != nil {
				t.Fatal(err)
			}
		}, ""},
		{"an overlay with an earlier base is loaded", func(*testing.T) {
			md := &RecipeMetadata{}
			md.Metadata.Name = "site-leaf"
			md.Spec.Base = "vr200-rke2-ubuntu-training"
			normalizeDeprecatedOverlay(md, "overlays/site-leaf.yaml")
		}, "spec.base"},
		{"an overlay with the current base is loaded", func(*testing.T) {
			md := &RecipeMetadata{}
			md.Metadata.Name = "site-leaf"
			md.Spec.Base = "vera-rubin-nvl72-rke2-ubuntu-training"
			normalizeDeprecatedOverlay(md, "overlays/site-leaf.yaml")
		}, ""},
		{"criteria carrying the deprecated constant reach the builder", func(*testing.T) {
			currentCriteria(&Criteria{Service: CriteriaServiceRKE2, Accelerator: CriteriaAcceleratorVR200}) //nolint:staticcheck // the deprecated constant is the input under test
		}, `accelerator "vr200"`},
		{"an overlay is looked up by its earlier name", func(t *testing.T) {
			store, err := LoadMetadataStoreFor(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), ""))
			if err != nil {
				t.Fatal(err)
			}
			if _, found := store.GetRecipeByName("vr200-rke2-ubuntu-training"); !found {
				t.Fatal("the overlay was not found by its earlier name")
			}
		}, "vr200-rke2-ubuntu-training"},
		{"a registry default names a manifest by its earlier path", func(*testing.T) {
			currentRegistryManifests("sriov-ib-networks", []string{"components/sriov-ib-networks/manifests/nvke-vr200.yaml"})
		}, "nvke-vr200.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			seen := observeDeprecations(t)
			tt.use(t)
			if tt.subject == "" {
				if len(*seen) != 0 {
					t.Fatalf("the current spelling warned: %+v", *seen)
				}
				return
			}
			if len(*seen) != 1 || !strings.Contains((*seen)[0].Subject, tt.subject) {
				t.Fatalf("warned %+v, want one notice naming %q", *seen, tt.subject)
			}
			if (*seen)[0].RemovedIn == "" || !strings.Contains((*seen)[0].Message(), "vera-rubin-nvl72") {
				t.Errorf("the notice %q names no removal release or no replacement", (*seen)[0].Message())
			}
		})
	}
}

// A site file still at the path it had before the rename keeps replacing the
// renamed embedded file. Opening the directory says so, also when nothing
// inside the file uses an earlier spelling, and says nothing about a file at
// a current path.
func TestExternalFileAtEarlierPathIsAnnounced(t *testing.T) {
	ctx := t.Context()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	registry, err := embedded.ReadFile(ctx, RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	const (
		earlierFile = overlaysDir + "vr200-site-probe.yaml"
		currentFile = overlaysDir + "vera-rubin-nvl72-other-probe.yaml"
		overlay     = "kind: RecipeMetadata\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: %s\nspec:\n  base: rke2\n" +
			"  criteria:\n    service: rke2\n    accelerator: vera-rubin-nvl72\n    os: ubuntu\n    intent: training\n    platform: slurm\n"
	)
	seen := observeDeprecations(t)
	_, err = NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: providertest.WriteDir(t, map[string][]byte{
			RegistryFileName: registry,
			earlierFile:      fmt.Appendf(nil, overlay, "vera-rubin-nvl72-site-probe"),
			currentFile:      fmt.Appendf(nil, overlay, "vera-rubin-nvl72-other-probe"),
		}),
	})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	if len(*seen) != 1 {
		t.Fatalf("warned %+v, want one notice", *seen)
	}
	notice := (*seen)[0]
	if !strings.Contains(notice.Subject, earlierFile) || !strings.Contains(notice.Replacement, overlaysDir+"vera-rubin-nvl72-site-probe.yaml") {
		t.Errorf("the notice %q does not name the file and its current path", notice.Message())
	}
}

// Two files that differ only in the accelerator's spelling are the two names
// of one file. When both define the same overlay the directory is refused
// where it is opened, so that every consumer gets the same answer, including
// one that never loads the overlays. That holds when both already declare
// the current metadata.name, and whatever other file sorts between the two.
// Two different overlays in such a pair of files are a site's own naming and
// load.
func TestOverlayFilesUnderBothNames(t *testing.T) {
	ctx := t.Context()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	registry, err := embedded.ReadFile(ctx, RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	overlay := func(name, intent string) []byte {
		return []byte("kind: RecipeMetadata\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: " + name + "\nspec:\n  base: rke2\n" +
			"  criteria:\n    service: rke2\n    accelerator: vera-rubin-nvl72\n    os: ubuntu\n    intent: " + intent + "\n    platform: slurm\n")
	}
	tests := []struct {
		name    string
		earlier []byte // overlays/vr200-lab.yaml
		current []byte // overlays/vera-rubin-nvl72-lab.yaml
		between []byte // overlays/vf-lab.yaml, which sorts between the two
		other   bool   // the current-named file is not an overlay
		bare    bool   // the files are named for the bare value: vr200.yaml
		wantErr bool
	}{
		{name: "both define one overlay under the current name", earlier: overlay("lab-training", "training"),
			current: overlay("lab-training", "training"), wantErr: true},
		{name: "one declares the earlier name of the other's overlay", earlier: overlay("vr200-lab", "training"),
			current: overlay("vera-rubin-nvl72-lab", "training"), wantErr: true},
		{name: "both define one overlay, and so does a file between them", earlier: overlay("lab-training", "training"),
			current: overlay("lab-training", "training"), between: overlay("lab-training", "training"), wantErr: true},
		{name: "each defines its own overlay", earlier: overlay("lab-training", "training"),
			current: overlay("lab-inference", "inference")},
		// A file named for the accelerator value alone is renamed too.
		{name: "both define one overlay, in files named for the bare value", earlier: overlay("lab-training", "training"),
			current: overlay("lab-training", "training"), bare: true, wantErr: true},
		// Another kind of document under overlays/ may share the overlay's
		// name: it is not a second copy of the overlay.
		{name: "one is an overlay and the other a ConfigMap of the same name", earlier: overlay("lab-training", "training"),
			current: []byte("kind: ConfigMap\napiVersion: v1\nmetadata:\n  name: lab-training\ndata:\n  key: value\n"), other: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			earlierFile, currentFile := "vr200-lab.yaml", "vera-rubin-nvl72-lab.yaml"
			if tt.bare {
				earlierFile, currentFile = "vr200.yaml", "vera-rubin-nvl72.yaml"
			}
			files := map[string][]byte{
				RegistryFileName:          registry,
				overlaysDir + earlierFile: tt.earlier,
				overlaysDir + currentFile: tt.current,
			}
			if tt.between != nil {
				files[overlaysDir+"vf-lab.yaml"] = tt.between
			}
			layered, err := NewLayeredDataProvider(ctx, embedded, LayeredProviderConfig{ExternalDir: providertest.WriteDir(t, files)})
			if (err != nil) != tt.wantErr {
				t.Fatalf("NewLayeredDataProvider: error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				for _, want := range []string{overlaysDir + earlierFile, overlaysDir + currentFile} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not name %s", err, want)
					}
				}
				return
			}
			store, err := LoadMetadataStoreFor(ctx, layered)
			if err != nil {
				t.Fatalf("LoadMetadataStoreFor: %v", err)
			}
			loaded := []string{"lab-training", "lab-inference"}
			if tt.other {
				loaded = loaded[:1]
			}
			for _, want := range loaded {
				if _, found := store.Overlays[want]; !found {
					t.Errorf("overlay %s was not loaded", want)
				}
			}
		})
	}
}

func TestCancelDuringRenameNotice(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	previous := warnDeprecated
	warnDeprecated = func(deprecation.Notice) { cancel() }
	t.Cleanup(func() { warnDeprecated = previous })
	dir := providertest.WriteDir(t, map[string][]byte{
		registryFileName:               []byte(providertest.EmptyRegistryYAML),
		overlaysDir + "vr200-lab.yaml": []byte("kind: RecipeMetadata\n"),
	})
	_, err := NewLayeredDataProvider(ctx, nil, LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true})
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
}

// A pair whose comparison read misses its deadline is unchecked, so opening
// the directory fails rather than letting one overlay replace the other.
func TestOverlayFilesUnderBothNamesReadPastDeadline(t *testing.T) {
	overlay := []byte("kind: RecipeMetadata\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: lab-training\n")
	earlier, current := overlaysDir+"vr200-lab.yaml", overlaysDir+"vera-rubin-nvl72-lab.yaml"
	dir := providertest.WriteDir(t, map[string][]byte{earlier: overlay, current: overlay})
	expired, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	layer := &LayeredDataProvider{externalDir: dir}
	err := layer.sameOverlayUnderBothNames(expired, earlier, current)
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeTimeout)
}

// A site leaf of equal specificity to a stock leaf is merged in name order,
// and the later one wins. The stock leaves were renamed, so they keep the
// place their earlier names gave them: a site leaf named between the two
// prefixes lost to the stock leaf before the rename and still does.
func TestRenamedStockLeafKeepsItsMergeOrder(t *testing.T) {
	ctx := t.Context()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	registry, err := embedded.ReadFile(ctx, RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	const stock = "vera-rubin-nvl72-rke2-ubuntu-training"
	leaf := func(name string) []byte {
		return []byte("kind: RecipeMetadata\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: " + name + "\nspec:\n  base: rke2-training\n" +
			"  criteria:\n    service: rke2\n    accelerator: vera-rubin-nvl72\n    os: ubuntu\n    intent: training\n")
	}
	tests := []struct {
		name     string
		declares string // the metadata.name in the site's file
		site     string // the name it is loaded under
		last     string // the leaf merged last, which wins
		// copyStock also puts an unchanged copy of the stock leaf in the
		// site's directory, which then supplies it in place of the
		// embedded one.
		copyStock bool
	}{
		{name: "a site leaf named between the two prefixes", declares: "vip-rke2-ubuntu-training", site: "vip-rke2-ubuntu-training", last: stock},
		// The stock leaf keeps its place whichever layer supplies it.
		{name: "the same, with the site's own copy of the stock leaf", declares: "vip-rke2-ubuntu-training", site: "vip-rke2-ubuntu-training", last: stock, copyStock: true},
		{name: "a site leaf named after both prefixes", declares: "zz-rke2-ubuntu-training", site: "zz-rke2-ubuntu-training", last: "zz-rke2-ubuntu-training"},
		{name: "a site leaf named before both prefixes", declares: "aa-rke2-ubuntu-training", site: "aa-rke2-ubuntu-training", last: stock},
		// Named with the current prefix by its author: it never had another
		// name, so it sorts before the stock leaf's earlier name as it did.
		{name: "a site leaf its author gave the current prefix", declares: "vera-rubin-nvl72-site-training", site: "vera-rubin-nvl72-site-training", last: stock},
		// Still declaring the earlier prefix: it was renamed at load, and
		// keeps the place its declared name gave it, after the stock leaf.
		{name: "a site leaf that declares the earlier prefix", declares: "vr200-site-training", site: "vera-rubin-nvl72-site-training", last: "vera-rubin-nvl72-site-training"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string][]byte{
				RegistryFileName:               registry,
				overlaysDir + "site-leaf.yaml": leaf(tt.declares),
			}
			if tt.copyStock {
				content, readErr := embedded.ReadFile(ctx, overlaysDir+stock+".yaml")
				if readErr != nil {
					t.Fatalf("read the stock leaf: %v", readErr)
				}
				files[overlaysDir+stock+".yaml"] = content
			}
			layered, err := NewLayeredDataProvider(ctx, embedded, LayeredProviderConfig{ExternalDir: providertest.WriteDir(t, files)})
			if err != nil {
				t.Fatalf("NewLayeredDataProvider: %v", err)
			}
			store, err := LoadMetadataStoreFor(ctx, layered)
			if err != nil {
				t.Fatalf("LoadMetadataStoreFor: %v", err)
			}
			if tt.copyStock && store.OverlaySources[stock] != CatalogSourceExternal {
				t.Fatalf("setup: the stock leaf is supplied by the %s catalog", store.OverlaySources[stock])
			}
			matches := store.FindMatchingOverlays(&Criteria{
				Service: CriteriaServiceRKE2, Accelerator: CriteriaAcceleratorVeraRubinNVL72,
				OS: CriteriaOSUbuntu, Intent: CriteriaIntentTraining,
			})
			var names []string
			for _, match := range matches {
				names = append(names, match.Metadata.Name)
			}
			if !slices.Contains(names, tt.site) || !slices.Contains(names, stock) {
				t.Fatalf("the leaves merged are %v, want both %s and %s", names, tt.site, stock)
			}
			if got := names[len(names)-1]; got != tt.last {
				t.Errorf("the leaf merged last is %s, want %s (order %v)", got, tt.last, names)
			}
		})
	}
}

// The live provider reads a renamed manifest the site supplies however the
// request writes its path, as the captured catalog does.
func TestLiveProviderReadsRenamedManifestByAnyWriting(t *testing.T) {
	ctx := t.Context()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	registry, err := embedded.ReadFile(ctx, RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	const (
		earlier  = "components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml"
		current  = "components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"
		siteFile = "kind: ConfigMap\n"
	)
	layered, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: providertest.WriteDir(t, map[string][]byte{RegistryFileName: registry, current: []byte(siteFile)}),
	})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	for _, request := range []string{current, earlier, "./" + earlier, "./" + current} {
		got, err := layered.ReadFile(ctx, request)
		if err != nil || string(got) != siteFile {
			t.Errorf("ReadFile(%q) = %q, %v, want the site's file", request, got, err)
		}
	}
}

// A captured catalog lists a site file that is still at the path it had
// before the rename under its current path, and reads it by either. It
// reports the file's origin by either path too.
func TestCapturedCatalogSourceFollowsEarlierPath(t *testing.T) {
	ctx := t.Context()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	registry, err := embedded.ReadFile(ctx, RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	const (
		earlier = "components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml"
		current = "components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"
		other   = "components/sriov-ib-networks/manifests/nvke-vr200.yaml"
	)
	layered, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: providertest.WriteDir(t, map[string][]byte{RegistryFileName: registry, earlier: []byte("kind: ConfigMap\n")}),
	})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	snapshot, err := NewCatalogSnapshot(ctx, layered)
	if err != nil {
		t.Fatalf("NewCatalogSnapshot: %v", err)
	}
	for _, name := range []string{earlier, current} {
		if got := snapshot.Source(name); got != CatalogSourceExternal {
			t.Errorf("Source(%s) = %s, want %s", name, got, CatalogSourceExternal)
		}
	}
	// A renamed manifest the site does not supply is still the embedded one.
	if got := snapshot.Source(other); got != CatalogSourceEmbedded {
		t.Errorf("Source(%s) = %s, want %s", other, got, CatalogSourceEmbedded)
	}
	// A catalog captured with an artifact inventory answers the same way.
	inventory := &ArtifactProvider{origins: map[string]string{current: sourceExternal}}
	for _, name := range []string{earlier, current} {
		if got := inventory.Source(name); got != CatalogSourceExternal {
			t.Errorf("with an inventory, Source(%s) = %s, want %s", name, got, CatalogSourceExternal)
		}
	}
	if got := inventory.Source(other); got != CatalogSourceEmbedded {
		t.Errorf("with an inventory, Source(%s) = %s, want %s", other, got, CatalogSourceEmbedded)
	}
}

// Capture lists a site file under overlays/ that is named for the earlier
// accelerator value under its current path, whatever kind of document it is.
// A reference that still uses the path the site gave the file, such as a
// manifest listing, must read it from the captured catalog as it does from
// the live one.
func TestCapturedCatalogReadsSiteFileByItsOwnPath(t *testing.T) {
	ctx := t.Context()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	registry, err := embedded.ReadFile(ctx, RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	const (
		own       = overlaysDir + "vr200-site-config.yaml"
		listed    = overlaysDir + "vera-rubin-nvl72-site-config.yaml"
		configMap = "kind: ConfigMap\napiVersion: v1\nmetadata:\n  name: site-config\n"
	)
	layered, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: providertest.WriteDir(t, map[string][]byte{RegistryFileName: registry, own: []byte(configMap)}),
	})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	snapshot, err := NewCatalogSnapshot(ctx, layered)
	if err != nil {
		t.Fatalf("NewCatalogSnapshot: %v", err)
	}
	inventory := &ArtifactProvider{
		files:   map[string][]byte{listed: []byte(configMap)},
		origins: map[string]string{listed: sourceExternal},
	}
	for label, provider := range map[string]DataProvider{"live": layered, "captured": snapshot, "captured with an inventory": inventory} {
		got, err := provider.ReadFile(ctx, own)
		if err != nil || string(got) != configMap {
			t.Errorf("%s catalog: ReadFile(%s) = %q, %v, want the site's file", label, own, got, err)
		}
		if source := provider.Source(own); source != CatalogSourceExternal {
			t.Errorf("%s catalog: Source(%s) = %s, want %s", label, own, source, CatalogSourceExternal)
		}
	}
}

// An overlay or mixin that names one renamed manifest by both paths is
// refused wherever it is loaded: from a data directory, and as a file loaded
// directly. Without the check the two paths would be read as one and the
// refusal would disappear.
func TestRenamedManifestNamedTwiceIsRefusedAtLoad(t *testing.T) {
	ctx := t.Context()
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	registry, err := embedded.ReadFile(ctx, RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	const (
		earlier = "components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml"
		current = "components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"
		both    = "      manifestFiles:\n        - " + earlier + "\n        - " + current + "\n"
		overlay = "kind: RecipeMetadata\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: site-nvke\nspec:\n  base: nvke\n" +
			"  criteria:\n    service: nvke\n    accelerator: h100\n    os: ubuntu\n    intent: training\n    platform: kubeflow\n"
		refs  = "  componentRefs:\n    - name: network-operator\n      type: Helm\n" + both
		mixin = "kind: RecipeMixin\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: site-policy\nspec:\n" +
			"  componentRefs:\n    - name: network-operator\n" + both
	)
	wantBoth := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("a listing of one manifest by both paths was accepted")
		}
		for _, want := range []string{earlier, current} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not name %s", err, want)
			}
		}
	}
	catalog := func(t *testing.T, files map[string][]byte) error {
		t.Helper()
		files[RegistryFileName] = registry
		layered, err := NewLayeredDataProvider(ctx, embedded, LayeredProviderConfig{ExternalDir: providertest.WriteDir(t, files)})
		if err != nil {
			t.Fatalf("NewLayeredDataProvider: %v", err)
		}
		_, err = LoadMetadataStoreFor(ctx, layered)
		return err
	}

	t.Run("an overlay in a data directory", func(t *testing.T) {
		wantBoth(t, catalog(t, map[string][]byte{overlaysDir + "site.yaml": []byte(overlay + refs)}))
	})
	t.Run("a mixin in a data directory", func(t *testing.T) {
		wantBoth(t, catalog(t, map[string][]byte{"mixins/site-policy.yaml": []byte(mixin)}))
	})
	t.Run("an overlay loaded directly", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "overlay.yaml")
		if err := os.WriteFile(path, []byte(overlay+refs), 0o600); err != nil {
			t.Fatalf("write overlay: %v", err)
		}
		_, err := LoadFromFileWithProvider(ctx, path, "", "test", nil)
		wantBoth(t, err)
	})
	// The same documents listing the manifest once load.
	t.Run("the current path alone", func(t *testing.T) {
		once := strings.Replace(overlay+refs, "        - "+earlier+"\n", "", 1)
		if err := catalog(t, map[string][]byte{overlaysDir + "site.yaml": []byte(once)}); err != nil {
			t.Errorf("an overlay listing the manifest once was refused: %v", err)
		}
	})
}

// Standalone validation reports an overlay that declares the earlier name of
// an overlay another catalog file declares under its current name: the two
// load as one overlay. It holds for a single file checked against a catalog
// and for a whole catalog.
func TestValidateStaticDuplicateAcrossSpellings(t *testing.T) {
	overlay := func(name string) []byte {
		return []byte("kind: RecipeMetadata\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: " + name + "\nspec:\n  base: rke2\n" +
			"  criteria:\n    service: rke2\n    accelerator: vera-rubin-nvl72\n    os: ubuntu\n    intent: training\n    platform: slurm\n")
	}
	const (
		earlierName = "vr200-site-training"
		currentName = "vera-rubin-nvl72-site-training"
	)

	t.Run("a single file against a captured catalog", func(t *testing.T) {
		dataDir := t.TempDir()
		input := filepath.Join(dataDir, "overlays", "mine.yaml")
		if err := os.MkdirAll(filepath.Dir(input), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(input, overlay(earlierName), 0o600); err != nil {
			t.Fatal(err)
		}
		header := RecipeMetadataHeader{Kind: RecipeMetadataKind}
		header.Metadata.Name = earlierName
		captured := &ArtifactProvider{files: map[string][]byte{
			"overlays/mine.yaml":   overlay(earlierName),
			"overlays/theirs.yaml": overlay(currentName),
		}}
		err := validateStaticOverlayName(t.Context(), captured, input, dataDir, header)
		if err == nil || !strings.Contains(err.Error(), "overlays/theirs.yaml") {
			t.Errorf("error = %v, want a duplicate naming overlays/theirs.yaml", err)
		}
		// Another name is not a duplicate.
		captured.files["overlays/theirs.yaml"] = overlay("vera-rubin-nvl72-other-training")
		if err := validateStaticOverlayName(t.Context(), captured, input, dataDir, header); err != nil {
			t.Errorf("a file with another name was reported as a duplicate: %v", err)
		}
	})

	t.Run("a whole catalog", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.CopyFS(dir, GetEmbeddedFS()); err != nil {
			t.Fatal(err)
		}
		for file, name := range map[string]string{"site-a.yaml": earlierName, "site-b.yaml": currentName} {
			if err := os.WriteFile(filepath.Join(dir, "overlays", file), overlay(name), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		diagnostics, err := ValidateStaticDirectory(t.Context(), dir)
		if err != nil {
			t.Fatalf("ValidateStaticDirectory: %v", err)
		}
		reported := false
		for _, d := range diagnostics {
			if strings.Contains(d.Message, "duplicate overlay name") && strings.Contains(d.Message, currentName) {
				reported = true
			}
		}
		if !reported {
			t.Errorf("no duplicate reported for %s; diagnostics: %+v", currentName, diagnostics)
		}
	})
}
