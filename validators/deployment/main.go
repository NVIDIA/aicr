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

// deployment is a validator container for all deployment phase checks.
// Each check is selected via the first argument.
//
// Usage:
//
//	deployment operator-health
//	deployment expected-resources
//	deployment gpu-operator-version
//	deployment check-nvidia-smi
//	deployment gke-gpu-nic-networks
//	deployment gke-gpu-nic-topology
//	deployment secondary-network-attachment
//	deployment snapshot-requirements
package main

import (
	"aicr.run/validators"
)

func main() {
	validators.Run(deploymentChecks())
}

// deploymentChecks maps each deployment-phase catalog entry's first argument
// to its check.
func deploymentChecks() map[string]validators.CheckFunc {
	return map[string]validators.CheckFunc{
		"operator-health":              checkOperatorHealth,
		"expected-resources":           checkExpectedResources,
		"gpu-operator-version":         checkGPUOperatorVersion,
		"check-nvidia-smi":             checkNvidiaSMI,
		"gke-gpu-nic-networks":         checkGKEGPUNICNetworks,
		"gke-gpu-nic-topology":         checkGKEGPUNICTopology,
		"secondary-network-attachment": checkSecondaryNetworkAttachment,
		"snapshot-requirements":        checkSnapshotRequirements,
	}
}
