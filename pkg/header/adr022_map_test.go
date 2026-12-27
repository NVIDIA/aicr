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

package header_test

import (
	"testing"

	"aicr.run/pkg/artifact"
	"aicr.run/pkg/assess"
	"aicr.run/pkg/bundler/deployer/localformat"
	"aicr.run/pkg/config"
	"aicr.run/pkg/evidence/catalogindex"
	"aicr.run/pkg/header"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/trustpolicy"
)

// adr022Row is one row of the ADR-022 §2 per-kind maturity map, bound to the
// constants and read gate the tree actually uses rather than to string
// literals. A row that disagrees with the map is a contract bug.
//
// The emitter constants live in five packages. Nothing previously tied them
// to the gate that must accept them or to the target they are headed for, so
// "did we get every emitter?" was answerable only by grep. That is the
// question the ADR-022 §3 emitter switch turns on, and this table answers it.
type adr022Row struct {
	// kind names the row as it appears in the ADR-022 §2 map.
	kind string

	// emitted is the value this release stamps on the artifact.
	emitted string

	// target is the §2 target the emitted value becomes at the emitter switch.
	target string

	// accepts is the kind/schema-scoped read gate guarding this row.
	accepts func(string) bool
}

// adr022Map mirrors the ADR-022 §2 per-kind maturity map. Every AICR wire kind
// with an emitter has a row; §7 requires a new kind to add one in the same
// change that introduces it. A kind emitted through more than one constant
// gets a row per constant, or an edit to the unbound one passes unnoticed.
//
// Scope: this file pins the *constant* contract — that each track constant
// routes to the right gate and target. It does not verify that an individual
// emit site selected the right constant. A catalog emitter that referenced
// RecipeResultAPIVersion instead of RecipeMetadataAPIVersion is invisible here,
// because the stable and authoring constants carried the same string until the
// emitter switch. That half lives in adr022_emit_test.go, which asserts the
// observed apiVersion on a real artifact against its track's constant.
//
// ComponentUpgrades (ADR-021) has a §2 row but no emitter yet, so it has no
// row here. It starts at header.GroupVersionV1Beta1, which
// IsSupportedAuthoringAPIVersion already accepts; add a row with its constant
// when its loader lands. A kind with a loader but no emitter, such as
// EvidenceTrustPolicy, has a row whose emitted is the version its loader
// accepts.
func adr022Map() []adr022Row {
	return []adr022Row{
		{kind: artifact.InventoryKind, emitted: artifact.APIVersion, target: header.GroupVersionV1Beta1, accepts: func(v string) bool { return header.IsSupportedArtifactInventory(artifact.InventoryKind, v) }},
		{kind: artifact.BindingsKind, emitted: artifact.APIVersion, target: header.GroupVersionV1Beta1, accepts: func(v string) bool { return header.IsSupportedArtifactBindings(artifact.BindingsKind, v) }},
		{kind: assess.Kind, emitted: assess.APIVersion, target: header.GroupVersionV1Beta1, accepts: func(v string) bool { return header.IsSupportedImageAssessment(assess.Kind, v) }},
		{kind: trustpolicy.Kind, emitted: trustpolicy.APIVersion, target: header.GroupVersionV1Beta1, accepts: func(v string) bool { return header.IsSupportedEvidenceTrustPolicy(trustpolicy.Kind, v) }},
		{kind: catalogindex.Kind, emitted: catalogindex.APIVersion, target: header.GroupVersionV1Beta1, accepts: func(v string) bool { return header.IsSupportedEvidenceIndex(catalogindex.Kind, v) }},
		{
			kind:    "Snapshot",
			emitted: snapshotter.FullAPIVersion,
			target:  header.GroupVersionV1,
			accepts: header.IsSupportedAPIVersion,
		},
		{
			kind:    "RecipeResult (default resolved recipe)",
			emitted: recipe.RecipeResultAPIVersion,
			target:  header.GroupVersionV1,
			accepts: header.IsSupportedAPIVersion,
		},
		{
			kind:    "RecipeCriteria",
			emitted: recipe.RecipeCriteriaAPIVersion,
			target:  header.GroupVersionV1,
			accepts: header.IsSupportedAPIVersion,
		},
		{
			kind:    "BundleProvenance",
			emitted: localformat.ProvenanceAPIVersion,
			target:  header.GroupVersionV1,
			accepts: header.IsSupportedAPIVersion,
		},
		{
			kind:    "AICRConfig",
			emitted: config.APIVersion,
			target:  header.GroupVersionV1Beta1,
			accepts: header.IsSupportedAuthoringAPIVersion,
		},
		{
			kind:    "RecipeMetadata, RecipeMixin (catalog)",
			emitted: recipe.RecipeMetadataAPIVersion,
			target:  header.GroupVersionV1Beta1,
			accepts: header.IsSupportedAuthoringAPIVersion,
		},
		{
			kind:    "ComponentRegistry",
			emitted: recipe.ComponentRegistryAPIVersion,
			target:  header.GroupVersionV1Beta1,
			accepts: header.IsSupportedAuthoringAPIVersion,
		},
		{
			kind:    "RecipeMetadata, RecipeResult (profile-bearing)",
			emitted: recipe.RecipeProfileAPIVersion,
			target:  header.GroupVersionV1Beta2,
			accepts: header.IsSupportedProfileAPIVersion,
		},
		{
			// Second constant on the same track. A configuration-bearing
			// RecipeResult is stamped through ConfiguredRecipeResultAPIVersion
			// (accounting.go, runtimeinventory.go) rather than
			// RecipeProfileAPIVersion (metadata_store.go), so binding only the
			// latter would let a future edit repoint this one alone and still
			// pass every assertion below.
			kind:    "RecipeResult (configuration-bearing)",
			emitted: recipe.ConfiguredRecipeResultAPIVersion,
			target:  header.GroupVersionV1Beta2,
			accepts: header.IsSupportedProfileAPIVersion,
		},
	}
}

// TestADR022EmittedValueIsReadable asserts a binary reads what it writes. An
// emitter pointed at a value its own gate rejects would produce artifacts no
// AICR release can load, including the one that wrote them.
func TestADR022EmittedValueIsReadable(t *testing.T) {
	t.Parallel()

	for _, row := range adr022Map() {
		t.Run(row.kind, func(t *testing.T) {
			t.Parallel()
			if !row.accepts(row.emitted) {
				t.Errorf("emitted apiVersion %q is rejected by this kind's read gate",
					row.emitted)
			}
		})
	}
}

// TestADR022TargetIsReadable asserts every §2 target parses. It was the
// reader-first invariant before the v0.22 switch; now that emitted == target it
// overlaps TestADR022EmittedValueIsReadable, and it stays because the two
// diverge again the moment a future kind is added on a target no gate accepts.
func TestADR022TargetIsReadable(t *testing.T) {
	t.Parallel()

	for _, row := range adr022Map() {
		t.Run(row.kind, func(t *testing.T) {
			t.Parallel()
			if !row.accepts(row.target) {
				t.Errorf("ADR-022 target apiVersion %q is rejected by this kind's read gate; "+
					"§3 requires readers to accept the target before emitters write it",
					row.target)
			}
		})
	}
}

// TestADR022EmittersAreOnTarget pins the migration stage. AICR is at ADR-022 §3
// Release N+2 (v1.0.0, issue #2417): every emitter writes its §2 target and no
// reader accepts an alpha value.
//
// This has been inverted once already — the Release N form asserted the
// opposite and failed at the N+1 switch by design. Keep it: an emitter silently
// reverting to a retired value, most likely by aliasing a retired constant
// instead of its track constant, is exactly what this catches. The retired
// constants still exist for RetirementNote, so that mistake still compiles.
func TestADR022EmittersAreOnTarget(t *testing.T) {
	t.Parallel()

	alpha := map[string]bool{
		header.RetiredGroupVersionV1Alpha2: true,
		header.RetiredGroupVersionV1Alpha3: true,
	}

	for _, row := range adr022Map() {
		t.Run(row.kind, func(t *testing.T) {
			t.Parallel()
			if alpha[row.emitted] {
				t.Errorf("emitted apiVersion %q is a retired value; no reader has "+
					"accepted it since Release N+2", row.emitted)
			}
			if row.emitted != row.target {
				t.Errorf("emitted apiVersion %q is not the §2 target %q; update this "+
					"table and the migration table in RELEASE.md together",
					row.emitted, row.target)
			}
		})
	}
}

// TestADR022TracksHaveDiverged is why the stable and authoring emitter
// constants are separate.
//
// They carried the same string through the reader-first release, which is what
// made a package aliasing either one — or aliasing header.GroupVersion directly
// — look correct while silently emitting the wrong value at the switch. Release
// N+1 separated them: Snapshot emits aicr.run/v1 while AICRConfig emits
// aicr.run/v1beta1, so a collapsed alias now shows up as a wrong value rather
// than a latent one.
func TestADR022TracksHaveDiverged(t *testing.T) {
	t.Parallel()

	tracks := map[string]string{
		"stable":    header.StableGroupVersion,
		"authoring": header.AuthoringGroupVersion,
		"profile":   header.ProfileGroupVersion,
	}

	seen := make(map[string]string, len(tracks))
	for name, gv := range tracks {
		if other, dup := seen[gv]; dup {
			t.Errorf("tracks %q and %q both emit %q; ADR-022 §2 sends them to "+
				"different maturities", other, name, gv)
		}
		seen[gv] = name
	}
}

// TestADR022RowUsesItsTracksGate asserts each kind is guarded by the gate for
// its own track, not merely by some gate that happens to accept the alpha
// value all three still share.
//
// Every gate accepts header.GroupVersion until #2417, so a kind wired to the
// wrong one still reads its own artifacts and looks correct.
// The targets are what distinguish the tracks, so that is what this checks: a
// gate must accept its row's target and reject the other two.
func TestADR022RowUsesItsTracksGate(t *testing.T) {
	t.Parallel()

	allTargets := []string{
		header.GroupVersionV1,
		header.GroupVersionV1Beta1,
		header.GroupVersionV1Beta2,
	}

	for _, row := range adr022Map() {
		t.Run(row.kind, func(t *testing.T) {
			t.Parallel()
			for _, target := range allTargets {
				accepted := row.accepts(target)
				if target == row.target && !accepted {
					t.Errorf("gate rejects this row's own target %q", target)
				}
				if target != row.target && accepted {
					t.Errorf("gate accepts %q, which belongs to another track; "+
						"this row's target is %q, so it is wired to the wrong gate",
						target, row.target)
				}
			}
		})
	}
}

// TestADR022GatesRejectEmptyAndUnknown asserts every gate fails closed. The
// empty string is rejected here by design: loaders that still tolerate a
// missing apiVersion special-case it before calling the gate, and ADR-022 §3
// retires that tolerance at Release N+2 (issue #2417).
func TestADR022GatesRejectEmptyAndUnknown(t *testing.T) {
	t.Parallel()

	// aicr.run/v1alpha1 in particular has never been valid on this domain:
	// ADR-013 moved the version to v1alpha2 at the domain rename, so the
	// legacy pairing was aicr.nvidia.com/v1alpha1.
	rejected := []string{
		"",
		"aicr.run/v1alpha1",
		"aicr.run/v1alpha9",
		"aicr.nvidia.com/v1alpha1",
		"v1",
	}

	for _, row := range adr022Map() {
		t.Run(row.kind, func(t *testing.T) {
			t.Parallel()
			for _, version := range rejected {
				if row.accepts(version) {
					t.Errorf("read gate accepted %q, want rejected", version)
				}
			}
		})
	}
}

func TestIsSupportedEvidenceIndex(t *testing.T) {
	t.Parallel()

	tests := []struct {
		kind, version string
		want          bool
	}{
		{catalogindex.Kind, "aicr.run/v1beta1", true},
		{"EvidenceIndex", "v1", false},
		{"EvidenceIndex", "aicr.run/v1", false},
		{"EvidenceIndex", "", false},
		{"EvidenceTrustPolicy", "aicr.run/v1beta1", false},
	}
	for _, tt := range tests {
		t.Run(tt.kind+" "+tt.version, func(t *testing.T) {
			t.Parallel()
			if got := header.IsSupportedEvidenceIndex(tt.kind, tt.version); got != tt.want {
				t.Errorf("IsSupportedEvidenceIndex(%q, %q) = %v, want %v", tt.kind, tt.version, got, tt.want)
			}
		})
	}
}
