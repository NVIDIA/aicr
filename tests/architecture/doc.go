// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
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

// Package architecture holds the repository-wide architecture gate that keeps
// pkg/cli and pkg/server consuming business logic only through pkg/client/v1,
// and repository consistency gates such as the tool pins in go.mod, the
// Renovate rules and the vulnerability scan's exclude list.
//
// All logic lives in _test.go files, matching tests/releasepolicy and
// tests/notices, so the package contributes no statements to the coverage floor.
package architecture
