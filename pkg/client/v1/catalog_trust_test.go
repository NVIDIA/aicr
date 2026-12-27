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
	"context"
	stderrors "errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"

	bundleattest "aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/oci"
	"aicr.run/pkg/recipe"
	recipecat "aicr.run/pkg/recipe/catalog"
	"aicr.run/pkg/recipe/ocisource"
	"aicr.run/pkg/recipe/providertest"
	"aicr.run/pkg/trustpolicy/sigverify/sigverifytest"
)

const catalogTrustPolicy = `kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata: {name: catalog-trust-test}
spec:
  catalogs:
    - match: {name: partner-x, source: oci, repository: ghcr.io/partner/catalogs/}
      catalog:
        signers:
          - class: partner
            keyless:
              issuer: https://token.actions.githubusercontent.com
              identity: ^https://github\.com/partner/catalog/\.github/workflows/release\.yaml@refs/tags/v.+$
`

func writeCatalogTrustPolicy(t *testing.T, doc string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "policy.yaml")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatalf("write policy: %v", err)
	}
	return path
}

// recordingOCIProvider stands in for the OCI source's provider, which keeps
// the record of the catalog check it ran.
type recordingOCIProvider struct {
	*providertest.Provider
	record *recipecat.ArtifactVerification
}

func (p *recordingOCIProvider) ArtifactVerification() *recipecat.ArtifactVerification {
	return p.record
}

func TestWithTrustPolicy(t *testing.T) {
	valid := writeCatalogTrustPolicy(t, catalogTrustPolicy)
	invalid := writeCatalogTrustPolicy(t, strings.Replace(catalogTrustPolicy, "source: oci", "source: git", 1))
	ociSource := OCISource("ghcr.io/partner/catalogs/x", "sha256:"+strings.Repeat("a", 64))

	tests := []struct {
		name     string
		path     string
		source   RecipeSourceOption
		wantCode errors.ErrorCode
	}{
		{name: "a missing file", path: filepath.Join(t.TempDir(), "absent.yaml"),
			source: EmbeddedSource(), wantCode: errors.ErrCodeInvalidRequest},
		{name: "an empty path", source: EmbeddedSource(), wantCode: errors.ErrCodeInvalidRequest},
		{name: "a policy that does not validate, with the embedded source", path: invalid,
			source: EmbeddedSource(), wantCode: errors.ErrCodeInvalidRequest},
		{name: "a policy that does not validate, with an OCI source", path: invalid,
			source: ociSource, wantCode: errors.ErrCodeInvalidRequest},
		{name: "a valid policy with the embedded source", path: valid, source: EmbeddedSource()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps := defaultClientDependencies()
			deps.newOCIProvider = func(context.Context, *recipe.EmbeddedDataProvider, ocisource.Config) (recipe.DataProvider, error) {
				t.Error("the OCI source was built")
				return providertest.NewMap(nil), nil
			}
			client, err := newClientWithContextAndDependencies(t.Context(), deps,
				WithRecipeSource(tt.source), WithTrustPolicy(tt.path))
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				if client != nil {
					t.Error("client returned for a policy that cannot be loaded")
				}
				return
			}
			if err != nil {
				t.Fatalf("newClientWithContextAndDependencies() error = %v", err)
			}
			t.Cleanup(func() { _ = client.Close() })
			if got := client.CatalogArtifactVerification(); got != nil {
				t.Errorf("CatalogArtifactVerification() = %+v, want nil for a non-OCI source", got)
			}
		})
	}

	var nilClient *Client
	if got := nilClient.CatalogArtifactVerification(); got != nil {
		t.Errorf("nil Client CatalogArtifactVerification() = %+v, want nil", got)
	}
}

// The loaded policy reaches the OCI source, which names the artifact as the
// caller did, and the Client returns the record the source kept.
func TestCatalogTrustReachesOCISource(t *testing.T) {
	const repository = "oci://ghcr.io/partner/catalogs/x"
	selector := "sha256:" + strings.Repeat("b", 64)
	valid := writeCatalogTrustPolicy(t, catalogTrustPolicy)

	for _, withPolicy := range []bool{false, true} {
		t.Run(map[bool]string{false: "without a policy", true: "with a policy"}[withPolicy], func(t *testing.T) {
			record := &recipecat.ArtifactVerification{Reference: repository + "@" + selector, Admitted: withPolicy}
			var got ocisource.Config
			built := 0
			deps := defaultClientDependencies()
			deps.newOCIProvider = func(_ context.Context, _ *recipe.EmbeddedDataProvider, config ocisource.Config) (recipe.DataProvider, error) {
				built++
				got = config
				return &recordingOCIProvider{Provider: providertest.NewMap(nil), record: record}, nil
			}
			opts := []Option{WithRecipeSource(OCISource(repository, selector))}
			if withPolicy {
				opts = append(opts, WithTrustPolicy(valid))
			}

			client, err := newClientWithContextAndDependencies(t.Context(), deps, opts...)
			if err != nil {
				t.Fatalf("newClientWithContextAndDependencies() error = %v", err)
			}
			t.Cleanup(func() { _ = client.Close() })
			if built != 1 {
				t.Fatalf("OCI source built %d times, want once", built)
			}
			switch {
			case withPolicy && (got.Policy == nil || got.Policy.Metadata.Name != "catalog-trust-test"):
				t.Errorf("Config.Policy = %+v, want the loaded policy", got.Policy)
			case !withPolicy && got.Policy != nil:
				t.Errorf("Config.Policy = %+v, want nil without WithTrustPolicy", got.Policy)
			}
			if got.Reference != repository+"@"+selector || got.PullOptions.Repository != repository ||
				got.PullOptions.Selector != selector {

				t.Errorf("Config = %+v, want the artifact named %s@%s", got, repository, selector)
			}
			if v := client.CatalogArtifactVerification(); v != record {
				t.Errorf("CatalogArtifactVerification() = %+v, want the source's record %+v", v, record)
			}
		})
	}
}

const (
	catalogGitHubIssuer    = "https://token.actions.githubusercontent.com"
	nvidiaCatalogIdentity  = "https://github.com/NVIDIA/aicr/.github/workflows/catalog-release.yaml@refs/tags/v1.6.0"
	nvidiaCatalogSource    = "https://github.com/NVIDIA/aicr"
	partnerCatalogIdentity = "https://github.com/partner/catalog/.github/workflows/release.yaml@refs/tags/v1.0.0"
	partnerCatalogSource   = "https://github.com/partner/catalog"
	partnerCatalogRepo     = "ghcr.io/partner/catalogs/x"
)

var testCatalogManifest = digest.FromString("catalog manifest")

// catalogRegistryYAML is a registry.yaml declaring name, or no name when
// name is empty.
func catalogRegistryYAML(name string) []byte {
	doc := "apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\n"
	if name != "" {
		doc += "metadata:\n  name: " + name + "\n"
	}
	return []byte(doc + "components: []\n")
}

// caseSensitiveCapture makes catalog capture behave as on a case-sensitive
// filesystem on every host. Tests that call it must not run in parallel.
func caseSensitiveCapture(t *testing.T) {
	t.Helper()
	t.Cleanup(recipe.SetCaseInsensitiveDirectoryForTesting(func(string) bool { return false }))
}

// embeddedCatalogClient returns an open embedded-source Client built on deps.
func embeddedCatalogClient(t *testing.T, deps clientDependencies) *Client {
	t.Helper()
	client, err := newClientWithContextAndDependencies(t.Context(), deps, WithRecipeSource(EmbeddedSource()))
	if err != nil {
		t.Fatalf("newClientWithContextAndDependencies() error = %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// stagedCatalogFake stands in for *oci.StagedRecipeArtifact. Materialize
// writes tree beneath root, and Close removes root as the real artifact
// removes its private child.
type stagedCatalogFake struct {
	root         string
	bundles      [][]byte
	tree         map[string][]byte
	materialized string
	closed       int
	closeErr     error
}

func newStagedCatalogFake(t *testing.T, name string, bundles ...[]byte) *stagedCatalogFake {
	t.Helper()
	root := filepath.Join(t.TempDir(), "staged")
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatalf("create the staging root: %v", err)
	}
	return &stagedCatalogFake{root: root, bundles: bundles,
		tree: map[string][]byte{recipe.RegistryFileName: catalogRegistryYAML(name)}}
}

func (f *stagedCatalogFake) Descriptor() ociv1.Descriptor {
	return ociv1.Descriptor{MediaType: ociv1.MediaTypeImageManifest, Digest: testCatalogManifest, Size: 512}
}

func (f *stagedCatalogFake) ReferrerLayers(context.Context, string, int64) ([][]byte, error) {
	return f.bundles, nil
}

func (f *stagedCatalogFake) AuthorizeDigestMaterialization(context.Context) error { return nil }

func (f *stagedCatalogFake) Materialize(context.Context) (string, error) {
	dir := filepath.Join(f.root, "extracted")
	for name, data := range f.tree {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return "", errors.Wrap(errors.ErrCodeInternal, "create "+path, err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return "", errors.Wrap(errors.ErrCodeInternal, "write "+path, err)
		}
	}
	f.materialized = dir
	return dir, nil
}

func (f *stagedCatalogFake) Close() error {
	f.closed++
	if err := os.RemoveAll(f.root); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "remove "+f.root, err)
	}
	return f.closeErr
}

// catalogStatementFor returns the catalog statement tools/catalog-release
// publish signs for the fake's manifest.
func catalogStatementFor(t *testing.T) []byte {
	t.Helper()
	data, err := bundleattest.BuildStatement(bundleattest.AttestSubject{
		Name:   partnerCatalogRepo,
		Digest: map[string]string{"sha256": testCatalogManifest.Encoded()},
	}, bundleattest.StatementMetadata{
		Recipe:        "recipe-catalog",
		RecipeSource:  partnerCatalogRepo + "@" + testCatalogManifest.String(),
		BuildType:     bundleattest.CatalogBuildType,
		BuilderID:     partnerCatalogSource,
		ToolVersion:   "v1.0.0",
		Deterministic: true,
	})
	if err != nil {
		t.Fatalf("BuildStatement: %v", err)
	}
	return data
}

// teamOverlayPolicy writes a policy whose one dir rule admits team-overlay at
// digest.
func teamOverlayPolicy(t *testing.T, digest string) string {
	t.Helper()
	return writeCatalogTrustPolicy(t, `kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata: {name: dir-trust-test}
spec:
  catalogs:
    - match: {name: team-overlay, source: dir, digest: "`+digest+`"}
`)
}

func TestVerifyCatalogArtifactOptions(t *testing.T) {
	pin := "@" + testCatalogManifest.String()
	policy := writeCatalogTrustPolicy(t, catalogTrustPolicy)
	dir := t.TempDir()

	tests := []struct {
		name           string
		opts           CatalogArtifactVerifyOptions
		wantMsg        string
		wantRepository string
	}{
		{name: "neither Ref nor Dir", opts: CatalogArtifactVerifyOptions{Policy: policy}, wantMsg: "exactly one of Ref and Dir"},
		{name: "both Ref and Dir", opts: CatalogArtifactVerifyOptions{Ref: partnerCatalogRepo + pin, Dir: dir, Policy: policy},
			wantMsg: "exactly one of Ref and Dir"},
		{name: "Dir without Policy", opts: CatalogArtifactVerifyOptions{Dir: dir}, wantMsg: "Dir requires Policy"},
		{name: "tag-only Ref", opts: CatalogArtifactVerifyOptions{Ref: partnerCatalogRepo + ":v1.0.0"}, wantMsg: "must pin a digest"},
		{name: "Ref pinned to another algorithm", opts: CatalogArtifactVerifyOptions{Ref: partnerCatalogRepo + "@sha512:" +
			strings.Repeat("ab", 64)}, wantMsg: "sha256"},
		{name: "whitespace-only Policy", opts: CatalogArtifactVerifyOptions{Ref: partnerCatalogRepo + pin, Policy: " \t"},
			wantMsg: "Policy"},
		{name: "whitespace-only Dir", opts: CatalogArtifactVerifyOptions{Dir: "  ", Policy: policy}, wantMsg: "Dir"},
		{name: "oci:// Ref", opts: CatalogArtifactVerifyOptions{Ref: "oci://" + partnerCatalogRepo + pin},
			wantRepository: partnerCatalogRepo},
		{name: "short-form Ref", opts: CatalogArtifactVerifyOptions{Ref: "partner/catalogs/x" + pin},
			wantRepository: "docker.io/partner/catalogs/x"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var pulled *oci.RecipePullOptions
			unavailable := errors.New(errors.ErrCodeUnavailable, "registry unavailable")
			deps := defaultClientDependencies()
			deps.stageCatalog = func(_ context.Context, opts oci.RecipePullOptions) (stagedCatalogArtifact, error) {
				pulled = &opts
				return nil, unavailable
			}
			client := embeddedCatalogClient(t, deps)

			got, err := client.VerifyCatalogArtifact(t.Context(), tt.opts)
			if got != nil {
				t.Errorf("record = %+v alongside an error", got)
			}
			if tt.wantRepository == "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
				if pulled != nil {
					t.Errorf("staged %+v for options that do not validate", *pulled)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeUnavailable, "registry unavailable")
			if pulled == nil || pulled.Repository != tt.wantRepository || pulled.Selector != testCatalogManifest.String() {
				t.Errorf("staged %+v, want %s@%s", pulled, tt.wantRepository, testCatalogManifest)
			}
		})
	}

	t.Run("nil client", func(t *testing.T) {
		var nilClient *Client
		_, err := nilClient.VerifyCatalogArtifact(t.Context(), CatalogArtifactVerifyOptions{Dir: dir, Policy: policy})
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	})
	t.Run("nil context", func(t *testing.T) {
		client := embeddedCatalogClient(t, defaultClientDependencies())
		//nolint:staticcheck // SA1012: a nil context is the input under test.
		_, err := client.VerifyCatalogArtifact(nil, CatalogArtifactVerifyOptions{Dir: dir, Policy: policy})
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	})
	t.Run("closed client", func(t *testing.T) {
		client := embeddedCatalogClient(t, defaultClientDependencies())
		if err := client.Close(); err != nil {
			t.Fatalf("Close() error = %v", err)
		}
		_, err := client.VerifyCatalogArtifact(t.Context(), CatalogArtifactVerifyOptions{Dir: dir, Policy: policy})
		errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "closed")
	})
	t.Run("policy that does not load", func(t *testing.T) {
		client := embeddedCatalogClient(t, defaultClientDependencies())
		_, err := client.VerifyCatalogArtifact(t.Context(), CatalogArtifactVerifyOptions{Dir: dir,
			Policy: filepath.Join(t.TempDir(), "absent.yaml")})
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	})
}

func TestVerifyCatalogArtifactDir(t *testing.T) {
	caseSensitiveCapture(t)
	tree := map[string][]byte{
		recipe.RegistryFileName:           catalogRegistryYAML("team-overlay"),
		"overlays/team-overlay-base.yaml": []byte("kind: RecipeMetadata\n"),
	}
	dir := providertest.WriteDir(t, tree)
	pinned, err := recipecat.ContentDigest(t.Context(), dir)
	if err != nil {
		t.Fatalf("ContentDigest() error = %v", err)
	}
	tree["overlays/team-overlay-base.yaml"] = []byte("kind: RecipeMetadata\n# changed\n")
	changed := providertest.WriteDir(t, tree)

	otherName := providertest.WriteDir(t, map[string][]byte{recipe.RegistryFileName: catalogRegistryYAML("other-team")})
	otherDigest, err := recipecat.ContentDigest(t.Context(), otherName)
	if err != nil {
		t.Fatalf("ContentDigest() error = %v", err)
	}
	withInventory := providertest.WriteDir(t, map[string][]byte{
		recipe.RegistryFileName:    catalogRegistryYAML("team-overlay"),
		"artifacts/inventory.yaml": []byte("must not be interpreted\n"),
	})
	unnamed := providertest.WriteDir(t, map[string][]byte{recipe.RegistryFileName: catalogRegistryYAML("")})
	unnamedDigest, err := recipecat.ContentDigest(t.Context(), unnamed)
	if err != nil {
		t.Fatalf("ContentDigest() error = %v", err)
	}

	tests := []struct {
		name     string
		dir      string
		policy   string
		wantCode errors.ErrorCode
		wantMsg  []string
	}{
		{name: "pinned", dir: dir, policy: teamOverlayPolicy(t, pinned)},
		{name: "one changed file", dir: changed, policy: teamOverlayPolicy(t, pinned),
			wantCode: errors.ErrCodeUnauthorized, wantMsg: []string{"match.digest", changed}},
		{name: "a policy with no dir rule", dir: dir, policy: writeCatalogTrustPolicy(t, catalogTrustPolicy),
			wantCode: errors.ErrCodeUnauthorized, wantMsg: []string{"match.digest", pinned}},
		{name: "a mismatched name", dir: otherName, policy: teamOverlayPolicy(t, otherDigest),
			wantCode: errors.ErrCodeUnauthorized, wantMsg: []string{`metadata.name "other-team"`, `admits only "team-overlay"`}},
		{name: "no name", dir: unnamed, policy: teamOverlayPolicy(t, unnamedDigest),
			wantCode: errors.ErrCodeUnauthorized, wantMsg: []string{"no metadata.name", `admits only "team-overlay"`}},
		{name: "a missing directory", dir: filepath.Join(t.TempDir(), "absent"),
			policy: teamOverlayPolicy(t, pinned), wantCode: errors.ErrCodeNotFound},
		{name: "an artifact inventory", dir: withInventory, policy: teamOverlayPolicy(t, pinned),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: []string{"catalog directory " + withInventory +
				" holds artifacts/inventory.yaml; a content digest is computed only for a catalog without an artifact inventory"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps := defaultClientDependencies()
			deps.stageCatalog = func(context.Context, oci.RecipePullOptions) (stagedCatalogArtifact, error) {
				t.Error("a directory was staged from a registry")
				return nil, errors.New(errors.ErrCodeInternal, "unexpected stage")
			}
			client := embeddedCatalogClient(t, deps)

			got, err := client.VerifyCatalogArtifact(t.Context(), CatalogArtifactVerifyOptions{Dir: tt.dir, Policy: tt.policy})
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				for _, msg := range tt.wantMsg {
					if err != nil && !strings.Contains(err.Error(), msg) {
						t.Errorf("error %q does not contain %q", err, msg)
					}
				}
				if got != nil {
					t.Errorf("record = %+v alongside an error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("VerifyCatalogArtifact() error = %v", err)
			}
			want := CatalogArtifactVerification{
				Reference:     tt.dir,
				ContentDigest: pinned,
				CatalogName:   "team-overlay",
				Admitted:      true,
				Rule:          "team-overlay (dir " + pinned + ")",
			}
			if !reflect.DeepEqual(*got, want) {
				t.Errorf("record = %+v, want %+v", *got, want)
			}
		})
	}
}

// A directory is refused, not admitted without its digest, where the capture
// cannot reproduce the tree.
func TestVerifyCatalogArtifactDirCaseInsensitive(t *testing.T) {
	t.Cleanup(recipe.SetCaseInsensitiveDirectoryForTesting(func(string) bool { return true }))
	dir := providertest.WriteDir(t, map[string][]byte{recipe.RegistryFileName: catalogRegistryYAML("team-overlay")})
	client := embeddedCatalogClient(t, defaultClientDependencies())

	got, err := client.VerifyCatalogArtifact(t.Context(), CatalogArtifactVerifyOptions{Dir: dir,
		Policy: teamOverlayPolicy(t, "sha256:"+strings.Repeat("a", 64))})
	if err == nil || got != nil {
		t.Fatalf("VerifyCatalogArtifact() = %+v, %v; want a refusal", got, err)
	}
	if !recipe.IsCatalogCaseInsensitive(err) {
		t.Errorf("error = %v, want the case-insensitive capture refusal", err)
	}
}

// Ref mode is exercised end to end except for the registry: staging is
// stubbed through the client's stageCatalog seam, and the signatures are real
// Sigstore bundles checked against a test trust root.
func TestVerifyCatalogArtifactRef(t *testing.T) {
	caseSensitiveCapture(t)
	keyless := sigverifytest.NewKeyless(t)
	statement := catalogStatementFor(t)
	nvidiaSigned := keyless.Sign(t, statement, nvidiaCatalogIdentity, catalogGitHubIssuer, nvidiaCatalogSource)
	partnerSigned := keyless.Sign(t, statement, partnerCatalogIdentity, catalogGitHubIssuer, partnerCatalogSource)
	pin := "@" + testCatalogManifest.String()
	policy := writeCatalogTrustPolicy(t, catalogTrustPolicy)

	tests := []struct {
		name        string
		ref         string
		policy      string
		catalogName string
		bundles     [][]byte
		stageErr    error
		closeErr    error
		wantCode    errors.ErrorCode
		wantRule    string
		wantSigner  string
	}{
		{name: "the nvidia catalog without a policy", ref: "ghcr.io/nvidia/aicr/catalog" + pin, catalogName: "nvidia",
			bundles: [][]byte{nvidiaSigned}, wantRule: "built-in nvidia", wantSigner: nvidiaCatalogIdentity},
		{name: "a partner catalog under its oci rule", ref: "oci://" + partnerCatalogRepo + pin, policy: policy,
			catalogName: "partner-x", bundles: [][]byte{partnerSigned},
			wantRule: "partner-x (oci ghcr.io/partner/catalogs/)", wantSigner: partnerCatalogIdentity},
		{name: "a partner catalog without a policy", ref: partnerCatalogRepo + pin, catalogName: "partner-x",
			bundles: [][]byte{partnerSigned}, wantCode: errors.ErrCodeUnauthorized},
		{name: "an unsigned catalog", ref: partnerCatalogRepo + pin, policy: policy, catalogName: "partner-x",
			wantCode: errors.ErrCodeUnauthorized},
		{name: "a partner catalog that declares the nvidia name", ref: partnerCatalogRepo + pin, policy: policy,
			catalogName: "nvidia", bundles: [][]byte{partnerSigned}, wantCode: errors.ErrCodeUnauthorized},
		{name: "a staged catalog that cannot be removed", ref: "ghcr.io/nvidia/aicr/catalog" + pin, catalogName: "nvidia",
			bundles: [][]byte{nvidiaSigned}, closeErr: stderrors.New("device busy"), wantCode: errors.ErrCodeInternal},
		{name: "a refused catalog that cannot be removed", ref: partnerCatalogRepo + pin, catalogName: "partner-x",
			bundles: [][]byte{partnerSigned}, closeErr: stderrors.New("device busy"), wantCode: errors.ErrCodeUnauthorized},
		{name: "a registry that cannot be reached", ref: partnerCatalogRepo + pin, policy: policy,
			stageErr: errors.New(errors.ErrCodeUnavailable, "registry unavailable"), wantCode: errors.ErrCodeUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			staged := newStagedCatalogFake(t, tt.catalogName, tt.bundles...)
			staged.closeErr = tt.closeErr
			var pulled oci.RecipePullOptions
			deps := defaultClientDependencies()
			deps.catalogTrustedRoot = keyless.TrustedRoot()
			deps.stageCatalog = func(_ context.Context, opts oci.RecipePullOptions) (stagedCatalogArtifact, error) {
				pulled = opts
				if tt.stageErr != nil {
					return nil, tt.stageErr
				}
				return staged, nil
			}
			client := embeddedCatalogClient(t, deps)

			got, err := client.VerifyCatalogArtifact(t.Context(), CatalogArtifactVerifyOptions{Ref: tt.ref, Policy: tt.policy})

			if pulled.Selector != testCatalogManifest.String() || pulled.TempDir != "" {
				t.Errorf("staged %+v, want the pinned digest under the system temporary directory", pulled)
			}
			if tt.stageErr == nil && staged.closed != 1 {
				t.Errorf("staged artifact closed %d times, want once", staged.closed)
			}
			if staged.materialized != "" {
				if _, statErr := os.Stat(staged.materialized); !os.IsNotExist(statErr) {
					t.Errorf("extracted catalog %s survived the check (stat error %v)", staged.materialized, statErr)
				}
			}
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				if got != nil {
					t.Errorf("record = %+v alongside an error", got)
				}
				if tt.closeErr != nil && !stderrors.Is(err, tt.closeErr) {
					t.Errorf("error = %v, want it to carry the cleanup failure", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("VerifyCatalogArtifact() error = %v", err)
			}
			if !got.Admitted || got.Reference != tt.ref || got.Rule != tt.wantRule || got.SignerIdentity != tt.wantSigner ||
				got.ManifestDigest != testCatalogManifest.String() || got.CatalogName != tt.catalogName ||
				!strings.HasPrefix(got.ContentDigest, "sha256:") {

				t.Errorf("record = %+v, want %s admitted under %s, signed by %s", got, tt.ref, tt.wantRule, tt.wantSigner)
			}
		})
	}
}

// Ref mode stages beneath the parent WithOCISourceTempDir gave an OCISource
// Client.
func TestVerifyCatalogArtifactRefTempDir(t *testing.T) {
	parent := t.TempDir()
	var pulled oci.RecipePullOptions
	deps := defaultClientDependencies()
	deps.newOCIProvider = func(context.Context, *recipe.EmbeddedDataProvider, ocisource.Config) (recipe.DataProvider, error) {
		return providertest.NewMap(map[string][]byte{recipe.RegistryFileName: []byte(providertest.EmptyRegistryYAML)}), nil
	}
	deps.stageCatalog = func(_ context.Context, opts oci.RecipePullOptions) (stagedCatalogArtifact, error) {
		pulled = opts
		return nil, errors.New(errors.ErrCodeUnavailable, "registry unavailable")
	}
	client, err := newClientWithContextAndDependencies(t.Context(), deps,
		WithRecipeSource(OCISource(partnerCatalogRepo, testCatalogManifest.String())), WithOCISourceTempDir(parent))
	if err != nil {
		t.Fatalf("newClientWithContextAndDependencies() error = %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	_, err = client.VerifyCatalogArtifact(t.Context(), CatalogArtifactVerifyOptions{Ref: partnerCatalogRepo + "@" + testCatalogManifest.String()})
	errorstest.WantReportedCode(t, err, errors.ErrCodeUnavailable)
	if pulled.TempDir != parent {
		t.Errorf("staged under %q, want %q", pulled.TempDir, parent)
	}
}

// A Ref gets the whole OCISource construction budget, so a pull that uses its
// own phase limit still leaves time for the check and extraction; a Dir keeps
// the verify cap.
func TestVerifyCatalogArtifactTimeout(t *testing.T) {
	tests := []struct {
		name string
		opts CatalogArtifactVerifyOptions
		want time.Duration
	}{
		{name: "ref", opts: CatalogArtifactVerifyOptions{Ref: partnerCatalogRepo + "@" + testCatalogManifest.String()},
			want: defaults.OCIRecipeConstructionTimeout},
		{name: "dir", opts: CatalogArtifactVerifyOptions{Dir: t.TempDir(), Policy: "policy.yaml"},
			want: defaults.VerifyOperationTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := catalogArtifactTimeout(tt.opts); got != tt.want {
				t.Errorf("catalogArtifactTimeout() = %v, want %v", got, tt.want)
			}
		})
	}
	t.Run("the staged pull runs under the Ref cap", func(t *testing.T) {
		var remaining time.Duration
		deps := defaultClientDependencies()
		deps.stageCatalog = func(ctx context.Context, _ oci.RecipePullOptions) (stagedCatalogArtifact, error) {
			if deadline, ok := ctx.Deadline(); ok {
				remaining = time.Until(deadline)
			}
			return nil, errors.New(errors.ErrCodeUnavailable, "registry unavailable")
		}
		client := embeddedCatalogClient(t, deps)

		_, err := client.VerifyCatalogArtifact(t.Context(), tests[0].opts)
		errorstest.WantReportedCode(t, err, errors.ErrCodeUnavailable)
		if want := defaults.OCIRecipeConstructionTimeout; remaining > want || remaining < want-time.Minute {
			t.Errorf("staging deadline in %v, want ~%v", remaining, want)
		}
	})
}
