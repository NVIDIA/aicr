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

package recipe

import (
	"context"
	"testing"
)

// TestH100TrainingCREAdoption pins which H100 training recipes gate on CRE
// Certifications: the EKS and AKS kubeflow leaves, per the ADR-025 amendment
// for H100, and no other. Both list the CRE checks next to the inherited
// TrainJob check, because an overlay cannot drop an inherited check; the
// validator skips the TrainJob check as superseded. The GKE kubeflow leaf stays
// opt-in: the committed gcp closure covers only the TCPXO plugin release
// AICR's installer pins, and GKE adoption is a separate decision. Both
// adopting leaves keep kubeflow-trainer on the registry pin rather than the
// 2.2.1 CRE documents (#3949), because 2.2.1 brings back the Argo CD
// webhook-certificate loop (#3425).
func TestH100TrainingCREAdoption(t *testing.T) {
	const (
		creCheck      = "nccl-cre-all-reduce-bw"
		goodputCheck  = "cre-training-goodput"
		trainJobCheck = "nccl-all-reduce-bw"
	)

	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry: %v", err)
	}
	trainerConfig := registry.Get(nvcreTrainerComponent)
	if trainerConfig == nil {
		t.Fatalf("%s not found in registry", nvcreTrainerComponent)
	}
	trainerVersion := trainerConfig.Helm.DefaultVersion

	tests := []struct {
		name              string
		criteria          *Criteria
		wantCRE           bool
		wantTrainJob      bool
		wantTrainJobValue string
	}{
		{
			name: "h100-eks-training",
			criteria: &Criteria{
				Service:     CriteriaServiceEKS,
				Accelerator: CriteriaAcceleratorH100,
				Intent:      CriteriaIntentTraining,
				Platform:    CriteriaPlatformAny,
			},
			wantTrainJob:      true,
			wantTrainJobValue: ">= 300",
		},
		{
			name: "h100-eks-ubuntu-training",
			criteria: &Criteria{
				Service:     CriteriaServiceEKS,
				Accelerator: CriteriaAcceleratorH100,
				OS:          CriteriaOSUbuntu,
				Intent:      CriteriaIntentTraining,
				Platform:    CriteriaPlatformAny,
			},
			wantTrainJob:      true,
			wantTrainJobValue: ">= 300",
		},
		{
			name: "h100-eks-ubuntu-training-kubeflow",
			criteria: &Criteria{
				Service:     CriteriaServiceEKS,
				Accelerator: CriteriaAcceleratorH100,
				OS:          CriteriaOSUbuntu,
				Intent:      CriteriaIntentTraining,
				Platform:    CriteriaPlatformKubeflow,
			},
			wantCRE:           true,
			wantTrainJob:      true,
			wantTrainJobValue: ">= 300",
		},
		{
			name: "h100-eks-ubuntu-training-slurm",
			criteria: &Criteria{
				Service:     CriteriaServiceEKS,
				Accelerator: CriteriaAcceleratorH100,
				OS:          CriteriaOSUbuntu,
				Intent:      CriteriaIntentTraining,
				Platform:    CriteriaPlatformSlurm,
			},
		},
		{
			name: "h100-aks-training",
			criteria: &Criteria{
				Service:     CriteriaServiceAKS,
				Accelerator: CriteriaAcceleratorH100,
				Intent:      CriteriaIntentTraining,
				Platform:    CriteriaPlatformAny,
			},
			wantTrainJob:      true,
			wantTrainJobValue: ">= 150",
		},
		{
			name: "h100-aks-ubuntu-training-kubeflow",
			criteria: &Criteria{
				Service:     CriteriaServiceAKS,
				Accelerator: CriteriaAcceleratorH100,
				OS:          CriteriaOSUbuntu,
				Intent:      CriteriaIntentTraining,
				Platform:    CriteriaPlatformKubeflow,
			},
			wantCRE:           true,
			wantTrainJob:      true,
			wantTrainJobValue: ">= 150",
		},
		{
			name: "h100-aks-ubuntu-training-slurm",
			criteria: &Criteria{
				Service:     CriteriaServiceAKS,
				Accelerator: CriteriaAcceleratorH100,
				OS:          CriteriaOSUbuntu,
				Intent:      CriteriaIntentTraining,
				Platform:    CriteriaPlatformSlurm,
			},
		},
		{
			name: "h100-gke-cos-training-kubeflow",
			criteria: &Criteria{
				Service:     CriteriaServiceGKE,
				Accelerator: CriteriaAcceleratorH100,
				OS:          CriteriaOSCOS,
				Intent:      CriteriaIntentTraining,
				Platform:    CriteriaPlatformKubeflow,
			},
			wantTrainJob:      true,
			wantTrainJobValue: ">= 300",
		},
	}

	ctx := context.Background()
	store, err := loadMetadataStore(ctx)
	if err != nil {
		t.Fatalf("loadMetadataStore: %v", err)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := store.BuildRecipeResult(ctx, tt.criteria)
			if err != nil {
				t.Fatalf("BuildRecipeResult: %v", err)
			}

			nvcre := result.GetComponentRef("nvcre")
			if got := nvcre != nil; got != tt.wantCRE {
				t.Errorf("nvcre componentRef present = %v, want %v", got, tt.wantCRE)
			}
			if tt.wantCRE {
				if nvcre.ValuesFile != nvcreValuesFile {
					t.Errorf("nvcre valuesFile = %q, want %q", nvcre.ValuesFile, nvcreValuesFile)
				}
				trainer := result.GetComponentRef(nvcreTrainerComponent)
				if trainer == nil {
					t.Fatalf("%s missing from a recipe that installs nvcre", nvcreTrainerComponent)
				}
				if trainer.Version != trainerVersion {
					t.Errorf("%s version = %q, want the registry pin %q",
						nvcreTrainerComponent, trainer.Version, trainerVersion)
				}
			}

			wants := []struct {
				check string
				want  bool
				value string
			}{
				{creCheck, tt.wantCRE, ">= 300"},
				{goodputCheck, tt.wantCRE, ">= 0.4"},
				{trainJobCheck, tt.wantTrainJob, tt.wantTrainJobValue},
			}
			for _, w := range wants {
				if got := performanceCheckPresent(result.Validation, w.check); got != w.want {
					t.Errorf("performance check %q present = %v, want %v", w.check, got, w.want)
				}
				got, found := findPerformanceConstraint(result.Validation, w.check)
				if found != w.want {
					t.Errorf("performance constraint %q present = %v (value %q), want %v", w.check, found, got, w.want)
					continue
				}
				if w.want && got != w.value {
					t.Errorf("%s = %q, want %q", w.check, got, w.value)
				}
			}
		})
	}
}
