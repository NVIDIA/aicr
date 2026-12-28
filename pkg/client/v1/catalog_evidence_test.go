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

package aicr

import (
	"bytes"
	"context"
	stderrors "errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	evattest "aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/evidence/catalogevidence"
	"aicr.run/pkg/evidence/catalogindex"
	evverifier "aicr.run/pkg/evidence/verifier"
	"aicr.run/pkg/recipe"
	recipecat "aicr.run/pkg/recipe/catalog"
	"aicr.run/pkg/recipe/ocisource"
	"aicr.run/pkg/recipe/providertest"
	"aicr.run/pkg/serializer"
	"aicr.run/pkg/trustpolicy"
	"aicr.run/pkg/trustpolicy/sigverify/sigverifytest"
)

const (
	teamOverlay       = "team-overlay"
	evidenceRepo      = "ghcr.io/partner/evidence"
	partnerCatalogs   = "ghcr.io/partner/catalogs/"
	evidenceIndexName = "partner-evidence"
)

// teamOverlayCatalog is a standalone catalog named team-overlay that resolves
// an eks recipe.
func teamOverlayCatalog() map[string][]byte {
	files := standaloneIdentityCatalog()
	files[recipe.RegistryFileName] = bytes.Replace(files[recipe.RegistryFileName],
		[]byte("kind: ComponentRegistry\n"), []byte("kind: ComponentRegistry\nmetadata:\n  name: "+teamOverlay+"\n"), 1)
	return files
}

// testDigest is a sha256 digest of 64 c characters.
func testDigest(c byte) string { return "sha256:" + strings.Repeat(string(c), 64) }

// evidencePolicyRules builds the rules of a test policy whose trust blocks all
// list one test key.
type evidencePolicyRules struct {
	t    *testing.T
	key  string
	body strings.Builder
}

func newEvidencePolicyRules(t *testing.T) *evidencePolicyRules {
	t.Helper()
	return &evidencePolicyRules{t: t, key: sigverifytest.WritePublicKeyPEM(t, sigverifytest.NewKeypair(t))}
}

func (r *evidencePolicyRules) block(field string) {
	r.body.WriteString("      " + field + ":\n        transparencyLog: ignore\n        signers:\n" +
		"          - class: community\n            key: {publicKey: " + r.key + "}\n")
}

func (r *evidencePolicyRules) dir(name, digest string, evidence bool) *evidencePolicyRules {
	r.body.WriteString("    - match: {name: " + name + ", source: dir, digest: '" + digest + "'}\n")
	if evidence {
		r.block("evidence")
	}
	return r
}

// oci adds an oci rule with both trust blocks.
func (r *evidencePolicyRules) oci(name, repository string) *evidencePolicyRules {
	r.body.WriteString("    - match: {name: " + name + ", source: oci, repository: " + repository + "}\n")
	r.block("catalog")
	r.block("evidence")
	return r
}

// ociTrustOnly adds an oci rule with no evidence block.
func (r *evidencePolicyRules) ociTrustOnly(name, repository string) *evidencePolicyRules {
	r.body.WriteString("    - match: {name: " + name + ", source: oci, repository: " + repository + "}\n")
	r.block("catalog")
	return r
}

// write stores the policy in a file and returns its path.
func (r *evidencePolicyRules) write() string {
	r.t.Helper()
	return writeCatalogTrustPolicy(r.t, "kind: EvidenceTrustPolicy\napiVersion: aicr.run/v1beta1\n"+
		"metadata: {name: consumer}\nspec:\n  catalogs:\n"+r.body.String())
}

// writeEvidenceIndex stores an index named evidenceIndexName holding entries
// and returns its path.
func writeEvidenceIndex(t *testing.T, entries ...catalogindex.Entry) string {
	t.Helper()
	index := catalogindex.New(evidenceIndexName)
	for _, e := range entries {
		if err := index.Add(e); err != nil {
			t.Fatalf("Add(%+v) error = %v", e, err)
		}
	}
	path := filepath.Join(t.TempDir(), "index.yaml")
	if err := index.Write(t.Context(), path); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	return path
}

// ruleIndex returns the position in p of the rule r points at, or -1 when r
// is not a pointer into p.
func ruleIndex(p *trustpolicy.Policy, r *trustpolicy.CatalogRule) int {
	if p == nil {
		return -1
	}
	for i := range p.Spec.Catalogs {
		if &p.Spec.Catalogs[i] == r {
			return i
		}
	}
	return -1
}

// gateCall is one call the stub gate received.
type gateCall struct {
	ctx        context.Context
	recipeYAML []byte
	catalog    catalogevidence.Catalog
	opts       catalogevidence.Options
}

// stubGate stands in for catalogevidence.Require.
type stubGate struct {
	calls  []gateCall
	result *catalogevidence.Verification
	err    error
}

func (s *stubGate) require(ctx context.Context, recipeYAML []byte, c catalogevidence.Catalog,
	o catalogevidence.Options) (*catalogevidence.Verification, error) {

	s.calls = append(s.calls, gateCall{ctx: ctx, recipeYAML: recipeYAML, catalog: c, opts: o})
	return s.result, s.err
}

// clientOn returns an open Client over source, built on deps.
func clientOn(t *testing.T, deps clientDependencies, source RecipeSourceOption) *Client {
	t.Helper()
	client, err := newClientWithContextAndDependencies(t.Context(), deps, WithRecipeSource(source))
	if err != nil {
		t.Fatalf("newClientWithContextAndDependencies() error = %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// ociClient returns an OCISource Client built with WithTrustPolicy(policy)
// whose source kept record.
func ociClient(t *testing.T, deps clientDependencies, policy string, record *recipecat.ArtifactVerification) *Client {
	t.Helper()
	deps.newOCIProvider = func(context.Context, *recipe.EmbeddedDataProvider, ocisource.Config) (recipe.DataProvider, error) {
		return &recordingOCIProvider{Provider: providertest.NewMap(nil), record: record}, nil
	}
	client, err := newClientWithContextAndDependencies(t.Context(), deps,
		WithRecipeSource(OCISource("oci://"+partnerCatalogs+"x", testDigest('c'))), WithTrustPolicy(policy))
	if err != nil {
		t.Fatalf("newClientWithContextAndDependencies() error = %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// uncapturedClient returns a Client over dir whose construction capture was
// declined, so it serves the directory uncaptured.
func uncapturedClient(t *testing.T, deps clientDependencies, dir string) *Client {
	t.Helper()
	saved := newCatalogSnapshot
	t.Cleanup(func() { newCatalogSnapshot = saved })
	newCatalogSnapshot = func(context.Context, *recipe.LayeredDataProvider) (*recipe.CatalogSnapshot, error) {
		// The case-insensitive refusal is the one decline that loads the
		// directory without a deprecation notice.
		return nil, errors.NewWithContext(errors.ErrCodeInvalidRequest, "declined", map[string]any{"caseInsensitive": true})
	}
	client := clientOn(t, deps, ExternalFilesystemSource(dir))
	newCatalogSnapshot = saved
	return client
}

// copyFile writes the bytes of src to a new file in another directory and
// returns its path.
func copyFile(t *testing.T, src string) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), filepath.Base(src))
	if err := os.WriteFile(dst, readFile(t, src), 0o600); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
	return dst
}

// resolvedBy returns an eks recipe client resolved.
func resolvedBy(t *testing.T, client *Client) *RecipeResult {
	t.Helper()
	result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks"})
	if err != nil {
		t.Fatalf("ResolveRecipe() error = %v", err)
	}
	return result
}

// ownedBy returns a recipe client owns without resolving it. Admission reads
// the client's source, not the recipe.
func ownedBy(client *Client) *RecipeResult {
	result := WrapResolved(&recipe.RecipeResult{Kind: "RecipeResult", APIVersion: "aicr.run/v1"})
	result.owner = client
	return result
}

// hasCaseInsensitiveCause reports whether err or an error it wraps is the
// case-insensitive capture refusal.
func hasCaseInsensitiveCause(err error) bool {
	for ; err != nil; err = stderrors.Unwrap(err) {
		if recipe.IsCatalogCaseInsensitive(err) {
			return true
		}
	}
	return false
}

func wantMessages(t *testing.T, err error, msgs ...string) {
	t.Helper()
	for _, msg := range msgs {
		if err != nil && !strings.Contains(err.Error(), msg) {
			t.Errorf("error %q does not contain %q", err, msg)
		}
	}
}

func TestRequireCatalogEvidenceAdmission(t *testing.T) {
	caseSensitiveCapture(t)
	dir := providertest.WriteDir(t, teamOverlayCatalog())
	pinned, err := recipecat.ContentDigest(t.Context(), dir)
	if err != nil {
		t.Fatalf("ContentDigest() error = %v", err)
	}
	admit := newEvidencePolicyRules(t).oci("partner-x", partnerCatalogs).dir(teamOverlay, pinned, true).write()
	wrongName := newEvidencePolicyRules(t).dir("other-team", pinned, true).write()
	noDir := newEvidencePolicyRules(t).oci("partner-x", partnerCatalogs).write()
	noOCI := newEvidencePolicyRules(t).dir(teamOverlay, pinned, true).write()
	// The same rules as admit, trusting another key.
	otherKeys := newEvidencePolicyRules(t).oci("partner-x", partnerCatalogs).dir(teamOverlay, pinned, true).write()
	index := writeEvidenceIndex(t)
	ociRule := "partner-x (oci " + partnerCatalogs + ")"

	gate := &stubGate{result: &catalogevidence.Verification{Signer: "signers[0] community", Verdict: "demonstrated"}}
	deps := defaultClientDependencies()
	deps.requireCatalogEvidence = gate.require

	layered := clientOn(t, deps, FilesystemSource(dir))
	standalone := clientOn(t, deps, ExternalFilesystemSource(dir))
	embedded := clientOn(t, deps, EmbeddedSource())
	composed := clientOn(t, deps, ComposedSource(ExternalFilesystemSource(dir)))
	admitted := &recipecat.ArtifactVerification{
		Admitted: true, CatalogName: "partner-x", Rule: ociRule, ContentDigest: testDigest('d')}
	ociAdmitted := ociClient(t, deps, admit, admitted)
	ociNoOCIRule := ociClient(t, deps, noOCI, admitted)
	ociRefused := ociClient(t, deps, admit, &recipecat.ArtifactVerification{
		Warnings: []string{"no catalog rule admits the signer"}})
	ociOtherRule := ociClient(t, deps, admit, &recipecat.ArtifactVerification{
		Admitted: true, CatalogName: "partner-x", Rule: "partner-x (oci ghcr.io/partner/)"})
	ociNVIDIA := ociClient(t, deps, admit, &recipecat.ArtifactVerification{
		Admitted: true, CatalogName: "nvidia", Rule: "built-in nvidia"})
	ociUnrecorded := ociClient(t, deps, admit, nil)
	uncaptured := uncapturedClient(t, deps, dir)

	tests := []struct {
		name            string
		client          *Client
		result          *RecipeResult
		policy          string
		caseInsensitive bool
		wantCode        errors.ErrorCode
		wantMsg         []string
		wantName        string
		wantRule        string
	}{
		{name: "layered --data is admitted by the dir pin", client: layered, result: ownedBy(layered),
			policy: admit, wantName: teamOverlay, wantRule: teamOverlay + " (dir " + pinned + ")"},
		{name: "standalone --data over the same directory is admitted by the same pin", client: standalone,
			result: resolvedBy(t, standalone), policy: admit, wantName: teamOverlay, wantRule: teamOverlay + " (dir " + pinned + ")"},
		{name: "a dir rule for another name", client: layered, result: ownedBy(layered), policy: wrongName,
			wantCode: errors.ErrCodeUnauthorized, wantMsg: []string{`metadata.name "team-overlay"`, `admits only "other-team"`}},
		{name: "no dir rule", client: standalone, result: resolvedBy(t, standalone), policy: noDir,
			wantCode: errors.ErrCodeUnauthorized, wantMsg: []string{"match.digest", pinned}},
		{name: "an embedded client", client: embedded, result: resolvedBy(t, embedded), policy: admit,
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: []string{"--require-evidence"}},
		{name: "a composed client", client: composed, result: resolvedBy(t, composed), policy: admit,
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: []string{"--with", "no catalog identity"}},
		{name: "an OCI catalog the client did not admit", client: ociRefused, result: ownedBy(ociRefused), policy: admit,
			wantCode: errors.ErrCodeUnauthorized, wantMsg: []string{"was not admitted", "WithTrustPolicy",
				"no catalog rule admits the signer"}},
		{name: "an admitted OCI catalog under its WithTrustPolicy file", client: ociAdmitted, result: ownedBy(ociAdmitted),
			policy: admit, wantName: "partner-x", wantRule: ociRule},
		{name: "an admitted OCI catalog under the same policy at another path", client: ociAdmitted,
			result: ownedBy(ociAdmitted), policy: copyFile(t, admit), wantName: "partner-x", wantRule: ociRule},
		{name: "an admitted OCI catalog under another policy with a same-named rule", client: ociAdmitted,
			result: ownedBy(ociAdmitted), policy: otherKeys, wantCode: errors.ErrCodeInvalidRequest,
			wantMsg: []string{"not the policy", "same policy as WithTrustPolicy"}},
		{name: "an admitted OCI catalog under a policy with no oci rule", client: ociNoOCIRule, result: ownedBy(ociNoOCIRule),
			policy: noOCI, wantCode: errors.ErrCodeUnauthorized, wantMsg: []string{"match.repository", partnerCatalogs + "x"}},
		{name: "an OCI catalog admitted under another rule", client: ociOtherRule, result: ownedBy(ociOtherRule),
			policy: admit, wantCode: errors.ErrCodeUnauthorized, wantMsg: []string{"partner-x (oci ghcr.io/partner/)", ociRule}},
		{name: "the nvidia OCI catalog", client: ociNVIDIA, result: ownedBy(ociNVIDIA), policy: admit,
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: []string{"nvidia catalog"}},
		{name: "an OCI catalog with no record of its check", client: ociUnrecorded, result: ownedBy(ociUnrecorded),
			policy: admit, wantCode: errors.ErrCodeInternal, wantMsg: []string{"no record"}},
		{name: "a --data directory the client did not capture", client: uncaptured, result: ownedBy(uncaptured),
			policy: admit, wantCode: errors.ErrCodeInvalidRequest, wantMsg: []string{"was not captured", dir}},
		{name: "a case-insensitive filesystem", client: layered, result: ownedBy(layered), policy: admit,
			caseInsensitive: true, wantCode: errors.ErrCodeInvalidRequest, wantMsg: []string{"case-insensitive", dir}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.caseInsensitive {
				t.Cleanup(recipe.SetCaseInsensitiveDirectoryForTesting(func(string) bool { return true }))
			}
			gate.calls = nil

			got, err := tt.client.RequireCatalogEvidence(t.Context(), tt.result,
				CatalogEvidenceOptions{Index: index, Policy: tt.policy, TrustRoot: "/roots/private.json"})
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				wantMessages(t, err, tt.wantMsg...)
				if got != nil {
					t.Errorf("verification = %+v alongside an error", got)
				}
				if len(gate.calls) > 0 {
					t.Errorf("the gate ran for a catalog that was not admitted: %+v", gate.calls[0].catalog)
				}
				if tt.caseInsensitive && !hasCaseInsensitiveCause(err) {
					t.Errorf("error = %v, want the case-insensitive capture refusal as its cause", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("RequireCatalogEvidence() error = %v", err)
			}
			if got != gate.result {
				t.Errorf("verification = %+v, want the gate's %+v", got, gate.result)
			}
			if len(gate.calls) != 1 {
				t.Fatalf("gate called %d times, want once", len(gate.calls))
			}
			call := gate.calls[0]
			if call.catalog.Name != tt.wantName || call.catalog.Rule == nil || call.catalog.Rule.String() != tt.wantRule {
				t.Errorf("catalog = %s under %v, want %s under %s", call.catalog.Name, call.catalog.Rule, tt.wantName, tt.wantRule)
			}
			if ruleIndex(call.opts.Policy, call.catalog.Rule) < 0 {
				t.Error("the rule is not a pointer into the policy the gate received")
			}
			if call.opts.Index == nil || call.opts.Index.Metadata.Name != evidenceIndexName {
				t.Errorf("index = %+v, want %s", call.opts.Index, evidenceIndexName)
			}
			if call.opts.TrustRoot != "/roots/private.json" {
				t.Errorf("TrustRoot = %q, want the caller's", call.opts.TrustRoot)
			}
			want, err := serializer.MarshalYAMLDeterministic(tt.result.Resolved())
			if err != nil {
				t.Fatalf("MarshalYAMLDeterministic() error = %v", err)
			}
			if !bytes.Equal(call.recipeYAML, want) {
				t.Errorf("recipe YAML = %q, want the resolved recipe", call.recipeYAML)
			}
		})
	}
}

// A --data directory edited after the client was built is refused, even under
// a policy that pins the edited bytes: the client resolves and bundles from
// what it captured at construction.
func TestRequireCatalogEvidenceDirChangedSinceBuilt(t *testing.T) {
	caseSensitiveCapture(t)
	tests := []struct {
		name string
		edit func(t *testing.T, dir string)
	}{
		{name: "an edited file", edit: func(t *testing.T, dir string) {
			path := filepath.Join(dir, "overlays", "eks.yaml")
			if err := os.WriteFile(path, append(readFile(t, path), "# edited\n"...), 0o600); err != nil {
				t.Fatalf("edit: %v", err)
			}
		}},
		{name: "an added file", edit: func(t *testing.T, dir string) {
			if err := os.WriteFile(filepath.Join(dir, "components", "custom", "extra.yaml"), []byte("added: true\n"), 0o600); err != nil {
				t.Fatalf("add: %v", err)
			}
		}},
		{name: "a file made executable", edit: func(t *testing.T, dir string) {
			if err := os.Chmod(filepath.Join(dir, "components", "custom", "values.yaml"), 0o700); err != nil {
				t.Fatalf("chmod: %v", err)
			}
		}},
	}
	sources := []struct {
		name   string
		source func(string) RecipeSourceOption
	}{
		{name: "layered", source: FilesystemSource},
		{name: "standalone", source: ExternalFilesystemSource},
	}
	for _, src := range sources {
		for _, tt := range tests {
			t.Run(src.name+"/"+tt.name, func(t *testing.T) {
				dir := providertest.WriteDir(t, teamOverlayCatalog())
				built, err := recipecat.ContentDigest(t.Context(), dir)
				if err != nil {
					t.Fatalf("ContentDigest() error = %v", err)
				}
				gate := &stubGate{result: &catalogevidence.Verification{Verdict: "demonstrated"}}
				deps := defaultClientDependencies()
				deps.requireCatalogEvidence = gate.require
				client := clientOn(t, deps, src.source(dir))
				result := ownedBy(client)
				index := writeEvidenceIndex(t)

				tt.edit(t, dir)
				edited, err := recipecat.ContentDigest(t.Context(), dir)
				if err != nil {
					t.Fatalf("ContentDigest() error = %v", err)
				}
				for _, pin := range []string{edited, built} {
					policy := newEvidencePolicyRules(t).dir(teamOverlay, pin, true).write()
					got, err := client.RequireCatalogEvidence(t.Context(), result, CatalogEvidenceOptions{Index: index, Policy: policy})
					errorstest.WantError(t, err, errors.ErrCodeConflict, "changed since the client was built")
					if got != nil || len(gate.calls) > 0 {
						t.Errorf("a directory changed since the client was built was admitted under the pin %s", pin)
					}
				}
			})
		}
	}
}

// A relative catalog path is anchored where the client was built, so a later
// change of working directory neither moves the gate's re-capture nor hides an
// edit.
func TestRequireCatalogEvidenceRelativeDir(t *testing.T) {
	caseSensitiveCapture(t)
	sources := []struct {
		name   string
		source func(string) RecipeSourceOption
	}{
		{name: "layered", source: FilesystemSource},
		{name: "standalone", source: ExternalFilesystemSource},
	}
	for _, src := range sources {
		t.Run(src.name, func(t *testing.T) {
			dir := providertest.WriteDir(t, teamOverlayCatalog())
			pin, err := recipecat.ContentDigest(t.Context(), dir)
			if err != nil {
				t.Fatalf("ContentDigest() error = %v", err)
			}
			policy := newEvidencePolicyRules(t).dir(teamOverlay, pin, true).write()
			index := writeEvidenceIndex(t)
			gate := &stubGate{result: &catalogevidence.Verification{Verdict: "demonstrated"}}
			deps := defaultClientDependencies()
			deps.requireCatalogEvidence = gate.require
			t.Chdir(filepath.Dir(dir))
			client := clientOn(t, deps, src.source(filepath.Base(dir)))
			result := ownedBy(client)
			t.Chdir(t.TempDir())
			opts := CatalogEvidenceOptions{Index: index, Policy: policy}

			if _, err = client.RequireCatalogEvidence(t.Context(), result, opts); err != nil {
				t.Fatalf("RequireCatalogEvidence() error = %v", err)
			}
			path := filepath.Join(dir, "overlays", "eks.yaml")
			if err = os.WriteFile(path, append(readFile(t, path), "# edited\n"...), 0o600); err != nil {
				t.Fatalf("edit: %v", err)
			}
			_, err = client.RequireCatalogEvidence(t.Context(), result, opts)
			errorstest.WantError(t, err, errors.ErrCodeConflict, "changed since the client was built")
		})
	}
}

// The gate looks up the digest `aicr evidence digest` reports for the recipe
// `aicr recipe` writes, from a layered and from a standalone --data client. It
// runs unstubbed: an index with no entry for the recipe is refused before any
// bundle is fetched.
func TestRequireCatalogEvidenceDigest(t *testing.T) {
	caseSensitiveCapture(t)
	registryOnly := map[string][]byte{recipe.RegistryFileName: catalogRegistryYAML(teamOverlay)}
	tests := []struct {
		name   string
		source func(dir string) RecipeSourceOption
		files  map[string][]byte
	}{
		{name: "layered", source: FilesystemSource, files: registryOnly},
		{name: "standalone", source: ExternalFilesystemSource, files: teamOverlayCatalog()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := providertest.WriteDir(t, tt.files)
			pinned, err := recipecat.ContentDigest(t.Context(), dir)
			if err != nil {
				t.Fatalf("ContentDigest() error = %v", err)
			}
			policy := newEvidencePolicyRules(t).dir(teamOverlay, pinned, true).write()
			index := writeEvidenceIndex(t, catalogindex.Entry{RecipeDigest: testDigest('e'), Catalog: teamOverlay,
				Bundle: catalogindex.BundleRef{OCI: evidenceRepo + ":run-1", Digest: testDigest('1')}})
			client := clientOn(t, defaultClientDependencies(), tt.source(dir))
			result := resolvedBy(t, client)

			recipeFile := filepath.Join(t.TempDir(), "recipe.yaml")
			ser, err := serializer.NewFileWriterOrStdout(serializer.FormatYAML, recipeFile)
			if err != nil {
				t.Fatalf("NewFileWriterOrStdout() error = %v", err)
			}
			if err = ser.Serialize(t.Context(), result.Resolved()); err != nil {
				t.Fatalf("Serialize() error = %v", err)
			}
			if closer, ok := ser.(interface{ Close() error }); ok {
				if err = closer.Close(); err != nil {
					t.Fatalf("Close() error = %v", err)
				}
			}
			digest, err := client.RecipeDigest(t.Context(), RecipeDigestOptions{Path: recipeFile})
			if err != nil {
				t.Fatalf("RecipeDigest() error = %v", err)
			}

			_, err = client.RequireCatalogEvidence(t.Context(), result, CatalogEvidenceOptions{Index: index, Policy: policy})
			errorstest.WantError(t, err, errors.ErrCodeUnauthorized,
				"has no entry for recipe sha256:"+digest+" and catalog "+teamOverlay)
		})
	}
}

func TestRequireCatalogEvidenceOptions(t *testing.T) {
	caseSensitiveCapture(t)
	dir := providertest.WriteDir(t, teamOverlayCatalog())
	pinned, err := recipecat.ContentDigest(t.Context(), dir)
	if err != nil {
		t.Fatalf("ContentDigest() error = %v", err)
	}
	policy := newEvidencePolicyRules(t).dir(teamOverlay, pinned, true).write()
	index := writeEvidenceIndex(t)
	valid := CatalogEvidenceOptions{Index: index, Policy: policy}
	absent := filepath.Join(t.TempDir(), "absent.yaml")

	gate := &stubGate{}
	deps := defaultClientDependencies()
	deps.requireCatalogEvidence = gate.require
	client := clientOn(t, deps, ExternalFilesystemSource(dir))
	other := clientOn(t, deps, ExternalFilesystemSource(dir))
	closed := clientOn(t, deps, ExternalFilesystemSource(dir))
	closedResult := resolvedBy(t, closed)
	if err = closed.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	result := resolvedBy(t, client)
	verification := &catalogevidence.Verification{Verdict: "demonstrated"}

	tests := []struct {
		name       string
		client     *Client
		ctx        context.Context
		result     *RecipeResult
		opts       CatalogEvidenceOptions
		gateResult *catalogevidence.Verification
		gateErr    error
		wantCode   errors.ErrorCode
		wantMsg    string
		wantGate   bool
	}{
		{name: "a nil result", client: client, opts: valid, wantCode: errors.ErrCodeInternal},
		{name: "a nil result on a nil client", opts: valid, wantCode: errors.ErrCodeInternal},
		{name: "a nil client", result: result, opts: valid, wantCode: errors.ErrCodeInvalidRequest},
		{name: "no Index", client: client, result: result, opts: CatalogEvidenceOptions{Policy: policy},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "Index"},
		{name: "a whitespace-only Index", client: client, result: result,
			opts: CatalogEvidenceOptions{Index: " \t", Policy: policy}, wantCode: errors.ErrCodeInvalidRequest, wantMsg: "Index"},
		{name: "no Policy", client: client, result: result, opts: CatalogEvidenceOptions{Index: index},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "Policy"},
		{name: "a whitespace-only Policy", client: client, result: result,
			opts: CatalogEvidenceOptions{Index: index, Policy: "  "}, wantCode: errors.ErrCodeInvalidRequest, wantMsg: "Policy"},
		{name: "a whitespace-only TrustRoot", client: client, result: result,
			opts: CatalogEvidenceOptions{Index: index, Policy: policy, TrustRoot: " "}, wantCode: errors.ErrCodeInvalidRequest,
			wantMsg: "TrustRoot"},
		{name: "a closed client", client: closed, result: closedResult, opts: valid,
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "closed"},
		{name: "a result another client resolved", client: other, result: result, opts: valid,
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "different Client"},
		{name: "a policy that does not load", client: client, result: result,
			opts: CatalogEvidenceOptions{Index: index, Policy: absent}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "an index that does not load", client: client, result: result,
			opts: CatalogEvidenceOptions{Index: absent, Policy: policy}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "the gate returns nothing", client: client, result: result, opts: valid,
			wantCode: errors.ErrCodeInternal, wantGate: true},
		{name: "the gate's code is kept", client: client, result: result, opts: valid,
			gateErr: errors.New(errors.ErrCodeNotFound, "bundle not found"), wantCode: errors.ErrCodeNotFound,
			wantMsg: "bundle not found", wantGate: true},
		{name: "admitted", client: client, result: result, opts: valid, gateResult: verification, wantGate: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gate.calls, gate.result, gate.err = nil, tt.gateResult, tt.gateErr
			ctx := tt.ctx
			if ctx == nil {
				ctx = t.Context()
			}

			got, err := tt.client.RequireCatalogEvidence(ctx, tt.result, tt.opts)
			if called := len(gate.calls) > 0; called != tt.wantGate {
				t.Errorf("gate called = %v, want %v", called, tt.wantGate)
			}
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
				if got != nil {
					t.Errorf("verification = %+v alongside an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("RequireCatalogEvidence() error = %v", err)
			}
			if got != verification {
				t.Errorf("verification = %+v, want %+v", got, verification)
			}
			deadline, ok := gate.calls[0].ctx.Deadline()
			if !ok || time.Until(deadline) > defaults.CatalogEvidenceTimeout {
				t.Errorf("gate context deadline = %v (set %v), want within %v", deadline, ok, defaults.CatalogEvidenceTimeout)
			}
		})
	}

	t.Run("a nil context", func(t *testing.T) {
		gate.calls = nil
		//nolint:staticcheck // SA1012: a nil context is the input under test.
		_, err := client.RequireCatalogEvidence(nil, result, valid)
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		if len(gate.calls) > 0 {
			t.Error("the gate ran without a context")
		}
	})
}

// verifyCall is one call the stub entry verifier received.
type verifyCall struct {
	entry        catalogindex.Entry
	recipeDigest string
	catalog      catalogevidence.Catalog
	opts         catalogevidence.Options
}

// stubEntryVerifier stands in for catalogevidence.VerifyEntry. It returns
// results[bundle digest], or err.
type stubEntryVerifier struct {
	calls   []verifyCall
	results map[string]*evverifier.VerifyResult
	err     error
}

func (s *stubEntryVerifier) verify(_ context.Context, e catalogindex.Entry, wantRecipeDigest string,
	c catalogevidence.Catalog, o catalogevidence.Options) (*evverifier.VerifyResult, error) {

	s.calls = append(s.calls, verifyCall{entry: e, recipeDigest: wantRecipeDigest, catalog: c, opts: o})
	if s.err != nil {
		return nil, s.err
	}
	return s.results[e.Bundle.Digest], nil
}

// verifiedBundle is what the verifier reports for a passing v4 bundle of
// recipe name whose v4 digest is recipeHex.
func verifiedBundle(name, recipeHex, catalogDigest string) *evverifier.VerifyResult {
	return &evverifier.VerifyResult{
		PredicateType: evattest.PredicateTypeV4,
		Predicate:     &evattest.Predicate{SchemaVersion: "1.2.0", Recipe: evattest.RecipeRef{Name: name, Digest: recipeHex}},
		RecipeName:    name,
		CatalogDigest: catalogDigest,
	}
}

// readFile returns the bytes at path, or nil when there is no file.
func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if stderrors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func TestAddCatalogEvidence(t *testing.T) {
	policy := newEvidencePolicyRules(t).
		oci("partner-x", partnerCatalogs).
		oci(teamOverlay, "ghcr.io/team/catalogs/").
		dir(teamOverlay, testDigest('a'), true).
		dir("plain", testDigest('b'), false).
		dir(teamOverlay, testDigest('c'), true).
		write()
	hexA, hexB := strings.Repeat("a", 64), strings.Repeat("b", 64)
	verifier := &stubEntryVerifier{results: map[string]*evverifier.VerifyResult{
		testDigest('1'): verifiedBundle("recipe-a", hexA, testDigest('f')),
		testDigest('2'): verifiedBundle("recipe-b", hexB, ""),
	}}
	deps := defaultClientDependencies()
	deps.verifyCatalogEvidence = verifier.verify
	client := embeddedCatalogClient(t, deps)
	indexPath := filepath.Join(t.TempDir(), "index.yaml")
	add := func(bundle string) (*CatalogEvidenceEntry, bool, error) {
		verifier.calls = nil
		return client.AddCatalogEvidence(t.Context(), CatalogEvidenceAddOptions{Index: indexPath,
			Bundle: bundle, Catalog: teamOverlay, Policy: policy, TrustRoot: "/roots/private.json"})
	}

	first, added, err := add("oci://" + evidenceRepo + ":run-1@" + testDigest('1'))
	if err != nil {
		t.Fatalf("AddCatalogEvidence() error = %v", err)
	}
	if !added {
		t.Error("added = false for a new entry")
	}
	wantFirst := CatalogEvidenceEntry{Recipe: "recipe-a", RecipeDigest: "sha256:" + hexA, Catalog: teamOverlay,
		CatalogDigest: testDigest('f'), Bundle: catalogindex.BundleRef{OCI: evidenceRepo + ":run-1", Digest: testDigest('1')}}
	if !reflect.DeepEqual(*first, wantFirst) {
		t.Errorf("entry = %+v, want %+v", *first, wantFirst)
	}
	if len(verifier.calls) != 1 {
		t.Fatalf("verified %d times, want once", len(verifier.calls))
	}
	call := verifier.calls[0]
	if call.entry.Catalog != teamOverlay || call.entry.Bundle != wantFirst.Bundle || call.recipeDigest != "" {
		t.Errorf("verified %+v for recipe %q, want bundle %+v with no recipe digest", call.entry, call.recipeDigest, wantFirst.Bundle)
	}
	if call.catalog.Name != teamOverlay || ruleIndex(call.opts.Policy, call.catalog.Rule) != 2 {
		t.Errorf("verified under rule %v (position %d), want the first dir rule named %s at 2",
			call.catalog.Rule, ruleIndex(call.opts.Policy, call.catalog.Rule), teamOverlay)
	}
	if call.opts.TrustRoot != "/roots/private.json" {
		t.Errorf("TrustRoot = %q, want the caller's", call.opts.TrustRoot)
	}
	index, err := catalogindex.Load(t.Context(), indexPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if index.Metadata.Name != teamOverlay || !reflect.DeepEqual(index.Spec.Entries, []catalogindex.Entry{wantFirst}) {
		t.Errorf("index = %+v, want one entry in an index named %s", index, teamOverlay)
	}

	second, added, err := add(evidenceRepo + "@" + testDigest('2'))
	if err != nil || !added {
		t.Fatalf("AddCatalogEvidence() added = %v, error = %v", added, err)
	}
	if second.Bundle.OCI != evidenceRepo || second.CatalogDigest != "" || second.RecipeDigest != "sha256:"+hexB {
		t.Errorf("second entry = %+v", *second)
	}
	if index, err = catalogindex.Load(t.Context(), indexPath); err != nil || len(index.Spec.Entries) != 2 {
		t.Fatalf("Load() = %+v, %v; want two entries", index, err)
	}

	// An identical entry succeeds without rewriting the file.
	before := readFile(t, indexPath)
	stamp := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	if err = os.Chtimes(indexPath, stamp, stamp); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	again, added, err := add("oci://" + evidenceRepo + ":run-1@" + testDigest('1'))
	if err != nil || added || again == nil || *again != wantFirst {
		t.Errorf("re-add = %+v, added %v, %v; want the listed entry, not added", again, added, err)
	}
	if info, statErr := os.Stat(indexPath); statErr != nil || !info.ModTime().Equal(stamp) {
		t.Errorf("re-add wrote the index: %v", statErr)
	}
	// Same key, another tag.
	_, _, err = add(evidenceRepo + ":run-9@" + testDigest('1'))
	errorstest.WantError(t, err, errors.ErrCodeConflict, "already listed")
	if !bytes.Equal(readFile(t, indexPath), before) {
		t.Error("a duplicate changed the index file")
	}
}

func TestAddCatalogEvidenceRefusals(t *testing.T) {
	policy := newEvidencePolicyRules(t).
		oci("partner-x", partnerCatalogs).
		dir(teamOverlay, testDigest('a'), true).
		dir("plain", testDigest('b'), false).
		write()
	hexA := strings.Repeat("a", 64)
	seeded := catalogindex.Entry{RecipeDigest: testDigest('e'), Catalog: teamOverlay,
		Bundle: catalogindex.BundleRef{OCI: evidenceRepo + ":run-0", Digest: testDigest('0')}}
	v3 := verifiedBundle("recipe-a", hexA, "")
	v3.PredicateType = evattest.PredicateTypeV3
	bundle := evidenceRepo + ":run-1@" + testDigest('1')

	tests := []struct {
		name       string
		opts       CatalogEvidenceAddOptions
		result     *evverifier.VerifyResult
		verifyErr  error
		wantCode   errors.ErrorCode
		wantMsg    []string
		wantVerify bool
		wantRule   int
		wantOCI    string
		wantName   string
	}{
		{name: "the nvidia catalog", opts: CatalogEvidenceAddOptions{Catalog: "nvidia"},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: []string{"nvidia", "--require-evidence"}},
		{name: "a rule without an evidence block", opts: CatalogEvidenceAddOptions{Catalog: "plain"},
			wantCode: errors.ErrCodeUnauthorized, wantMsg: []string{"spec.catalogs[2].evidence"}},
		{name: "no rule for the catalog", opts: CatalogEvidenceAddOptions{Catalog: "absent"},
			wantCode: errors.ErrCodeUnauthorized, wantMsg: []string{"match.name", `"absent"`}},
		{name: "a bundle that does not verify", opts: CatalogEvidenceAddOptions{Catalog: teamOverlay},
			verifyErr: errors.New(errors.ErrCodeUnauthorized, "verdict observed, want demonstrated"),
			wantCode:  errors.ErrCodeUnauthorized, wantMsg: []string{"verdict observed"}, wantVerify: true, wantRule: 1},
		{name: "a bundle that could not be checked", opts: CatalogEvidenceAddOptions{Catalog: teamOverlay},
			verifyErr: errors.New(errors.ErrCodeUnavailable, "registry unreachable"),
			wantCode:  errors.ErrCodeUnavailable, wantVerify: true, wantRule: 1},
		{name: "a v3 bundle", opts: CatalogEvidenceAddOptions{Catalog: teamOverlay}, result: v3,
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: []string{evattest.PredicateTypeV3, evattest.PredicateTypeV4},
			wantVerify: true, wantRule: 1},
		{name: "no result", opts: CatalogEvidenceAddOptions{Catalog: teamOverlay},
			wantCode: errors.ErrCodeInternal, wantVerify: true, wantRule: 1},
		{name: "a Name that is not the existing index's", opts: CatalogEvidenceAddOptions{Catalog: teamOverlay, Name: "renamed"},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: []string{evidenceIndexName, "renamed"}},
		{name: "a bundle with no digest", opts: CatalogEvidenceAddOptions{Catalog: teamOverlay, Bundle: evidenceRepo + ":run-1"},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: []string{"sha256"}},
		{name: "a bundle pinned to another algorithm", opts: CatalogEvidenceAddOptions{Catalog: teamOverlay,
			Bundle: evidenceRepo + "@sha512:" + strings.Repeat("ab", 64)}, wantCode: errors.ErrCodeInvalidRequest,
			wantMsg: []string{"sha256"}},
		{name: "a bundle that is not a reference", opts: CatalogEvidenceAddOptions{Catalog: teamOverlay, Bundle: "Not A Ref@" +
			testDigest('1')}, wantCode: errors.ErrCodeInvalidRequest, wantMsg: []string{"OCI reference"}},
		{name: "a bundle with a credential", opts: CatalogEvidenceAddOptions{Catalog: teamOverlay,
			Bundle: "host.example/ORG/evidence?token=ZFAKESECRET@" + testDigest('1')}, wantCode: errors.ErrCodeInvalidRequest,
			wantMsg: []string{`Bundle "(not shown because it can carry a credential)" is not an OCI reference`}},
		{name: "an oci rule when no dir rule has the name", opts: CatalogEvidenceAddOptions{Catalog: "partner-x"},
			result: verifiedBundle("recipe-a", hexA, ""), wantVerify: true, wantRule: 0, wantOCI: evidenceRepo + ":run-1",
			wantName: evidenceIndexName},
		{name: "a short-form bundle", opts: CatalogEvidenceAddOptions{Catalog: teamOverlay,
			Bundle: "partner/evidence@" + testDigest('1')}, result: verifiedBundle("recipe-a", hexA, ""),
			wantVerify: true, wantRule: 1, wantOCI: "docker.io/partner/evidence", wantName: evidenceIndexName},
		{name: "the existing name, given", opts: CatalogEvidenceAddOptions{Catalog: teamOverlay, Name: evidenceIndexName},
			result: verifiedBundle("recipe-a", hexA, ""), wantVerify: true, wantRule: 1, wantOCI: evidenceRepo + ":run-1",
			wantName: evidenceIndexName},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			verifier := &stubEntryVerifier{err: tt.verifyErr,
				results: map[string]*evverifier.VerifyResult{testDigest('1'): tt.result}}
			deps := defaultClientDependencies()
			deps.verifyCatalogEvidence = verifier.verify
			client := embeddedCatalogClient(t, deps)
			indexPath := writeEvidenceIndex(t, seeded)
			before := readFile(t, indexPath)
			opts := tt.opts
			opts.Index, opts.Policy = indexPath, policy
			if opts.Bundle == "" {
				opts.Bundle = bundle
			}

			got, _, err := client.AddCatalogEvidence(t.Context(), opts)
			if called := len(verifier.calls) > 0; called != tt.wantVerify {
				t.Errorf("verified = %v, want %v", called, tt.wantVerify)
			}
			if tt.wantVerify && len(verifier.calls) > 0 {
				call := verifier.calls[0]
				if at := ruleIndex(call.opts.Policy, call.catalog.Rule); at != tt.wantRule || call.catalog.Name != opts.Catalog {
					t.Errorf("verified %s under the rule at %d, want %s at %d", call.catalog.Name, at, opts.Catalog, tt.wantRule)
				}
			}
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				wantMessages(t, err, tt.wantMsg...)
				if err != nil && strings.Contains(err.Error(), "ZFAKESECRET") {
					t.Errorf("error %q holds the credential", err)
				}
				if got != nil {
					t.Errorf("entry = %+v alongside an error", got)
				}
				if !bytes.Equal(readFile(t, indexPath), before) {
					t.Error("a refusal changed the index file")
				}
				return
			}
			if err != nil {
				t.Fatalf("AddCatalogEvidence() error = %v", err)
			}
			if got.Bundle.OCI != tt.wantOCI || got.Catalog != opts.Catalog {
				t.Errorf("entry = %+v, want bundle.oci %s for catalog %s", *got, tt.wantOCI, opts.Catalog)
			}
			index, err := catalogindex.Load(t.Context(), indexPath)
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}
			if index.Metadata.Name != tt.wantName || len(index.Spec.Entries) != 2 {
				t.Errorf("index = %+v, want two entries in an index named %s", index, tt.wantName)
			}
		})
	}
}

// Same-named rules whose evidence blocks differ are told apart only by the
// catalog's content digest, which selects the dir rule as the gate does.
func TestAddCatalogEvidenceRuleSelection(t *testing.T) {
	differing := newEvidencePolicyRules(t).dir(teamOverlay, testDigest('a'), true)
	differing.key = sigverifytest.WritePublicKeyPEM(t, sigverifytest.NewKeypair(t))
	differingPolicy := differing.
		dir(teamOverlay, testDigest('b'), true).
		dir("other", testDigest('c'), true).
		dir(teamOverlay, testDigest('d'), false).
		write()
	equalPolicy := newEvidencePolicyRules(t).
		oci(teamOverlay, partnerCatalogs).
		dir(teamOverlay, testDigest('a'), true).
		dir(teamOverlay, testDigest('b'), true).
		write()
	withoutBlock := newEvidencePolicyRules(t).
		dir(teamOverlay, testDigest('a'), true).
		dir(teamOverlay, testDigest('b'), false).
		write()
	ociOnly := newEvidencePolicyRules(t).oci(teamOverlay, partnerCatalogs)
	ociOnly.key = sigverifytest.WritePublicKeyPEM(t, sigverifytest.NewKeypair(t))
	ociOnlyPolicy := ociOnly.oci(teamOverlay, "ghcr.io/team/catalogs/").write()

	consumerPolicy := newEvidencePolicyRules(t).
		ociTrustOnly(teamOverlay, partnerCatalogs).
		dir(teamOverlay, testDigest('a'), true).
		write()
	mixed := newEvidencePolicyRules(t).dir(teamOverlay, testDigest('a'), true)
	mixed.key = sigverifytest.WritePublicKeyPEM(t, sigverifytest.NewKeypair(t))
	mixedPolicy := mixed.oci(teamOverlay, partnerCatalogs).write()
	laterBlock := newEvidencePolicyRules(t).
		dir(teamOverlay, testDigest('a'), false).
		dir(teamOverlay, testDigest('b'), true).
		write()
	noBlocks := newEvidencePolicyRules(t).
		ociTrustOnly(teamOverlay, partnerCatalogs).
		dir(teamOverlay, testDigest('a'), false).
		write()

	ruleA := teamOverlay + " (dir " + testDigest('a') + ")"
	ruleB := teamOverlay + " (dir " + testDigest('b') + ")"
	tests := []struct {
		name     string
		policy   string
		digest   string
		wantRule int
		wantCode errors.ErrorCode
		wantMsg  []string
	}{
		{name: "differing blocks and no digest", policy: differingPolicy, wantCode: errors.ErrCodeInvalidRequest,
			wantMsg: []string{ruleA, ruleB, "--catalog-digest", "CatalogDigest"}},
		{name: "the first rule's digest", policy: differingPolicy, digest: testDigest('a'), wantRule: 0},
		{name: "the second rule's digest", policy: differingPolicy, digest: testDigest('b'), wantRule: 1},
		{name: "equal blocks and no digest", policy: equalPolicy, wantRule: 1},
		{name: "equal blocks and a later rule's digest", policy: equalPolicy, digest: testDigest('b'), wantRule: 2},
		{name: "a block and no block, no digest", policy: withoutBlock, wantRule: 0},
		{name: "an oci rule without a block and a dir rule with one", policy: consumerPolicy, wantRule: 1},
		{name: "a first dir rule without a block and a later one with it", policy: laterBlock, wantRule: 1},
		{name: "differing dir and oci blocks", policy: mixedPolicy, wantCode: errors.ErrCodeInvalidRequest,
			wantMsg: []string{ruleA, teamOverlay + " (oci " + partnerCatalogs + ")", "--catalog-digest",
				"for a catalog directory"}},
		{name: "differing dir and oci blocks, the dir digest", policy: mixedPolicy, digest: testDigest('a'), wantRule: 0},
		{name: "no rule carries a block", policy: noBlocks, wantCode: errors.ErrCodeUnauthorized,
			wantMsg: []string{"spec.catalogs[1].evidence"}},
		{name: "a digest whose rule has no block", policy: withoutBlock, digest: testDigest('b'),
			wantCode: errors.ErrCodeUnauthorized, wantMsg: []string{"spec.catalogs[1].evidence"}},
		{name: "differing oci rules, which no digest selects", policy: ociOnlyPolicy,
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: []string{partnerCatalogs, "same evidence block", "dir rule",
				"--catalog-digest"}},
		{name: "a digest no rule pins", policy: differingPolicy, digest: testDigest('9'),
			wantCode: errors.ErrCodeUnauthorized, wantMsg: []string{testDigest('9'), "match.digest"}},
		{name: "a digest pinned by a rule of another name", policy: differingPolicy, digest: testDigest('c'),
			wantCode: errors.ErrCodeUnauthorized, wantMsg: []string{"other (dir", `"team-overlay"`}},
		{name: "a digest without an algorithm", policy: differingPolicy, digest: strings.Repeat("a", 64),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: []string{"CatalogDigest"}},
		{name: "an uppercase digest", policy: differingPolicy, digest: "sha256:" + strings.Repeat("A", 64),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: []string{"CatalogDigest"}},
		{name: "a short digest", policy: differingPolicy, digest: "sha256:abc",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: []string{"CatalogDigest"}},
		{name: "a whitespace-only digest", policy: differingPolicy, digest: " ",
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: []string{"CatalogDigest"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			verifier := &stubEntryVerifier{results: map[string]*evverifier.VerifyResult{
				testDigest('1'): verifiedBundle("recipe-a", strings.Repeat("a", 64), ""),
			}}
			deps := defaultClientDependencies()
			deps.verifyCatalogEvidence = verifier.verify
			client := embeddedCatalogClient(t, deps)
			indexPath := filepath.Join(t.TempDir(), "index.yaml")

			_, _, err := client.AddCatalogEvidence(t.Context(), CatalogEvidenceAddOptions{Index: indexPath,
				Bundle: evidenceRepo + "@" + testDigest('1'), Catalog: teamOverlay, Policy: tt.policy,
				CatalogDigest: tt.digest})
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				wantMessages(t, err, tt.wantMsg...)
				if len(verifier.calls) > 0 {
					t.Error("a bundle was verified under a refused selection")
				}
				if readFile(t, indexPath) != nil {
					t.Error("a refusal created an index")
				}
				return
			}
			if err != nil {
				t.Fatalf("AddCatalogEvidence() error = %v", err)
			}
			if len(verifier.calls) != 1 {
				t.Fatalf("verified %d times, want once", len(verifier.calls))
			}
			call := verifier.calls[0]
			if at := ruleIndex(call.opts.Policy, call.catalog.Rule); at != tt.wantRule {
				t.Errorf("verified under the rule at %d, want %d", at, tt.wantRule)
			}
		})
	}
}

func TestAddCatalogEvidenceNewIndexName(t *testing.T) {
	policy := newEvidencePolicyRules(t).dir(teamOverlay, testDigest('a'), true).write()
	verifier := &stubEntryVerifier{results: map[string]*evverifier.VerifyResult{
		testDigest('1'): verifiedBundle("recipe-a", strings.Repeat("a", 64), ""),
	}}
	deps := defaultClientDependencies()
	deps.verifyCatalogEvidence = verifier.verify
	client := embeddedCatalogClient(t, deps)
	indexPath := filepath.Join(t.TempDir(), "index.yaml")

	if _, _, err := client.AddCatalogEvidence(t.Context(), CatalogEvidenceAddOptions{Index: indexPath,
		Bundle: evidenceRepo + "@" + testDigest('1'), Catalog: teamOverlay, Policy: policy, Name: "team-evidence"}); err != nil {
		t.Fatalf("AddCatalogEvidence() error = %v", err)
	}
	index, err := catalogindex.Load(t.Context(), indexPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if index.Metadata.Name != "team-evidence" {
		t.Errorf("metadata.name = %q, want the given Name", index.Metadata.Name)
	}
}

func TestAddCatalogEvidenceOptions(t *testing.T) {
	policy := newEvidencePolicyRules(t).dir(teamOverlay, testDigest('a'), true).write()
	bundle := evidenceRepo + "@" + testDigest('1')
	indexPath := filepath.Join(t.TempDir(), "index.yaml")
	malformed := filepath.Join(t.TempDir(), "malformed.yaml")
	if err := os.WriteFile(malformed, []byte("kind: EvidenceIndex\napiVersion: aicr.run/v1beta1\nmetadata: {name: x}\nspec: {unknown: 1}\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	malformedBytes := readFile(t, malformed)
	valid := CatalogEvidenceAddOptions{Index: indexPath, Bundle: bundle, Catalog: teamOverlay, Policy: policy}
	with := func(edit func(*CatalogEvidenceAddOptions)) CatalogEvidenceAddOptions {
		opts := valid
		edit(&opts)
		return opts
	}

	verifier := &stubEntryVerifier{results: map[string]*evverifier.VerifyResult{}}
	deps := defaultClientDependencies()
	deps.verifyCatalogEvidence = verifier.verify
	client := embeddedCatalogClient(t, deps)
	closed := embeddedCatalogClient(t, deps)
	if err := closed.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	tests := []struct {
		name     string
		client   *Client
		opts     CatalogEvidenceAddOptions
		wantCode errors.ErrorCode
		wantMsg  string
	}{
		{name: "a nil client", opts: valid, wantCode: errors.ErrCodeInvalidRequest},
		{name: "a closed client", client: closed, opts: valid, wantCode: errors.ErrCodeInvalidRequest, wantMsg: "closed"},
		{name: "no Index", client: client, opts: with(func(o *CatalogEvidenceAddOptions) { o.Index = "" }),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "Index"},
		{name: "a whitespace-only Index", client: client, opts: with(func(o *CatalogEvidenceAddOptions) { o.Index = " " }),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "Index"},
		{name: "no Bundle", client: client, opts: with(func(o *CatalogEvidenceAddOptions) { o.Bundle = "" }),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "Bundle"},
		{name: "a whitespace-only Bundle", client: client, opts: with(func(o *CatalogEvidenceAddOptions) { o.Bundle = "\t" }),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "Bundle"},
		{name: "no Catalog", client: client, opts: with(func(o *CatalogEvidenceAddOptions) { o.Catalog = "" }),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "Catalog"},
		{name: "a whitespace-only Catalog", client: client, opts: with(func(o *CatalogEvidenceAddOptions) { o.Catalog = " " }),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "Catalog"},
		{name: "no Policy", client: client, opts: with(func(o *CatalogEvidenceAddOptions) { o.Policy = "" }),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "Policy"},
		{name: "a whitespace-only Policy", client: client, opts: with(func(o *CatalogEvidenceAddOptions) { o.Policy = "  " }),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "Policy"},
		{name: "a whitespace-only Name", client: client, opts: with(func(o *CatalogEvidenceAddOptions) { o.Name = " " }),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "Name"},
		{name: "a whitespace-only TrustRoot", client: client, opts: with(func(o *CatalogEvidenceAddOptions) { o.TrustRoot = " " }),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "TrustRoot"},
		{name: "a policy that does not load", client: client,
			opts:     with(func(o *CatalogEvidenceAddOptions) { o.Policy = filepath.Join(t.TempDir(), "absent.yaml") }),
			wantCode: errors.ErrCodeInvalidRequest},
		{name: "a malformed index", client: client, opts: with(func(o *CatalogEvidenceAddOptions) { o.Index = malformed }),
			wantCode: errors.ErrCodeInvalidRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			verifier.calls = nil
			got, _, err := tt.client.AddCatalogEvidence(t.Context(), tt.opts)
			errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
			if got != nil {
				t.Errorf("entry = %+v alongside an error", got)
			}
			if len(verifier.calls) > 0 {
				t.Errorf("verified %+v for options that do not validate", verifier.calls[0].entry)
			}
			if readFile(t, indexPath) != nil {
				t.Error("an index was created for options that do not validate")
			}
		})
	}
	if !bytes.Equal(readFile(t, malformed), malformedBytes) {
		t.Error("a malformed index was rewritten")
	}

	t.Run("a nil context", func(t *testing.T) {
		//nolint:staticcheck // SA1012: a nil context is the input under test.
		_, _, err := client.AddCatalogEvidence(nil, valid)
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	})
}

// The default verifier runs: a bundle on an unreachable registry could not be
// checked, and neither an existing index nor an absent one is written.
func TestAddCatalogEvidenceDefaultVerifier(t *testing.T) {
	policy := newEvidencePolicyRules(t).dir(teamOverlay, testDigest('a'), true).write()
	client := embeddedCatalogClient(t, defaultClientDependencies())
	existing := writeEvidenceIndex(t, catalogindex.Entry{RecipeDigest: testDigest('e'), Catalog: teamOverlay,
		Bundle: catalogindex.BundleRef{OCI: evidenceRepo + ":run-0", Digest: testDigest('0')}})
	before := readFile(t, existing)
	absent := filepath.Join(t.TempDir(), "index.yaml")

	for _, indexPath := range []string{existing, absent} {
		_, _, err := client.AddCatalogEvidence(t.Context(), CatalogEvidenceAddOptions{Index: indexPath,
			Bundle: "127.0.0.1:1/partner/evidence:run-1@" + testDigest('1'), Catalog: teamOverlay, Policy: policy})
		errorstest.WantError(t, err, errors.ErrCodeUnavailable, "could not be checked")
	}
	if !bytes.Equal(readFile(t, existing), before) {
		t.Error("a bundle that could not be checked changed the index file")
	}
	if readFile(t, absent) != nil {
		t.Error("a bundle that could not be checked created an index")
	}
}

// The verification names the resolved recipe, not the index entry's free text,
// and falls back to the entry's recipe digest when the recipe derives no name.
func TestRequireCatalogEvidenceRecipeName(t *testing.T) {
	caseSensitiveCapture(t)
	dir := providertest.WriteDir(t, teamOverlayCatalog())
	pin, err := recipecat.ContentDigest(t.Context(), dir)
	if err != nil {
		t.Fatalf("ContentDigest() error = %v", err)
	}
	policy := newEvidencePolicyRules(t).dir(teamOverlay, pin, true).write()
	index := writeEvidenceIndex(t)
	gate := &stubGate{}
	deps := defaultClientDependencies()
	deps.requireCatalogEvidence = gate.require
	client := clientOn(t, deps, ExternalFilesystemSource(dir))

	tests := []struct {
		name   string
		result *RecipeResult
		want   string
	}{
		{name: "a resolved recipe", result: resolvedBy(t, client), want: "eks"},
		{name: "a recipe with no criteria", result: ownedBy(client), want: testDigest('e')},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gate.result = &catalogevidence.Verification{Entry: catalogindex.Entry{
				Recipe: "a-name-only-the-index-says", RecipeDigest: testDigest('e')}}
			got, err := client.RequireCatalogEvidence(t.Context(), tt.result,
				CatalogEvidenceOptions{Index: index, Policy: policy})
			if err != nil {
				t.Fatalf("RequireCatalogEvidence() error = %v", err)
			}
			if got.Recipe != tt.want {
				t.Errorf("Recipe = %q, want %q", got.Recipe, tt.want)
			}
		})
	}
}
