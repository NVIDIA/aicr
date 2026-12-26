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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	recipecat "aicr.run/pkg/recipe/catalog"
	"aicr.run/pkg/recipe/ocisource"
	"aicr.run/pkg/recipe/providertest"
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
