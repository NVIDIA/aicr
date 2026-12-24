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

import "aicr.run/pkg/validator/outcome"

// ClusterAutoscalingCheckName is the catalog name of the conformance check
// that records the cluster's autoscaler arrangement. Exported so the catalog
// package can assert that an embedded entry with this exact name exists, as it
// does for the other named checks.
const ClusterAutoscalingCheckName = "cluster-autoscaling"

// ResultNonceEnv names the validator container's environment variable that
// holds the random nonce the orchestrator generates for each validator Job.
// validators.Run echoes it in its result-contract stamp, as
// ctrf.ExtraKeyResultNonce, and the orchestrator records a result's image and
// platform lines only from logs whose stamp carries it. In a validator built
// on validators.Run, relayed output cannot supply that stamp, and processes
// the check starts do not inherit the nonce. Any other validator must keep the
// nonce from the processes it starts.
const ResultNonceEnv = "AICR_RESULT_NONCE"

// IsObservationOnlyCheck reports whether every pass of the named check is an
// observation rather than a demonstration. The list belongs to the shared
// result classifier (pkg/validator/outcome), whose vocabulary version covers
// it; the conformance image's tests assert each name is a registered check
// that emits the marker.
func IsObservationOnlyCheck(name string) bool {
	return outcome.IsObservationOnly(name)
}

// ObservationOnlyChecks returns the names of the observation-only checks, for
// tests that pin the set to the registered checks.
func ObservationOnlyChecks() []string {
	return outcome.ObservationOnlyChecks()
}
