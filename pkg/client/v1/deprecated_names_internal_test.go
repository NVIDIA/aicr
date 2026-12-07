// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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

package aicr

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/serializer"
)

// earlierNVKERecipe returns the stock NVKE Vera Rubin training recipe as the
// release before the rename wrote it: the earlier accelerator value, overlay
// names, manifest paths and tuning accelerator.
func earlierNVKERecipe(t *testing.T, client *Client) *recipe.RecipeResult {
	t.Helper()
	resolved, err := client.ResolveRecipe(t.Context(), RecipeRequest{
		Service: "nvke", Accelerator: "vera-rubin-nvl72", OS: "ubuntu", Intent: "training",
	})
	if err != nil {
		t.Fatalf("setup: ResolveRecipe: %v", err)
	}
	saved := resolved.internal.DeepCopy()
	saved.Criteria.Accelerator = "vr200"
	for i, name := range saved.Metadata.AppliedOverlays {
		saved.Metadata.AppliedOverlays[i] = strings.Replace(name, "vera-rubin-nvl72-", "vr200-", 1)
	}
	listed := false
	for i := range saved.ComponentRefs {
		ref := &saved.ComponentRefs[i]
		for earlier, current := range recipe.RenamedManifests() {
			for _, files := range [][]string{ref.ManifestFiles, ref.PreManifestFiles} {
				for j, file := range files {
					if file == current {
						files[j] = earlier
						listed = true
					}
				}
			}
		}
		if ref.Name == "nodewright-customizations" {
			if _, set := ref.Overrides["accelerator"]; set {
				ref.Overrides["accelerator"] = "vr200"
			}
		}
	}
	if !listed {
		t.Fatal("setup: the NVKE recipe lists no renamed manifest")
	}
	return saved
}

// The notice for an adopted recipe is built from fixed strings. The recipe
// comes from the caller, who for the server is whoever posts one, and
// notices are remembered by subject for the life of the process.
func TestAdoptRecipeNoticeDoesNotQuoteTheRecipe(t *testing.T) {
	client, err := NewClient(WithRecipeSource(EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	var notices []deprecation.Notice
	previous := warnDeprecation
	warnDeprecation = func(n deprecation.Notice) { notices = append(notices, n) }
	t.Cleanup(func() { warnDeprecation = previous })

	const adopted = 5
	for i := range adopted {
		posted := fmt.Sprintf("vr200-posted-%d", i)
		decoded := &recipe.RecipeResult{
			Kind:       recipe.RecipeResultKind,
			APIVersion: "aicr.run/v1",
			Criteria:   &recipe.Criteria{Service: recipe.CriteriaServiceRKE2, Accelerator: recipe.CriteriaAcceleratorH100},
			Validation: &recipe.ValidationConfig{Performance: &recipe.ValidationPhase{Constraints: []recipe.Constraint{
				{Name: "nccl-benchmark-profile", Value: "vr200/posted-" + posted},
			}}},
		}
		decoded.Metadata.AppliedOverlays = []string{"base", posted}
		decoded.Metadata.ExcludedOverlays = []recipe.ExcludedOverlay{{Name: posted + "-excluded"}}
		if _, adoptErr := client.AdoptRecipe(t.Context(), decoded); adoptErr != nil {
			t.Fatalf("AdoptRecipe: %v", adoptErr)
		}
	}
	if len(notices) != adopted {
		t.Fatalf("warned %d times for %d adopted recipes", len(notices), adopted)
	}
	for _, notice := range notices {
		if strings.Contains(notice.Message(), "posted") {
			t.Errorf("the notice %q quotes the recipe", notice.Message())
		}
		if notice.Subject != notices[0].Subject {
			t.Errorf("subject %q differs from %q: one entry per posted recipe", notice.Subject, notices[0].Subject)
		}
	}
}

// A recipe written by the release before the rename bundles through the SDK,
// and one that names a renamed manifest by both paths is refused.
func TestBundleComponentsFromEarlierReleaseRecipe(t *testing.T) {
	client, err := NewClient(WithRecipeSource(EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	adopted, err := client.AdoptRecipe(t.Context(), earlierNVKERecipe(t, client))
	if err != nil {
		t.Fatalf("AdoptRecipe: %v", err)
	}
	components, err := client.BundleComponents(t.Context(), adopted)
	if err != nil {
		t.Fatalf("BundleComponents: %v", err)
	}
	policy := false
	for _, component := range components {
		if component.Component.Name == "network-operator" {
			policy = strings.Contains(string(component.Manifests), "kind: NicClusterPolicy")
		}
	}
	if !policy {
		t.Error("the bundle of the earlier recipe carries no NicClusterPolicy for network-operator")
	}

	both := earlierNVKERecipe(t, client)
	for i := range both.ComponentRefs {
		ref := &both.ComponentRefs[i]
		for earlier, current := range recipe.RenamedManifests() {
			for _, file := range ref.ManifestFiles {
				if file == earlier {
					ref.ManifestFiles = append(ref.ManifestFiles, current)
				}
			}
		}
	}
	adoptedBoth, err := client.AdoptRecipe(t.Context(), both)
	if err != nil {
		t.Fatalf("AdoptRecipe: %v", err)
	}
	_, err = client.BundleComponents(t.Context(), adoptedBoth)
	if err == nil {
		t.Fatal("a recipe naming one manifest by both paths was bundled")
	}
	if !strings.Contains(err.Error(), "nvke-vr200.yaml") || !strings.Contains(err.Error(), "nvke-vera-rubin-nvl72.yaml") {
		t.Errorf("error %q does not name both paths", err)
	}
}

// Inheriting from a recipe written by the release before the rename gives a
// recipe with no earlier name in it, and a source that names a renamed
// manifest by both paths is refused when its manifest lists are inherited.
func TestResolveRecipeInheritFromEarlierReleaseRecipe(t *testing.T) {
	client, err := NewClient(WithRecipeSource(EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	request := RecipeRequest{Service: "nvke", Accelerator: "vera-rubin-nvl72", OS: "ubuntu", Intent: "training"}

	write := func(t *testing.T, saved *recipe.RecipeResult) string {
		t.Helper()
		data, marshalErr := serializer.MarshalYAMLDeterministic(saved)
		if marshalErr != nil {
			t.Fatalf("setup: marshal: %v", marshalErr)
		}
		if !strings.Contains(string(data), "vr200") {
			t.Fatal("setup: the saved recipe carries no earlier name")
		}
		path := filepath.Join(t.TempDir(), "saved.yaml")
		if writeErr := os.WriteFile(path, data, 0o600); writeErr != nil {
			t.Fatalf("setup: write: %v", writeErr)
		}
		return path
	}

	request.InheritFrom = write(t, earlierNVKERecipe(t, client))
	result, err := client.ResolveRecipe(t.Context(), request)
	if err != nil {
		t.Fatalf("ResolveRecipe: %v", err)
	}
	data, err := serializer.MarshalYAMLDeterministic(result.internal)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(data), "vr200") {
		t.Errorf("the inherited recipe carries an earlier name:\n%s", data)
	}

	both := earlierNVKERecipe(t, client)
	for i := range both.ComponentRefs {
		ref := &both.ComponentRefs[i]
		for earlier, current := range recipe.RenamedManifests() {
			for _, file := range ref.ManifestFiles {
				if file == earlier {
					ref.ManifestFiles = append(ref.ManifestFiles, current)
				}
			}
		}
	}
	request.InheritFrom = write(t, both)
	if _, bothErr := client.ResolveRecipe(t.Context(), request); bothErr == nil {
		t.Error("an inheritance source naming one manifest by both paths was accepted")
	}
	request.Inherit = "namespace"
	if _, namespaceErr := client.ResolveRecipe(t.Context(), request); namespaceErr != nil {
		t.Errorf("namespace inheritance takes no manifest list, yet the source was refused: %v", namespaceErr)
	}
}

// Under a catalog captured with an artifact inventory the inheritance source
// is read without a provider. A recipe written by the release before the
// rename is read in the current names there too, and one that names a
// renamed manifest by both paths is refused.
func TestReadInheritanceSourceFromEarlierReleaseRecipe(t *testing.T) {
	client, err := NewClient(WithRecipeSource(EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	write := func(t *testing.T, saved *recipe.RecipeResult) string {
		t.Helper()
		data, marshalErr := serializer.MarshalYAMLDeterministic(saved)
		if marshalErr != nil {
			t.Fatalf("setup: marshal: %v", marshalErr)
		}
		path := filepath.Join(t.TempDir(), "saved.yaml")
		if writeErr := os.WriteFile(path, data, 0o600); writeErr != nil {
			t.Fatalf("setup: write: %v", writeErr)
		}
		return path
	}

	source, err := readInheritanceSource(t.Context(), write(t, earlierNVKERecipe(t, client)), recipe.InheritAll)
	if err != nil {
		t.Fatalf("readInheritanceSource: %v", err)
	}
	data, err := serializer.MarshalYAMLDeterministic(source)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(data), "vr200") {
		t.Errorf("the inheritance source still carries an earlier name:\n%s", data)
	}
	if _, deprecated := source.DeprecatedNotice(); deprecated {
		t.Error("the inheritance source still carries an earlier spelling")
	}

	both := earlierNVKERecipe(t, client)
	for i := range both.ComponentRefs {
		ref := &both.ComponentRefs[i]
		for earlier, current := range recipe.RenamedManifests() {
			for _, file := range ref.ManifestFiles {
				if file == earlier {
					ref.ManifestFiles = append(ref.ManifestFiles, current)
				}
			}
		}
	}
	if _, err := readInheritanceSource(t.Context(), write(t, both), recipe.InheritAll); err == nil {
		t.Error("an inheritance source naming one manifest by both paths was accepted")
	}
}
