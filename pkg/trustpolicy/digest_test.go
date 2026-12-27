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

package trustpolicy

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// ContentDigest is the same for the same document and keys wherever the file
// is, and differs when the document or a key it names differs.
func TestContentDigest(t *testing.T) {
	doc := "kind: EvidenceTrustPolicy\napiVersion: aicr.run/v1beta1\nmetadata: {name: example}\nspec:\n  catalogs:\n" +
		"    - match: {name: team-overlay, source: dir, digest: '" + testDigest + "'}\n" +
		"      evidence:\n        transparencyLog: ignore\n        signers:\n" +
		"          - class: community\n            key: {publicKey: " + testKeyPath + "}\n"
	load := func(t *testing.T, dir, document string) string {
		t.Helper()
		path := filepath.Join(dir, "policy.yaml")
		writeFile(t, path, []byte(document))
		p, err := Load(t.Context(), path)
		if err != nil {
			t.Fatalf("Load() error = %v", err)
		}
		return p.ContentDigest()
	}
	base := t.TempDir()
	key := writeKey(t, base)
	want := load(t, base, doc)
	if !regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(want) {
		t.Fatalf("ContentDigest() = %q, want sha256:<64 hex>", want)
	}

	copyKey := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, testKeyPath), readFile(t, key))
		return dir
	}
	tests := []struct {
		name string
		dir  string
		doc  string
		same bool
	}{
		{name: "the same document and key at another path", dir: copyKey(t), doc: doc, same: true},
		{name: "the same document naming another key", dir: func() string {
			dir := t.TempDir()
			writeKey(t, dir)
			return dir
		}(), doc: doc},
		{name: "an edited document", dir: copyKey(t), doc: doc + "# edited\n"},
		{name: "another rule name", dir: copyKey(t), doc: strings.Replace(doc, "team-overlay", "team-other", 1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := load(t, tt.dir, tt.doc); (got == want) != tt.same {
				t.Errorf("ContentDigest() = %s, base %s; want same = %v", got, want, tt.same)
			}
		})
	}

	t.Run("Read", func(t *testing.T) {
		p, err := Read(t.Context(), "policy.yaml", strings.NewReader(doc), base)
		if err != nil {
			t.Fatalf("Read() error = %v", err)
		}
		if p.ContentDigest() != want {
			t.Errorf("Read ContentDigest() = %s, want Load's %s", p.ContentDigest(), want)
		}
	})
	t.Run("a policy built in code", func(t *testing.T) {
		if got := (&Policy{}).ContentDigest(); got != "" {
			t.Errorf("ContentDigest() = %q, want empty", got)
		}
	})
}
