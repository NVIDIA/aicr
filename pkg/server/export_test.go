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

package server

import (
	"maps"
	"slices"
)

// RoutePaths returns the paths newRoutes registers, which withCatalogHeaders
// wraps, for the external OpenAPI tests.
func RoutePaths() []string {
	return slices.Sorted(maps.Keys(newRoutes(nil, nil)))
}

// OpenAPIOperationMethods returns, sorted, the operation keys OpenAPI allows
// under a path item, as the route parity tests use them.
func OpenAPIOperationMethods() []string {
	return slices.Sorted(maps.Keys(httpMethods))
}
