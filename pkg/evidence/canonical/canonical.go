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

// Package canonical holds the recipe YAML canonicalization and subject
// digest that recipe evidence is built and verified against. It is a leaf
// package (yaml and pkg/errors only) so that producers outside the
// evidence pipeline, such as the bundler's split.yaml, can compute the
// same digest without importing the attestation package and its OCI
// dependencies.
package canonical

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sort"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/errors"
)

// CanonicalizeRecipeYAML sorts recipe YAML mapping keys recursively and
// strips comments. Any edit to input, including to metadata.version (the
// CLI version that generated the recipe), changes the output. A digest
// computed from it is therefore sensitive to which aicr binary produced
// the recipe, not just to recipe content. New evidence should use
// CanonicalizeRecipeYAMLV4. This form is retained only so already-signed
// V1/V2 evidence keeps verifying under the algorithm it was signed with.
func CanonicalizeRecipeYAML(input []byte) ([]byte, error) {
	return canonicalizeRecipeYAML(input)
}

// CanonicalizeRecipeYAMLV3 applies CanonicalizeRecipeYAML, then strips the
// top-level metadata.version field (the CLI version that generated the
// recipe, not recipe content) so two binaries built differently for the
// same commit and the same recipe produce identical output. New evidence
// should use CanonicalizeRecipeYAMLV4. This form is retained so
// already-signed V3 evidence keeps verifying under the algorithm it was
// signed with.
func CanonicalizeRecipeYAMLV3(input []byte) ([]byte, error) {
	return canonicalizeRecipeYAML(input, "version")
}

// CanonicalizeRecipeYAMLV4 applies CanonicalizeRecipeYAMLV3, then also strips
// the top-level metadata.catalog field. The catalog identity is not recipe
// content: it identifies the whole catalog, so it changes with any catalog
// file. A recipe without metadata.catalog canonicalizes as under V3.
func CanonicalizeRecipeYAMLV4(input []byte) ([]byte, error) {
	return canonicalizeRecipeYAML(input, "version", "catalog")
}

// canonicalizeRecipeYAML canonicalizes input and removes the named top-level
// metadata keys.
func canonicalizeRecipeYAML(input []byte, strippedKeys ...string) ([]byte, error) {
	if len(input) == 0 {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "cannot canonicalize empty recipe")
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(input, &doc); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "failed to parse recipe YAML", err)
	}

	canonicalize(&doc)
	stripMetadataKeys(&doc, strippedKeys)

	out, err := yaml.Marshal(&doc)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to marshal canonical recipe YAML", err)
	}

	return out, nil
}

// SubjectDigest returns the lowercase hex sha256 of the
// CanonicalizeRecipeYAML bytes, the V1/V2 subject digest for a recipe. New
// evidence should use SubjectDigestV4. This form exists only so
// already-signed V1/V2 evidence keeps verifying under the algorithm it was
// signed with.
func SubjectDigest(recipeYAML []byte) (string, error) {
	canon, err := CanonicalizeRecipeYAML(recipeYAML)
	if err != nil {
		return "", err
	}
	return DigestOfCanonical(canon), nil
}

// SubjectDigestV3 returns the lowercase hex sha256 of the
// CanonicalizeRecipeYAMLV3 bytes (metadata.version excluded), the subject
// digest of predicate type v3 evidence. New evidence should use
// SubjectDigestV4.
func SubjectDigestV3(recipeYAML []byte) (string, error) {
	canon, err := CanonicalizeRecipeYAMLV3(recipeYAML)
	if err != nil {
		return "", err
	}
	return DigestOfCanonical(canon), nil
}

// SubjectDigestV4 returns the lowercase hex sha256 of the
// CanonicalizeRecipeYAMLV4 bytes (metadata.version and metadata.catalog
// excluded). This is the digest new recipe evidence (predicate type v4) is
// built and verified against. For a recipe without metadata.catalog it
// equals SubjectDigestV3.
func SubjectDigestV4(recipeYAML []byte) (string, error) {
	canon, err := CanonicalizeRecipeYAMLV4(recipeYAML)
	if err != nil {
		return "", err
	}
	return DigestOfCanonical(canon), nil
}

// DigestOfCanonical hashes already-canonicalized recipe bytes — for
// callers that hold the canonical form and want to skip re-canonicalizing.
func DigestOfCanonical(canon []byte) string {
	sum := sha256.Sum256(canon)
	return hex.EncodeToString(sum[:])
}

// canonicalize walks a yaml.Node tree, stripping comments and sorting
// mapping keys recursively. Operates in place.
func canonicalize(n *yaml.Node) {
	if n == nil {
		return
	}
	n.HeadComment = ""
	n.LineComment = ""
	n.FootComment = ""

	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, child := range n.Content {
			canonicalize(child)
		}
	case yaml.MappingNode:
		// Mapping nodes carry [k1, v1, k2, v2, ...] in Content. Pair
		// them up, recurse into each, then sort by key value.
		pairs := make([]mapEntry, 0, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			canonicalize(n.Content[i])
			canonicalize(n.Content[i+1])
			pairs = append(pairs, mapEntry{
				key:   n.Content[i],
				value: n.Content[i+1],
			})
		}
		sort.Slice(pairs, func(i, j int) bool {
			return pairs[i].key.Value < pairs[j].key.Value
		})
		n.Content = n.Content[:0]
		for _, p := range pairs {
			n.Content = append(n.Content, p.key, p.value)
		}
	case yaml.ScalarNode, yaml.AliasNode:
	}
}

type mapEntry struct {
	key   *yaml.Node
	value *yaml.Node
}

// stripMetadataKeys removes the named top-level metadata entries from doc,
// in place. doc must already be canonicalized, so its root is a mapping
// node. If removing them empties the metadata mapping, the metadata key is
// removed too, so a recipe whose only metadata fields were removed
// canonicalizes identically to one with no metadata key at all. A document
// with no metadata mapping, none of the keys within it, or a metadata
// mapping that stays non-empty after removal, is otherwise left unchanged.
func stripMetadataKeys(doc *yaml.Node, keys []string) {
	if len(keys) == 0 || doc == nil || doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		metadata := root.Content[i+1]
		if root.Content[i].Value != "metadata" || metadata.Kind != yaml.MappingNode {
			continue
		}
		filtered := make([]*yaml.Node, 0, len(metadata.Content))
		removed := false
		for j := 0; j+1 < len(metadata.Content); j += 2 {
			if slices.Contains(keys, metadata.Content[j].Value) {
				removed = true
				continue
			}
			filtered = append(filtered, metadata.Content[j], metadata.Content[j+1])
		}
		if removed && len(filtered) == 0 {
			root.Content = append(root.Content[:i], root.Content[i+2:]...)
		} else {
			metadata.Content = filtered
		}
		return
	}
}
