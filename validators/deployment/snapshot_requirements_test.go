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
	"context"
	stderrors "errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	v1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// snapshotCluster describes the parts of a cluster the snapshot-requirements
// check reads, so each test states only what differs from a ready cluster.
type snapshotCluster struct {
	nodes    []corev1.Node
	operator string // GPU Operator version label; empty means no label
	// operatorAnnotation, when set, is the Deployment's
	// nvidia.com/gpu-operator-version annotation.
	operatorAnnotation string
	// operatorImage, when set, is the image of the operator container. With no
	// operator label and no image there is no operator Deployment at all.
	operatorImage string
	ns            string // the Snapshot namespace; empty means "snapshot"
	namespace     map[string]string
	noNS          bool
	claim         *corev1.PersistentVolumeClaim
	// snapshotOperator is the Snapshot operator Deployment; nil means Snapshot
	// is not installed.
	snapshotOperator *appsv1.Deployment
	extraNodes       []corev1.Node // non-GPU nodes
}

func snapshotGPUNode(name, kernel, runtimeVersion string, labels map[string]string) corev1.Node {
	all := map[string]string{
		"kubernetes.io/hostname":       name,
		"nvidia.com/gpu.present":       "true",
		"nvidia.com/cuda.driver.major": "580",
	}
	for k, v := range labels {
		all[k] = v
	}
	return corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: all},
		Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{
			KernelVersion:           kernel,
			ContainerRuntimeVersion: runtimeVersion,
		}},
	}
}

// snapshotCPUNode is a node without a GPU, labeled with its hostname and labels.
func snapshotCPUNode(name string, labels map[string]string) corev1.Node {
	all := map[string]string{"kubernetes.io/hostname": name}
	for k, v := range labels {
		all[k] = v
	}
	return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: all}}
}

func snapshotClaim(phase corev1.PersistentVolumeClaimPhase, modes ...corev1.PersistentVolumeAccessMode) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "snapshot-pvc", Namespace: "snapshot"},
		Spec:       corev1.PersistentVolumeClaimSpec{AccessModes: modes},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: phase},
	}
}

// snapshotOperator is the operator Deployment as the chart renders it: named
// <release full name>-operator with the operator component label, mounting the
// checkpoint claim as the "checkpoints" volume, and pinned when nodeSelector is
// set.
func snapshotOperator(name, claim string, nodeSelector map[string]string) *appsv1.Deployment {
	labels := map[string]string{"app.kubernetes.io/name": "snapshot", "app.kubernetes.io/component": "operator"}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "snapshot", Labels: labels},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					NodeSelector: nodeSelector,
					Volumes: []corev1.Volume{
						{Name: "other", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
						{Name: snapshotCheckpointVolume, VolumeSource: corev1.VolumeSource{
							PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
						}},
					},
				},
			},
		},
	}
}

// readySnapshotCluster meets every requirement: one GPU node on a new kernel
// under containerd with driver 580, GPU Operator 26.7.2, no MIG, an unrestricted
// snapshot namespace, the Snapshot operator, and the bound ReadWriteMany
// checkpoint claim it mounts.
func readySnapshotCluster() snapshotCluster {
	return snapshotCluster{
		nodes:            []corev1.Node{snapshotGPUNode("gpu-1", "6.12.115-140.210.amzn2023.x86_64", "containerd://2.3.7", nil)},
		operator:         "v26.7.2",
		namespace:        map[string]string{},
		claim:            snapshotClaim(corev1.ClaimBound, corev1.ReadWriteMany),
		snapshotOperator: snapshotOperator("snapshot-operator", "snapshot-pvc", nil),
	}
}

func (c snapshotCluster) objects() []runtime.Object {
	ns := c.ns
	if ns == "" {
		ns = "snapshot"
	}
	var objs []runtime.Object
	for i := range c.nodes {
		objs = append(objs, &c.nodes[i])
	}
	for i := range c.extraNodes {
		objs = append(objs, &c.extraNodes[i])
	}
	if c.operator != "" || c.operatorImage != "" {
		deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "gpu-operator", Namespace: "gpu-operator"}}
		if c.operator != "" {
			deploy.Labels = map[string]string{"app.kubernetes.io/version": c.operator}
		}
		if c.operatorAnnotation != "" {
			deploy.Annotations = map[string]string{"nvidia.com/gpu-operator-version": c.operatorAnnotation}
		}
		if c.operatorImage != "" {
			deploy.Spec.Template.Spec.Containers = []corev1.Container{{Name: "gpu-operator", Image: c.operatorImage}}
		}
		objs = append(objs, deploy)
	}
	if !c.noNS {
		objs = append(objs, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: c.namespace}})
	}
	if c.claim != nil {
		claim := c.claim.DeepCopy()
		claim.Namespace = ns
		objs = append(objs, claim)
	}
	if c.snapshotOperator != nil {
		deploy := c.snapshotOperator.DeepCopy()
		deploy.Namespace = ns
		objs = append(objs, deploy)
	}
	return objs
}

func snapshotContext(declared bool, objs []runtime.Object) *validators.Context {
	return snapshotContextIn(declared, "snapshot", objs)
}

// snapshotContextIn is snapshotContext for a recipe that installs snapshot into
// namespace.
func snapshotContextIn(declared bool, namespace string, objs []runtime.Object) *validators.Context {
	var refs []recipe.ComponentRef
	if declared {
		refs = append(refs, recipe.ComponentRef{Name: "snapshot", Namespace: namespace, Type: recipe.ComponentTypeHelm})
	}
	return &validators.Context{
		Ctx:             context.Background(),
		Clientset:       k8sfake.NewClientset(objs...),
		ValidationInput: v1.ToValidationInput(&recipe.RecipeResult{ComponentRefs: refs}),
	}
}

func TestCheckSnapshotRequirements_SkipsWhenSnapshotNotDeclared(t *testing.T) {
	t.Parallel()

	err := checkSnapshotRequirements(snapshotContext(false, readySnapshotCluster().objects()))
	if !validators.IsSkip(err) {
		t.Fatalf("checkSnapshotRequirements() = %v, want a skip: the recipe does not declare snapshot", err)
	}
}

func TestCheckSnapshotRequirements_PassesOnReadyCluster(t *testing.T) {
	t.Parallel()

	if err := checkSnapshotRequirements(snapshotContext(true, readySnapshotCluster().objects())); err != nil {
		t.Fatalf("checkSnapshotRequirements() = %v, want nil on a cluster that meets every requirement", err)
	}
}

func TestCheckSnapshotRequirements_FailsOnEachUnmetRequirement(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(c *snapshotCluster)
		want   string
	}{
		{
			name:   "no GPU node",
			mutate: func(c *snapshotCluster) { c.nodes = nil },
			want:   "gpu-nodes",
		},
		{
			name: "kernel older than 5.13",
			mutate: func(c *snapshotCluster) {
				c.nodes = []corev1.Node{snapshotGPUNode("gpu-1", "5.4.0-1045-aws", "containerd://1.7.2", nil)}
			},
			want: "kernel",
		},
		{
			name: "unsupported container runtime",
			mutate: func(c *snapshotCluster) {
				c.nodes = []corev1.Node{snapshotGPUNode("gpu-1", "6.12.1", "docker://24.0.7", nil)}
			},
			want: "container-runtime",
		},
		{
			name:   "GPU Operator older than 26.3",
			mutate: func(c *snapshotCluster) { c.operator = "v25.3.4" },
			want:   "gpu-operator",
		},
		{
			name:   "GPU Operator not found",
			mutate: func(c *snapshotCluster) { c.operator = "" },
			want:   "gpu-operator",
		},
		{
			name: "driver older than 580",
			mutate: func(c *snapshotCluster) {
				c.nodes = []corev1.Node{snapshotGPUNode("gpu-1", "6.12.1", "containerd://2.3.7", map[string]string{"nvidia.com/cuda.driver.major": "575"})}
			},
			want: "driver",
		},
		{
			name: "driver version not reported",
			mutate: func(c *snapshotCluster) {
				n := snapshotGPUNode("gpu-1", "6.12.1", "containerd://2.3.7", nil)
				delete(n.Labels, "nvidia.com/cuda.driver.major")
				c.nodes = []corev1.Node{n}
			},
			want: "driver",
		},
		{
			name: "MIG enabled",
			mutate: func(c *snapshotCluster) {
				c.nodes = []corev1.Node{snapshotGPUNode("gpu-1", "6.12.1", "containerd://2.3.7", map[string]string{"nvidia.com/mig.config": "all-1g.10gb"})}
			},
			want: "mig",
		},
		{
			name: "namespace enforces a restricted Pod Security level",
			mutate: func(c *snapshotCluster) {
				c.namespace = map[string]string{"pod-security.kubernetes.io/enforce": "baseline"}
			},
			want: "privileged-namespace",
		},
		{
			name: "ReadWriteOnce claim with two GPU nodes",
			mutate: func(c *snapshotCluster) {
				c.claim = snapshotClaim(corev1.ClaimBound, corev1.ReadWriteOnce)
				c.nodes = append(c.nodes, snapshotGPUNode("gpu-2", "6.12.115-140.210.amzn2023.x86_64", "containerd://2.3.7", nil))
			},
			want: "checkpoint-store",
		},
		{
			name:   "claim not bound",
			mutate: func(c *snapshotCluster) { c.claim = snapshotClaim(corev1.ClaimPending, corev1.ReadWriteMany) },
			want:   "checkpoint-store",
		},
		{
			name:   "Snapshot operator not installed",
			mutate: func(c *snapshotCluster) { c.snapshotOperator = nil },
			want:   "checkpoint-store",
		},
		{
			name:   "Snapshot namespace missing",
			mutate: func(c *snapshotCluster) { c.noNS = true },
			want:   "privileged-namespace",
		},
		{
			name: "GPU nodes mix container runtimes",
			mutate: func(c *snapshotCluster) {
				c.nodes = append(c.nodes, snapshotGPUNode("gpu-2", "6.12.1", "cri-o://1.30.1", nil))
			},
			want: "container-runtime",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := readySnapshotCluster()
			tt.mutate(&c)

			err := checkSnapshotRequirements(snapshotContext(true, c.objects()))
			if err == nil {
				t.Fatalf("checkSnapshotRequirements() = nil, want a failure naming %q", tt.want)
			}
			if validators.IsSkip(err) {
				t.Fatalf("checkSnapshotRequirements() skipped, want a failure naming %q: a declared component must not skip", tt.want)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %q, want it to name %q", err.Error(), tt.want)
			}
		})
	}
}

// TestCheckSnapshotRequirements_OperatorImageReferences covers how the GPU
// Operator version is read: a version label beats the image, an image tag is a
// version, and a digest alone is not, so a digest-only image needs the version
// label or annotation.
func TestCheckSnapshotRequirements_OperatorImageReferences(t *testing.T) {
	t.Parallel()

	const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const digestOnly = "nvcr.io/nvidia/gpu-operator@" + digest
	tests := []struct {
		name       string
		label      string
		annotation string
		image      string
		wantErr    string // "" means the check passes
	}{
		{name: "tag on the image", image: "nvcr.io/nvidia/gpu-operator:v26.7.2"},
		{name: "tag and digest on the image", image: "nvcr.io/nvidia/gpu-operator:v26.7.2@" + digest},
		{name: "label beats a digest-only image", label: "v26.7.2", image: digestOnly},
		{name: "annotation on a digest-only image", annotation: "v26.7.2", image: digestOnly},
		{
			name:       "old version in the annotation",
			annotation: "v25.3.4",
			image:      digestOnly,
			wantErr:    "Snapshot needs >= v26.3.0",
		},
		{
			// OLM pins the image by digest only.
			name:    "digest-only image with no label or annotation fails closed",
			image:   digestOnly,
			wantErr: "pinned by digest only; reference it as repo:tag@sha256:<digest>, or set the Deployment's app.kubernetes.io/version label or nvidia.com/gpu-operator-version annotation to the deployed version (on an OLM install, OLM drops either when it rewrites the Deployment at an operator install or upgrade, so set it again after each)",
		},
		{
			name:    "old tag on the image",
			image:   "nvcr.io/nvidia/gpu-operator:v25.3.4",
			wantErr: "Snapshot needs >= v26.3.0",
		},
		// A release candidate compares as its release, as in every recipe
		// version constraint, so the check agrees with them on the same cluster.
		// An image tag loses the suffix before the comparison; a label or an
		// annotation keeps it.
		{name: "release candidate tag of the floor version", image: "nvcr.io/nvidia/gpu-operator:v26.3.0-rc.1"},
		{
			name:    "release candidate tag below the floor",
			image:   "nvcr.io/nvidia/gpu-operator:v26.2.0-rc.1",
			wantErr: "Snapshot needs >= v26.3.0",
		},
		{name: "release candidate label of the floor version", label: "v26.3.0-rc.1", image: digestOnly},
		{
			name:    "release candidate label below the floor",
			label:   "v26.2.0-rc.1",
			image:   digestOnly,
			wantErr: "GPU Operator v26.2.0-rc.1; Snapshot needs >= v26.3.0",
		},
		{name: "release candidate annotation of the floor version", annotation: "v26.3.0-rc.1", image: digestOnly},
		{
			name:    "a version that does not compare fails closed",
			label:   "main",
			image:   digestOnly,
			wantErr: "could not compare GPU Operator vmain with >= v26.3.0",
		},
		{
			name:       "release candidate annotation below the floor",
			annotation: "v26.2.0-rc.1",
			image:      digestOnly,
			wantErr:    "GPU Operator v26.2.0-rc.1; Snapshot needs >= v26.3.0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := readySnapshotCluster()
			c.operator = tt.label
			c.operatorAnnotation = tt.annotation
			c.operatorImage = tt.image

			err := checkSnapshotRequirements(snapshotContext(true, c.objects()))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("checkSnapshotRequirements() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkSnapshotRequirements() = nil, want a failure containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), gpuOperatorComponent) || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %q, want it to name %s and contain %q", err.Error(), gpuOperatorComponent, tt.wantErr)
			}
		})
	}
}

// TestCheckSnapshotRequirements_ReportsEveryFailure keeps the check from
// stopping at the first unmet requirement: an operator fixing a cluster should
// see all of them in one run.
func TestCheckSnapshotRequirements_ReportsEveryFailure(t *testing.T) {
	t.Parallel()

	c := readySnapshotCluster()
	c.operator = "v25.3.4"
	c.nodes = []corev1.Node{snapshotGPUNode("gpu-1", "5.4.0", "docker://24.0.7", nil)}

	err := checkSnapshotRequirements(snapshotContext(true, c.objects()))
	if err == nil {
		t.Fatal("checkSnapshotRequirements() = nil, want a failure")
	}
	for _, want := range []string{"kernel", "container-runtime", "gpu-operator"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to name %q", err.Error(), want)
		}
	}
}

// TestCheckSnapshotRequirements_SingleNodeReadWriteOnceIsAccepted covers the
// node-local checkpoint store: a ReadWriteOnce claim passes when the one GPU
// node is the only node the operator can run on, so the operator and that
// node's agent mount the claim from the same node. This cluster has no other
// node.
func TestCheckSnapshotRequirements_SingleNodeReadWriteOnceIsAccepted(t *testing.T) {
	t.Parallel()

	c := readySnapshotCluster()
	c.claim = snapshotClaim(corev1.ClaimBound, corev1.ReadWriteOnce)

	if err := checkSnapshotRequirements(snapshotContext(true, c.objects())); err != nil {
		t.Fatalf("checkSnapshotRequirements() = %v, want nil for a ReadWriteOnce claim on a single GPU node", err)
	}
}

// TestCheckSnapshotRequirements_MissingInstallFails: the deployment phase runs
// after the install, so a recipe that declares snapshot fails when the operator,
// the claim it mounts or the namespace is missing. Without the operator the
// claim is not read, so a claim waiting for its first consumer is not reported
// as Pending.
func TestCheckSnapshotRequirements_MissingInstallFails(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(c *snapshotCluster)
		want   []string
		reject string // must not appear in the error
	}{
		{
			name:   "operator missing",
			mutate: func(c *snapshotCluster) { c.snapshotOperator = nil },
			want:   []string{"checkpoint-store: no snapshot operator Deployment (*-operator, app.kubernetes.io/component=operator) in snapshot"},
		},
		{
			name: "operator missing and a pre-created claim waiting for its first consumer",
			mutate: func(c *snapshotCluster) {
				c.snapshotOperator = nil
				c.claim = snapshotClaim(corev1.ClaimPending, corev1.ReadWriteMany)
			},
			want:   []string{"checkpoint-store: no snapshot operator Deployment"},
			reject: "Pending",
		},
		{
			name:   "claim missing",
			mutate: func(c *snapshotCluster) { c.claim = nil },
			want:   []string{"checkpoint-store: claim snapshot/snapshot-pvc, which the snapshot operator mounts, does not exist"},
		},
		{
			name: "nothing installed",
			mutate: func(c *snapshotCluster) {
				c.noNS = true
				c.claim = nil
				c.snapshotOperator = nil
			},
			want: []string{
				"checkpoint-store: no snapshot operator Deployment",
				"privileged-namespace: namespace snapshot does not exist, so Snapshot is not installed there",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := readySnapshotCluster()
			tt.mutate(&c)

			err := checkSnapshotRequirements(snapshotContext(true, c.objects()))
			if err == nil {
				t.Fatalf("checkSnapshotRequirements() = nil, want a failure containing %q", tt.want)
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q should contain %q", err, want)
				}
			}
			if tt.reject != "" && strings.Contains(err.Error(), tt.reject) {
				t.Errorf("error %q must not contain %q", err, tt.reject)
			}
		})
	}
}

// TestCheckSnapshotRequirements_UsesTheRecipeNamespace: the Snapshot namespace
// is the one the recipe's snapshot component names, and "snapshot" when it
// names none.
func TestCheckSnapshotRequirements_UsesTheRecipeNamespace(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		recipeNS  string // the snapshot componentRef's namespace; empty names none
		clusterNS string
		want      []string // empty means the check passes
	}{
		{name: "installed in the recipe namespace", recipeNS: "checkpointing", clusterNS: "checkpointing"},
		{
			name:      "installed in the default namespace only",
			recipeNS:  "checkpointing",
			clusterNS: "snapshot",
			want: []string{
				"checkpoint-store: no snapshot operator Deployment (*-operator, app.kubernetes.io/component=operator) in checkpointing",
				"privileged-namespace: namespace checkpointing does not exist",
			},
		},
		{name: "the recipe names no namespace, installed in the default", clusterNS: "snapshot"},
		{
			name:      "the recipe names no namespace, installed elsewhere",
			clusterNS: "checkpointing",
			want: []string{
				"checkpoint-store: no snapshot operator Deployment (*-operator, app.kubernetes.io/component=operator) in snapshot",
				"privileged-namespace: namespace snapshot does not exist",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := readySnapshotCluster()
			c.ns = tt.clusterNS

			err := checkSnapshotRequirements(snapshotContextIn(true, tt.recipeNS, c.objects()))
			if len(tt.want) == 0 {
				if err != nil {
					t.Fatalf("checkSnapshotRequirements() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkSnapshotRequirements() = nil, want a failure containing %q", tt.want)
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q should contain %q", err, want)
				}
			}
		})
	}
}

// TestCheckSnapshotRequirements_MixedRuntimesNameTheNodes: the agent DaemonSet
// is configured for one runtime, so GPU nodes on more than one fail, and the
// failure says which nodes run which.
func TestCheckSnapshotRequirements_MixedRuntimesNameTheNodes(t *testing.T) {
	t.Parallel()

	c := readySnapshotCluster()
	c.nodes = []corev1.Node{
		snapshotGPUNode("gpu-1", "6.12.1", "containerd://2.3.7", nil),
		snapshotGPUNode("gpu-2", "6.12.1", "cri-o://1.30.1", nil),
		snapshotGPUNode("gpu-3", "6.12.1", "containerd://1.7.2", nil),
	}

	err := checkSnapshotRequirements(snapshotContext(true, c.objects()))
	want := "container-runtime: the GPU nodes run more than one container runtime (containerd on gpu-1, gpu-3; cri-o on gpu-2)"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("checkSnapshotRequirements() = %v, want an error containing %q", err, want)
	}
}

func TestSnapshotKernelSupported(t *testing.T) {
	t.Parallel()

	tests := []struct {
		kernel string
		want   bool
	}{
		{"6.12.115-140.210.amzn2023.x86_64", true},
		{"6.8.0-1021-aws", true},
		{"5.13.0", true},
		{"5.15.0-1030-gke", true},
		{"6.6.78.1-1.azl3", true},  // Azure Linux: four numeric components
		{"5.15.153.1-2.cm2", true}, // CBL-Mariner: four numeric components
		{"5.12.19-300.fc34", false},
		{"5.4.0-1045-aws", false},
		{"4.18.0-513.el8.x86_64", false},
		{"not-a-version", false},
		{"", false},
		{"99999999999999999999.1", false}, // major overflows int
		{"6.99999999999999999999", false}, // minor overflows int
	}
	for _, tt := range tests {
		if got := snapshotKernelSupported(tt.kernel); got != tt.want {
			t.Errorf("snapshotKernelSupported(%q) = %v, want %v", tt.kernel, got, tt.want)
		}
	}
}

func TestSnapshotRuntimeSupported(t *testing.T) {
	t.Parallel()

	tests := []struct {
		version string
		want    bool
	}{
		{"containerd://2.3.7", true},
		{"containerd://1.7.2+unknown", true},
		{"cri-o://1.30.1", true},
		{"docker://24.0.7", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := snapshotRuntimeSupported(tt.version); got != tt.want {
			t.Errorf("snapshotRuntimeSupported(%q) = %v, want %v", tt.version, got, tt.want)
		}
	}
}

func TestSnapshotMIGEnabled(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		labels map[string]string
		want   bool
	}{
		{"no MIG labels", map[string]string{"nvidia.com/gpu.present": "true"}, false},
		{"MIG config all-disabled", map[string]string{"nvidia.com/mig.config": "all-disabled"}, false},
		{"MIG strategy single without a config", map[string]string{"nvidia.com/mig.strategy": "single"}, false},
		{"MIG config selects a profile", map[string]string{"nvidia.com/mig.config": "all-1g.10gb"}, true},
		{"product names a MIG slice", map[string]string{"nvidia.com/gpu.product": "NVIDIA-H100-80GB-HBM3-MIG-1g.10gb"}, true},
		{"mixed strategy with MIG profile devices", map[string]string{
			"nvidia.com/gpu.product":         "NVIDIA-H100-80GB-HBM3",
			"nvidia.com/mig.strategy":        "mixed",
			"nvidia.com/mig-1g.10gb.count":   "7",
			"nvidia.com/mig-1g.10gb.product": "NVIDIA-H100-80GB-HBM3-MIG-1g.10gb",
		}, true},
		{"mixed strategy with no MIG devices", map[string]string{"nvidia.com/mig.strategy": "mixed", "nvidia.com/mig-1g.10gb.count": "0"}, false},
		{"a MIG count that is not a number", map[string]string{"nvidia.com/mig-1g.10gb.count": "many"}, false},
		{"a MIG label that is not a count", map[string]string{"nvidia.com/mig-1g.10gb.memory": "9984"}, false},
	}
	for _, tt := range tests {
		if got := snapshotMIGEnabled(tt.labels); got != tt.want {
			t.Errorf("snapshotMIGEnabled(%s) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestCheckSnapshotRequirements_DriverLabels(t *testing.T) {
	t.Parallel()

	const current, legacy = "nvidia.com/cuda.driver-version.major", "nvidia.com/cuda.driver.major"
	tests := []struct {
		name     string
		labels   map[string]string // replaces the node's driver labels
		wantErr  bool
		wantText string
	}{
		{name: "current label only", labels: map[string]string{current: "580"}},
		{name: "legacy label only", labels: map[string]string{legacy: "580"}},
		{name: "current label wins over a stale legacy one", labels: map[string]string{current: "575", legacy: "580"}, wantErr: true},
		{name: "old driver on the current label", labels: map[string]string{current: "570"}, wantErr: true},
		{name: "neither label", labels: map[string]string{}, wantErr: true},
		{name: "not a number", labels: map[string]string{current: "latest"}, wantErr: true,
			wantText: "reports a non-numeric " + current + `: "latest"`},
		{name: "not a number on the legacy label", labels: map[string]string{legacy: "latest"}, wantErr: true,
			wantText: "reports a non-numeric " + legacy + `: "latest"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := readySnapshotCluster()
			node := snapshotGPUNode("gpu-1", "6.12.115-140.210.amzn2023.x86_64", "containerd://2.3.7", nil)
			delete(node.Labels, legacy)
			for k, v := range tt.labels {
				node.Labels[k] = v
			}
			c.nodes = []corev1.Node{node}

			err := checkSnapshotRequirements(snapshotContext(true, c.objects()))
			if tt.wantErr != (err != nil) {
				t.Fatalf("checkSnapshotRequirements() = %v, want error=%t", err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "driver") {
				t.Errorf("error %q should name the driver requirement", err)
			}
			if tt.wantText != "" && (err == nil || !strings.Contains(err.Error(), tt.wantText)) {
				t.Errorf("error %v should contain %q", err, tt.wantText)
			}
		})
	}
}

// TestCheckSnapshotRequirements_ClaimComesFromTheOperator covers a recipe that
// sets storage.pvc.name: once the operator is deployed, the claim it mounts is the
// one that counts, and it must exist.
func TestCheckSnapshotRequirements_ClaimComesFromTheOperator(t *testing.T) {
	t.Parallel()

	custom := func(phase corev1.PersistentVolumeClaimPhase, modes ...corev1.PersistentVolumeAccessMode) *corev1.PersistentVolumeClaim {
		claim := snapshotClaim(phase, modes...)
		claim.Name = "my-claim"
		return claim
	}
	tests := []struct {
		name    string
		objs    func(c snapshotCluster) []runtime.Object
		wantErr string // "" means the check passes
	}{
		{
			name: "the operator's own claim is bound and ReadWriteMany",
			objs: func(c snapshotCluster) []runtime.Object {
				c.claim = nil
				c.snapshotOperator = snapshotOperator("snapshot-operator", "my-claim", nil)
				return append(c.objects(), custom(corev1.ClaimBound, corev1.ReadWriteMany))
			},
		},
		{
			name: "the operator's claim does not exist, though the default one does",
			objs: func(c snapshotCluster) []runtime.Object {
				c.snapshotOperator = snapshotOperator("snapshot-operator", "my-claim", nil)
				return c.objects()
			},
			wantErr: "claim snapshot/my-claim, which the snapshot operator mounts, does not exist",
		},
		{
			name: "the operator's claim is pending",
			objs: func(c snapshotCluster) []runtime.Object {
				c.claim = nil
				c.snapshotOperator = snapshotOperator("snapshot-operator", "my-claim", nil)
				return append(c.objects(), custom(corev1.ClaimPending, corev1.ReadWriteMany))
			},
			wantErr: "claim snapshot/my-claim is Pending",
		},
		{
			name: "operator deployed with the default claim name and no claim",
			objs: func(c snapshotCluster) []runtime.Object {
				c.claim = nil
				return c.objects()
			},
			wantErr: "which the snapshot operator mounts, does not exist",
		},
		{
			// Flux names the release <namespace>-<name>, so the chart renders
			// snapshot-snapshot-operator.
			name: "operator under another release name mounts a missing claim",
			objs: func(c snapshotCluster) []runtime.Object {
				c.snapshotOperator = snapshotOperator("snapshot-snapshot-operator", "my-claim", nil)
				return c.objects()
			},
			wantErr: "claim snapshot/my-claim, which the snapshot operator mounts, does not exist",
		},
		{
			name: "operator under another release name with its claim bound",
			objs: func(c snapshotCluster) []runtime.Object {
				c.claim = nil
				c.snapshotOperator = snapshotOperator("snapshot-snapshot-operator", "my-claim", nil)
				return append(c.objects(), custom(corev1.ClaimBound, corev1.ReadWriteMany))
			},
		},
		{
			name: "an operator with no checkpoints volume falls back to the default claim",
			objs: func(c snapshotCluster) []runtime.Object {
				c.snapshotOperator.Spec.Template.Spec.Volumes = nil
				c.claim = snapshotClaim(corev1.ClaimPending, corev1.ReadWriteMany)
				return c.objects()
			},
			wantErr: "claim snapshot/snapshot-pvc is Pending",
		},
		{
			name: "a Deployment named like the operator without the chart's component label is not it",
			objs: func(c snapshotCluster) []runtime.Object {
				c.snapshotOperator.Labels = map[string]string{"app.kubernetes.io/name": "snapshot"}
				return c.objects()
			},
			wantErr: "no snapshot operator Deployment",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := checkSnapshotRequirements(snapshotContext(true, tt.objs(readySnapshotCluster())))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("checkSnapshotRequirements() = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("checkSnapshotRequirements() = %v, want an error containing %q", err, tt.wantErr)
			}
		})
	}
}

// TestCheckSnapshotRequirements_FailsClosedOnReadErrors: a declared component
// whose prerequisites cannot be read must fail, not pass or skip (#2122).
func TestCheckSnapshotRequirements_FailsClosedOnReadErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		resource string
		want     string
	}{
		{name: "nodes cannot be listed", resource: "nodes", want: "nodes"},
		{name: "the claim cannot be read", resource: "persistentvolumeclaims", want: "could not read claim"},
		{name: "the namespace cannot be read", resource: "namespaces", want: "could not read namespace"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx := snapshotContext(true, readySnapshotCluster().objects())
			client, ok := ctx.Clientset.(*k8sfake.Clientset)
			if !ok {
				t.Fatalf("clientset is %T, want the fake", ctx.Clientset)
			}
			client.PrependReactor("*", tt.resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, stderrors.New("forbidden: read denied")
			})

			err := checkSnapshotRequirements(ctx)
			if err == nil {
				t.Fatalf("checkSnapshotRequirements() = nil, want a failure when %s", tt.name)
			}
			if validators.IsSkip(err) {
				t.Fatalf("checkSnapshotRequirements() skipped when %s: a declared component must not skip", tt.name)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q should contain %q", err, tt.want)
			}
		})
	}
}

// TestCheckSnapshotRequirements_SingleNodeExceptionIsReadWriteOnceOnly: the
// single-node exception is for a claim one node can write. A ReadOnlyMany or
// ReadWriteOncePod claim does not establish that, and a ReadWriteOnce claim is
// not enough once there is more than one GPU node.
func TestCheckSnapshotRequirements_SingleNodeExceptionIsReadWriteOnceOnly(t *testing.T) {
	t.Parallel()

	twoNodes := []corev1.Node{
		snapshotGPUNode("gpu-1", "6.12.115-140.210.amzn2023.x86_64", "containerd://2.3.7", nil),
		snapshotGPUNode("gpu-2", "6.12.115-140.210.amzn2023.x86_64", "containerd://2.3.7", nil),
	}
	tests := []struct {
		name  string
		nodes []corev1.Node
		modes []corev1.PersistentVolumeAccessMode
		want  string // "" means the check passes
	}{
		{name: "one node, ReadWriteOnce", modes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}},
		{name: "one node, ReadWriteOnce and ReadOnlyMany", modes: []corev1.PersistentVolumeAccessMode{corev1.ReadOnlyMany, corev1.ReadWriteOnce}},
		{name: "one node, ReadOnlyMany only", modes: []corev1.PersistentVolumeAccessMode{corev1.ReadOnlyMany}, want: "needs ReadWriteMany"},
		{name: "one node, ReadWriteOncePod only", modes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOncePod}, want: "needs ReadWriteMany"},
		{name: "two nodes, ReadWriteOnce", nodes: twoNodes, modes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}, want: "the cluster has 2 GPU nodes, whose agents all mount it"},
		{name: "two nodes, ReadWriteMany", nodes: twoNodes, modes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := readySnapshotCluster()
			if tt.nodes != nil {
				c.nodes = tt.nodes
			}
			c.claim = snapshotClaim(corev1.ClaimBound, tt.modes...)

			err := checkSnapshotRequirements(snapshotContext(true, c.objects()))
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("checkSnapshotRequirements() = %v, want nil", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Fatalf("checkSnapshotRequirements() = %v, want an error containing %q", err, tt.want)
			}
		})
	}
}

// TestCheckSnapshotRequirements_ReadWriteOnceNeedsTheOperatorOnTheGPUNode: the
// operator mounts the claim too, so a ReadWriteOnce claim works only if the
// operator's node selector and required node affinity match the single GPU node
// and no other node, and the operator tolerates the GPU node's NoSchedule and
// NoExecute taints.
func TestCheckSnapshotRequirements_ReadWriteOnceNeedsTheOperatorOnTheGPUNode(t *testing.T) {
	t.Parallel()

	// gpu-1 and cpu-1 share the pool=shared label; cpu-2 and cpu-3 do not.
	cpuNodes := []corev1.Node{
		snapshotCPUNode("cpu-1", map[string]string{"pool": "shared"}),
		snapshotCPUNode("cpu-2", map[string]string{"pool": "system"}),
		snapshotCPUNode("cpu-3", map[string]string{"pool": "system"}),
	}
	required := func(term corev1.NodeSelectorTerm) *corev1.Affinity {
		return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{term}},
		}}
	}
	// GKE taints GPU pools this way; the chart's operator tolerates nothing by
	// default.
	gpuTaint := corev1.Taint{Key: "nvidia.com/gpu", Value: "present", Effect: corev1.TaintEffectNoSchedule}
	tolerateGPU := []corev1.Toleration{{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}}
	const pinTolerating = "pin it to the GPU node (operator.nodeSelector kubernetes.io/hostname=gpu-1, and operator.tolerations covering nvidia.com/gpu=present:NoSchedule) or use a ReadWriteMany claim"
	byHostname := map[string]string{"kubernetes.io/hostname": "gpu-1"}
	cordonTaint := corev1.Taint{Key: corev1.TaintNodeUnschedulable, Effect: corev1.TaintEffectNoSchedule}
	tests := []struct {
		name          string
		onlyNode      bool // the GPU node is the cluster's only node
		selector      map[string]string
		affinity      *corev1.Affinity
		taints        []corev1.Taint // on the GPU node
		unschedulable bool           // the GPU node is cordoned
		tolerations   []corev1.Toleration
		want          string // "" means the check passes
		notWant       string // must not appear in the error
	}{
		{
			name: "only node, cordoned", onlyNode: true, unschedulable: true, taints: []corev1.Taint{cordonTaint},
			want:    "the GPU node (gpu-1) is not schedulable now (cordoned), so the snapshot operator cannot run on it; rerun once it is",
			notWant: "operator.tolerations",
		},
		{
			name: "only node, cordoned before the taint is set", onlyNode: true, unschedulable: true,
			want: "is not schedulable now (cordoned)", notWant: "operator.tolerations",
		},
		{
			name: "only node, not Ready", onlyNode: true,
			taints: []corev1.Taint{
				{Key: corev1.TaintNodeNotReady, Effect: corev1.TaintEffectNoSchedule},
				{Key: corev1.TaintNodeNotReady, Effect: corev1.TaintEffectNoExecute},
			},
			want: "is not schedulable now (not Ready), so", notWant: "operator.tolerations",
		},
		{
			name: "only node, unreachable", onlyNode: true,
			taints: []corev1.Taint{{Key: corev1.TaintNodeUnreachable, Effect: corev1.TaintEffectNoExecute}},
			want:   "is not schedulable now (unreachable), so", notWant: "operator.tolerations",
		},
		{
			name: "only node, disk pressure", onlyNode: true,
			taints: []corev1.Taint{{Key: "node.kubernetes.io/disk-pressure", Effect: corev1.TaintEffectNoSchedule}},
			want:   "is not schedulable now (node.kubernetes.io/disk-pressure:NoSchedule)", notWant: "operator.tolerations",
		},
		{
			name: "only node, cordoned and not Ready", onlyNode: true, unschedulable: true,
			taints:  []corev1.Taint{cordonTaint, {Key: corev1.TaintNodeNotReady, Effect: corev1.TaintEffectNoExecute}},
			want:    "the GPU node (gpu-1) is not schedulable now (cordoned, not Ready), so the snapshot operator cannot run on it; rerun once it is",
			notWant: "operator.tolerations",
		},
		{
			// The cordon must not hide the taint the operator does not tolerate.
			name: "pinned, cordoned and tainted for GPUs", selector: byHostname, unschedulable: true, taints: []corev1.Taint{gpuTaint, cordonTaint},
			want:    "the snapshot operator does not tolerate nvidia.com/gpu=present:NoSchedule on the GPU node (gpu-1), the only node its node selector and required node affinity match; " + pinTolerating + "; the GPU node is also not schedulable now (cordoned)",
			notWant: "rerun once it is",
		},
		{
			// The cordon must not hide that the operator is pinned elsewhere.
			name: "four nodes, hostname pin on a CPU node, GPU node cordoned", selector: map[string]string{"kubernetes.io/hostname": "cpu-1"},
			unschedulable: true, taints: []corev1.Taint{cordonTaint},
			want:    "the snapshot operator can run only on cpu-1, not the GPU node (gpu-1); pin it to the GPU node (operator.nodeSelector kubernetes.io/hostname=gpu-1) or use a ReadWriteMany claim; the GPU node is also not schedulable now (cordoned)",
			notWant: "operator.tolerations",
		},
		{
			// An AICR bundle's default: the operator tolerates every taint, so
			// it can be scheduled on a cordoned, tainted GPU node.
			name: "only node, cordoned and tainted, operator tolerates every taint", onlyNode: true, unschedulable: true,
			taints: []corev1.Taint{gpuTaint, cordonTaint}, tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
		},
		{name: "only node, operator not pinned", onlyNode: true},
		{name: "only node, operator pinned by hostname", onlyNode: true, selector: map[string]string{"kubernetes.io/hostname": "gpu-1"}},
		{
			name: "only node, tainted, operator does not tolerate it", onlyNode: true, taints: []corev1.Taint{gpuTaint},
			want: "the snapshot operator does not tolerate nvidia.com/gpu=present:NoSchedule on the GPU node (gpu-1), the only node its node selector and required node affinity match; " + pinTolerating,
		},
		{name: "only node, tainted, operator tolerates it", onlyNode: true, taints: []corev1.Taint{gpuTaint}, tolerations: tolerateGPU},
		{
			name: "only node, tainted, a toleration for another key", onlyNode: true, taints: []corev1.Taint{gpuTaint},
			tolerations: []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpExists}},
			want:        "does not tolerate nvidia.com/gpu=present:NoSchedule on the GPU node (gpu-1)",
		},
		{
			name: "only node, an untolerated NoExecute taint", onlyNode: true,
			taints: []corev1.Taint{{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoExecute}},
			want:   "does not tolerate dedicated=gpu:NoExecute on the GPU node (gpu-1)",
		},
		{
			name: "only node, a PreferNoSchedule taint does not keep it off", onlyNode: true,
			taints: []corev1.Taint{{Key: "nvidia.com/gpu", Value: "present", Effect: corev1.TaintEffectPreferNoSchedule}},
		},
		{name: "four nodes, hostname pin on a tainted GPU node it tolerates", selector: byHostname, taints: []corev1.Taint{gpuTaint}, tolerations: tolerateGPU},
		{
			name: "four nodes, hostname pin on a tainted GPU node", selector: byHostname, taints: []corev1.Taint{gpuTaint},
			want: "the snapshot operator does not tolerate nvidia.com/gpu=present:NoSchedule on the GPU node (gpu-1), the only node its node selector and required node affinity match; " + pinTolerating,
		},
		{
			name: "four nodes, operator not pinned, GPU node tainted", taints: []corev1.Taint{gpuTaint},
			want: "the snapshot operator does not tolerate nvidia.com/gpu=present:NoSchedule on the GPU node (gpu-1), so it can run only on cpu-1, cpu-2, cpu-3; " + pinTolerating,
		},
		{
			name: "four nodes, hostname pin on a CPU node, GPU node tainted", selector: map[string]string{"kubernetes.io/hostname": "cpu-1"}, taints: []corev1.Taint{gpuTaint},
			want: "the snapshot operator can run only on cpu-1, not the GPU node (gpu-1); " + pinTolerating,
		},
		{name: "four nodes, operator not pinned", want: "the snapshot operator can be scheduled on 4 nodes, not only the GPU node (gpu-1); pin it to the GPU node"},
		{name: "four nodes, hostname pin on the GPU node", selector: map[string]string{"kubernetes.io/hostname": "gpu-1"}},
		{name: "four nodes, nodeSelector on the GPU label", selector: map[string]string{"nvidia.com/gpu.present": "true"}},
		{name: "four nodes, hostname pin on a CPU node", selector: map[string]string{"kubernetes.io/hostname": "cpu-1"}, want: "the snapshot operator can run only on cpu-1, not the GPU node (gpu-1)"},
		{name: "a selector that also matches a CPU node", selector: map[string]string{"pool": "shared"}, want: "the snapshot operator can be scheduled on 2 nodes, not only the GPU node (gpu-1)"},
		{name: "a selector that matches no node", selector: map[string]string{"pool": "gpu"}, want: "node selector and required node affinity match no node"},
		{
			name: "required node affinity pins the GPU node by name",
			affinity: required(corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{
				{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"gpu-1"}},
			}}),
		},
		{
			name:     "selector and required node affinity together narrow to the GPU node",
			selector: map[string]string{"pool": "shared"},
			affinity: required(corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: "nvidia.com/gpu.present", Operator: corev1.NodeSelectorOpExists},
			}}),
		},
		{
			name: "required node affinity that cannot be evaluated",
			affinity: required(corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: "pool", Operator: "Near", Values: []string{"gpu"}},
			}}),
			want: "the snapshot operator's required node affinity could not be evaluated, so where it can run is unknown",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := readySnapshotCluster()
			c.claim = snapshotClaim(corev1.ClaimBound, corev1.ReadWriteOnce)
			c.nodes = []corev1.Node{snapshotGPUNode("gpu-1", "6.12.115-140.210.amzn2023.x86_64", "containerd://2.3.7", map[string]string{"pool": "shared"})}
			c.nodes[0].Spec.Taints = tt.taints
			c.nodes[0].Spec.Unschedulable = tt.unschedulable
			if !tt.onlyNode {
				c.extraNodes = cpuNodes
			}
			c.snapshotOperator = snapshotOperator("snapshot-operator", "snapshot-pvc", tt.selector)
			c.snapshotOperator.Spec.Template.Spec.Affinity = tt.affinity
			c.snapshotOperator.Spec.Template.Spec.Tolerations = tt.tolerations
			err := checkSnapshotRequirements(snapshotContext(true, c.objects()))
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("checkSnapshotRequirements() = %v, want nil", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Fatalf("checkSnapshotRequirements() = %v, want an error containing %q", err, tt.want)
			case tt.notWant != "" && strings.Contains(err.Error(), tt.notWant):
				t.Fatalf("checkSnapshotRequirements() = %v, want no %q in it", err, tt.notWant)
			}
		})
	}
}

// TestCheckSnapshotRequirements_ReadWriteOnceWhenTheNodesAreNotKnown: a
// ReadWriteOnce claim is accepted only on evidence that the agent and the
// operator share the only GPU node. With no GPU node, GPU nodes that cannot be
// listed, or a node list that is refused, checkpoint-store fails and says why,
// and a refused read keeps its code.
func TestCheckSnapshotRequirements_ReadWriteOnceWhenTheNodesAreNotKnown(t *testing.T) {
	t.Parallel()

	const rwo = "checkpoint-store: claim snapshot/snapshot-pvc is ReadWriteOnce, which works only when the agent and the operator share one node, and "
	denied := apierrors.NewForbidden(corev1.Resource("nodes"), "", stderrors.New("RBAC: access denied"))
	tests := []struct {
		name     string
		noGPU    bool
		failList func(labelSelector bool) bool // which node lists are refused
		want     string
		wantCode errors.ErrorCode
	}{
		{
			name:     "no GPU node",
			noGPU:    true,
			want:     rwo + "no node carries nvidia.com/gpu.present=true, so whether the agent and the operator share one was not evaluated",
			wantCode: errors.ErrCodeInternal,
		},
		{
			name:     "GPU nodes cannot be listed",
			failList: func(bool) bool { return true },
			want:     rwo + "the GPU nodes could not be listed, so whether the agent and the operator share a node is unknown",
			wantCode: errors.ErrCodeUnauthorized,
		},
		{
			name:     "the unfiltered node list is denied",
			failList: func(labelSelector bool) bool { return !labelSelector },
			want:     rwo + "could not list the nodes to see where the snapshot operator can run",
			wantCode: errors.ErrCodeUnauthorized,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := readySnapshotCluster()
			c.claim = snapshotClaim(corev1.ClaimBound, corev1.ReadWriteOnce)
			if tt.noGPU {
				c.nodes = nil
			}
			ctx := snapshotContext(true, c.objects())
			if tt.failList != nil {
				client, ok := ctx.Clientset.(*k8sfake.Clientset)
				if !ok {
					t.Fatalf("clientset is %T, want the fake", ctx.Clientset)
				}
				client.PrependReactor("list", "nodes", func(action k8stesting.Action) (bool, runtime.Object, error) {
					list, isList := action.(k8stesting.ListAction)
					if isList && tt.failList(!list.GetListRestrictions().Labels.Empty()) {
						return true, nil, denied
					}
					return false, nil, nil
				})
			}

			err := checkSnapshotRequirements(ctx)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("checkSnapshotRequirements() = %v, want an error containing %q", err, tt.want)
			}
			if got := errorstest.ReportedCode(err); got != tt.wantCode {
				t.Errorf("error code = %s, want %s (error: %v)", got, tt.wantCode, err)
			}
		})
	}
}

// TestCheckSnapshotRequirements_ReportsEachRequirement pins the PASS and FAIL
// line printed for every requirement, the only record of what a passing
// requirement verified.
// Not parallel: captureStdout swaps os.Stdout.
func TestCheckSnapshotRequirements_ReportsEachRequirement(t *testing.T) {
	c := readySnapshotCluster()
	c.nodes = []corev1.Node{snapshotGPUNode("gpu-1", "5.4.0-1045-aws", "containerd://2.3.7", nil)}
	c.namespace = map[string]string{snapshotPodSecurityLabel: snapshotPrivilegedLevel}

	out, err := captureStdout(t, func() error {
		return checkSnapshotRequirements(snapshotContext(true, c.objects()))
	})
	if err == nil {
		t.Fatal("checkSnapshotRequirements() = nil, want the kernel failure")
	}
	want := []string{
		"PASS gpu-nodes: 1 GPU node(s)",
		`FAIL kernel: gpu-1 runs "5.4.0-1045-aws"; Snapshot needs >= 5.13`,
		"PASS container-runtime: every GPU node runs containerd",
		"PASS driver: every GPU node reports driver 580 or newer",
		"PASS mig: no GPU node has MIG enabled",
		"PASS gpu-operator: GPU Operator v26.7.2 meets >= v26.3.0",
		"PASS checkpoint-store: claim snapshot/snapshot-pvc is bound and ReadWriteMany",
		"PASS privileged-namespace: namespace snapshot enforces the privileged Pod Security level",
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if !slices.Equal(lines, want) {
		t.Errorf("report lines =\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

// TestCheckSnapshotRequirements_NoGPUNodeSkipsTheNodeRequirements: with no GPU
// node, gpu-nodes fails and says the four node requirements were not
// evaluated, and no empty line is printed for them.
func TestCheckSnapshotRequirements_NoGPUNodeSkipsTheNodeRequirements(t *testing.T) {
	c := readySnapshotCluster()
	c.nodes = nil
	c.namespace = map[string]string{snapshotPodSecurityLabel: snapshotPrivilegedLevel}

	out, err := captureStdout(t, func() error {
		return checkSnapshotRequirements(snapshotContext(true, c.objects()))
	})
	if err == nil {
		t.Fatal("checkSnapshotRequirements() = nil, want the gpu-nodes failure")
	}
	want := []string{
		"FAIL gpu-nodes: no node carries nvidia.com/gpu.present=true, so the node requirements " +
			"(kernel, container-runtime, driver, mig) were not evaluated; Snapshot's agent runs only on GPU nodes",
		"PASS gpu-operator: GPU Operator v26.7.2 meets >= v26.3.0",
		"PASS checkpoint-store: claim snapshot/snapshot-pvc is bound and ReadWriteMany",
		"PASS privileged-namespace: namespace snapshot enforces the privileged Pod Security level",
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if !slices.Equal(lines, want) {
		t.Errorf("report lines =\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
}

// TestCheckSnapshotRequirements_RawBlockClaimIsRejected: Snapshot mounts the
// checkpoint claim as a filesystem, so an explicit Block volume mode fails
// whatever the access mode; an omitted or Filesystem mode is fine.
func TestCheckSnapshotRequirements_RawBlockClaimIsRejected(t *testing.T) {
	t.Parallel()

	block, filesystem := corev1.PersistentVolumeBlock, corev1.PersistentVolumeFilesystem
	tests := []struct {
		name string
		mode *corev1.PersistentVolumeMode
		want string
	}{
		{name: "Block", mode: &block, want: "volumeMode Block"},
		{name: "Filesystem", mode: &filesystem},
		{name: "omitted"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := readySnapshotCluster()
			c.claim.Spec.VolumeMode = tt.mode
			err := checkSnapshotRequirements(snapshotContext(true, c.objects()))
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("checkSnapshotRequirements() = %v, want nil", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Fatalf("checkSnapshotRequirements() = %v, want an error containing %q", err, tt.want)
			}
		})
	}
}

// TestCheckSnapshotRequirements_NodeListFailureStillReportsIndependentRequirements:
// when the GPU nodes cannot be listed, the GPU Operator, the claim and the
// namespace are still evaluated and reported, so one run lists what it can.
func TestCheckSnapshotRequirements_NodeListFailureStillReportsIndependentRequirements(t *testing.T) {
	t.Parallel()

	c := readySnapshotCluster()
	c.operator = "v25.3.4" // below the floor, independent of the nodes
	c.namespace = map[string]string{snapshotPodSecurityLabel: "baseline"}
	ctx := snapshotContext(true, c.objects())
	client, ok := ctx.Clientset.(*k8sfake.Clientset)
	if !ok {
		t.Fatalf("clientset is %T, want the fake", ctx.Clientset)
	}
	client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(corev1.Resource("nodes"), "x", stderrors.New("RBAC: access denied"))
	})

	err := checkSnapshotRequirements(ctx)
	if err == nil {
		t.Fatal("checkSnapshotRequirements() = nil, want a failure")
	}
	for _, want := range []string{"gpu-nodes: could not list GPU nodes", "gpu-operator: GPU Operator v25.3.4", "privileged-namespace: "} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should contain %q", err, want)
		}
	}
	if got := errorstest.ReportedCode(err); got != errors.ErrCodeUnauthorized {
		t.Errorf("error code = %s, want %s", got, errors.ErrCodeUnauthorized)
	}
}

// admissionProbe records the pod creates a context's clientset receives and
// answers them without storing anything, so a test sees exactly what the check
// asked the API server to admit.
type admissionProbe struct {
	creates []k8stesting.CreateActionImpl
}

func (p *admissionProbe) install(t *testing.T, ctx *validators.Context, denial error) {
	t.Helper()
	client, ok := ctx.Clientset.(*k8sfake.Clientset)
	if !ok {
		t.Fatalf("clientset is %T, want the fake", ctx.Clientset)
	}
	client.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		create, isCreate := action.(k8stesting.CreateActionImpl)
		if !isCreate {
			t.Fatalf("action is %T, want a create", action)
		}
		p.creates = append(p.creates, create)
		return true, create.GetObject(), denial
	})
}

func hasOnePrivilegedContainer(pod *corev1.Pod) bool {
	if len(pod.Spec.Containers) != 1 {
		return false
	}
	sc := pod.Spec.Containers[0].SecurityContext

	return sc != nil && sc.Privileged != nil && *sc.Privileged
}

// TestCheckSnapshotRequirements_NamespaceWithoutAPodSecurityLabelIsAskedToAdmit:
// with no enforce label the cluster's Pod Security default applies, so the check
// asks the API server, as a dry run, rather than reading the absence as consent.
func TestCheckSnapshotRequirements_NamespaceWithoutAPodSecurityLabelIsAskedToAdmit(t *testing.T) {
	t.Parallel()

	denial := apierrors.NewForbidden(corev1.Resource("pods"), "aicr-snapshot-admission-probe-",
		stderrors.New(`violates PodSecurity "restricted:latest": privileged (container "probe" must not set securityContext.privileged=true)`))
	tests := []struct {
		name    string
		labels  map[string]string
		denial  error
		wantOK  bool
		wantAsk bool   // whether the API server is asked at all
		want    string // error text, when the check fails
	}{
		{name: "no label, privileged pod admitted", labels: map[string]string{}, wantOK: true, wantAsk: true},
		{name: "no label, a restricted default refuses it", labels: map[string]string{}, denial: denial, wantAsk: true, want: `violates PodSecurity "restricted:latest"`},
		{name: "enforce privileged is not asked", labels: map[string]string{snapshotPodSecurityLabel: "privileged"}, wantOK: true},
		{name: "enforce baseline fails without asking", labels: map[string]string{snapshotPodSecurityLabel: "baseline"}, want: `enforces the "baseline" Pod Security level`},
		{name: "enforce restricted fails without asking", labels: map[string]string{snapshotPodSecurityLabel: "restricted"}, want: `enforces the "restricted" Pod Security level`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := readySnapshotCluster()
			c.namespace = tt.labels
			ctx := snapshotContext(true, c.objects())
			probe := &admissionProbe{}
			probe.install(t, ctx, tt.denial)

			err := checkSnapshotRequirements(ctx)
			switch {
			case tt.wantOK && err != nil:
				t.Fatalf("checkSnapshotRequirements() = %v, want nil", err)
			case !tt.wantOK && (err == nil || !strings.Contains(err.Error(), "privileged-namespace: ") || !strings.Contains(err.Error(), tt.want)):
				t.Fatalf("checkSnapshotRequirements() = %v, want a privileged-namespace failure containing %q", err, tt.want)
			}
			if asked := len(probe.creates) > 0; asked != tt.wantAsk {
				t.Fatalf("API server asked to admit a pod = %v, want %v", asked, tt.wantAsk)
			}
			if !tt.wantAsk {
				return
			}
			if len(probe.creates) != 1 {
				t.Fatalf("pod creates = %d, want 1", len(probe.creates))
			}
			create := probe.creates[0]
			if got := create.CreateOptions.DryRun; len(got) != 1 || got[0] != metav1.DryRunAll {
				t.Errorf("create options dry run = %v, want [%s]: the probe pod must never be stored", got, metav1.DryRunAll)
			}
			pod, ok := create.GetObject().(*corev1.Pod)
			if !ok || create.GetNamespace() != "snapshot" {
				t.Fatalf("probe is %T in namespace %q, want a pod in the snapshot namespace", create.GetObject(), create.GetNamespace())
			}
			// The fake client answers before name validation; a real API server
			// rejects a pod with neither name nor generateName, dry run or not.
			if pod.GenerateName != snapshotProbePodPrefix || pod.Name != "" {
				t.Errorf("probe pod name/generateName = %q/%q, want \"\"/%q", pod.Name, pod.GenerateName, snapshotProbePodPrefix)
			}
			if !hasOnePrivilegedContainer(pod) {
				t.Errorf("probe pod = %+v, want one privileged container, the shape of Snapshot's node agent", pod.Spec)
			}
			if !pod.Spec.HostPID || !pod.Spec.HostIPC || !pod.Spec.HostNetwork {
				t.Errorf("probe pod hostPID/hostIPC/hostNetwork = %v/%v/%v, want all true like the node agent",
					pod.Spec.HostPID, pod.Spec.HostIPC, pod.Spec.HostNetwork)
			}
			hostPaths := map[string]bool{}
			for _, v := range pod.Spec.Volumes {
				if v.HostPath != nil {
					hostPaths[v.HostPath.Path] = true
				}
			}
			for _, want := range append(slices.Clone(snapshotAgentHostPaths), snapshotRuntimeHostPaths["containerd"]...) {
				if !hostPaths[want] {
					t.Errorf("probe pod has no hostPath volume for %s, which the node agent mounts", want)
				}
			}
			res := pod.Spec.Containers[0].Resources
			if res.Requests.Cpu().IsZero() || res.Requests.Memory().IsZero() || res.Limits.Cpu().IsZero() || res.Limits.Memory().IsZero() {
				t.Errorf("probe resources = %+v, want cpu and memory requests and limits so a ResourceQuota does not refuse the dry run", res)
			}
		})
	}
}

// TestCheckSnapshotRequirements_ForbiddenReadsAreUnauthorized: a denied read of a
// declared prerequisite names RBAC (UNAUTHORIZED), not an internal fault, and a
// timeout stays a timeout. The code survives the aggregation over all the
// requirements.
func TestCheckSnapshotRequirements_ForbiddenReadsAreUnauthorized(t *testing.T) {
	t.Parallel()

	forbidden := func(resource string) error {
		return apierrors.NewForbidden(corev1.Resource(resource), "x", stderrors.New("RBAC: access denied"))
	}
	const (
		operatorUnknown    = "checkpoint-store: could not list the Deployments in snapshot, so the snapshot operator and the checkpoint claim it mounts are unknown"
		gpuOperatorUnknown = "gpu-operator: could not detect the GPU Operator version"
	)
	tests := []struct {
		name      string
		resource  string
		namespace string // when set, only reads in this namespace fail
		err       error
		want      errors.ErrorCode
		detail    string // when set, the error must contain it
	}{
		{name: "nodes forbidden", resource: "nodes", err: forbidden("nodes"), want: errors.ErrCodeUnauthorized},
		{name: "claim forbidden", resource: "persistentvolumeclaims", err: forbidden("persistentvolumeclaims"), want: errors.ErrCodeUnauthorized},
		{name: "namespace forbidden", resource: "namespaces", err: forbidden("namespaces"), want: errors.ErrCodeUnauthorized},
		{name: "nodes unauthorized", resource: "nodes", err: apierrors.NewUnauthorized("token expired"), want: errors.ErrCodeUnauthorized},
		{name: "claim read times out", resource: "persistentvolumeclaims", err: apierrors.NewTimeoutError("slow", 1), want: errors.ErrCodeTimeout},
		{name: "claim read fails", resource: "persistentvolumeclaims", err: apierrors.NewInternalError(stderrors.New("boom")), want: errors.ErrCodeInternal},
		// Only the Snapshot namespace fails, so the GPU Operator reads succeed
		// and the code comes from checkpoint-store alone. The default claim,
		// bound ReadWriteMany here, must not stand in for the unknown one.
		{name: "operator deployment forbidden", resource: "deployments", namespace: "snapshot", err: forbidden("deployments"), want: errors.ErrCodeUnauthorized, detail: operatorUnknown},
		{name: "operator deployment read times out", resource: "deployments", namespace: "snapshot", err: apierrors.NewTimeoutError("slow", 1), want: errors.ErrCodeTimeout, detail: operatorUnknown},
		{name: "claim read unavailable", resource: "persistentvolumeclaims", err: apierrors.NewServiceUnavailable("try again later"), want: errors.ErrCodeUnavailable},
		// A connection to the API server that is refused, reset or lost is
		// SERVICE_UNAVAILABLE as a 503 is, not INTERNAL.
		{name: "claim read connection refused", resource: "persistentvolumeclaims", err: connectionError("dial", "connect", syscall.ECONNREFUSED), want: errors.ErrCodeUnavailable},
		{name: "claim read connection reset", resource: "persistentvolumeclaims", err: connectionError("read", "read", syscall.ECONNRESET), want: errors.ErrCodeUnavailable},
		{name: "claim read HTTP/2 connection lost", resource: "persistentvolumeclaims", err: &url.Error{Op: "Get", URL: "https://10.0.0.1/api", Err: stderrors.New("http2: client connection lost")}, want: errors.ErrCodeUnavailable},
		// Only the GPU Operator's namespace fails; its later namespaces answer
		// NotFound, which must not replace the denied or timed-out read.
		{name: "GPU Operator deployment forbidden", resource: "deployments", namespace: "gpu-operator", err: forbidden("deployments"), want: errors.ErrCodeUnauthorized, detail: gpuOperatorUnknown},
		{name: "GPU Operator deployment read times out", resource: "deployments", namespace: "gpu-operator", err: apierrors.NewTimeoutError("slow", 1), want: errors.ErrCodeTimeout, detail: gpuOperatorUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			ctx := snapshotContext(true, readySnapshotCluster().objects())
			client, ok := ctx.Clientset.(*k8sfake.Clientset)
			if !ok {
				t.Fatalf("clientset is %T, want the fake", ctx.Clientset)
			}
			client.PrependReactor("*", tt.resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
				if tt.namespace != "" && action.GetNamespace() != tt.namespace {
					return false, nil, nil
				}
				return true, nil, tt.err
			})

			err := checkSnapshotRequirements(ctx)
			if err == nil {
				t.Fatal("checkSnapshotRequirements() = nil, want a failure when a read is refused")
			}
			if got := errorstest.ReportedCode(err); got != tt.want {
				t.Errorf("error code = %s, want %s (error: %v)", got, tt.want, err)
			}
			if tt.detail != "" && !strings.Contains(err.Error(), tt.detail) {
				t.Errorf("error %q should contain %q", err, tt.detail)
			}
			if tt.namespace == "snapshot" && strings.Contains(err.Error(), "gpu-operator: could not") {
				t.Errorf("error %q: the GPU Operator read must not fail when only %s is refused", err, tt.namespace)
			}
			if tt.namespace == "gpu-operator" && strings.Contains(err.Error(), "checkpoint-store: ") {
				t.Errorf("error %q: checkpoint-store must not fail when only %s is refused", err, tt.namespace)
			}
		})
	}
}

// connectionError is the error client-go returns when the connection to the
// API server fails in op: a dial refused, or a read reset.
func connectionError(op, syscallName string, errno syscall.Errno) error {
	return &url.Error{Op: "Get", URL: "https://10.0.0.1/api",
		Err: &net.OpError{Op: op, Net: "tcp", Err: os.NewSyscallError(syscallName, errno)}}
}

// TestCheckSnapshotRequirements_AdmissionDryRunErrors: only a Pod Security
// refusal gets the relabel advice. An exhausted ResourceQuota or a LimitRange
// also answers Forbidden, and a webhook or policy denial may carry any code;
// those are refusals the label does not fix, reported with their message. A
// timeout, a failing webhook or an
// unavailable API server received no admission decision, so the failure
// carries the error's code and no advice.
func TestCheckSnapshotRequirements_AdmissionDryRunErrors(t *testing.T) {
	t.Parallel()

	const (
		refused    = "for a reason other than Pod Security, so the label would not fix it"
		notJudged  = "admission could not be evaluated"
		webhook403 = `admission webhook "validation.gatekeeper.sh" denied the request: [privileged-containers] privileged container is not allowed: probe`
	)
	tests := []struct {
		name      string
		denial    error
		want      errors.ErrorCode
		wantLabel bool   // whether the error advises labeling the namespace privileged
		wantText  string // text the error must contain when it gives no label advice
	}{
		{
			name:      "Pod Security refuses",
			denial:    apierrors.NewForbidden(corev1.Resource("pods"), "probe", stderrors.New(`violates PodSecurity "baseline:latest"`)),
			want:      errors.ErrCodeInternal,
			wantLabel: true,
		},
		{
			name:     "a policy webhook refuses with 403",
			denial:   apierrors.NewForbidden(corev1.Resource("pods"), "probe", stderrors.New(webhook403)),
			want:     errors.ErrCodeInternal,
			wantText: refused + `: pods "probe" is forbidden: ` + webhook403,
		},
		{
			name: "a policy webhook refuses with no code (400)",
			denial: &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: http.StatusBadRequest,
				Message: `admission webhook "validate.kyverno.svc-fail" denied the request: privileged containers are not allowed`}},
			want:     errors.ErrCodeInternal,
			wantText: refused + `: admission webhook "validate.kyverno.svc-fail" denied the request`,
		},
		{
			name: "a ValidatingAdmissionPolicy refuses (422)",
			denial: &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: http.StatusUnprocessableEntity,
				Reason: metav1.StatusReasonInvalid, Message: "ValidatingAdmissionPolicy 'no-privileged' with binding 'all' denied request: privileged is not allowed"}},
			want:     errors.ErrCodeInternal,
			wantText: refused + ": ValidatingAdmissionPolicy 'no-privileged' with binding 'all' denied request",
		},
		{name: "an invalid request that no policy denied", denial: apierrors.NewBadRequest("the server rejected our request"),
			want: errors.ErrCodeInternal, wantText: notJudged},
		{
			name:     "an exhausted ResourceQuota refuses",
			denial:   apierrors.NewForbidden(corev1.Resource("pods"), "probe", stderrors.New("exceeded quota: pods, requested: pods=1, used: pods=10, limited: pods=10")),
			want:     errors.ErrCodeInternal,
			wantText: refused,
		},
		{name: "dry run times out", denial: apierrors.NewTimeoutError("slow", 1), want: errors.ErrCodeTimeout, wantText: notJudged},
		{name: "admission webhook call fails", denial: apierrors.NewInternalError(stderrors.New(`failed calling webhook "policy.example.com"`)), want: errors.ErrCodeInternal, wantText: notJudged},
		{name: "API server unavailable", denial: apierrors.NewServiceUnavailable("try again later"), want: errors.ErrCodeUnavailable, wantText: notJudged},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := readySnapshotCluster()
			c.namespace = map[string]string{}
			ctx := snapshotContext(true, c.objects())
			probe := &admissionProbe{}
			probe.install(t, ctx, tt.denial)

			err := checkSnapshotRequirements(ctx)
			if err == nil || !strings.Contains(err.Error(), "privileged-namespace: ") {
				t.Fatalf("checkSnapshotRequirements() = %v, want a privileged-namespace failure", err)
			}
			if got := errorstest.ReportedCode(err); got != tt.want {
				t.Errorf("error code = %s, want %s (error: %v)", got, tt.want, err)
			}
			if got := strings.Contains(err.Error(), "label the namespace pod-security.kubernetes.io/enforce=privileged"); got != tt.wantLabel {
				t.Errorf("error %q advises labeling the namespace = %v, want %v", err, got, tt.wantLabel)
			}
			if !tt.wantLabel && !strings.Contains(err.Error(), tt.wantText) {
				t.Errorf("error %q should contain %q", err, tt.wantText)
			}
		})
	}
}

// TestCheckSnapshotRequirements_ProbeMountsTheGPUNodesRuntime: the probe mounts
// the runtime directories the agent mounts on the GPU nodes' runtime, so a
// hostPath policy judges the same paths as for the agent. With no runtime known
// it mounts containerd's, the chart's default.
func TestCheckSnapshotRequirements_ProbeMountsTheGPUNodesRuntime(t *testing.T) {
	t.Parallel()

	containerd := []string{"/run/containerd", "/var/lib/containerd"}
	crio := []string{"/var/run/crio", "/var/lib/containers"}
	tests := []struct {
		name      string
		runtime   string
		listFails bool
		want      []string
		reject    []string
	}{
		{name: "containerd", runtime: "containerd://2.3.7", want: containerd, reject: crio},
		{name: "CRI-O", runtime: "cri-o://1.30.1", want: crio, reject: containerd},
		{name: "GPU nodes cannot be listed", listFails: true, want: containerd, reject: crio},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := readySnapshotCluster()
			c.namespace = map[string]string{}
			if tt.runtime != "" {
				c.nodes = []corev1.Node{snapshotGPUNode("gpu-1", "6.12.1", tt.runtime, nil)}
			}
			ctx := snapshotContext(true, c.objects())
			if tt.listFails {
				client, ok := ctx.Clientset.(*k8sfake.Clientset)
				if !ok {
					t.Fatalf("clientset is %T, want the fake", ctx.Clientset)
				}
				client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(corev1.Resource("nodes"), "", stderrors.New("RBAC: access denied"))
				})
			}
			probe := &admissionProbe{}
			probe.install(t, ctx, nil)

			_ = checkSnapshotRequirements(ctx)
			if len(probe.creates) != 1 {
				t.Fatalf("probe creates = %d, want 1", len(probe.creates))
			}
			pod, ok := probe.creates[0].GetObject().(*corev1.Pod)
			if !ok {
				t.Fatalf("probe object is %T, want a pod", probe.creates[0].GetObject())
			}
			hostPaths := map[string]bool{}
			for _, v := range pod.Spec.Volumes {
				if v.HostPath != nil {
					hostPaths[v.HostPath.Path] = true
				}
			}
			for _, path := range append(slices.Clone(snapshotAgentHostPaths), tt.want...) {
				if !hostPaths[path] {
					t.Errorf("probe pod has no hostPath volume for %s", path)
				}
			}
			for _, path := range tt.reject {
				if hostPaths[path] {
					t.Errorf("probe pod mounts %s, which the agent does not mount on this runtime", path)
				}
			}
		})
	}
}

// TestSnapshotFailureCode: a denied read wins over a timeout, which wins over a
// plain unmet requirement.
func TestSnapshotFailureCode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		failed []snapshotRequirement
		want   errors.ErrorCode
	}{
		{name: "unmet requirements only", failed: []snapshotRequirement{{name: "kernel"}}, want: errors.ErrCodeInternal},
		{name: "a timeout", failed: []snapshotRequirement{{name: "kernel"}, {name: "claim", code: errors.ErrCodeTimeout}}, want: errors.ErrCodeTimeout},
		{name: "a denial after a timeout", failed: []snapshotRequirement{{code: errors.ErrCodeTimeout}, {code: errors.ErrCodeUnauthorized}}, want: errors.ErrCodeUnauthorized},
		{name: "a denial before a timeout", failed: []snapshotRequirement{{code: errors.ErrCodeUnauthorized}, {code: errors.ErrCodeTimeout}}, want: errors.ErrCodeUnauthorized},
		{name: "an unavailable API server", failed: []snapshotRequirement{{name: "kernel"}, {code: errors.ErrCodeUnavailable}}, want: errors.ErrCodeUnavailable},
		{name: "a timeout after an unavailable API server", failed: []snapshotRequirement{{code: errors.ErrCodeUnavailable}, {code: errors.ErrCodeTimeout}}, want: errors.ErrCodeTimeout},
		{name: "an unavailable API server after a denial", failed: []snapshotRequirement{{code: errors.ErrCodeUnauthorized}, {code: errors.ErrCodeUnavailable}}, want: errors.ErrCodeUnauthorized},
	}
	for _, tt := range tests {
		if got := snapshotFailureCode(tt.failed); got != tt.want {
			t.Errorf("%s: snapshotFailureCode() = %s, want %s", tt.name, got, tt.want)
		}
	}
}

// TestCheckSnapshotRequirements_ReadWriteOnceComparesTheHostnameLabel: the
// operator's nodeSelector names a kubernetes.io/hostname value, which need not
// equal the node name, so the pinning advice names the label's value, or the
// node name when the node has no hostname label.
func TestCheckSnapshotRequirements_ReadWriteOnceComparesTheHostnameLabel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		selector string
		noLabel  bool // the GPU node has no kubernetes.io/hostname label
		want     string
	}{
		{name: "selector matches the hostname label", selector: "gpu-1"},
		{
			name: "selector names the node, not its label", selector: "gpu-1.example",
			want: "node selector and required node affinity match no node; pin it to the GPU node (operator.nodeSelector kubernetes.io/hostname=gpu-1) or use a ReadWriteMany claim",
		},
		{
			name: "no hostname label, the advice names the node", selector: "gpu-1", noLabel: true,
			want: "node selector and required node affinity match no node; pin it to the GPU node (operator.nodeSelector kubernetes.io/hostname=gpu-1.example) or use a ReadWriteMany claim",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := readySnapshotCluster()
			c.claim = snapshotClaim(corev1.ClaimBound, corev1.ReadWriteOnce)
			c.nodes = []corev1.Node{snapshotGPUNode("gpu-1.example", "6.12.115-140.210.amzn2023.x86_64", "containerd://2.3.7",
				map[string]string{"kubernetes.io/hostname": "gpu-1"})}
			if tt.noLabel {
				delete(c.nodes[0].Labels, "kubernetes.io/hostname")
			}
			c.extraNodes = []corev1.Node{snapshotCPUNode("cpu-1", nil)}
			c.snapshotOperator = snapshotOperator("snapshot-operator", "snapshot-pvc", map[string]string{"kubernetes.io/hostname": tt.selector})

			err := checkSnapshotRequirements(snapshotContext(true, c.objects()))
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("checkSnapshotRequirements() = %v, want nil", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Fatalf("checkSnapshotRequirements() = %v, want an error containing %q", err, tt.want)
			}
		})
	}
}

// TestCheckSnapshotRequirements_AdmissionProbeRunsAsTheAgentServiceAccount: a
// policy may admit privileged pods for the agent's service account only, so the
// probe uses the deployed agent's account, and the namespace default before the
// install.
func TestCheckSnapshotRequirements_AdmissionProbeRunsAsTheAgentServiceAccount(t *testing.T) {
	t.Parallel()

	agent := func(name, sa string, labels map[string]string) *appsv1.DaemonSet {
		return &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "snapshot", Labels: labels},
			Spec:       appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{ServiceAccountName: sa}}},
		}
	}
	chartLabels := map[string]string{"app.kubernetes.io/component": "snapshot-agent"}
	tests := []struct {
		name    string
		objects []runtime.Object
		wantSA  string
	}{
		{name: "agent deployed", objects: []runtime.Object{agent("snapshot-agent", "snapshot-agent-sa", chartLabels)}, wantSA: "snapshot-agent-sa"},
		{name: "agent under another release name", objects: []runtime.Object{agent("snapshot-snapshot-agent", "snapshot-snapshot", chartLabels)}, wantSA: "snapshot-snapshot"},
		{name: "a DaemonSet named like the agent without the chart's component label", objects: []runtime.Object{agent("other-agent", "other-sa", nil)}, wantSA: ""},
		{name: "no agent DaemonSet", wantSA: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := readySnapshotCluster()
			c.namespace = map[string]string{}
			ctx := snapshotContext(true, append(c.objects(), tt.objects...))
			probe := &admissionProbe{}
			probe.install(t, ctx, nil)

			if err := checkSnapshotRequirements(ctx); err != nil {
				t.Fatalf("checkSnapshotRequirements() = %v, want nil", err)
			}
			if len(probe.creates) != 1 {
				t.Fatalf("probe creates = %d, want 1", len(probe.creates))
			}
			pod, ok := probe.creates[0].GetObject().(*corev1.Pod)
			if !ok {
				t.Fatalf("probe object is %T, want a pod", probe.creates[0].GetObject())
			}
			if got := pod.Spec.ServiceAccountName; got != tt.wantSA {
				t.Errorf("probe service account = %q, want %q", got, tt.wantSA)
			}
		})
	}
}

// TestCheckSnapshotRequirements_AgentDaemonSetReadFailureIsNotHidden: when the
// agent's service account cannot be read, the probe must not silently run as
// "default"; the requirement fails with the read's code.
func TestCheckSnapshotRequirements_AgentDaemonSetReadFailureIsNotHidden(t *testing.T) {
	t.Parallel()

	c := readySnapshotCluster()
	c.namespace = map[string]string{}
	ctx := snapshotContext(true, c.objects())
	client, ok := ctx.Clientset.(*k8sfake.Clientset)
	if !ok {
		t.Fatalf("clientset is %T, want the fake", ctx.Clientset)
	}
	client.PrependReactor("list", "daemonsets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(corev1.Resource("daemonsets"), "x", stderrors.New("RBAC: access denied"))
	})
	probe := &admissionProbe{}
	probe.install(t, ctx, nil)

	err := checkSnapshotRequirements(ctx)
	if err == nil || !strings.Contains(err.Error(), "could not read the snapshot agent DaemonSet") {
		t.Fatalf("checkSnapshotRequirements() = %v, want a failure naming the DaemonSet read", err)
	}
	if got := errorstest.ReportedCode(err); got != errors.ErrCodeUnauthorized {
		t.Errorf("error code = %s, want %s", got, errors.ErrCodeUnauthorized)
	}
	if len(probe.creates) != 0 {
		t.Errorf("probe creates = %d, want 0: the probe must not run as an unverified account", len(probe.creates))
	}
}

// TestCheckSnapshotRequirements_OperatorNeedsTheSuffixAndTheLabel: the operator
// is the Deployment with both the -operator name suffix and the chart's
// component label, so another workload's Deployment that carries only one of
// them is not read as Snapshot's.
func TestCheckSnapshotRequirements_OperatorNeedsTheSuffixAndTheLabel(t *testing.T) {
	t.Parallel()

	const notFound = "checkpoint-store: no snapshot operator Deployment"
	noLabel := snapshotOperator("snapshot-operator", "snapshot-pvc", nil)
	noLabel.Labels = map[string]string{"app.kubernetes.io/name": "snapshot"}
	tests := []struct {
		name   string
		deploy *appsv1.Deployment
		want   string // empty means the check passes
	}{
		{name: "suffix and label", deploy: snapshotOperator("snapshot-operator", "snapshot-pvc", nil)},
		{name: "label without the -operator suffix", deploy: snapshotOperator("snapshot-controller", "snapshot-pvc", nil), want: notFound},
		{name: "suffix without the component label", deploy: noLabel, want: notFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := readySnapshotCluster()
			c.snapshotOperator = tt.deploy

			err := checkSnapshotRequirements(snapshotContext(true, c.objects()))
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("checkSnapshotRequirements() = %v, want nil", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Fatalf("checkSnapshotRequirements() = %v, want an error containing %q", err, tt.want)
			}
		})
	}
}

// TestCheckSnapshotRequirements_PendingClaimAdviceFollowsItsAccessMode: a claim
// that is not bound gets advice for the access mode it asks for, so a
// ReadWriteOnce claim is not told it needs ReadWriteMany.
func TestCheckSnapshotRequirements_PendingClaimAdviceFollowsItsAccessMode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		modes   []corev1.PersistentVolumeAccessMode
		want    string
		notWant string
	}{
		{name: "ReadWriteMany", modes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			want: "claim snapshot/snapshot-pvc is Pending; it asks for ReadWriteMany and needs a storage class that supports it"},
		{name: "ReadWriteOnce", modes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			want: "claim snapshot/snapshot-pvc is Pending; check that its storage class can provision a ReadWriteOnce volume", notWant: "ReadWriteMany"},
		{name: "no access mode", want: "claim snapshot/snapshot-pvc is Pending; it names no access mode", notWant: "ReadWriteMany"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := readySnapshotCluster()
			c.claim = snapshotClaim(corev1.ClaimPending, tt.modes...)

			err := checkSnapshotRequirements(snapshotContext(true, c.objects()))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("checkSnapshotRequirements() = %v, want an error containing %q", err, tt.want)
			}
			if tt.notWant != "" && strings.Contains(err.Error(), tt.notWant) {
				t.Errorf("error %q should not mention %s", err, tt.notWant)
			}
		})
	}
}

// snapshotAgentSet is the node agent DaemonSet as the chart renders it, with the
// status the DaemonSet controller reports: a pod on current of the desired nodes.
func snapshotAgentSet(desired, current int32) *appsv1.DaemonSet {
	return &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Name: "snapshot-agent", Namespace: "snapshot", UID: "agent-uid",
			Labels: map[string]string{"app.kubernetes.io/component": "snapshot-agent"}},
		Spec:   appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{ServiceAccountName: "snapshot-agent"}}},
		Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: desired, CurrentNumberScheduled: current},
	}
}

// failedCreateEvent is the event the DaemonSet controller records when the
// API server refuses one of the agent's pods.
func failedCreateEvent(name, uid, message string, at time.Time) *corev1.Event {
	return &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: name, Namespace: "snapshot"},
		InvolvedObject: corev1.ObjectReference{Kind: "DaemonSet", Name: "snapshot-agent", Namespace: "snapshot", UID: types.UID(uid)},
		Reason:         "FailedCreate",
		Message:        message,
		LastTimestamp:  metav1.NewTime(at),
	}
}

// eventTimeOnly is e as an events.k8s.io recorder writes it: its time in
// EventTime, with no LastTimestamp.
func eventTimeOnly(e *corev1.Event) *corev1.Event {
	e.EventTime = metav1.NewMicroTime(e.LastTimestamp.Time)
	e.LastTimestamp = metav1.Time{}
	return e
}

// firstTimestampOnly is e with its time in FirstTimestamp alone.
func firstTimestampOnly(e *corev1.Event) *corev1.Event {
	e.FirstTimestamp = e.LastTimestamp
	e.LastTimestamp = metav1.Time{}
	return e
}

// otherEvent is e recorded on another object or for another reason; uid ""
// leaves the object's UID unset, so only its kind, name or reason tells it
// apart from the agent's refusals.
func otherEvent(e *corev1.Event, kind, name, reason, uid string) *corev1.Event {
	e.InvolvedObject.Kind, e.InvolvedObject.Name, e.InvolvedObject.UID = kind, name, types.UID(uid)
	e.Reason = reason
	return e
}

// TestCheckSnapshotRequirements_PrivilegedNamespaceRestsOnTheAgentsPods: the
// DaemonSet controller, not the validator, creates the agent's pods, and
// admission can weigh who creates a pod. So once the agent targets a node, the
// requirement rests on whether its pods exist, the newest FailedCreate event
// says why they do not, and no probe is sent. Only before that does the
// validator's dry run decide.
func TestCheckSnapshotRequirements_PrivilegedNamespaceRestsOnTheAgentsPods(t *testing.T) {
	t.Parallel()

	const (
		podSecurity = `Error creating: pods "snapshot-agent-x" is forbidden: violates PodSecurity "baseline:latest": privileged (container "agent" must not set securityContext.privileged=true)`
		webhook     = `Error creating: admission webhook "validation.gatekeeper.sh" denied the request: [privileged-containers] privileged container is not allowed: agent`
		labelAdvice = "label the namespace pod-security.kubernetes.io/enforce=privileged"
	)
	earlier := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	later := earlier.Add(time.Minute)
	privileged := map[string]string{snapshotPodSecurityLabel: "privileged"}
	tests := []struct {
		name       string
		labels     map[string]string
		objects    []runtime.Object
		eventsFail bool
		wantOK     bool
		want       []string
		notWant    []string
		wantProbe  bool
	}{
		{
			name:    "the agent has a pod on every node",
			labels:  map[string]string{},
			objects: []runtime.Object{snapshotAgentSet(2, 2)},
			wantOK:  true,
			want:    []string{"has a pod on all 2 node(s) it targets"},
		},
		{
			name:    "an old refusal does not count once the pods exist",
			labels:  map[string]string{},
			objects: []runtime.Object{snapshotAgentSet(1, 1), failedCreateEvent("e1", "agent-uid", podSecurity, earlier)},
			wantOK:  true,
		},
		{
			name:    "Pod Security refused the agent in a namespace with no label",
			labels:  map[string]string{},
			objects: []runtime.Object{snapshotAgentSet(1, 0), failedCreateEvent("e1", "agent-uid", podSecurity, earlier)},
			want:    []string{"has a pod on 0 of the 1 node(s) it targets", "the API server refused its pods: " + podSecurity, labelAdvice},
		},
		{
			name:    "a policy webhook refused the agent in a privileged namespace",
			labels:  privileged,
			objects: []runtime.Object{snapshotAgentSet(1, 0), failedCreateEvent("e1", "agent-uid", webhook, earlier)},
			want:    []string{"the API server refused its pods: " + webhook},
			notWant: []string{labelAdvice},
		},
		{
			name:    "a baseline namespace fails before the agent's pods are consulted",
			labels:  map[string]string{snapshotPodSecurityLabel: "baseline"},
			objects: []runtime.Object{snapshotAgentSet(1, 1)},
			want:    []string{`enforces the "baseline" Pod Security level`},
		},
		{
			name:    "a Pod Security refusal in a privileged namespace gets no label advice",
			labels:  privileged,
			objects: []runtime.Object{snapshotAgentSet(1, 0), failedCreateEvent("e1", "agent-uid", podSecurity, earlier)},
			want:    []string{"the API server refused its pods: " + podSecurity},
			notWant: []string{labelAdvice},
		},
		// The fake lists events by name, so the newest refusal is listed last
		// in one row and first in the next: neither list order passes both.
		{
			name:   "the newest refusal is reported when it is listed last",
			labels: map[string]string{},
			objects: []runtime.Object{snapshotAgentSet(1, 0),
				failedCreateEvent("e1", "agent-uid", podSecurity, earlier), failedCreateEvent("e2", "agent-uid", webhook, later)},
			want:    []string{webhook},
			notWant: []string{podSecurity, labelAdvice},
		},
		{
			name:   "the newest refusal is reported when it is listed first",
			labels: map[string]string{},
			objects: []runtime.Object{snapshotAgentSet(1, 0),
				failedCreateEvent("e1", "agent-uid", webhook, later), failedCreateEvent("e2", "agent-uid", podSecurity, earlier)},
			want:    []string{webhook},
			notWant: []string{podSecurity, labelAdvice},
		},
		{
			name:   "an event with only EventTime set is dated by it",
			labels: map[string]string{},
			objects: []runtime.Object{snapshotAgentSet(1, 0),
				eventTimeOnly(failedCreateEvent("e1", "agent-uid", webhook, later)), failedCreateEvent("e2", "agent-uid", podSecurity, earlier)},
			want:    []string{webhook},
			notWant: []string{podSecurity},
		},
		{
			name:   "an event with only FirstTimestamp set is dated by it",
			labels: map[string]string{},
			objects: []runtime.Object{snapshotAgentSet(1, 0),
				firstTimestampOnly(failedCreateEvent("e1", "agent-uid", webhook, later)), failedCreateEvent("e2", "agent-uid", podSecurity, earlier)},
			want:    []string{webhook},
			notWant: []string{podSecurity},
		},
		{
			// Each newer event passes all but one of the filters: the agent's
			// own SuccessfulCreate, and FailedCreate events with no UID on a
			// ReplicaSet of the agent's name and on another DaemonSet.
			name:   "only a FailedCreate on the agent DaemonSet is reported",
			labels: map[string]string{},
			objects: []runtime.Object{snapshotAgentSet(1, 0),
				failedCreateEvent("e1", "agent-uid", podSecurity, earlier),
				otherEvent(failedCreateEvent("e2", "agent-uid", "Created pod: snapshot-agent-x7k2p", later), "DaemonSet", "snapshot-agent", "SuccessfulCreate", "agent-uid"),
				otherEvent(failedCreateEvent("e3", "", "replicaset refused", later), "ReplicaSet", "snapshot-agent", "FailedCreate", ""),
				otherEvent(failedCreateEvent("e4", "", "other daemonset refused", later), "DaemonSet", "other-agent", "FailedCreate", "")},
			want:    []string{"the API server refused its pods: " + podSecurity, labelAdvice},
			notWant: []string{"Created pod", "replicaset refused", "other daemonset refused"},
		},
		{
			name:    "a refusal of an earlier DaemonSet of the same name is not this one's",
			labels:  map[string]string{},
			objects: []runtime.Object{snapshotAgentSet(1, 0), failedCreateEvent("e1", "old-uid", podSecurity, earlier)},
			want:    []string{"no FailedCreate event says why"},
			notWant: []string{podSecurity},
		},
		{
			name:    "a refusal recorded without a UID is the agent's",
			labels:  map[string]string{},
			objects: []runtime.Object{snapshotAgentSet(1, 0), failedCreateEvent("e1", "", podSecurity, earlier)},
			want:    []string{"the API server refused its pods: " + podSecurity},
		},
		{
			name:   "an agent read without a UID takes its refusals by name",
			labels: map[string]string{},
			objects: []runtime.Object{func() *appsv1.DaemonSet {
				agent := snapshotAgentSet(1, 0)
				agent.UID = ""
				return agent
			}(), failedCreateEvent("e1", "agent-uid", podSecurity, earlier)},
			want: []string{"the API server refused its pods: " + podSecurity},
		},
		{
			name:    "no event says why",
			labels:  privileged,
			objects: []runtime.Object{snapshotAgentSet(1, 0)},
			want:    []string{"has a pod on 0 of the 1 node(s) it targets", "no FailedCreate event says why"},
		},
		{
			name:       "the events cannot be read",
			labels:     map[string]string{},
			objects:    []runtime.Object{snapshotAgentSet(1, 0)},
			eventsFail: true,
			want:       []string{"its events could not be read to say why"},
		},
		{
			name:      "an agent that targets no node yet leaves it to the probe",
			labels:    map[string]string{},
			objects:   []runtime.Object{snapshotAgentSet(0, 0)},
			wantOK:    true,
			want:      []string{"dry run sent by the validator"},
			wantProbe: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c := readySnapshotCluster()
			c.namespace = tt.labels
			ctx := snapshotContext(true, append(c.objects(), tt.objects...))
			if tt.eventsFail {
				client, ok := ctx.Clientset.(*k8sfake.Clientset)
				if !ok {
					t.Fatalf("clientset is %T, want the fake", ctx.Clientset)
				}
				client.PrependReactor("list", "events", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(corev1.Resource("events"), "", stderrors.New("RBAC: access denied"))
				})
			}
			probe := &admissionProbe{}
			probe.install(t, ctx, nil)

			r := snapshotNamespaceRequirement(ctx, "snapshot", c.nodes)
			if r.ok != tt.wantOK {
				t.Fatalf("privileged-namespace ok = %v (%s), want %v", r.ok, r.detail, tt.wantOK)
			}
			if r.code != "" {
				t.Errorf("code = %s, want none: the agent's state was read", r.code)
			}
			for _, want := range tt.want {
				if !strings.Contains(r.detail, want) {
					t.Errorf("detail %q should contain %q", r.detail, want)
				}
			}
			for _, notWant := range tt.notWant {
				if strings.Contains(r.detail, notWant) {
					t.Errorf("detail %q should not contain %q", r.detail, notWant)
				}
			}
			if asked := len(probe.creates) > 0; asked != tt.wantProbe {
				t.Errorf("admission probe sent = %v, want %v", asked, tt.wantProbe)
			}
		})
	}
}
