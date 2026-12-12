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

package gpu

import "context"

// HardwareDetector abstracts GPU hardware detection for testability.
// Implementations enumerate PCI devices and kernel module state without
// requiring GPU drivers to be installed.
type HardwareDetector interface {
	// Detect discovers GPU hardware and driver module state.
	// Returns HardwareInfo describing what was found, or an error if
	// detection could not be performed (e.g., sysfs not available).
	Detect(ctx context.Context) (*HardwareInfo, error)
}

// HardwareInfo describes the GPU hardware state detected without drivers.
type HardwareInfo struct {
	// GPUPresent is true if at least one NVIDIA GPU was found via PCI enumeration.
	GPUPresent bool

	// GPUCount is the number of NVIDIA GPUs detected via PCI enumeration.
	GPUCount int

	// DriverLoaded is true if the nvidia kernel module is currently loaded.
	DriverLoaded bool

	// DriverVersion is the running NVIDIA kernel-module version (e.g.
	// "580.173.02"), or "" when no driver is loaded or the version could not
	// be read. Read from sysfs/procfs, so it reports the driver actually in
	// use whether the GPU Operator or the node image installed it.
	DriverVersion string

	// DetectionSource identifies which detection method produced this result
	// (e.g., "nfd", "sysfs").
	DetectionSource string

	// SKU is the AICR accelerator enum value (e.g. "h100", "l40") resolved
	// from the GPU's PCI device ID, or "" when the device ID is unknown or
	// the node carries a heterogeneous mix of GPU SKUs. Lets the fingerprint
	// name the accelerator without nvidia-smi or a GFD node label.
	SKU string
}
