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

package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestEvidenceIndexAdd(t *testing.T) {
	bundle := "ghcr.io/partner/evidence:run-1@sha256:" + strings.Repeat("1", 64)
	required := []string{"--index", "index.yaml", "--bundle", bundle, "--catalog", "team-overlay", "--policy", "policy.yaml"}
	base := aicr.CatalogEvidenceAddOptions{Index: "index.yaml", Bundle: bundle, Catalog: "team-overlay", Policy: "policy.yaml"}
	named := base
	named.Name, named.TrustRoot = "partner-evidence", "root.json"
	pinned := base
	pinned.CatalogDigest = "sha256:" + strings.Repeat("a", 64)
	without := func(flag string) []string {
		var out []string
		for i := 0; i < len(required); i += 2 {
			if required[i] != flag {
				out = append(out, required[i], required[i+1])
			}
		}
		return out
	}
	with := func(extra ...string) []string { return append(append([]string{}, required...), extra...) }

	tests := []struct {
		name     string
		args     []string
		sdkErr   error
		present  bool
		want     *aicr.CatalogEvidenceAddOptions
		wantCode errors.ErrorCode
		wantMsg  string
	}{
		{name: "required flags", args: required, want: &base},
		{name: "already present", args: required, want: &base, present: true},
		{name: "name and trust root", args: with("--name", "partner-evidence", "--trust-root", "root.json"), want: &named},
		{name: "catalog digest", args: with("--catalog-digest", pinned.CatalogDigest), want: &pinned},
		{name: "empty catalog digest", args: with("--catalog-digest", ""),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "--catalog-digest"},
		{name: "repeated catalog digest",
			args:     with("--catalog-digest", pinned.CatalogDigest, "--catalog-digest", pinned.CatalogDigest),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "once"},
		{name: "SDK refusal", args: required, want: &base,
			sdkErr: errors.New(errors.ErrCodeUnauthorized, "refused"), wantCode: errors.ErrCodeUnauthorized, wantMsg: "refused"},
		{name: "no index", args: without("--index"), wantCode: errors.ErrCodeInvalidRequest, wantMsg: "--index"},
		{name: "no bundle", args: without("--bundle"), wantCode: errors.ErrCodeInvalidRequest, wantMsg: "--bundle"},
		{name: "no catalog", args: without("--catalog"), wantCode: errors.ErrCodeInvalidRequest, wantMsg: "--catalog"},
		{name: "no policy", args: without("--policy"), wantCode: errors.ErrCodeInvalidRequest, wantMsg: "--policy"},
		{name: "empty name", args: with("--name", ""), wantCode: errors.ErrCodeInvalidRequest, wantMsg: "--name"},
		{name: "empty trust root", args: with("--trust-root", ""), wantCode: errors.ErrCodeInvalidRequest, wantMsg: "--trust-root"},
		{name: "repeated bundle", args: with("--bundle", bundle), wantCode: errors.ErrCodeInvalidRequest, wantMsg: "once"},
		{name: "positional argument", args: with("extra"), wantCode: errors.ErrCodeInvalidRequest, wantMsg: "extra"},
		{name: "positional argument with a credential", args: with("https://zuser:ZFAKESECRET@host.example/evidence"),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `unexpected argument "(not shown because it can carry a credential)"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls []aicr.CatalogEvidenceAddOptions
			prev := addCatalogEvidenceCall
			t.Cleanup(func() { addCatalogEvidenceCall = prev })
			addCatalogEvidenceCall = func(_ *aicr.Client, _ context.Context,
				opts aicr.CatalogEvidenceAddOptions) (*aicr.CatalogEvidenceEntry, bool, error) {

				calls = append(calls, opts)
				if tt.sdkErr != nil {
					return nil, false, tt.sdkErr
				}
				entry := &aicr.CatalogEvidenceEntry{RecipeDigest: "sha256:abc", Catalog: opts.Catalog}
				entry.Bundle.OCI, entry.Bundle.Digest = "ghcr.io/partner/evidence:run-1", "sha256:def"
				return entry, !tt.present, nil
			}
			cmd := evidenceCmd()
			var out bytes.Buffer
			cmd.Writer = &out
			err := cmd.Run(t.Context(), append([]string{"evidence", "index", "add"}, tt.args...))

			if tt.want == nil && len(calls) != 0 {
				t.Errorf("SDK called with %+v despite a bad command line", calls)
			}
			if tt.want != nil && (len(calls) != 1 || calls[0] != *tt.want) {
				t.Errorf("SDK calls = %+v, want one with %+v", calls, *tt.want)
			}
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("command error = %v", err)
			}
			verb := "added to "
			if tt.present {
				verb = "already listed in "
			}
			want := verb + filepath.Base(tt.want.Index) + ": recipe sha256:abc, catalog team-overlay, " +
				"bundle ghcr.io/partner/evidence:run-1@sha256:def\n"
			if out.String() != want {
				t.Errorf("output = %q, want %q", out.String(), want)
			}
		})
	}
}
