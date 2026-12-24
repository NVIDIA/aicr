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

// Package outcome is the shared result classifier of ADR-034
// (docs/design/034-validation-results-and-evidence-trust.md). It gives every
// declared check exactly one result word, every requested phase a state, and
// the run a verdict.
//
// It reads only what minimal evidence redaction keeps: a test's name and
// status, and its observationOnly, skipReason and failReason extras. So the
// CLI, the evidence emitter and the verifier compute the same outcome from the
// same bytes, and none of them keeps its own copy of the rules.
//
// ResultVocabulary versions everything the classifier reads apart from the
// reports: the observation-only list and the mapping from reason codes to
// result words. Changing either bumps it.
package outcome
