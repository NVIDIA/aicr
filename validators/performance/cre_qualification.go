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

package main

import (
	"fmt"
	"math"
	"strings"

	aicrErrors "aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
	"aicr.run/validators/helper"
)

// creGoodputImage is the training/nemotron5-8b workload image, shared by every
// combination whose closure records it at this digest.
const creGoodputImage = "nvcr.io/nvidia/pytorch:25.08-py3@sha256:ace9a848c0ae543317e3c4763b6b4248961c47902625abfe3c77a0fb931c50fb"

// creCombination is a recipe criteria pair a Cluster Readiness Engine check can
// be qualified on.
type creCombination struct {
	Service     recipe.CriteriaServiceType
	Accelerator recipe.CriteriaAcceleratorType
}

// creQualifiedEntries is the qualification record — the combinations each CRE
// check has been measured on end to end, and what it was measured with. No
// driver, metric-extraction, cleanup, or evidence path branches on service or
// accelerator, so qualifying a new combination is an entry here plus a measured
// threshold in the recipe, never a new code path.
//
// nccl-cre-all-reduce-bw is qualified on eks x h100, eks x gb300, gke x h100 and
// aks x h100.
//
// On eks x h100 it was measured on CRE v0.12.0 on 2026-12-02 against 2x
// p5.48xlarge on a NodeWright-tuned cluster: 490.00 GB/s bus bandwidth. Earlier
// measurements were 489.70 GB/s on v0.8.2 on 2026-10-23, against 489.33 GB/s from
// the TrainJob nccl-all-reduce-bw check on the same nodes, and 489.80 GB/s at the
// original 2026-09-02 qualification on v0.1.0.
//
// On eks x gb300 it was measured on CRE v0.12.0 on 2026-11-18 against 2x
// p6e-gb300.36xlarge (8 GPUs, one EFA device per node) with spec.fabric efa:
// 841 GB/s peak bus bandwidth, the NVLS-class figure the TrainJob
// nccl-all-reduce-bw-nvls check measures on the same nodes (841.17 GB/s).
// CRE's single peak is the NVLS path, so that entry supersedes the nvls
// variant. Fabric efa is named so the run selects the EFA variant explicitly
// instead of depending on CRE's node-label detection
// (cluster-readiness-engine#576, #591).
//
// On gke x h100 it was measured on CRE v0.12.0 on 2026-11-19 against 2x a3-megagpu-8g
// (16 H100 GPUs, TCPXO): 337.06, 338.02 and 338.09 GB/s peak bus bandwidth
// over three runs, against 336.98 GB/s from the TrainJob nccl-all-reduce-bw
// check on the same nodes. The check itself, driven from a validator built at the
// entry's commit against a fresh cluster on 2026-11-20, measured 337.90 GB/s
// and passed its transport assertion. The entry sets no Image: on GKE CRE derives the
// workload image from the TCPXO plugin release it detects on the cluster
// (pytorch:25.06-py3 for v1.0.15 and v1.0.16, pytorch:26.01-py3 for v1.0.17),
// and a fixed pin would run the wrong CUDA major on a cluster whose plugin
// differs from the one measured. The committed gcp closure records the image
// only for the plugin release AICR's installer pins, so the entry still sets
// none and the run pulls the image CRE selects, by tag.
//
// On aks x h100 it was measured on CRE v0.12.0 on 2026-12-02 against 2x
// Standard_ND96isr_H100_v5 (16 H100 GPUs, InfiniBand): 461.86 GB/s peak bus
// bandwidth, with the transport asserted as IBext_v11. CRE does not detect the
// NIC resource on Azure and requests nvidia.com/mlnxnics, which AKS nodes do
// not advertise (the Network Operator's shared RDMA device plugin exposes
// rdma/hca_shared_devices_a), so the entry sets NicResource; without it the
// workers stay Pending and the run ends without a verdict.
//
// nccl-cre-all-reduce-bw-net is qualified on eks x gb300 only. It is the same
// entry with NVLS and MNNVL disabled through spec.env, so the peak is the EFA
// path alone, and it supersedes the net variant. On the NCCL 2.31.2 and
// aws-ofi-nccl 1.21.1 image the catalog selects it measures about 31 GB/s,
// against about 45 GB/s on the 2.27.7 and 1.16.3 image the TrainJob check uses:
// 2.31.2's tuner picks Ring over Tree for AllReduce from 16M up. The entry also
// sets NCCL_ALGO=Tree until NVIDIA/nccl#2630 is fixed (#3911). Tree measured
// about 46 GB/s in the #3911 diagnostic run, and 46.90 GB/s through this check
// on CRE v0.12.0 on 2026-12-01 against 2x p6e-gb300r.36xlarge, which passed its
// Libfabric transport assertion at a floor of 40.
//
// cre-training-goodput is qualified on eks x h100, eks x gb300, gke x h100 and
// aks x h100 with training/nemotron5-8b.
//
// On eks x h100 it was measured on CRE v0.12.0 on 2026-12-02 against 2x
// p5.48xlarge on a NodeWright-tuned cluster: goodput 0.5761 and 0.5807 over two
// runs, 458.90 and 468.90 TFLOPS per GPU, about 0.92 and 0.90 s average step
// time, no lost work; 0.5723 on v0.8.2 on 2026-10-23 (462.05 TFLOPS per GPU);
// 0.5835 on v0.6.0 with the catalog at bfd321046 (NVCRE#487); 0.7671 on CRE v0.1.0. The step count comes from the
// NVCRE catalog entry, and startup time counts against goodput, so a figure is
// tied to the CRE version that produced it. These are single measurements, so
// a recipe constraint is a floor below them rather than a calibrated threshold.
// Catalogs before bfd321046 do not run this entry: every rank exits in
// GPTModel.__init__ because it passed --attention-backend flash with
// NVTE_FUSED_ATTN already set by the base image.
//
// On eks x gb300 it was measured on CRE v0.12.0 on 2026-12-01 against 2x
// p6e-gb300r.36xlarge (8 GPUs): goodput 0.3736 and 0.3733 over two runs, 792.05
// and 777.60 TFLOPS per GPU, 0.533 and 0.543 s average step time, no lost work.
// On gke x h100 it was measured on the same version and date against 2x
// a3-megagpu-8g (16 H100 GPUs): goodput 0.7111 and 0.7029 over two runs, 411.45
// and 410.15 TFLOPS per GPU, 1.026 and 1.029 s average step time, no lost work.
// Startup time counts against
// goodput, so the ratio does not compare across accelerators. The gke entry sets
// no Image for the same reason as the gke nccl-cre-all-reduce-bw entry: CRE
// picks the workload image from the detected TCPXO plugin release, so the run
// pulls it by tag. On aks x h100 it was measured on the same version on
// 2026-12-02 against 2x Standard_ND96isr_H100_v5 (16 H100 GPUs): goodput 0.6272, 427.20
// TFLOPS per GPU, 0.988 s average step time, no lost work.
// A combination with no entry reports the check unqualified, so it skips rather
// than failing a healthy cluster.
//
// Each Image is the image the catalog selects for that entry on its
// combination, pinned to the digest the committed closure for that platform and
// accelerator (recipes/components/nvcre/workload-images*.yaml) records for the
// CRE version the registry pins. A chart bump re-derives that file, and
// TestCREQualifiedImagesMatchWorkloadClosure then fails until the pins follow.
// The NCCL entry's EFA override already runs its trainer and workers on the
// nccl-tests image; the pin also moves the launcher's fix-ssh-permissions init
// container, the one container left on pytorch:26.01-py3, onto it.
var creQualifiedEntries = map[string]map[creCombination]creCatalogEntry{
	checkNameCRENCCLAllReduceBW: {
		{Service: recipe.CriteriaServiceEKS, Accelerator: recipe.CriteriaAcceleratorH100}: {
			Domain:   creNCCLDomain,
			Variant:  creNCCLVariant,
			MaxNodes: 2,
			Image: "public.ecr.aws/hpc-cloud/nccl-tests:cuda12.8.1-efa1.43.2-ofiv1.16.3-ncclv2.27.7-1-testsv2.16.9" +
				"@sha256:6cabd2c0c37bfa09921912919b747d3b804298966e28e301dbfefc5c7dd3bfe2",
		},
		{Service: recipe.CriteriaServiceEKS, Accelerator: recipe.CriteriaAcceleratorGB300}: {
			Domain:   creNCCLDomain,
			Variant:  creNCCLVariant,
			MaxNodes: 2,
			Image: "public.ecr.aws/hpc-cloud/nccl-tests:cuda13.1.2-efa1.50.0-ofiv1.21.1-ncclv2.31.2-1-testsv2.20.0" +
				"@sha256:d6e0dfcb291f8c931a7c38420a13667ae0d9b83a32e667a91ec768e96dc4a4bb",
			Fabric:     creFabricEFA,
			Supersedes: variantNVLS,
		},
		{Service: recipe.CriteriaServiceGKE, Accelerator: recipe.CriteriaAcceleratorH100}: {
			Domain:   creNCCLDomain,
			Variant:  creNCCLVariant,
			MaxNodes: 2,
		},
		{Service: recipe.CriteriaServiceAKS, Accelerator: recipe.CriteriaAcceleratorH100}: {
			Domain:      creNCCLDomain,
			Variant:     creNCCLVariant,
			MaxNodes:    2,
			Image:       "nvcr.io/nvidia/pytorch:26.01-py3@sha256:38ed2ecb2c16d10677006d73fb0a150855d6ec81db8fc66e800b5ae92741007e",
			NicResource: helper.AKSRdmaSharedResource,
		},
	},
	checkNameCRENCCLAllReduceBWNET: {
		{Service: recipe.CriteriaServiceEKS, Accelerator: recipe.CriteriaAcceleratorGB300}: {
			Domain:   creNCCLDomain,
			Variant:  creNCCLVariant,
			MaxNodes: 2,
			Image: "public.ecr.aws/hpc-cloud/nccl-tests:cuda13.1.2-efa1.50.0-ofiv1.21.1-ncclv2.31.2-1-testsv2.20.0" +
				"@sha256:d6e0dfcb291f8c931a7c38420a13667ae0d9b83a32e667a91ec768e96dc4a4bb",
			Fabric: creFabricEFA,
			Env: []creEnvVar{
				{Name: "NCCL_NVLS_ENABLE", Value: "0"},
				{Name: "NCCL_MNNVL_ENABLE", Value: "0"},
				{Name: "NCCL_ALGO", Value: "Tree"},
			},
			MaxBytes:   creNetMaxBytes,
			Supersedes: variantNET,
		},
	},
	checkNameCRETrainingGoodput: {
		{Service: recipe.CriteriaServiceEKS, Accelerator: recipe.CriteriaAcceleratorH100}: {
			Domain:   creTrainingDomain,
			Variant:  creTrainingVariant,
			MaxNodes: 2,
			Image:    creGoodputImage,
		},
		{Service: recipe.CriteriaServiceGKE, Accelerator: recipe.CriteriaAcceleratorH100}: {
			Domain:   creTrainingDomain,
			Variant:  creTrainingVariant,
			MaxNodes: 2,
		},
		{Service: recipe.CriteriaServiceEKS, Accelerator: recipe.CriteriaAcceleratorGB300}: {
			Domain:   creTrainingDomain,
			Variant:  creTrainingVariant,
			MaxNodes: 2,
			Image:    creGoodputImage,
		},
		{Service: recipe.CriteriaServiceAKS, Accelerator: recipe.CriteriaAcceleratorH100}: {
			Domain:      creTrainingDomain,
			Variant:     creTrainingVariant,
			MaxNodes:    2,
			Image:       creGoodputImage,
			NicResource: helper.AKSRdmaSharedResource,
		},
	},
}

// creThreshold parses a CRE check's constraint and refuses one the check cannot
// honor: an operator other than >=, since both CRE checks compare measured >=
// threshold and any other would be evaluated as a floor while the trace line
// printed the operator the recipe actually asked for — "<= 0.5" reported as
// satisfied by a ratio above it — and a non-finite threshold, which ParseFloat
// accepts but no measurement can be judged against. Refusing runs before the
// Certification is created, so no GPU work starts on a constraint the verdict
// cannot keep.
func creThreshold(checkName, value string) (float64, error) {
	trimmed := strings.TrimSpace(value)
	end := 0
	for end < len(trimmed) && strings.ContainsRune("><=!", rune(trimmed[end])) {
		end++
	}
	if operator := trimmed[:end]; operator != "" && operator != ">=" {
		return 0, aicrErrors.New(aicrErrors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s compares with >= and cannot honor constraint %q", checkName, value))
	}
	threshold, err := parseThreshold(value)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(threshold) || math.IsInf(threshold, 0) {
		return 0, aicrErrors.New(aicrErrors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s cannot judge a measurement against non-finite threshold %q", checkName, value))
	}
	return threshold, nil
}

// lookupCREQualification reports the catalog entry checkName was qualified with
// on the given combination. A false second return means the combination carries
// no qualification, which callers report as a skip rather than a failure: an
// unmeasured combination has no calibrated threshold to judge against.
func lookupCREQualification(
	checkName string,
	service recipe.CriteriaServiceType,
	accelerator recipe.CriteriaAcceleratorType,
) (creCatalogEntry, bool) {

	entries, ok := creQualifiedEntries[checkName]
	if !ok {
		return creCatalogEntry{}, false
	}
	entry, ok := entries[creCombination{Service: service, Accelerator: accelerator}]
	return entry, ok
}
