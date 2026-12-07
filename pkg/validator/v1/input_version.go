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

package v1

// ValidationInputVersion is the version of the ValidationInput this build
// writes and reads. The caller stamps it on the input it gives the validator
// Jobs, and validators.Run reports it on the result-contract stamp as
// ctrf.ExtraKeyInputVersion. Bump it when the input gains a field a check
// derives its expectations from:
//   - 1: the input carries its version. No check reads a catalog-derived
//     field yet.
const ValidationInputVersion = 1

// catalogInputVersions maps a check to the first ValidationInputVersion whose
// input carries everything the check derives from the recipe catalog. A check
// listed here no longer reads the catalog built into its image. An image that
// reports an older version, or none, still does, so with a layered or
// standalone catalog its verdict describes the wrong files.
var catalogInputVersions = map[string]int{}

// SetCatalogInputVersionForTesting lists check as deriving its expectations
// from ValidationInputVersion version, and returns a function that restores
// the previous state.
func SetCatalogInputVersionForTesting(check string, version int) (restore func()) {
	previous, listed := catalogInputVersions[check]
	catalogInputVersions[check] = version
	return func() {
		if listed {
			catalogInputVersions[check] = previous
		} else {
			delete(catalogInputVersions, check)
		}
	}
}

// CatalogInputVersion returns the first ValidationInputVersion that carries
// the catalog-derived input of the named check, and false for a check that
// derives nothing from the recipe catalog.
func CatalogInputVersion(check string) (int, bool) {
	version, ok := catalogInputVersions[check]
	return version, ok
}
