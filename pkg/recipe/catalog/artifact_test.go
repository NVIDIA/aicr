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

package catalog_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"io/fs"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"
	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	"github.com/sigstore/sigstore-go/pkg/root"
	"github.com/sigstore/sigstore-go/pkg/sign"
	"google.golang.org/protobuf/encoding/protojson"

	"aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/oci"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/catalog"
	"aicr.run/pkg/recipe/providertest"
	"aicr.run/pkg/trustpolicy"
	"aicr.run/pkg/trustpolicy/sigverify"
	"aicr.run/pkg/trustpolicy/sigverify/sigverifytest"
)

const (
	githubIssuer      = "https://token.actions.githubusercontent.com"
	nvidiaIdentity    = "https://github.com/NVIDIA/aicr/.github/workflows/catalog-release.yaml@refs/tags/v1.6.0"
	nvidiaMainSigned  = "https://github.com/NVIDIA/aicr/.github/workflows/catalog-release.yaml@refs/heads/main"
	nvidiaSourceRepo  = "https://github.com/NVIDIA/aicr"
	partnerIdentity   = "https://github.com/partner/catalog/.github/workflows/release.yaml@refs/tags/v1.0.0"
	partnerSourceRepo = "https://github.com/partner/catalog"
	partnerRepository = "ghcr.io/partner/catalogs/x"
	partnerRule       = "partner-x (oci ghcr.io/partner/catalogs/)"
	partnerKMS        = "awskms:///alias/partner-catalog"
	mainIdentityRule  = `^https://github\.com/NVIDIA/aicr/\.github/workflows/catalog-release\.yaml@refs/heads/main$`

	keylessPartnerSigner = `keyless:
              issuer: https://token.actions.githubusercontent.com
              identity: ^https://github\.com/partner/catalog/\.github/workflows/release\.yaml@refs/tags/v.+$`

	notSigned = "is not signed by AICR's release workflow; v2.0.0 refuses it. " +
		"Pass aicr.WithTrustPolicy with a catalog rule that admits its signer."
	couldNotBeChecked = "could not be checked"

	builtInRefused = "bundles[0] under built-in nvidia: "
	builtInNeeds   = "the built-in nvidia rule admits only a keyless signature by an identity matching " +
		catalog.BuiltInNVIDIAIdentity + ", issuer " + githubIssuer + " and source repository " + nvidiaSourceRepo
	keyRefused   = builtInRefused + "signed with a key, and " + builtInNeeds
	noPolicyHint = "To fix: for an AICR catalog, use one published from an AICR release tag; " +
		"for a catalog published by someone else, pass a trust policy (verify-catalog --policy, aicr.WithTrustPolicy) with " +
		`an oci catalog rule whose match.repository is a "/"-terminated prefix of ` + partnerRepository +
		", such as ghcr.io/partner/catalogs/"
)

var _ catalog.StagedArtifact = (*oci.StagedRecipeArtifact)(nil)

// manifestDigest is the fixed digest of every fake artifact; otherDigest is a
// digest no fake artifact has.
var (
	manifestDigest = digestOf("catalog manifest")
	otherDigest    = digestOf("another manifest")
)

func digestOf(s string) digest.Digest {
	sum := sha256.Sum256([]byte(s))
	return digest.NewDigestFromEncoded(digest.SHA256, hex.EncodeToString(sum[:]))
}

// fakeStaged stands in for *oci.StagedRecipeArtifact. Materialize writes tree
// to a new directory; events records the calls in order.
type fakeStaged struct {
	t            *testing.T
	bundles      [][]byte
	referrerErr  error
	authorizeErr error
	tree         map[string][]byte
	events       []string
	materialized int
}

func (f *fakeStaged) Descriptor() ociv1.Descriptor {
	return ociv1.Descriptor{MediaType: ociv1.MediaTypeImageManifest, Digest: manifestDigest, Size: 512}
}

func (f *fakeStaged) ReferrerLayers(_ context.Context, artifactType string, maxBytes int64) ([][]byte, error) {
	f.events = append(f.events, "referrers")
	if artifactType != "application/vnd.dev.sigstore.bundle.v0.3+json" || maxBytes <= 0 {
		f.t.Errorf("ReferrerLayers(%q, %d), want the Sigstore bundle type and a positive bound", artifactType, maxBytes)
	}
	return f.bundles, f.referrerErr
}

func (f *fakeStaged) AuthorizeDigestMaterialization(context.Context) error {
	f.events = append(f.events, "authorize")
	return f.authorizeErr
}

func (f *fakeStaged) Materialize(context.Context) (string, error) {
	f.events = append(f.events, "materialize")
	f.materialized++
	return providertest.WriteDir(f.t, f.tree), nil
}

// newStaged returns an artifact whose catalog declares name ("" declares
// none) and carries bundles. Capture runs as on a case-sensitive filesystem
// on every host, so the tests that use it must not run in parallel.
func newStaged(t *testing.T, name string, bundles ...[]byte) *fakeStaged {
	t.Helper()
	t.Cleanup(recipe.SetCaseInsensitiveDirectoryForTesting(func(string) bool { return false }))
	return &fakeStaged{t: t, bundles: bundles, tree: map[string][]byte{"registry.yaml": registryYAML(name)}}
}

func registryYAML(name string) []byte {
	doc := "apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\n"
	if name != "" {
		doc += "metadata:\n  name: " + name + "\n"
	}
	return []byte(doc + "components: []\n")
}

// statement returns the in-toto statement tools/catalog-release publish signs
// for subject, with buildType.
func statement(t *testing.T, subject digest.Digest, buildType string) []byte {
	t.Helper()
	data, err := attestation.BuildStatement(attestation.AttestSubject{
		Name:   partnerRepository,
		Digest: map[string]string{"sha256": subject.Encoded()},
	}, attestation.StatementMetadata{
		Recipe:        "recipe-catalog",
		RecipeSource:  partnerRepository + "@" + subject.String(),
		BuildType:     buildType,
		BuilderID:     "https://github.com/partner/catalog",
		ToolVersion:   "v1.0.0",
		Deterministic: true,
	})
	if err != nil {
		t.Fatalf("BuildStatement: %v", err)
	}
	return data
}

func catalogStatement(t *testing.T) []byte {
	t.Helper()
	return statement(t, manifestDigest, attestation.CatalogBuildType)
}

// sbomStatement is a statement over the manifest that is not SLSA provenance.
func sbomStatement() []byte {
	return []byte(`{"_type":"https://in-toto.io/Statement/v1",` +
		`"subject":[{"name":"catalog","digest":{"sha256":"` + manifestDigest.Encoded() + `"}}],` +
		`"predicateType":"https://spdx.dev/Document","predicate":{}}`)
}

// signers holds the signing fixtures one test shares.
type signers struct {
	keyless *sigverifytest.Keyless
	keypair *sign.EphemeralKeypair
}

func newSigners(t *testing.T) *signers {
	t.Helper()
	return &signers{keyless: sigverifytest.NewKeyless(t), keypair: sigverifytest.NewKeypair(t)}
}

func (s *signers) nvidia(t *testing.T, payload []byte) []byte {
	t.Helper()
	return s.keyless.Sign(t, payload, nvidiaIdentity, githubIssuer, nvidiaSourceRepo)
}

func (s *signers) partner(t *testing.T, payload []byte) []byte {
	t.Helper()
	return s.keyless.Sign(t, payload, partnerIdentity, githubIssuer, partnerSourceRepo)
}

func (s *signers) key(t *testing.T, payload []byte) []byte {
	t.Helper()
	return sigverifytest.SignWithKey(t, payload, s.keypair)
}

// partnerPolicy reads a policy whose one oci rule admits partner-x from
// ghcr.io/partner/catalogs/ on signer.
func partnerPolicy(t *testing.T, tlog trustpolicy.TransparencyLog, signer string) *trustpolicy.Policy {
	t.Helper()
	doc := `kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata: {name: artifact-test}
spec:
  catalogs:
    - match: {name: partner-x, source: oci, repository: ghcr.io/partner/catalogs/}
      catalog:
        transparencyLog: ` + string(tlog) + `
        signers:
          - class: partner
            ` + signer + "\n"
	p, err := trustpolicy.Read(t.Context(), "policy.yaml", strings.NewReader(doc), t.TempDir())
	if err != nil {
		t.Fatalf("trustpolicy.Read: %v", err)
	}
	return p
}

func keylessPolicy(t *testing.T) *trustpolicy.Policy {
	t.Helper()
	return partnerPolicy(t, trustpolicy.TransparencyLogRequired, keylessPartnerSigner)
}

// swapKMSResolution resolves every kms signer to kp's public key; callers
// must not run in parallel.
func swapKMSResolution(t *testing.T, kp *sign.EphemeralKeypair) {
	t.Helper()
	orig := sigverify.ResolveKMSIdentity
	sigverify.ResolveKMSIdentity = func(_ context.Context, uri string, src attestation.TrustedRootSource) (attestation.VerificationIdentity, error) {
		if uri != partnerKMS {
			t.Errorf("resolved kms signer %q, want %q", uri, partnerKMS)
		}
		return attestation.NewPublicKeyVerificationIdentity(kp.GetPublicKey(), src)
	}
	t.Cleanup(func() { sigverify.ResolveKMSIdentity = orig })
}

func options(s *signers, repository string) catalog.ArtifactOptions {
	return catalog.ArtifactOptions{
		Reference:   repository + "@" + manifestDigest.String(),
		Repository:  repository,
		TrustedRoot: s.keyless.TrustedRoot(),
	}
}

// verify runs VerifyArtifact and checks that no message it returns has an
// empty field spliced in or asks for an edit to the built-in rule, which no
// policy holds.
func verify(t *testing.T, staged *fakeStaged, opts catalog.ArtifactOptions) (string, *catalog.ArtifactVerification, error) {
	t.Helper()
	dir, v, err := catalog.VerifyArtifact(t.Context(), staged, opts)
	var messages []string
	if err != nil {
		messages = append(messages, err.Error())
	}
	if v != nil {
		messages = append(messages, v.Warnings...)
	}
	for _, m := range messages {
		if strings.Contains(m, "  ") {
			t.Errorf("message has a double space: %q", m)
		}
		if strings.Contains(m, "catalog.signers of catalog rule built-in nvidia") ||
			strings.Contains(m, "evidence trust policy built-in") {

			t.Errorf("message names a field of the built-in rule: %q", m)
		}
	}
	return dir, v, err
}

// wantRefused checks that VerifyArtifact refused with code, contains every
// part, and materialized nothing.
func wantRefused(t *testing.T, staged *fakeStaged, err error, code errors.ErrorCode, parts ...string) {
	t.Helper()
	errorstest.WantReportedCode(t, err, code)
	for _, part := range parts {
		if err != nil && !strings.Contains(err.Error(), part) {
			t.Errorf("error %q does not contain %q", err, part)
		}
	}
	if staged.materialized != 0 {
		t.Errorf("Materialize calls = %d, want 0", staged.materialized)
	}
}

func wantAdmitted(t *testing.T, staged *fakeStaged, dir string, v *catalog.ArtifactVerification, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("VerifyArtifact: %v", err)
	}
	if !v.Admitted || dir == "" || staged.materialized != 1 {
		t.Fatalf("Admitted = %v, dir = %q, Materialize calls = %d; want admitted and extracted once (warnings %q)",
			v.Admitted, dir, staged.materialized, v.Warnings)
	}
}

func TestVerifyArtifactBuiltIn(t *testing.T) {
	s := newSigners(t)
	staged := newStaged(t, "nvidia", s.nvidia(t, catalogStatement(t)))
	opts := options(s, "ghcr.io/nvidia/aicr/catalog")
	opts.Enforce = true

	dir, v, err := verify(t, staged, opts)
	wantAdmitted(t, staged, dir, v, err)
	want := catalog.ArtifactVerification{
		Reference:      opts.Reference,
		ManifestDigest: manifestDigest.String(),
		ContentDigest:  v.ContentDigest,
		CatalogName:    "nvidia",
		Admitted:       true,
		Rule:           "built-in nvidia",
		Signer:         "signers[0] first-party: keyless " + githubIssuer + " " + catalog.BuiltInNVIDIAIdentity,
		SignerIdentity: nvidiaIdentity,
		SignerIssuer:   githubIssuer,
		Class:          "first-party",
		RekorLogIndex:  v.RekorLogIndex,
	}
	if !strings.HasPrefix(v.ContentDigest, "sha256:") || v.ContentDigest == manifestDigest.String() {
		t.Errorf("ContentDigest = %q, want the extracted tree's sha256 identity", v.ContentDigest)
	}
	got, _ := json.Marshal(v)
	wantJSON, _ := json.Marshal(want)
	if string(got) != string(wantJSON) {
		t.Errorf("record =\n%s\nwant\n%s", got, wantJSON)
	}
	if want := []string{"authorize", "referrers", "materialize"}; !slices.Equal(staged.events, want) {
		t.Errorf("calls = %q, want %q", staged.events, want)
	}
}

func TestVerifyArtifactPolicy(t *testing.T) {
	s := newSigners(t)
	keyPath := sigverifytest.WritePublicKeyPEM(t, s.keypair)
	tests := []struct {
		name       string
		bundle     func(*testing.T, []byte) []byte
		policy     func(*testing.T) *trustpolicy.Policy
		kms        bool
		wantSigner string
	}{
		{name: "keyless", bundle: s.partner, policy: keylessPolicy,
			wantSigner: "signers[0] partner: keyless " + githubIssuer},
		{name: "key", bundle: s.key, wantSigner: "signers[0] partner: key " + keyPath,
			policy: func(t *testing.T) *trustpolicy.Policy {
				return partnerPolicy(t, trustpolicy.TransparencyLogIgnore, "key: {publicKey: "+keyPath+"}")
			}},
		{name: "kms", bundle: s.key, kms: true, wantSigner: "signers[0] partner: kms " + partnerKMS,
			policy: func(t *testing.T) *trustpolicy.Policy {
				return partnerPolicy(t, trustpolicy.TransparencyLogIgnore, "kms: "+partnerKMS)
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name+" admitted by the rule", func(t *testing.T) {
			if tt.kms {
				swapKMSResolution(t, s.keypair)
			}
			staged := newStaged(t, "partner-x", tt.bundle(t, catalogStatement(t)))
			opts := options(s, partnerRepository)
			opts.Policy = tt.policy(t)

			dir, v, err := verify(t, staged, opts)
			wantAdmitted(t, staged, dir, v, err)
			if v.Rule != partnerRule || v.Class != string(trustpolicy.ClassPartner) || v.CatalogName != "partner-x" {
				t.Errorf("record = %+v, want rule %q, class partner, name partner-x", v, partnerRule)
			}
			if !strings.HasPrefix(v.Signer, tt.wantSigner) || v.SignerIdentity == "" || v.SignerIssuer == "" {
				t.Errorf("signer = %q %q %q, want %q...", v.Signer, v.SignerIdentity, v.SignerIssuer, tt.wantSigner)
			}
		})
		t.Run(tt.name+" refused without a policy", func(t *testing.T) {
			staged := newStaged(t, "partner-x", tt.bundle(t, catalogStatement(t)))
			opts := options(s, partnerRepository)
			opts.Enforce = true

			_, v, err := verify(t, staged, opts)
			wantRefused(t, staged, err, errors.ErrCodeUnauthorized,
				partnerRepository, "tried built-in nvidia;", builtInRefused, catalog.BuiltInNVIDIAIdentity, noPolicyHint)
			if v != nil {
				t.Errorf("record = %+v, want none on a refusal", v)
			}
		})
	}

	t.Run("a signer the rule does not list", func(t *testing.T) {
		staged := newStaged(t, "partner-x", s.key(t, catalogStatement(t)))
		opts := options(s, partnerRepository)
		opts.Policy = keylessPolicy(t)

		_, _, err := verify(t, staged, opts)
		wantRefused(t, staged, err, errors.ErrCodeUnauthorized, "tried built-in nvidia, "+partnerRule,
			keyRefused+"; bundles[0] under "+partnerRule+": the bundle is signed with a key",
			"(add a key or kms signer to catalog.signers of catalog rule "+partnerRule+", or sign keylessly)",
			"To fix: add a signer that admits its signature to catalog.signers of catalog rule "+partnerRule)
	})
}

func TestVerifyArtifactRepository(t *testing.T) {
	s := newSigners(t)
	tests := []struct {
		name       string
		repository string
		wantCode   errors.ErrorCode
		wantPart   string
	}{
		{name: "outside the rule's prefix", repository: "ghcr.io/partner/catalogs-other/x",
			wantCode: errors.ErrCodeUnauthorized, wantPart: "for a catalog published by someone else, add to evidence trust policy artifact-test " +
				`an oci catalog rule whose match.repository is a "/"-terminated prefix of ghcr.io/partner/catalogs-other/x, ` +
				"such as ghcr.io/partner/catalogs-other/"},
		{name: "scheme", repository: "oci://" + partnerRepository, wantCode: errors.ErrCodeInvalidRequest},
		{name: "digest", repository: partnerRepository + "@" + manifestDigest.String(), wantCode: errors.ErrCodeInvalidRequest},
		{name: "tag", repository: partnerRepository + ":v1", wantCode: errors.ErrCodeInvalidRequest},
		{name: "not normalized", repository: "partner/catalogs/x", wantCode: errors.ErrCodeInvalidRequest},
		{name: "empty", repository: "", wantCode: errors.ErrCodeInvalidRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			staged := newStaged(t, "partner-x", s.partner(t, catalogStatement(t)))
			opts := options(s, tt.repository)
			opts.Reference = partnerRepository + "@" + manifestDigest.String()
			opts.Policy = keylessPolicy(t)

			_, _, err := verify(t, staged, opts)
			wantRefused(t, staged, err, tt.wantCode, tt.wantPart)
			if tt.wantCode == errors.ErrCodeInvalidRequest && len(staged.events) != 0 {
				t.Errorf("calls = %q, want none before the repository is checked", staged.events)
			}
		})
	}

	t.Run("a registry port is canonical", func(t *testing.T) {
		staged := newStaged(t, "nvidia", s.nvidia(t, catalogStatement(t)))
		dir, v, err := verify(t, staged, options(s, "localhost:5000/nvidia/catalog"))
		wantAdmitted(t, staged, dir, v, err)
	})
}

func TestVerifyArtifactName(t *testing.T) {
	s := newSigners(t)
	tests := []struct {
		name     string
		declared string
		bundle   func(*testing.T, []byte) []byte
		policy   bool
		enforce  bool
		wantPart string
	}{
		{name: "partner-signed claims nvidia", declared: "nvidia", bundle: s.partner, policy: true,
			wantPart: `declares metadata.name "nvidia"`},
		{name: "built-in-signed names partner-x", declared: "partner-x", bundle: s.nvidia, enforce: true,
			wantPart: `catalog rule built-in nvidia admits only "nvidia"`},
		{name: "partner-signed names other", declared: "other", bundle: s.partner, policy: true,
			wantPart: `catalog rule ` + partnerRule + ` admits only "partner-x"`},
		{name: "partner-signed declares no name", bundle: s.partner, policy: true,
			wantPart: "declares no metadata.name"},
		{name: "built-in-signed declares no name", bundle: s.nvidia, enforce: true,
			wantPart: "declares no metadata.name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			staged := newStaged(t, tt.declared, tt.bundle(t, catalogStatement(t)))
			opts := options(s, partnerRepository)
			opts.Enforce = tt.enforce
			if tt.policy {
				opts.Policy = keylessPolicy(t)
			}

			dir, v, err := verify(t, staged, opts)
			errorstest.WantError(t, err, errors.ErrCodeUnauthorized, tt.wantPart)
			if dir != "" || v != nil {
				t.Errorf("VerifyArtifact = %q, %+v; want nothing on a refusal", dir, v)
			}
		})
	}

	t.Run("built-in-signed names partner-x without enforcement", func(t *testing.T) {
		staged := newStaged(t, "partner-x", s.nvidia(t, catalogStatement(t)))
		dir, v, err := verify(t, staged, options(s, partnerRepository))
		if err != nil || dir == "" {
			t.Fatalf("VerifyArtifact = %q, %v; want the catalog loaded", dir, err)
		}
		if v.Admitted || v.CatalogName != "partner-x" || v.Rule != "built-in nvidia" {
			t.Errorf("record = %+v, want not admitted, named partner-x, signed under built-in nvidia", v)
		}
		if len(v.Warnings) != 1 || !strings.Contains(v.Warnings[0], `declares metadata.name "partner-x"`) {
			t.Errorf("warnings = %q, want one naming the declared name", v.Warnings)
		}
	})
}

func TestVerifyArtifactStatementType(t *testing.T) {
	s := newSigners(t)
	tests := []struct {
		name     string
		bundles  func(*testing.T) [][]byte
		wantPart string
	}{
		{name: "SBOM statement only", wantPart: `predicate type "https://spdx.dev/Document"`,
			bundles: func(t *testing.T) [][]byte { return [][]byte{s.nvidia(t, sbomStatement())} }},
		{name: "SBOM statement and a catalog statement", bundles: func(t *testing.T) [][]byte {
			return [][]byte{s.nvidia(t, sbomStatement()), s.nvidia(t, catalogStatement(t))}
		}},
		{name: "bundle build type", wantPart: `build type "` + attestation.BundleBuildType + `"`,
			bundles: func(t *testing.T) [][]byte {
				return [][]byte{s.nvidia(t, statement(t, manifestDigest, attestation.BundleBuildType))}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			staged := newStaged(t, "nvidia", tt.bundles(t)...)
			opts := options(s, "ghcr.io/nvidia/aicr/catalog")
			opts.Enforce = true

			dir, v, err := verify(t, staged, opts)
			if tt.wantPart == "" {
				wantAdmitted(t, staged, dir, v, err)
				return
			}
			wantRefused(t, staged, err, errors.ErrCodeUnauthorized, "is not a catalog statement", tt.wantPart)
		})
	}
}

// tamper replaces the DSSE payload of a signed bundle, keeping its signature.
func tamper(t *testing.T, data, payload []byte) []byte {
	t.Helper()
	var pb protobundle.Bundle
	if err := protojson.Unmarshal(data, &pb); err != nil {
		t.Fatalf("unmarshal bundle: %v", err)
	}
	pb.GetDsseEnvelope().Payload = payload
	out, err := protojson.Marshal(&pb)
	if err != nil {
		t.Fatalf("marshal bundle: %v", err)
	}
	return out
}

func TestVerifyArtifactUnsigned(t *testing.T) {
	s := newSigners(t)
	tests := []struct {
		name     string
		bundles  func(*testing.T) [][]byte
		wantPart string
	}{
		{name: "no referrers", wantPart: "no Sigstore bundle",
			bundles: func(*testing.T) [][]byte { return nil }},
		{name: "statement over another digest", wantPart: "no subject digest is the manifest digest",
			bundles: func(t *testing.T) [][]byte {
				return [][]byte{s.nvidia(t, statement(t, otherDigest, attestation.CatalogBuildType))}
			}},
		{name: "payload changed after signing", wantPart: "sigstore verification failed",
			bundles: func(t *testing.T) [][]byte {
				signed := s.nvidia(t, statement(t, otherDigest, attestation.CatalogBuildType))
				return [][]byte{tamper(t, signed, catalogStatement(t))}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			staged := newStaged(t, "nvidia", tt.bundles(t)...)
			opts := options(s, "ghcr.io/nvidia/aicr/catalog")
			opts.Enforce = true

			_, _, err := verify(t, staged, opts)
			wantRefused(t, staged, err, errors.ErrCodeUnauthorized, tt.wantPart)
		})
	}
}

func TestVerifyArtifactUncheckable(t *testing.T) {
	s := newSigners(t)
	failingRoot := func(context.Context) (root.TrustedMaterial, error) {
		return nil, errors.New(errors.ErrCodeUnavailable, "trust root cache is read-only")
	}
	tests := []struct {
		name     string
		edit     func(*fakeStaged, *catalog.ArtifactOptions)
		wantCode errors.ErrorCode
		wantPart string
	}{
		{name: "referrers cannot be listed", wantCode: errors.ErrCodeUnavailable, wantPart: "referrers API unsupported",
			edit: func(f *fakeStaged, _ *catalog.ArtifactOptions) {
				f.referrerErr = errors.New(errors.ErrCodeUnavailable, "referrers API unsupported")
			}},
		{name: "trust root cannot load", wantCode: errors.ErrCodeUnavailable, wantPart: "trust root cache is read-only",
			edit: func(_ *fakeStaged, o *catalog.ArtifactOptions) { o.TrustedRoot = failingRoot }},
		{name: "bundle does not parse", wantCode: errors.ErrCodeInvalidRequest, wantPart: "invalid sigstore bundle",
			edit: func(f *fakeStaged, _ *catalog.ArtifactOptions) { f.bundles = [][]byte{[]byte("not a bundle")} }},
	}
	for _, tt := range tests {
		t.Run(tt.name+" warns without enforcement", func(t *testing.T) {
			staged := newStaged(t, "nvidia", s.nvidia(t, catalogStatement(t)))
			opts := options(s, "ghcr.io/nvidia/aicr/catalog")
			tt.edit(staged, &opts)

			dir, v, err := verify(t, staged, opts)
			if err != nil || dir == "" || staged.materialized != 1 {
				t.Fatalf("VerifyArtifact = %q, %v (Materialize calls %d); want the catalog loaded", dir, err, staged.materialized)
			}
			if v.Admitted {
				t.Error("Admitted = true for a catalog that could not be checked")
			}
			prefix := "catalog " + opts.Reference + " " + couldNotBeChecked + ": "
			suffix := "; v2.0.0 refuses an unverified catalog. Pass aicr.WithTrustPolicy with a catalog rule that admits its signer."
			if len(v.Warnings) != 1 || !strings.HasPrefix(v.Warnings[0], prefix) ||
				!strings.Contains(v.Warnings[0], tt.wantPart) || !strings.HasSuffix(v.Warnings[0], suffix) {

				t.Errorf("warnings = %q, want one %q...%q naming %q", v.Warnings, prefix, suffix, tt.wantPart)
			}
		})
		t.Run(tt.name+" refuses when enforced", func(t *testing.T) {
			staged := newStaged(t, "nvidia", s.nvidia(t, catalogStatement(t)))
			opts := options(s, "ghcr.io/nvidia/aicr/catalog")
			opts.Enforce = true
			tt.edit(staged, &opts)

			_, _, err := verify(t, staged, opts)
			wantRefused(t, staged, err, tt.wantCode, tt.wantPart)
		})
	}
}

// A bundle that does not parse leaves only that bundle unchecked: a catalog
// signature beside it still admits the catalog.
func TestVerifyArtifactUnparseableBesideASignature(t *testing.T) {
	s := newSigners(t)
	staged := newStaged(t, "nvidia", []byte("not a bundle"), s.nvidia(t, catalogStatement(t)))
	opts := options(s, "ghcr.io/nvidia/aicr/catalog")
	opts.Enforce = true

	dir, v, err := verify(t, staged, opts)
	wantAdmitted(t, staged, dir, v, err)
	if v.Rule != "built-in nvidia" || len(v.Warnings) != 0 {
		t.Errorf("record = %+v, want admitted under built-in nvidia with no warnings", v)
	}
}

// A signer that cannot be resolved leaves the bundle unchecked, under the code
// it reports, even when the cause it wraps is a refusal.
func TestVerifyArtifactUnresolvedSignerWrappingARefusal(t *testing.T) {
	s := newSigners(t)
	orig := sigverify.ResolveKMSIdentity
	sigverify.ResolveKMSIdentity = func(context.Context, string, attestation.TrustedRootSource) (attestation.VerificationIdentity, error) {
		return nil, errors.Wrap(errors.ErrCodeUnavailable, "key service unreachable",
			errors.New(errors.ErrCodeUnauthorized, "access denied"))
	}
	t.Cleanup(func() { sigverify.ResolveKMSIdentity = orig })
	staged := newStaged(t, "partner-x", s.key(t, catalogStatement(t)))
	opts := options(s, partnerRepository)
	opts.Policy = partnerPolicy(t, trustpolicy.TransparencyLogIgnore, "kms: "+partnerKMS)

	_, _, err := verify(t, staged, opts)
	wantRefused(t, staged, err, errors.ErrCodeUnavailable, couldNotBeChecked, "key service unreachable")
}

// An extracted catalog that holds an artifact inventory is refused, enforced
// or not, for the inventory, with the reason the SDK gives an OCI catalog that
// supplies one.
func TestVerifyArtifactInventory(t *testing.T) {
	s := newSigners(t)
	tests := []struct {
		name    string
		bundle  func(*testing.T, []byte) []byte
		enforce bool
	}{
		{name: "admitted and enforced", bundle: s.nvidia, enforce: true},
		{name: "not admitted or enforced", bundle: s.partner},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			staged := newStaged(t, "nvidia", tt.bundle(t, catalogStatement(t)))
			staged.tree["artifacts/inventory.yaml"] = []byte("must not be interpreted\n")
			opts := options(s, "ghcr.io/nvidia/aicr/catalog")
			opts.Enforce = tt.enforce

			dir, v, err := verify(t, staged, opts)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest,
				"OCI catalogs cannot supply an artifact inventory: catalog "+opts.Reference+" holds artifacts/inventory.yaml")
			if se, ok := stderrors.AsType[*errors.StructuredError](err); !ok || se.Context["reason"] != "artifact-source-unsupported" {
				t.Errorf("error = %v, want reason artifact-source-unsupported", err)
			}
			if dir != "" || v != nil {
				t.Errorf("VerifyArtifact = %q, %+v; want nothing on a refusal", dir, v)
			}
		})
	}
}

func TestVerifyArtifactBuiltInRequirements(t *testing.T) {
	s := newSigners(t)
	const otherRepo = "https://github.com/other/catalog"
	staged := newStaged(t, "nvidia", s.keyless.Sign(t, catalogStatement(t), nvidiaIdentity, githubIssuer, otherRepo))
	opts := options(s, "ghcr.io/nvidia/aicr/catalog")
	opts.Enforce = true

	_, _, err := verify(t, staged, opts)
	wantRefused(t, staged, err, errors.ErrCodeUnauthorized, builtInRefused+"signed by "+nvidiaIdentity+
		" (issuer "+githubIssuer+", source repository "+otherRepo+"), and "+builtInNeeds)
	if strings.Contains(err.Error(), "does not match") {
		t.Errorf("error = %v, want the failed requirement shown, not an identity mismatch", err)
	}
}

func TestVerifyArtifactInventoryCase(t *testing.T) {
	s := newSigners(t)
	tests := []struct {
		name        string
		caseFolds   bool
		wantRefusal bool
	}{
		{name: "a case-sensitive filesystem keeps it apart from the inventory"},
		{name: "a case-insensitive filesystem resolves the inventory path to it", caseFolds: true, wantRefusal: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			catalog.SetLstat(t, func(path string) (fs.FileInfo, error) {
				if !tt.caseFolds {
					return nil, fs.ErrNotExist
				}
				return os.Lstat(strings.Replace(path, "artifacts/inventory.yaml", "Artifacts/Inventory.yaml", 1))
			})
			staged := newStaged(t, "nvidia", s.nvidia(t, catalogStatement(t)))
			staged.tree["Artifacts/Inventory.yaml"] = []byte("must not be interpreted\n")
			opts := options(s, "ghcr.io/nvidia/aicr/catalog")
			opts.Enforce = true

			dir, v, err := verify(t, staged, opts)
			if tt.wantRefusal {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "OCI catalogs cannot supply an artifact inventory")
				return
			}
			wantAdmitted(t, staged, dir, v, err)
		})
	}
}

func TestVerifyArtifactUnreadableCatalog(t *testing.T) {
	s := newSigners(t)
	tests := []struct {
		name string
		tree map[string][]byte
	}{
		{name: "no registry", tree: map[string][]byte{"overlays/base.yaml": []byte("kind: RecipeMetadata\n")}},
		{name: "not a registry", tree: map[string][]byte{"registry.yaml": []byte("kind: Other\n")}},
	}
	for _, tt := range tests {
		t.Run(tt.name+" warns without enforcement", func(t *testing.T) {
			staged := newStaged(t, "", s.nvidia(t, catalogStatement(t)))
			staged.tree = tt.tree

			dir, v, err := verify(t, staged, options(s, "ghcr.io/nvidia/aicr/catalog"))
			if err != nil || dir == "" {
				t.Fatalf("VerifyArtifact = %q, %v; want the catalog loaded", dir, err)
			}
			if v.Admitted || v.Rule != "built-in nvidia" || len(v.Warnings) != 1 ||
				!strings.Contains(v.Warnings[0], couldNotBeChecked) {

				t.Errorf("record = %+v, want signed but not admitted, with one %q warning", v, couldNotBeChecked)
			}
		})
		t.Run(tt.name+" refuses when enforced", func(t *testing.T) {
			staged := newStaged(t, "", s.nvidia(t, catalogStatement(t)))
			staged.tree = tt.tree
			opts := options(s, "ghcr.io/nvidia/aicr/catalog")
			opts.Enforce = true

			dir, v, err := verify(t, staged, opts)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, couldNotBeChecked)
			if dir != "" || v != nil {
				t.Errorf("VerifyArtifact = %q, %+v; want nothing on a refusal", dir, v)
			}
		})
	}
}

func TestVerifyArtifactNoPolicyWarn(t *testing.T) {
	s := newSigners(t)
	staged := newStaged(t, "partner-x", s.partner(t, catalogStatement(t)))
	opts := options(s, partnerRepository)

	dir, v, err := verify(t, staged, opts)
	if err != nil || dir == "" || staged.materialized != 1 {
		t.Fatalf("VerifyArtifact = %q, %v (Materialize calls %d); want the catalog loaded", dir, err, staged.materialized)
	}
	if v.Admitted || v.Rule != "" || v.Signer != "" || v.CatalogName != "partner-x" || !strings.HasPrefix(v.ContentDigest, "sha256:") {
		t.Errorf("record = %+v, want not admitted, no rule, the name and the content digest", v)
	}
	if want := []string{"catalog " + opts.Reference + " " + notSigned}; !slices.Equal(v.Warnings, want) {
		t.Errorf("warnings = %q, want %q", v.Warnings, want)
	}
}

func TestVerifyArtifactIgnoresEmbeddedPolicy(t *testing.T) {
	s := newSigners(t)
	staged := newStaged(t, "partner-x", s.partner(t, catalogStatement(t)))
	staged.tree["trust-policy.yaml"] = []byte(`kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata: {name: embedded}
spec:
  catalogs:
    - match: {name: partner-x, source: oci, repository: ghcr.io/partner/catalogs/}
      catalog:
        signers:
          - class: partner
            ` + keylessPartnerSigner + "\n")
	opts := options(s, partnerRepository)
	opts.Enforce = true

	_, _, err := verify(t, staged, opts)
	wantRefused(t, staged, err, errors.ErrCodeUnauthorized, noPolicyHint)
}

func TestVerifyArtifactIdentityOverride(t *testing.T) {
	s := newSigners(t)
	tests := []struct {
		name     string
		identity string
		wantCode errors.ErrorCode
		want     []string
	}{
		{name: "main branch pattern admits", identity: mainIdentityRule},
		{
			name: "default pattern refuses a main-signed catalog", wantCode: errors.ErrCodeUnauthorized,
			want: []string{
				builtInRefused + "signed by " + nvidiaMainSigned + " (issuer " + githubIssuer + ", source repository " +
					nvidiaSourceRepo + "), and " + builtInNeeds,
				"To fix: for an AICR catalog, use one published from an AICR release tag; for a catalog published by someone else",
			},
		},
		{name: "pattern outside NVIDIA/aicr", identity: `^https://github\.com/other/.*`, wantCode: errors.ErrCodeInvalidRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bundle := s.keyless.Sign(t, catalogStatement(t), nvidiaMainSigned, githubIssuer, nvidiaSourceRepo)
			staged := newStaged(t, "nvidia", bundle)
			opts := options(s, "ghcr.io/nvidia/aicr/catalog-staging")
			opts.Enforce = true
			opts.NVIDIAIdentity = tt.identity

			dir, v, err := verify(t, staged, opts)
			if tt.wantCode != "" {
				wantRefused(t, staged, err, tt.wantCode, tt.want...)
				return
			}
			wantAdmitted(t, staged, dir, v, err)
			if v.Rule != "built-in nvidia" || !strings.Contains(v.Signer, mainIdentityRule) || v.SignerIdentity != nvidiaMainSigned {
				t.Errorf("record = %+v, want the overridden built-in rule", v)
			}
		})
	}
}

func TestVerifyArtifactBeforeMaterialize(t *testing.T) {
	s := newSigners(t)
	hookErr := errors.New(errors.ErrCodeInvalidRequest, "catalog supports AICR >=1.7.0, not v1.6.2")
	tests := []struct {
		name      string
		bundle    func(*testing.T, []byte) []byte
		enforce   bool
		hookErr   error
		wantCalls int
	}{
		{name: "runs after admission", bundle: s.nvidia, enforce: true, wantCalls: 1},
		{name: "runs after an unenforced check", bundle: s.partner, wantCalls: 1},
		{name: "skipped when refused", bundle: s.partner, enforce: true},
		{name: "an error stops extraction", bundle: s.nvidia, enforce: true, hookErr: hookErr, wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			staged := newStaged(t, "nvidia", tt.bundle(t, catalogStatement(t)))
			opts := options(s, "ghcr.io/nvidia/aicr/catalog")
			opts.Enforce = tt.enforce
			calls := 0
			opts.BeforeMaterialize = func(context.Context) error {
				calls++
				if staged.materialized != 0 {
					t.Error("BeforeMaterialize ran after Materialize")
				}
				return tt.hookErr
			}

			_, _, err := verify(t, staged, opts)
			if calls != tt.wantCalls {
				t.Errorf("BeforeMaterialize calls = %d, want %d", calls, tt.wantCalls)
			}
			switch {
			case tt.hookErr != nil:
				if err != tt.hookErr { //nolint:errorlint // the hook's error is returned as-is
					t.Errorf("error = %v, want the hook's error itself", err)
				}
				wantRefused(t, staged, err, errors.ErrCodeInvalidRequest)
			case tt.enforce && tt.wantCalls == 0:
				wantRefused(t, staged, err, errors.ErrCodeUnauthorized)
			case err != nil || staged.materialized != 1:
				t.Errorf("VerifyArtifact error = %v, Materialize calls = %d; want extracted once", err, staged.materialized)
			}
		})
	}
}

func TestVerifyArtifactRequiresInputs(t *testing.T) {
	s := newSigners(t)
	tests := []struct {
		name     string
		edit     func(*fakeStaged, *catalog.ArtifactOptions)
		ctx      func(context.Context) context.Context
		nilStage bool
		wantCode errors.ErrorCode
	}{
		{name: "no artifact", nilStage: true, wantCode: errors.ErrCodeInvalidRequest},
		{name: "no reference", wantCode: errors.ErrCodeInvalidRequest,
			edit: func(_ *fakeStaged, o *catalog.ArtifactOptions) { o.Reference = "" }},
		{name: "tag selector", wantCode: errors.ErrCodeInvalidRequest,
			edit: func(f *fakeStaged, _ *catalog.ArtifactOptions) {
				f.authorizeErr = errors.New(errors.ErrCodeInvalidRequest, "requires an immutable sha256 manifest selector")
			}},
		{name: "canceled", wantCode: errors.ErrCodeCanceled, ctx: func(ctx context.Context) context.Context {
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			return canceled
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			staged := newStaged(t, "nvidia", s.nvidia(t, catalogStatement(t)))
			opts := options(s, "ghcr.io/nvidia/aicr/catalog")
			if tt.edit != nil {
				tt.edit(staged, &opts)
			}
			ctx := t.Context()
			if tt.ctx != nil {
				ctx = tt.ctx(ctx)
			}
			var stagedArg catalog.StagedArtifact = staged
			if tt.nilStage {
				stagedArg = nil
			}
			_, _, err := catalog.VerifyArtifact(ctx, stagedArg, opts)
			wantRefused(t, staged, err, tt.wantCode)
		})
	}
}

// TestVerifyArtifactCaseInsensitiveCapture keeps a catalog admitted when its
// content digest cannot be captured on a case-insensitive filesystem, which
// the signature over the manifest digest does not depend on.
func TestVerifyArtifactCaseInsensitiveCapture(t *testing.T) {
	s := newSigners(t)
	staged := newStaged(t, "nvidia", s.nvidia(t, catalogStatement(t)))
	t.Cleanup(recipe.SetCaseInsensitiveDirectoryForTesting(func(string) bool { return true }))
	opts := options(s, "ghcr.io/nvidia/aicr/catalog")
	opts.Enforce = true

	dir, v, err := verify(t, staged, opts)
	wantAdmitted(t, staged, dir, v, err)
	if v.ContentDigest != "" || len(v.Warnings) != 1 || !strings.Contains(v.Warnings[0], "content digest") {
		t.Errorf("ContentDigest = %q, warnings = %q; want no digest and one warning saying why", v.ContentDigest, v.Warnings)
	}
}

func TestArtifactVerificationJSON(t *testing.T) {
	got, err := json.Marshal(catalog.ArtifactVerification{})
	if err != nil || string(got) != `{"admitted":false}` {
		t.Errorf("zero record = %s, %v; want only admitted", got, err)
	}
	idx := int64(7)
	got, err = json.Marshal(catalog.ArtifactVerification{
		Reference: "r", ManifestDigest: "m", ContentDigest: "c", CatalogName: "n", Admitted: true, Rule: "ru",
		Signer: "s", SignerIdentity: "si", SignerIssuer: "is", Class: "cl", RekorLogIndex: &idx, Warnings: []string{"w"},
	})
	want := `{"reference":"r","manifestDigest":"m","contentDigest":"c","catalogName":"n","admitted":true,"rule":"ru",` +
		`"signer":"s","signerIdentity":"si","signerIssuer":"is","class":"cl","rekorLogIndex":7,"warnings":["w"]}`
	if err != nil || string(got) != want {
		t.Errorf("record = %s, %v; want %s", got, err, want)
	}
}
