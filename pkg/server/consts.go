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

// keyMethod is the HTTP-method label used both as a structured-error
// detail key (e.g. on 405 responses) and as a Prometheus metric label
// dimension.
const keyMethod = "method"

// keyPath is the request-path label used as a structured-error detail
// key and as a Prometheus metric label dimension. Matches the
// keyMethod convention so HTTP labels stay consistent across metrics,
// logs, and error responses.
const keyPath = "path"

// Structured-error detail keys used by the recipe and bundle handlers.
// Mirror the values the legacy pkg/recipe handlers emit so the
// facade-backed responses stay byte-identical.
const (
	keyError      = "error"
	keyAllowed    = "allowed"
	keyLimitBytes = "limit_bytes"
	keyService    = "service"
	keyProfile    = "profile"
	keyNodes      = "nodes"
	keyParam      = "param"
	keyComponents = "components"
)
