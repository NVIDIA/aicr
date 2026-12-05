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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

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

func TestRecipeNameSpellings(t *testing.T) {
	tests := []struct {
		name        string
		earlier     string
		current     string
		wantRenamed bool
	}{
		{"leaf overlay", "vr200-rke2-ubuntu-training", "vera-rubin-nvl72-rke2-ubuntu-training", true},
		{"dashboard segment", "vr200-ubuntu", "vera-rubin-nvl72-ubuntu", true},
		{"accelerator alone", "vr200", "vera-rubin-nvl72", true},
		{"another accelerator", "gb200-eks-ubuntu-training", "gb200-eks-ubuntu-training", false},
		{"prefix of a longer value", "vr2000-rke2", "vr2000-rke2", false},
		{"not a leading segment", "rke2-vr200", "rke2-vr200", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, renamed := CurrentRecipeName(tt.earlier)
			if got != tt.current || renamed != tt.wantRenamed {
				t.Errorf("CurrentRecipeName(%q) = %q, %v; want %q, %v",
					tt.earlier, got, renamed, tt.current, tt.wantRenamed)
			}
			if !tt.wantRenamed {
				return
			}
			back, ok := EarlierRecipeName(tt.current)
			if back != tt.earlier || !ok {
				t.Errorf("EarlierRecipeName(%q) = %q, %v; want %q, true", tt.current, back, ok, tt.earlier)
			}
		})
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

	provider, err := NewLayeredDataProvider(embedded, LayeredProviderConfig{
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

// A hydrated recipe written by an earlier release names the accelerator and
// its overlays by the earlier spellings.
func TestRecipeResultNormalizeDeprecated(t *testing.T) {
	var nilResult *RecipeResult
	if _, deprecated := nilResult.NormalizeDeprecated(); deprecated {
		t.Error("nil recipe reported a deprecated value")
	}

	result := &RecipeResult{Criteria: &Criteria{Accelerator: earlierAccelerator}}
	result.Metadata.AppliedOverlays = []string{"base", "rke2", "vr200-rke2-ubuntu-training"}
	result.Metadata.ExcludedOverlays = []ExcludedOverlay{{Name: "vr200-rke2-ubuntu-training-kubeflow"}}
	result.ComponentRefs = []ComponentRef{{
		Name: "sriov-ib-networks",
		ManifestFiles: []string{
			"components/sriov-ib-networks/manifests/nvke-vr200.yaml",
			"components/sriov-ib-networks/manifests/other.yaml",
		},
	}}

	if _, deprecated := result.NormalizeDeprecated(); !deprecated {
		t.Error("the earlier accelerator was not reported")
	}
	if result.Criteria.Accelerator != CriteriaAcceleratorVeraRubinNVL72 {
		t.Errorf("criteria.accelerator = %q, want %q", result.Criteria.Accelerator, CriteriaAcceleratorVeraRubinNVL72)
	}
	wantApplied := []string{"base", "rke2", "vera-rubin-nvl72-rke2-ubuntu-training"}
	if !slices.Equal(result.Metadata.AppliedOverlays, wantApplied) {
		t.Errorf("appliedOverlays = %v, want %v", result.Metadata.AppliedOverlays, wantApplied)
	}
	if got, want := result.Metadata.ExcludedOverlays[0].Name, "vera-rubin-nvl72-rke2-ubuntu-training-kubeflow"; got != want {
		t.Errorf("excludedOverlays[0].name = %q, want %q", got, want)
	}
	wantFiles := []string{
		"components/sriov-ib-networks/manifests/nvke-vera-rubin-nvl72.yaml",
		"components/sriov-ib-networks/manifests/other.yaml",
	}
	if !slices.Equal(result.ComponentRefs[0].ManifestFiles, wantFiles) {
		t.Errorf("manifestFiles = %v, want %v", result.ComponentRefs[0].ManifestFiles, wantFiles)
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
	provider, err := NewLayeredDataProvider(embedded, LayeredProviderConfig{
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
	provider, err := NewLayeredDataProvider(embedded, LayeredProviderConfig{
		ExternalDir: providertest.WriteDir(t, map[string][]byte{
			RegistryFileName:                           registry,
			overlaysDir + "vr200-site.yaml":            overlay("vr200-site"),
			overlaysDir + "vera-rubin-nvl72-site.yaml": overlay("vera-rubin-nvl72-site"),
		}),
	})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	_, err = LoadMetadataStoreFor(ctx, provider)
	if err == nil {
		t.Fatal("a catalog defining one overlay under both spellings loaded without error")
	}
	for _, want := range []string{"vr200-site.yaml", "vera-rubin-nvl72-site.yaml", `"vera-rubin-nvl72-site"`} {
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

// A recipe migrated only in part still names an overlay the earlier way. It
// is rewritten, announced, and kept available as it was recorded.
func TestRecipeResultPartialMigration(t *testing.T) {
	result := &RecipeResult{Criteria: &Criteria{Accelerator: CriteriaAcceleratorVeraRubinNVL72}}
	result.Metadata.AppliedOverlays = []string{"base", "vr200-rke2-ubuntu-training"}

	notice, deprecated := result.NormalizeDeprecated()
	if !deprecated {
		t.Fatal("a recipe naming an overlay the earlier way was not announced")
	}
	if !strings.Contains(notice.Subject, "vr200-rke2-ubuntu-training") || notice.RemovedIn != "v2.0.0" {
		t.Errorf("notice = %+v, want it to name the earlier overlay and v2.0.0", notice)
	}
	if got := result.Metadata.AppliedOverlays[1]; got != "vera-rubin-nvl72-rke2-ubuntu-training" {
		t.Errorf("appliedOverlays[1] = %q, want the current name", got)
	}
	recorded := result.AsRecorded()
	if recorded == result || recorded.Metadata.AppliedOverlays[1] != "vr200-rke2-ubuntu-training" {
		t.Errorf("AsRecorded() = %v, want the recipe with the names it was loaded with", recorded.Metadata.AppliedOverlays)
	}
	if copied := result.DeepCopy().AsRecorded(); copied.Metadata.AppliedOverlays[1] != "vr200-rke2-ubuntu-training" {
		t.Error("a copy of the recipe lost its recorded form")
	}

	untouched := &RecipeResult{Criteria: &Criteria{Accelerator: CriteriaAcceleratorH100}}
	untouched.Metadata.AppliedOverlays = []string{"base", "h100-eks-ubuntu-training"}
	if _, deprecated := untouched.NormalizeDeprecated(); deprecated {
		t.Error("a recipe with current names was announced as deprecated")
	}
	if untouched.AsRecorded() != untouched {
		t.Error("AsRecorded() of an unchanged recipe should be the recipe itself")
	}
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

// A recipe edited after it was loaded is still identified by its content as
// it stands: AsRecorded restores only the spellings loading rewrote, and a
// copy of the recipe cannot change what the original reports.
func TestAsRecordedKeepsLaterEdits(t *testing.T) {
	loaded := &RecipeResult{Criteria: &Criteria{Accelerator: earlierAccelerator}}
	loaded.Metadata.AppliedOverlays = []string{"base", "vr200-rke2-ubuntu-training"}
	loaded.Metadata.ExcludedOverlays = []ExcludedOverlay{{Name: "vr200-rke2-site-gate"}}
	loaded.Metadata.ConstraintWarnings = []ConstraintWarning{{Overlay: "vr200-rke2-site-gate", Constraint: "K8s.server.version"}}
	loaded.ComponentRefs = []ComponentRef{{
		Name:             "cert-manager",
		Namespace:        "cert-manager",
		PreManifestFiles: []string{"components/sriov-ib-networks/manifests/nvke-vr200.yaml"},
	}}
	if _, deprecated := loaded.NormalizeDeprecated(); !deprecated {
		t.Fatal("the earlier spellings were not rewritten")
	}
	if got, want := loaded.Metadata.ConstraintWarnings[0].Overlay, loaded.Metadata.ExcludedOverlays[0].Name; got != want {
		t.Errorf("constraintWarnings names %q but excludedOverlays names %q; one overlay has two names", got, want)
	}
	if got, want := loaded.ComponentRefs[0].PreManifestFiles[0], "components/sriov-ib-networks/manifests/nvke-vera-rubin-nvl72.yaml"; got != want {
		t.Errorf("preManifestFiles[0] = %q, want %q", got, want)
	}

	edited := loaded.DeepCopy()
	edited.ComponentRefs[0].Namespace = "site-cert-manager"

	recorded := edited.AsRecorded()
	if got := recorded.ComponentRefs[0].Namespace; got != "site-cert-manager" {
		t.Errorf("recorded namespace = %q; the edit made after loading was dropped", got)
	}
	if string(recorded.Criteria.Accelerator) != earlierAccelerator ||
		recorded.Metadata.AppliedOverlays[1] != "vr200-rke2-ubuntu-training" ||
		recorded.Metadata.ConstraintWarnings[0].Overlay != "vr200-rke2-site-gate" ||
		recorded.ComponentRefs[0].PreManifestFiles[0] != "components/sriov-ib-networks/manifests/nvke-vr200.yaml" {

		t.Errorf("recorded spellings were not restored: %+v %v %+v %v", recorded.Criteria,
			recorded.Metadata.AppliedOverlays, recorded.Metadata.ConstraintWarnings, recorded.ComponentRefs[0].PreManifestFiles)
	}

	// Changing what one recipe reports as recorded must not reach another.
	recorded.Metadata.AppliedOverlays[1] = "tampered"
	recorded.Criteria.Accelerator = "tampered"
	original := loaded.AsRecorded()
	if original.Metadata.AppliedOverlays[1] != "vr200-rke2-ubuntu-training" || string(original.Criteria.Accelerator) != earlierAccelerator {
		t.Errorf("the original's recorded form changed: %v %q", original.Metadata.AppliedOverlays, original.Criteria.Accelerator)
	}
	if original.ComponentRefs[0].Namespace != "cert-manager" {
		t.Errorf("the original picked up the copy's edit: namespace %q", original.ComponentRefs[0].Namespace)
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

// A recipe migrated only in part can hold one overlay name in both spellings:
// here the excluded-overlay entry is already current and the constraint
// warning is not. Restoring by name alone would rewrite the entry that was
// current all along and change the recipe's digest.
func TestAsRecordedRestoresEachPlaceSeparately(t *testing.T) {
	loaded := &RecipeResult{Criteria: &Criteria{Accelerator: CriteriaAcceleratorVeraRubinNVL72}}
	loaded.Metadata.ExcludedOverlays = []ExcludedOverlay{{Name: "vera-rubin-nvl72-rke2-site-gate"}}
	loaded.Metadata.ConstraintWarnings = []ConstraintWarning{{Overlay: "vr200-rke2-site-gate"}}
	before := loaded.DeepCopy()

	if _, deprecated := loaded.NormalizeDeprecated(); !deprecated {
		t.Fatal("the earlier spelling was not rewritten")
	}
	recorded := loaded.AsRecorded()
	if got, want := recorded.Metadata.ExcludedOverlays[0].Name, before.Metadata.ExcludedOverlays[0].Name; got != want {
		t.Errorf("excludedOverlays[0].name restored to %q, but the file held %q", got, want)
	}
	if got, want := recorded.Metadata.ConstraintWarnings[0].Overlay, before.Metadata.ConstraintWarnings[0].Overlay; got != want {
		t.Errorf("constraintWarnings[0].overlay restored to %q, but the file held %q", got, want)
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
			provider, err := NewLayeredDataProvider(embedded, LayeredProviderConfig{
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

// One overlay can have several constraint warnings. A file edited by hand can
// name the overlay the current way in one and the earlier way in another, and
// each has to come back as the file held it.
func TestAsRecordedRestoresEachOccurrence(t *testing.T) {
	loaded := &RecipeResult{Criteria: &Criteria{Accelerator: CriteriaAcceleratorVeraRubinNVL72}}
	loaded.Metadata.ConstraintWarnings = []ConstraintWarning{
		{Overlay: "vera-rubin-nvl72-rke2-site-gate", Constraint: "K8s.server.version"},
		{Overlay: "vr200-rke2-site-gate", Constraint: "OS.release.VERSION_ID"},
	}
	loaded.Metadata.AppliedOverlays = []string{"vera-rubin-nvl72-rke2-ubuntu-training", "vr200-rke2-ubuntu-training"}
	before := loaded.DeepCopy()

	if _, deprecated := loaded.NormalizeDeprecated(); !deprecated {
		t.Fatal("the earlier spellings were not rewritten")
	}
	recorded := loaded.AsRecorded()
	for i := range before.Metadata.ConstraintWarnings {
		if got, want := recorded.Metadata.ConstraintWarnings[i].Overlay, before.Metadata.ConstraintWarnings[i].Overlay; got != want {
			t.Errorf("constraintWarnings[%d].overlay restored to %q, but the file held %q", i, got, want)
		}
	}
	if !slices.Equal(recorded.Metadata.AppliedOverlays, before.Metadata.AppliedOverlays) {
		t.Errorf("appliedOverlays restored to %v, but the file held %v", recorded.Metadata.AppliedOverlays, before.Metadata.AppliedOverlays)
	}
}

// A saved RKE2 recipe sets the tuning accelerator to the earlier value. It is
// read with the current one, so the loaded recipe agrees with its criteria,
// and restored for the recipe's recorded form.
func TestRecipeResultTunedAcceleratorOverride(t *testing.T) {
	loaded := &RecipeResult{Criteria: &Criteria{Accelerator: earlierAccelerator}}
	loaded.ComponentRefs = []ComponentRef{
		{Name: nodewrightCustomizationsComponent, Overrides: map[string]any{"service": "rke2", "accelerator": earlierAccelerator}},
		{Name: "another-component", Overrides: map[string]any{"accelerator": earlierAccelerator}},
	}
	if _, deprecated := loaded.NormalizeDeprecated(); !deprecated {
		t.Fatal("the earlier spellings were not rewritten")
	}
	if got := loaded.ComponentRefs[0].Overrides["accelerator"]; got != string(CriteriaAcceleratorVeraRubinNVL72) {
		t.Errorf("loaded tuning accelerator = %v, want the current value", got)
	}
	if got := loaded.ComponentRefs[1].Overrides["accelerator"]; got != earlierAccelerator {
		t.Errorf("another component's override was rewritten to %v", got)
	}
	recorded := loaded.AsRecorded()
	if got := recorded.ComponentRefs[0].Overrides["accelerator"]; got != earlierAccelerator {
		t.Errorf("recorded tuning accelerator = %v, want the value the file held", got)
	}
	if got := loaded.ComponentRefs[0].Overrides["accelerator"]; got != string(CriteriaAcceleratorVeraRubinNVL72) {
		t.Errorf("restoring the recorded form changed the loaded recipe: %v", got)
	}

	// A recipe whose only earlier spelling is this override is still announced.
	only := &RecipeResult{Criteria: &Criteria{Accelerator: CriteriaAcceleratorVeraRubinNVL72}}
	only.ComponentRefs = []ComponentRef{{Name: nodewrightCustomizationsComponent, Overrides: map[string]any{"accelerator": earlierAccelerator}}}
	if _, deprecated := only.NormalizeDeprecated(); !deprecated {
		t.Error("a recipe whose tuning accelerator used the earlier value was not announced")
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
	provider, err := NewLayeredDataProvider(embedded, LayeredProviderConfig{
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

// The file may pad or case the tuning accelerator. The recorded form has to
// hold exactly what the file held, or the recipe's digest changes.
func TestAsRecordedKeepsTunedAcceleratorVerbatim(t *testing.T) {
	const held = " vr200 "
	loaded := &RecipeResult{Criteria: &Criteria{Accelerator: CriteriaAcceleratorVeraRubinNVL72}}
	loaded.ComponentRefs = []ComponentRef{{Name: nodewrightCustomizationsComponent, Overrides: map[string]any{"accelerator": held}}}
	if _, deprecated := loaded.NormalizeDeprecated(); !deprecated {
		t.Fatal("the padded earlier value was not rewritten")
	}
	if got := loaded.ComponentRefs[0].Overrides["accelerator"]; got != string(CriteriaAcceleratorVeraRubinNVL72) {
		t.Errorf("loaded tuning accelerator = %q, want the current value", got)
	}
	if got := loaded.AsRecorded().ComponentRefs[0].Overrides["accelerator"]; got != held {
		t.Errorf("recorded tuning accelerator = %q, want %q exactly", got, held)
	}
}

// A caller can insert an entry after loading. The entries that were there
// still come back as the file held them, wherever they now sit.
func TestAsRecordedSurvivesInsertedEntries(t *testing.T) {
	const earlier = "components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml"
	loaded := &RecipeResult{Criteria: &Criteria{Accelerator: earlierAccelerator}}
	loaded.Metadata.AppliedOverlays = []string{"base", "vr200-nvke-ubuntu-training"}
	loaded.ComponentRefs = []ComponentRef{{Name: "network-operator", ManifestFiles: []string{earlier}}}
	if _, deprecated := loaded.NormalizeDeprecated(); !deprecated {
		t.Fatal("the earlier spellings were not rewritten")
	}

	edited := loaded.DeepCopy()
	edited.ComponentRefs[0].ManifestFiles = append([]string{"components/network-operator/manifests/nfd-network-rule.yaml"},
		edited.ComponentRefs[0].ManifestFiles...)
	edited.Metadata.AppliedOverlays = append([]string{"site-first"}, edited.Metadata.AppliedOverlays...)

	recorded := edited.AsRecorded()
	wantFiles := []string{"components/network-operator/manifests/nfd-network-rule.yaml", earlier}
	if !slices.Equal(recorded.ComponentRefs[0].ManifestFiles, wantFiles) {
		t.Errorf("manifestFiles = %v, want %v", recorded.ComponentRefs[0].ManifestFiles, wantFiles)
	}
	wantApplied := []string{"site-first", "base", "vr200-nvke-ubuntu-training"}
	if !slices.Equal(recorded.Metadata.AppliedOverlays, wantApplied) {
		t.Errorf("appliedOverlays = %v, want %v", recorded.Metadata.AppliedOverlays, wantApplied)
	}
}

// A saved recipe can carry a benchmark profile that names the earlier
// accelerator. It is read with the current one, announced even when it is
// the only earlier spelling in the file, and restored for the recorded form.
func TestRecipeResultBenchmarkProfile(t *testing.T) {
	loaded := &RecipeResult{Criteria: &Criteria{Accelerator: CriteriaAcceleratorVeraRubinNVL72}}
	loaded.Validation = &ValidationConfig{Performance: &ValidationPhase{Constraints: []Constraint{
		{Name: "nccl-all-reduce-bw", Value: ">= 600"},
		{Name: benchmarkProfileConstraint, Value: "vr200/rke2"},
	}}}
	notice, deprecated := loaded.NormalizeDeprecated()
	if !deprecated {
		t.Fatal("a recipe whose only earlier spelling is a benchmark profile was not announced")
	}
	if !strings.Contains(notice.Subject, "vr200/rke2") {
		t.Errorf("notice subject = %q, want it to name the earlier benchmark profile", notice.Subject)
	}
	constraints := loaded.Validation.Performance.Constraints
	if got, want := constraints[1].Value, "vera-rubin-nvl72/rke2"; got != want {
		t.Errorf("loaded benchmark profile = %q, want %q", got, want)
	}
	if constraints[0].Value != ">= 600" {
		t.Errorf("another constraint was rewritten to %q", constraints[0].Value)
	}
	if got := loaded.AsRecorded().Validation.Performance.Constraints[1].Value; got != "vr200/rke2" {
		t.Errorf("recorded benchmark profile = %q, want the value the file held", got)
	}
}

// A mixin or overlay that names one manifest by both its earlier and its
// current path names it once after the rewrite, so a caller is not handed the
// same object twice. A repeat that no rewrite produced is left as it was.
func TestNormalizeDeprecatedComponentRefsDropsRepeats(t *testing.T) {
	const (
		earlier = "components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml"
		current = "components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"
		other   = "components/network-operator/manifests/other.yaml"
	)
	refs := []ComponentRef{
		{Name: "network-operator", ManifestFiles: []string{earlier, other, current, other}},
		{Name: "untouched", ManifestFiles: []string{other, other}},
	}
	normalizeDeprecatedComponentRefs(refs, "mixin.yaml")

	if want := []string{current, other, other}; !slices.Equal(refs[0].ManifestFiles, want) {
		t.Errorf("manifestFiles = %v, want %v", refs[0].ManifestFiles, want)
	}
	if want := []string{other, other}; !slices.Equal(refs[1].ManifestFiles, want) {
		t.Errorf("a list no rewrite touched changed: %v", refs[1].ManifestFiles)
	}
}

// A caller can load a recipe, set its accelerator again to the deprecated
// constant its configuration still holds, and adopt it. That normalizes the
// recipe a second time, with the names already current. The second pass must
// keep what the first recorded, or the attestation changes for a recipe the
// caller did not really alter.
func TestRenormalizingKeepsTheFirstRecord(t *testing.T) {
	loaded := &RecipeResult{Criteria: &Criteria{Accelerator: earlierAccelerator}}
	loaded.Metadata.AppliedOverlays = []string{"base", "vr200-rke2-ubuntu-training"}
	loaded.ComponentRefs = []ComponentRef{{
		Name:          nodewrightCustomizationsComponent,
		Overrides:     map[string]any{"accelerator": earlierAccelerator},
		ManifestFiles: []string{"components/sriov-ib-networks/manifests/nvke-vr200.yaml"},
	}}
	before := loaded.DeepCopy()
	if _, deprecated := loaded.NormalizeDeprecated(); !deprecated {
		t.Fatal("the earlier spellings were not rewritten")
	}

	again := loaded.DeepCopy()
	again.Criteria.Accelerator = CriteriaAcceleratorVR200
	if _, deprecated := again.NormalizeDeprecated(); !deprecated {
		t.Fatal("the accelerator set again was not rewritten")
	}

	recorded := again.AsRecorded()
	if recorded.Criteria.Accelerator != before.Criteria.Accelerator {
		t.Errorf("recorded accelerator = %q, want %q", recorded.Criteria.Accelerator, before.Criteria.Accelerator)
	}
	if !slices.Equal(recorded.Metadata.AppliedOverlays, before.Metadata.AppliedOverlays) {
		t.Errorf("recorded appliedOverlays = %v, want %v", recorded.Metadata.AppliedOverlays, before.Metadata.AppliedOverlays)
	}
	if got, want := recorded.ComponentRefs[0].Overrides["accelerator"], before.ComponentRefs[0].Overrides["accelerator"]; got != want {
		t.Errorf("recorded tuning accelerator = %v, want %v", got, want)
	}
	if !slices.Equal(recorded.ComponentRefs[0].ManifestFiles, before.ComponentRefs[0].ManifestFiles) {
		t.Errorf("recorded manifestFiles = %v, want %v", recorded.ComponentRefs[0].ManifestFiles, before.ComponentRefs[0].ManifestFiles)
	}

	// A pass that finds nothing to rewrite leaves the record in place too.
	unchanged := loaded.DeepCopy()
	if _, deprecated := unchanged.NormalizeDeprecated(); deprecated {
		t.Error("a recipe already normalized was reported as rewritten")
	}
	if got := unchanged.AsRecorded().Metadata.AppliedOverlays[1]; got != "vr200-rke2-ubuntu-training" {
		t.Errorf("a pass with nothing to rewrite dropped the record: appliedOverlays[1] = %q", got)
	}
}

// Two warnings for one overlay differ in the constraint that failed. A file
// can name the overlay the earlier way in just one of them, and a caller can
// reorder them after loading. Each still comes back as the file held it.
func TestAsRecordedTellsWarningsApartByConstraint(t *testing.T) {
	loaded := &RecipeResult{Criteria: &Criteria{Accelerator: CriteriaAcceleratorVeraRubinNVL72}}
	loaded.Metadata.ConstraintWarnings = []ConstraintWarning{
		{Overlay: "vera-rubin-nvl72-rke2-site-gate", Constraint: "K8s.server.version"},
		{Overlay: "vr200-rke2-site-gate", Constraint: "OS.release.VERSION_ID"},
	}
	if _, deprecated := loaded.NormalizeDeprecated(); !deprecated {
		t.Fatal("the earlier spelling was not rewritten")
	}

	reordered := loaded.DeepCopy()
	warnings := reordered.Metadata.ConstraintWarnings
	warnings[0], warnings[1] = warnings[1], warnings[0]

	want := map[string]string{
		"K8s.server.version":    "vera-rubin-nvl72-rke2-site-gate",
		"OS.release.VERSION_ID": "vr200-rke2-site-gate",
	}
	for _, warning := range reordered.AsRecorded().Metadata.ConstraintWarnings {
		if warning.Overlay != want[warning.Constraint] {
			t.Errorf("warning for %s names %q, but the file held %q", warning.Constraint, warning.Overlay, want[warning.Constraint])
		}
	}
	for _, warning := range loaded.AsRecorded().Metadata.ConstraintWarnings {
		if warning.Overlay != want[warning.Constraint] {
			t.Errorf("in file order: warning for %s names %q, want %q", warning.Constraint, warning.Overlay, want[warning.Constraint])
		}
	}
}

// A caller can put an earlier leaf name back into a loaded recipe and adopt
// it. The second pass rewrites that one name, and must not lose the record
// of the other names the first pass rewrote in the same list.
func TestRenormalizingOneNameKeepsTheOthers(t *testing.T) {
	file := []string{"base", "vr200-rke2-ubuntu-training", "vr200-rke2-ubuntu-training-kubeflow"}
	loaded := &RecipeResult{Criteria: &Criteria{Accelerator: earlierAccelerator}}
	loaded.Metadata.AppliedOverlays = slices.Clone(file)
	if _, deprecated := loaded.NormalizeDeprecated(); !deprecated {
		t.Fatal("the earlier spellings were not rewritten")
	}

	again := loaded.DeepCopy()
	again.Metadata.AppliedOverlays[2] = "vr200-rke2-ubuntu-training-kubeflow"
	if _, deprecated := again.NormalizeDeprecated(); !deprecated {
		t.Fatal("the leaf name put back was not rewritten")
	}
	if got := again.AsRecorded().Metadata.AppliedOverlays; !slices.Equal(got, file) {
		t.Errorf("recorded appliedOverlays = %v, want %v", got, file)
	}
	if got := again.AsRecorded().Criteria.Accelerator; string(got) != earlierAccelerator {
		t.Errorf("recorded accelerator = %q, want the value the file held", got)
	}
}

// Two warnings for one overlay can fail the same constraint and differ only
// in the value they expected. Removing one after loading must leave the other
// as the file held it.
func TestAsRecordedTellsWarningsApartByExpectedValue(t *testing.T) {
	loaded := &RecipeResult{Criteria: &Criteria{Accelerator: CriteriaAcceleratorVeraRubinNVL72}}
	loaded.Metadata.ConstraintWarnings = []ConstraintWarning{
		{Overlay: "vr200-rke2-site-gate", Constraint: "NodeTopology.gpu-nodes.label", Expected: "fabric=ib"},
		{Overlay: "vera-rubin-nvl72-rke2-site-gate", Constraint: "NodeTopology.gpu-nodes.label", Expected: "tuning=on"},
	}
	if _, deprecated := loaded.NormalizeDeprecated(); !deprecated {
		t.Fatal("the earlier spelling was not rewritten")
	}

	edited := loaded.DeepCopy()
	edited.Metadata.ConstraintWarnings = edited.Metadata.ConstraintWarnings[1:]

	remaining := edited.AsRecorded().Metadata.ConstraintWarnings
	if len(remaining) != 1 || remaining[0].Overlay != "vera-rubin-nvl72-rke2-site-gate" {
		t.Errorf("the surviving warning came back as %+v, but the file held the current name for it", remaining)
	}
	all := loaded.AsRecorded().Metadata.ConstraintWarnings
	if all[0].Overlay != "vr200-rke2-site-gate" || all[1].Overlay != "vera-rubin-nvl72-rke2-site-gate" {
		t.Errorf("unedited warnings came back as %+v", all)
	}
}

// A caller can replace a padded earlier tuning value with a padded current
// one after loading. That is an edit, not the value loading wrote, so the
// recorded form keeps it.
func TestAsRecordedKeepsAnEditedTunedAccelerator(t *testing.T) {
	loaded := &RecipeResult{Criteria: &Criteria{Accelerator: CriteriaAcceleratorVeraRubinNVL72}}
	loaded.ComponentRefs = []ComponentRef{{Name: nodewrightCustomizationsComponent, Overrides: map[string]any{"accelerator": " vr200 "}}}
	if _, deprecated := loaded.NormalizeDeprecated(); !deprecated {
		t.Fatal("the padded earlier value was not rewritten")
	}

	edited := loaded.DeepCopy()
	edited.ComponentRefs[0].Overrides["accelerator"] = " vera-rubin-nvl72 "
	if _, deprecated := edited.NormalizeDeprecated(); deprecated {
		t.Error("a current value was reported as deprecated")
	}
	if got := edited.AsRecorded().ComponentRefs[0].Overrides["accelerator"]; got != " vera-rubin-nvl72 " {
		t.Errorf("recorded tuning accelerator = %q, want the value the caller set", got)
	}
	if got := loaded.AsRecorded().ComponentRefs[0].Overrides["accelerator"]; got != " vr200 " {
		t.Errorf("the unedited recipe's recorded value = %q, want %q", got, " vr200 ")
	}
}
