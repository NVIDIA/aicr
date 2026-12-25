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

package attestation

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

// emitBundleWithEditedPredicate emits an unsigned bundle and applies edit to
// the predicate in its statement, as a hand edit would.
func emitBundleWithEditedPredicate(t *testing.T, edit func(pred map[string]any)) string {
	t.Helper()
	dir := emitUnsignedBundle(t)
	path := filepath.Join(dir, SummaryBundleDirName, StatementFilename)
	var stmt map[string]any
	if err := json.Unmarshal(mustReadFile(t, path), &stmt); err != nil {
		t.Fatalf("decode statement: %v", err)
	}
	pred, ok := stmt["predicate"].(map[string]any)
	if !ok {
		t.Fatal("statement has no predicate")
	}
	edit(pred)
	out, err := json.Marshal(stmt)
	if err != nil {
		t.Fatalf("encode statement: %v", err)
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatalf("write statement: %v", err)
	}
	return dir
}

// countingRegistry serves an in-process registry and counts the requests it
// receives.
func countingRegistry(t *testing.T) (repo string, requests *atomic.Int64) {
	t.Helper()
	requests = &atomic.Int64{}
	reg := registry.New(registry.WithReferrersSupport(true), registry.Logger(log.New(io.Discard, "", 0)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "http://") + "/aicr-evidence", requests
}

func TestPredicateKeysDifferingOnlyInCaseAreRejected(t *testing.T) {
	tests := []struct {
		name string
		edit func(map[string]any)
		want string
	}{
		{
			name: "top level",
			edit: func(p map[string]any) { p["Recipe"] = p["recipe"] },
			want: `predicate: keys "Recipe" and "recipe"`,
		},
		{
			name: "nested object",
			edit: func(p map[string]any) {
				p["phases"] = map[string]any{"deployment": map[string]any{"passed": 1, "Passed": 2}}
			},
			want: `predicate.phases.deployment: keys "Passed" and "passed"`,
		},
		{
			name: "object inside a list",
			edit: func(p map[string]any) {
				p["validatorImages"] = []any{map[string]any{"image": "a"}, map[string]any{"image": "b", "IMAGE": "c"}}
			},
			want: `predicate.validatorImages[1]: keys "IMAGE" and "image"`,
		},
		{
			name: "non-ASCII fold",
			edit: func(p map[string]any) { p["extra"] = map[string]any{"s": 1, "\u017f": 2} },
			want: "predicate.extra: keys",
		},
	}
	signing := fakeVaultKMS(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := emitBundleWithEditedPredicate(t, tt.edit)

			_, _, err := loadOnDiskBundle(context.Background(), dir)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)

			repo, requests := countingRegistry(t)
			for _, noSign := range []bool{false, true} {
				err = Publish(context.Background(), PublishOptions{
					BundleDir: dir, Push: repo + ":tag", PlainHTTP: true, NoSign: noSign, OIDCResolve: signing,
				})
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
			}

			err = SignExisting(context.Background(), SignExistingOptions{
				Pointer: signableSignPointer(), PointerPath: filepath.Join(dir, "pointer.yaml"), BundleDir: dir,
				Artifact:    MainArtifactDescriptor{Digest: "sha256:abc", MediaType: "application/json", Size: 1},
				OIDCResolve: signing,
			})
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)

			if n := requests.Load(); n != 0 {
				t.Errorf("registry received %d requests, want none", n)
			}
			if _, statErr := os.Stat(filepath.Join(dir, SummaryBundleDirName, AttestationFilename)); !os.IsNotExist(statErr) {
				t.Errorf("signed attestation exists or stat failed: %v", statErr)
			}
		})
	}
}

// encoding/json reads "Predicate" as "predicate" and takes the last one, while
// the signer takes only "predicate", so an envelope collision would check one
// predicate and sign another.
func TestStatementEnvelopeKeysDifferingOnlyInCaseAreRejected(t *testing.T) {
	tests := []struct {
		name  string
		extra string
		want  string
	}{
		{"second predicate", "Predicate", `statement: keys "Predicate" and "predicate"`},
		{"second predicate type", "PredicateType", `statement: keys "PredicateType" and "predicateType"`},
		{"subject list entry", "", `statement.subject[0]: keys "NAME" and "name"`},
	}
	signing := fakeVaultKMS(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := emitUnsignedBundle(t)
			path := filepath.Join(dir, SummaryBundleDirName, StatementFilename)
			body := mustReadFile(t, path)
			var stmt map[string]json.RawMessage
			if err := json.Unmarshal(body, &stmt); err != nil {
				t.Fatalf("decode statement: %v", err)
			}
			var out string
			if tt.extra == "" {
				out = strings.Replace(string(body), `"name":`, `"NAME":"x","name":`, 1)
			} else {
				// The signed key keeps an altered value; the added key, last so
				// that encoding/json takes it, keeps the original.
				original := string(stmt[strings.ToLower(tt.extra[:1])+tt.extra[1:]])
				altered := strings.Replace(original, "v0.0.0-test", "v9-never-checked", 1)
				trimmed := strings.TrimSuffix(strings.TrimSpace(string(body)), "}")
				out = strings.Replace(trimmed, original, altered, 1) + `,"` + tt.extra + `":` + original + "}"
			}
			if out == string(body) {
				t.Fatal("statement was not edited")
			}
			if err := os.WriteFile(path, []byte(out), 0o600); err != nil {
				t.Fatalf("write statement: %v", err)
			}

			_, _, err := loadOnDiskBundle(context.Background(), dir)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)

			repo, requests := countingRegistry(t)
			for _, noSign := range []bool{false, true} {
				err = Publish(context.Background(), PublishOptions{
					BundleDir: dir, Push: repo + ":tag", PlainHTTP: true, NoSign: noSign, OIDCResolve: signing,
				})
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
			}
			err = SignExisting(context.Background(), SignExistingOptions{
				Pointer: signableSignPointer(), PointerPath: filepath.Join(dir, "pointer.yaml"), BundleDir: dir,
				Artifact:    MainArtifactDescriptor{Digest: "sha256:abc", MediaType: "application/json", Size: 1},
				OIDCResolve: signing,
			})
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)

			if n := requests.Load(); n != 0 {
				t.Errorf("registry received %d requests, want none", n)
			}
			if _, statErr := os.Stat(filepath.Join(dir, SummaryBundleDirName, AttestationFilename)); !os.IsNotExist(statErr) {
				t.Errorf("signed attestation exists or stat failed: %v", statErr)
			}
		})
	}
}

func TestMisshapenPredicateFailsBeforeAnyRegistryWrite(t *testing.T) {
	const statement = `{"predicate":{"recipe":"not-an-object"}}`
	signing := fakeVaultKMS(t)

	t.Run("statement builder", func(t *testing.T) {
		pred, err := bundlePredicateStruct(&Bundle{StatementJSON: []byte(statement)})
		if err != nil {
			t.Fatalf("bundlePredicateStruct: %v", err)
		}
		_, err = BuildArtifactStatementFromStruct("ghcr.io/example/aicr-evidence",
			strings.Repeat("a", 64), PredicateTypeV4, pred)
		errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "recipe-evidence shape")
	})

	t.Run("publish", func(t *testing.T) {
		dir := emitBundleWithEditedPredicate(t, func(p map[string]any) { p["recipe"] = "not-an-object" })
		repo, requests := countingRegistry(t)
		err := Publish(context.Background(), PublishOptions{
			BundleDir: dir, Push: repo + ":tag", PlainHTTP: true, OIDCResolve: signing,
		})
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		if n := requests.Load(); n != 0 {
			t.Errorf("registry received %d requests, want none", n)
		}
	})

	t.Run("sign and push", func(t *testing.T) {
		tests := []struct {
			name      string
			statement string
			want      string
		}{
			{"shape", statement, "recipe-evidence shape"},
			{"no recipe identity", `{"predicate":{"schemaVersion":"1.2.0"}}`, "predicate.recipe.{name,digest}"},
			{"predicate type", `{"predicate":{"recipe":{"name":"r","digest":"d"},"profile":{}}}`, "profile block"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				dir := emitUnsignedBundle(t)
				repo, requests := countingRegistry(t)
				_, err := signAndPush(context.Background(), &Bundle{
					SummaryDir:    filepath.Join(dir, SummaryBundleDirName),
					RecipeName:    "r",
					PredicateType: PredicateTypeV4,
					StatementJSON: []byte(tt.statement),
				}, signPushOptions{Push: repo + ":tag", PlainHTTP: true, OIDCResolve: signing})
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
				if n := requests.Load(); n != 0 {
					t.Errorf("registry received %d requests, want none", n)
				}
			})
		}
	})
}

// The diagnostic path is built only for a collision, so a deeply nested
// statement costs memory in proportion to its size, not to depth times size.
func TestCheckStatementKeysDeepNesting(t *testing.T) {
	const depth = 2000
	key := strings.Repeat("k", 100)
	nested := func(leaf string) []byte {
		return []byte(strings.Repeat(`{"`+key+`":[`, depth) + leaf + strings.Repeat(`]}`, depth))
	}

	var before, after runtime.MemStats
	statement := nested(`{"a":1}`)
	runtime.ReadMemStats(&before)
	if err := checkStatementKeys(statement); err != nil {
		t.Fatalf("checkStatementKeys: %v", err)
	}
	runtime.ReadMemStats(&after)
	// Joining the path at every level would take over 400 MB here.
	if used := after.TotalAlloc - before.TotalAlloc; used > 100<<20 {
		t.Errorf("checking %d bytes allocated %d bytes", len(statement), used)
	}

	err := checkStatementKeys(nested(`{"a":1,"A":2}`))
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest,
		"statement"+strings.Repeat("."+key+"[0]", depth)+`: keys "A" and "a"`)
}
