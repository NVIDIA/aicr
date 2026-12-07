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

package bundler

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
)

// resolveVeraRubin resolves the stock Vera Rubin training recipe for service
// against provider.
func resolveVeraRubin(t *testing.T, provider recipe.DataProvider, service recipe.CriteriaServiceType) *recipe.RecipeResult {
	t.Helper()
	rr, err := recipe.NewBuilder(recipe.WithDataProvider(provider)).BuildFromCriteria(t.Context(), &recipe.Criteria{
		Service: service, Accelerator: recipe.CriteriaAcceleratorVeraRubinNVL72,
		OS: recipe.CriteriaOSUbuntu, Intent: recipe.CriteriaIntentTraining,
	})
	if err != nil {
		t.Fatalf("setup: BuildFromCriteria: %v", err)
	}
	return rr
}

// asEarlierRelease returns rr as the release before the rename wrote it: the
// earlier accelerator value, overlay names, manifest paths and tuning
// accelerator, bound to the same catalog.
func asEarlierRelease(t *testing.T, rr *recipe.RecipeResult) *recipe.RecipeResult {
	t.Helper()
	saved := rr.DeepCopy()
	saved.BindDataProvider(rr.DataProvider())
	saved.Criteria.Accelerator = "vr200"
	for i, name := range saved.Metadata.AppliedOverlays {
		saved.Metadata.AppliedOverlays[i] = strings.Replace(name, "vera-rubin-nvl72-", "vr200-", 1)
	}
	for i := range saved.ComponentRefs {
		ref := &saved.ComponentRefs[i]
		for earlier, current := range recipe.RenamedManifests() {
			for _, files := range [][]string{ref.ManifestFiles, ref.PreManifestFiles} {
				for j, file := range files {
					if file == current {
						files[j] = earlier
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
	if _, deprecated := saved.DeprecatedNotice(); !deprecated {
		t.Fatal("setup: the recipe carries no earlier spelling")
	}
	return saved
}

// makeBundle bundles rr with the selectors the stock recipes need and returns
// the output directory.
func makeBundle(t *testing.T, rr *recipe.RecipeResult, extra ...config.Option) (string, error) {
	t.Helper()
	opts := append([]config.Option{
		config.WithDeployer(config.DeployerHelm),
		config.WithVersion("v0.0.0-test"),
		config.WithDeterministic(true),
		config.WithSystemNodeSelector(map[string]string{"nodeGroup": "system"}),
		config.WithAcceleratedNodeSelector(map[string]string{"nvidia.com/gpu.present": "true"}),
		config.WithStorageClass("test-rwo"),
		config.WithSharedStorageClass("test-rwx"),
		config.WithEstimatedNodeCount(3),
	}, extra...)
	b, err := New(WithConfig(config.NewConfig(opts...)))
	if err != nil {
		t.Fatalf("setup: New: %v", err)
	}
	dir := t.TempDir()
	_, err = b.Make(t.Context(), rr, dir)
	return dir, err
}

// earlierNames returns the files of a bundle whose path or content carries
// the earlier accelerator name, with a note of which.
func earlierNames(t *testing.T, dir string) map[string]string {
	t.Helper()
	found := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, relErr := filepath.Rel(dir, path)
		if relErr != nil {
			return relErr
		}
		if strings.Contains(rel, "vr200") {
			found[rel] = "path"
		}
		data, readErr := os.ReadFile(path) //nolint:gosec // a file of this test's own temp dir
		if readErr != nil {
			return readErr
		}
		if strings.Contains(strings.ToLower(string(data)), "vr200") {
			found[rel] = "content"
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk bundle: %v", err)
	}
	return found
}

// A recipe written by the release before the rename is bundled in the current
// names. The one place the earlier identifier remains is the tuning
// component, which is handed the profile name nvidia-tuned publishes, as in a
// bundle of a recipe resolved now.
func TestMakeBundlesEarlierReleaseRecipeInCurrentNames(t *testing.T) {
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	for _, service := range []recipe.CriteriaServiceType{recipe.CriteriaServiceRKE2, recipe.CriteriaServiceNVKE} {
		t.Run(string(service), func(t *testing.T) {
			fresh := resolveVeraRubin(t, embedded, service)
			saved := asEarlierRelease(t, fresh)
			savedBefore := saved.Criteria.Accelerator

			dir, err := makeBundle(t, saved)
			if err != nil {
				t.Fatalf("Make: %v", err)
			}
			freshDir, err := makeBundle(t, fresh)
			if err != nil {
				t.Fatalf("Make of the fresh recipe: %v", err)
			}
			got, want := earlierNames(t, dir), earlierNames(t, freshDir)
			for file, where := range got {
				if _, alsoFresh := want[file]; !alsoFresh {
					t.Errorf("%s carries the earlier name in its %s; a bundle of the fresh recipe does not", file, where)
				}
			}
			if _, inRecipe := got[RecipeFileName]; inRecipe {
				t.Errorf("%s carries the earlier name", RecipeFileName)
			}
			if saved.Criteria.Accelerator != savedBefore {
				t.Error("Make changed the caller's recipe")
			}
		})
	}
}

// A recipe that names one renamed manifest by both paths is refused before
// anything is written.
func TestMakeRejectsRenamedManifestNamedTwice(t *testing.T) {
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	saved := asEarlierRelease(t, resolveVeraRubin(t, embedded, recipe.CriteriaServiceNVKE))
	added := false
	for i := range saved.ComponentRefs {
		ref := &saved.ComponentRefs[i]
		for earlier, current := range recipe.RenamedManifests() {
			for _, file := range ref.ManifestFiles {
				if file == earlier {
					ref.ManifestFiles = append(ref.ManifestFiles, current)
					added = true
				}
			}
		}
	}
	if !added {
		t.Fatal("setup: the recipe lists no renamed manifest")
	}
	dir, err := makeBundle(t, saved)
	if err == nil {
		t.Fatal("a recipe naming one manifest by both paths was bundled")
	}
	if !strings.Contains(err.Error(), "nvke-vr200.yaml") || !strings.Contains(err.Error(), "nvke-vera-rubin-nvl72.yaml") {
		t.Errorf("error %q does not name both paths", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("the refused bundle left %d entries behind", len(entries))
	}
}

// A value override that sets the tuning accelerator in the earlier spelling
// is announced once, and the tuning component is handed the profile name
// nvidia-tuned publishes. The current spelling is not announced.
func TestMakeAnnouncesEarlierTunedAcceleratorOverride(t *testing.T) {
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	tests := []struct {
		name     string
		value    string
		announce bool
	}{
		{"the earlier value", "vr200", true},
		{"the current value", "vera-rubin-nvl72", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var notices []deprecation.Notice
			previous := warnDeprecated
			warnDeprecated = func(n deprecation.Notice) { notices = append(notices, n) }
			t.Cleanup(func() { warnDeprecated = previous })

			dir, err := makeBundle(t, resolveVeraRubin(t, embedded, recipe.CriteriaServiceRKE2),
				config.WithValueOverrides(map[string]map[string]string{
					"nodewrightcustomizations": {"accelerator": tt.value},
				}))
			if err != nil {
				t.Fatalf("Make: %v", err)
			}
			if tt.announce != (len(notices) == 1) {
				t.Errorf("notices = %+v, want announced = %v", notices, tt.announce)
			}
			if tt.announce && len(notices) == 1 && !strings.Contains(notices[0].Message(), "vera-rubin-nvl72") {
				t.Errorf("the notice %q does not name the replacement", notices[0].Message())
			}
			values, err := filepath.Glob(filepath.Join(dir, "*-nodewright-customizations", "values.yaml"))
			if err != nil || len(values) != 1 {
				t.Fatalf("the bundle has no single nodewright-customizations values file: %v %v", values, err)
			}
			data, err := os.ReadFile(values[0])
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "accelerator: vr200") {
				t.Errorf("the tuning values do not carry the profile name nvidia-tuned publishes:\n%s", data)
			}
		})
	}
}

// A site rule conditioned on the current accelerator value applies to a
// recipe written by the release before the rename, as it does to one
// resolved now.
func TestMakeAppliesCurrentValueRuleToEarlierReleaseRecipe(t *testing.T) {
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	stock, err := embedded.ReadFile(t.Context(), recipe.RegistryFileName)
	if err != nil {
		t.Fatalf("read embedded registry: %v", err)
	}
	const (
		anchor  = "    validations:\n"
		message = "site rule: pass the accelerated node selector"
		rule    = "      - function: CheckAcceleratedSelectorMissing\n        severity: error\n        conditions:\n" +
			"          service:\n            - rke2\n          accelerator:\n            - vera-rubin-nvl72\n" +
			"        message: \"" + message + "\"\n"
	)
	at := strings.Index(string(stock), anchor)
	if at < 0 {
		t.Fatal("setup: the registry has no validations block to add the rule to")
	}
	registry := string(stock[:at+len(anchor)]) + rule + string(stock[at+len(anchor):])
	layered, err := recipe.NewLayeredDataProvider(embedded, recipe.LayeredProviderConfig{
		ExternalDir: providertest.WriteDir(t, map[string][]byte{recipe.RegistryFileName: []byte(registry)}),
	})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	saved := asEarlierRelease(t, resolveVeraRubin(t, layered, recipe.CriteriaServiceRKE2))

	// The stock options carry the selector, so the rule has nothing to say.
	if _, makeErr := makeBundle(t, saved); makeErr != nil {
		t.Fatalf("Make with the selector: %v", makeErr)
	}
	// Without it the rule must fire for the earlier recipe too.
	b, err := New(WithConfig(config.NewConfig(
		config.WithDeployer(config.DeployerHelm),
		config.WithVersion("v0.0.0-test"),
		config.WithDeterministic(true),
		config.WithSystemNodeSelector(map[string]string{"nodeGroup": "system"}),
		config.WithStorageClass("test-rwo"),
		config.WithSharedStorageClass("test-rwx"),
		config.WithEstimatedNodeCount(3),
	)))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = b.Make(t.Context(), saved, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), message) {
		t.Errorf("Make without the selector: error = %v, want the site rule's message", err)
	}
}
