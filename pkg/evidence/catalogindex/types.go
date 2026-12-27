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

package catalogindex

// The wire identity of an evidence index.
const (
	Kind       = "EvidenceIndex"
	APIVersion = "aicr.run/v1beta1"
)

// Index is one EvidenceIndex document.
type Index struct {
	Kind       string   `json:"kind" yaml:"kind"`
	APIVersion string   `json:"apiVersion" yaml:"apiVersion"`
	Metadata   Metadata `json:"metadata" yaml:"metadata"`
	Spec       Spec     `json:"spec" yaml:"spec"`
}

// Metadata names an index.
type Metadata struct {
	Name string `json:"name" yaml:"name"`
}

// Spec lists the evidence an index points at.
type Spec struct {
	Entries []Entry `json:"entries" yaml:"entries"`
}

// Entry points at one evidence bundle for a recipe from a catalog.
type Entry struct {
	// Recipe names the recipe for a reader. It is not part of the key.
	Recipe string `json:"recipe,omitempty" yaml:"recipe,omitempty"`

	// RecipeDigest is the recipe's v4 digest.
	RecipeDigest string `json:"recipeDigest" yaml:"recipeDigest"`

	// Catalog is the name of the catalog the recipe comes from.
	Catalog string `json:"catalog" yaml:"catalog"`

	// CatalogDigest is recorded only, and is never compared.
	CatalogDigest string `json:"catalogDigest,omitempty" yaml:"catalogDigest,omitempty"`

	// Bundle is the evidence bundle.
	Bundle BundleRef `json:"bundle" yaml:"bundle"`
}

// BundleRef pins an evidence bundle in an OCI registry.
type BundleRef struct {
	// OCI is the artifact reference, with or without "oci://" and never with a
	// digest.
	OCI string `json:"oci" yaml:"oci"`

	// Digest is the manifest digest the bundle is pinned to.
	Digest string `json:"digest" yaml:"digest"`
}

// New returns an empty index named name. Write refuses it if name is invalid.
func New(name string) *Index {
	return &Index{Kind: Kind, APIVersion: APIVersion, Metadata: Metadata{Name: name}}
}

// Lookup returns the entries for recipeDigest from catalog, in index order.
func (x *Index) Lookup(recipeDigest, catalog string) []Entry {
	var found []Entry
	for _, e := range x.Spec.Entries {
		if e.RecipeDigest == recipeDigest && e.Catalog == catalog {
			found = append(found, e)
		}
	}
	return found
}
