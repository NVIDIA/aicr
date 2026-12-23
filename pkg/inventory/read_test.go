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

package inventory

import (
	"context"
	stderrors "errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/header"
)

// The component fixtures below all carry a namespace that is not their name.
// Every deployer's transform combines the two, so a rule that reached for the
// wrong one still produces a plausible string when they agree.
var (
	fixtureGPUOperator = Component{Name: "gpu-operator", Namespace: "nvidia-gpu-operator", HasUpstreamChart: true}
	fixtureCertManager = Component{Name: "cert-manager", Namespace: "cert-manager-system", HasUpstreamChart: true}
	// A Kustomize or manifest-only component: no upstream chart, so the
	// chart version of whatever wrapper carries it is never its version.
	fixtureDRALabeler = Component{Name: "dra-node-labeler", Namespace: "kube-system"}
)

// helmRec is a Helm-sourced record. chartVersion and the stamp are separate
// arguments so a fixture can make them disagree, which is the only way to see
// which one the version rule read.
func helmRec(name, namespace, status, chartVersion string, annotations map[string]string) installedRelease {
	return installedRelease{
		Source:       sourceHelm,
		Name:         name,
		Namespace:    namespace,
		Revision:     1,
		Status:       status,
		ChartName:    name,
		ChartVersion: chartVersion,
		AppVersion:   "ignored-app-version",
		Annotations:  annotations,
	}
}

// argoRec is an Argo-sourced record. Annotations are settable even though the
// reader never fills them, so a test can prove the version rule branches on
// Source rather than on the map being nil.
func argoRec(name, namespace, chartVersion string, annotations map[string]string) installedRelease {
	return installedRelease{
		Source:       sourceArgo,
		Name:         name,
		Namespace:    namespace,
		ChartName:    name,
		ChartVersion: chartVersion,
		Annotations:  annotations,
	}
}

func stamp(version string) map[string]string {
	return map[string]string{
		header.AnnotationComponentVersion: version,
		header.AnnotationGeneratedBy:      "v0.23.0",
	}
}

// TestAttributeRecord pins the per-deployer name transform.
//
// scope.covers is deliberately loose and matches all of these shapes under
// every deployer; this is the layer that decides which one is actually the
// component's, so each case names a shape another deployer would have written
// and asserts it does not match here.
func TestAttributeRecord(t *testing.T) {
	// A component whose own name ends in an injected phase. It exists so the
	// "-post" record below has two readings, and the exact one must win.
	// Deliberately in gpu-operator's namespace: under the Argo rule a
	// different namespace would exclude gpu-operator before the tiers were
	// compared, and the tier comparison is the claim.
	postNamed := Component{Name: "gpu-operator-post", Namespace: "nvidia-gpu-operator", HasUpstreamChart: true}
	// A component whose name is a suffix of another's, for the Argo rule.
	shortNamed := Component{Name: "operator", Namespace: "nvidia-gpu-operator", HasUpstreamChart: true}
	noNamespace := Component{Name: "bare", HasUpstreamChart: true}
	// Names helm-controller shortens: longNamed on its own, edgeNamed only
	// once an injected folder is composed on.
	longNamed := Component{Name: "a-component-with-a-really-long-name-for-testing",
		Namespace: "a-long-target-namespace", HasUpstreamChart: true}
	edgeNamed := Component{Name: "a-component-thirty-one-chars-xx", Namespace: "agentgateway-system",
		HasUpstreamChart: true}
	// Without a target namespace helm-controller shortens the bare name.
	longBare := Component{Name: "a-bare-component-whose-name-alone-runs-past-the-limit-x", HasUpstreamChart: true}
	edgeBare := Component{Name: "a-bare-component-forty-six-characters-longxx", HasUpstreamChart: true}

	comps := []Component{fixtureGPUOperator, fixtureCertManager, fixtureDRALabeler}

	tests := []struct {
		name     string
		deployer Deployer
		comps    []Component
		record   installedRelease
		want     string
		wantKind matchKind
	}{
		{
			name: "helm takes the component name exactly", deployer: DeployerHelm, comps: comps,
			record: helmRec("gpu-operator", "nvidia-gpu-operator", "deployed", "v25.3.3", nil),
			want:   "gpu-operator", wantKind: matchPrimary,
		},
		{
			name: "helmfile shares the helm transform", deployer: DeployerHelmfile, comps: comps,
			record: helmRec("cert-manager", "cert-manager-system", "deployed", "1.20.2", nil),
			want:   "cert-manager", wantKind: matchPrimary,
		},
		{
			name: "fleet shares the helm transform", deployer: DeployerFleet, comps: comps,
			record: helmRec("cert-manager", "cert-manager-system", "deployed", "1.20.2", nil),
			want:   "cert-manager", wantKind: matchPrimary,
		},
		{
			name: "terraform shares the helm transform", deployer: DeployerTerraform, comps: comps,
			record: helmRec("cert-manager", "cert-manager-system", "deployed", "1.20.2", nil),
			want:   "cert-manager", wantKind: matchPrimary,
		},
		{
			name: "terraform folds an injected readiness folder into its parent", deployer: DeployerTerraform, comps: comps,
			record: helmRec("gpu-operator-readiness", "nvidia-gpu-operator", "deployed", "0.1.0", nil),
			want:   "gpu-operator", wantKind: matchInjected,
		},
		{
			name: "terraform does not read an argo prefixed name", deployer: DeployerTerraform, comps: comps,
			record:   helmRec("tenant-a-gpu-operator", "nvidia-gpu-operator", "deployed", "v25.3.3", nil),
			wantKind: matchNone,
		},
		{
			name: "terraform does not read a flux composed name", deployer: DeployerTerraform, comps: comps,
			record:   helmRec("nvidia-gpu-operator-gpu-operator", "nvidia-gpu-operator", "deployed", "v25.3.3", nil),
			wantKind: matchNone,
		},
		{
			name: "helm folds an injected pre folder into its parent", deployer: DeployerHelm, comps: comps,
			record: helmRec("gpu-operator-pre", "nvidia-gpu-operator", "deployed", "0.1.0", nil),
			want:   "gpu-operator", wantKind: matchInjected,
		},
		{
			name: "helm folds an injected post folder into its parent", deployer: DeployerHelm, comps: comps,
			record: helmRec("gpu-operator-post", "nvidia-gpu-operator", "deployed", "0.1.0", nil),
			want:   "gpu-operator", wantKind: matchInjected,
		},
		{
			name: "helm folds an injected readiness folder into its parent", deployer: DeployerHelm, comps: comps,
			record: helmRec("gpu-operator-readiness", "nvidia-gpu-operator", "deployed", "0.1.0", nil),
			want:   "gpu-operator", wantKind: matchInjected,
		},
		{
			name:     "a component named for a phase beats stripping the phase",
			deployer: DeployerHelm, comps: append(append([]Component{}, comps...), postNamed),
			record: helmRec("gpu-operator-post", "nvidia-gpu-operator", "deployed", "3.0.0", nil),
			want:   "gpu-operator-post", wantKind: matchPrimary,
		},
		{
			name: "helm does not read a flux composed name", deployer: DeployerHelm, comps: comps,
			record:   helmRec("nvidia-gpu-operator-gpu-operator", "nvidia-gpu-operator", "deployed", "v25.3.3", nil),
			wantKind: matchNone,
		},
		{
			name: "helm does not read an argo prefixed name", deployer: DeployerHelm, comps: comps,
			record:   helmRec("tenant-a-gpu-operator", "nvidia-gpu-operator", "deployed", "v25.3.3", nil),
			wantKind: matchNone,
		},
		{
			name: "flux composes the target namespace onto the name", deployer: DeployerFlux, comps: comps,
			record: helmRec("nvidia-gpu-operator-gpu-operator", "nvidia-gpu-operator", "deployed", "v25.3.3", nil),
			want:   "gpu-operator", wantKind: matchPrimary,
		},
		{
			name: "flux does not read a bare component name", deployer: DeployerFlux, comps: comps,
			record:   helmRec("gpu-operator", "nvidia-gpu-operator", "deployed", "v25.3.3", nil),
			wantKind: matchNone,
		},
		{
			name: "flux composes onto an injected folder too", deployer: DeployerFlux, comps: comps,
			record: helmRec("nvidia-gpu-operator-gpu-operator-post", "nvidia-gpu-operator", "deployed", "0.1.0", nil),
			want:   "gpu-operator", wantKind: matchInjected,
		},
		{
			name:     "flux reads a shortened name",
			deployer: DeployerFlux, comps: []Component{longNamed},
			record: helmRec("a-long-target-namespace-a-component-with-6278757063b2", "a-long-target-namespace",
				"deployed", "1.0.0", nil),
			want: longNamed.Name, wantKind: matchPrimary,
		},
		{
			name:     "flux reads a shortened bare name",
			deployer: DeployerFlux, comps: []Component{longBare},
			record: helmRec("a-bare-component-whose-name-alone-runs-p-297474ef3bb6", "flux-system", "deployed", "1.0.0", nil),
			want:   longBare.Name, wantKind: matchPrimary,
		},
		{
			name:     "flux reads a bare injected folder that only the phase pushes over the limit",
			deployer: DeployerFlux, comps: []Component{edgeBare},
			record: helmRec("a-bare-component-forty-six-characters-lo-79567df76d19", "flux-system", "deployed", "0.1.0", nil),
			want:   edgeBare.Name, wantKind: matchInjected,
		},
		{
			name:     "flux reads a shortened injected folder, hashed with its phase",
			deployer: DeployerFlux, comps: []Component{longNamed},
			record: helmRec("a-long-target-namespace-a-component-with-7d167a3d14da", "a-long-target-namespace",
				"deployed", "0.1.0", nil),
			want: longNamed.Name, wantKind: matchInjected,
		},
		{
			name:     "flux reads a shortened pre folder",
			deployer: DeployerFlux, comps: []Component{longNamed},
			record: helmRec("a-long-target-namespace-a-component-with-f0e9613fb3ce", "a-long-target-namespace",
				"deployed", "0.1.0", nil),
			want: longNamed.Name, wantKind: matchInjected,
		},
		{
			name:     "flux reads a shortened readiness folder",
			deployer: DeployerFlux, comps: []Component{longNamed},
			record: helmRec("a-long-target-namespace-a-component-with-fbf3df0172d8", "a-long-target-namespace",
				"deployed", "0.1.0", nil),
			want: longNamed.Name, wantKind: matchInjected,
		},
		{
			name:     "flux reads an injected folder that only the phase pushes over the limit",
			deployer: DeployerFlux, comps: []Component{edgeNamed},
			record: helmRec("agentgateway-system-a-component-thirty-o-0a391db4fe81", "agentgateway-system",
				"deployed", "0.1.0", nil),
			want: edgeNamed.Name, wantKind: matchInjected,
		},
		{
			name:     "flux does not read a phase appended to a shortened name",
			deployer: DeployerFlux, comps: []Component{longNamed},
			record: helmRec("a-long-target-namespace-a-component-with-6278757063b2-post", "a-long-target-namespace",
				"deployed", "0.1.0", nil),
			wantKind: matchNone,
		},
		{
			name:     "flux falls back to the bare name with no target namespace",
			deployer: DeployerFlux, comps: []Component{noNamespace},
			record: helmRec("bare", "default", "deployed", "1.0.0", nil),
			want:   "bare", wantKind: matchPrimary,
		},
		{
			name:     "flux with no target namespace does not compose a leading separator",
			deployer: DeployerFlux, comps: []Component{noNamespace},
			record:   helmRec("-bare", "default", "deployed", "1.0.0", nil),
			wantKind: matchNone,
		},
		{
			name:     "argocd accepts a hyphenated prefix in the component namespace",
			deployer: DeployerArgoCD, comps: comps,
			record: argoRec("tenant-a-gpu-operator", "nvidia-gpu-operator", "v25.3.3", nil),
			want:   "gpu-operator", wantKind: matchPrimary,
		},
		{
			name:     "argocd accepts a prefix fused onto the first token",
			deployer: DeployerArgoCD, comps: comps,
			record: argoRec("tenantgpu-operator", "nvidia-gpu-operator", "v25.3.3", nil),
			want:   "gpu-operator", wantKind: matchPrimary,
		},
		{
			name: "argocd-helm shares the argocd transform", deployer: DeployerArgoCDHelm, comps: comps,
			record: argoRec("aicr-cert-manager", "cert-manager-system", "1.20.2", nil),
			want:   "cert-manager", wantKind: matchPrimary,
		},
		{
			// Too loose to version from and too close to drop: a component
			// whose namespace moved would otherwise read as newly installed.
			name:     "argocd marks a suffix match in another namespace unplaced",
			deployer: DeployerArgoCD, comps: comps,
			record: argoRec("tenant-a-gpu-operator", "some-other-tenant", "v25.3.3", nil),
			want:   "gpu-operator", wantKind: matchUnplaced,
		},
		{
			name:     "argocd folds a prefixed injected folder into its parent",
			deployer: DeployerArgoCD, comps: comps,
			record: argoRec("tenant-a-gpu-operator-readiness", "nvidia-gpu-operator", "", nil),
			want:   "gpu-operator", wantKind: matchInjected,
		},
		{
			name:     "argocd prefers the longer of two suffix matches",
			deployer: DeployerArgoCD, comps: append([]Component{shortNamed}, comps...),
			record: argoRec("tenant-a-gpu-operator", "nvidia-gpu-operator", "v25.3.3", nil),
			want:   "gpu-operator", wantKind: matchPrimary,
		},
		{
			name:     "argocd prefers a component named for a phase over stripping it",
			deployer: DeployerArgoCD, comps: append(append([]Component{}, comps...), postNamed),
			record: argoRec("tenant-a-gpu-operator-post", "nvidia-gpu-operator", "3.0.0", nil),
			want:   "gpu-operator-post", wantKind: matchPrimary,
		},
		{
			name: "an unrelated workload matches nothing", deployer: DeployerHelm, comps: comps,
			record:   helmRec("prometheus", "monitoring", "deployed", "1.0.0", nil),
			wantKind: matchNone,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, kind := attributeRecord(tt.deployer, tt.comps, tt.record)
			if kind != tt.wantKind {
				t.Fatalf("attributeRecord(%q, %q) kind = %v, want %v",
					tt.deployer, tt.record.Name, kind, tt.wantKind)
			}
			name := ""
			if got >= 0 {
				name = tt.comps[got].Name
			}
			if name != tt.want {
				t.Errorf("attributeRecord(%q, %q) component = %q, want %q",
					tt.deployer, tt.record.Name, name, tt.want)
			}
		})
	}
}

// TestVersionFor pins ADR-021 Decision 5 plus the registry guard on rule 2.
//
// Every case makes the stamp and the chart version disagree, so a rule that
// read the wrong one cannot produce the expected string by coincidence.
func TestVersionFor(t *testing.T) {
	tests := []struct {
		name      string
		record    installedRelease
		component Component
		want      string
	}{
		{
			name:      "the stamp beats the wrapper chart version",
			record:    helmRec("gpu-operator", "nvidia-gpu-operator", "deployed", "0.1.0", stamp("v25.3.3")),
			component: fixtureGPUOperator,
			want:      "v25.3.3",
		},
		{
			// Helm writes the target of an upgrade before applying anything,
			// so a pending or failed newest revision names a version the
			// cluster may not be running. Reading it as installed would
			// report the upgrade to that version as already made.
			name:      "a pending upgrade to the target version establishes nothing",
			record:    helmRec("gpu-operator", "nvidia-gpu-operator", "pending-upgrade", "v25.10.0", nil),
			component: fixtureGPUOperator,
			want:      "",
		},
		{
			// A pre-upgrade hook fails before any resource is updated, and a
			// later failure may have updated some: either way the old chart
			// may still be what runs.
			name:      "a failed upgrade establishes nothing",
			record:    helmRec("gpu-operator", "nvidia-gpu-operator", "failed", "v25.10.0", stamp("v25.10.0")),
			component: fixtureGPUOperator,
			want:      "",
		},
		{
			name:      "a pending install establishes nothing",
			record:    helmRec("gpu-operator", "nvidia-gpu-operator", "pending-install", "v25.10.0", nil),
			component: fixtureGPUOperator,
			want:      "",
		},
		{
			name:      "a pending rollback establishes nothing",
			record:    helmRec("gpu-operator", "nvidia-gpu-operator", "pending-rollback", "v25.3.3", nil),
			component: fixtureGPUOperator,
			want:      "",
		},
		{
			name:      "an unrecognized status establishes nothing",
			record:    helmRec("gpu-operator", "nvidia-gpu-operator", "unknown", "v25.3.3", nil),
			component: fixtureGPUOperator,
			want:      "",
		},
		{
			name:      "the stamp answers for a component with no upstream chart",
			record:    helmRec("dra-node-labeler", "kube-system", "deployed", "0.1.0", stamp("release-1.4")),
			component: fixtureDRALabeler,
			want:      "release-1.4",
		},
		{
			name:      "an unstamped upstream release reports its chart version",
			record:    helmRec("gpu-operator", "nvidia-gpu-operator", "deployed", "v25.3.3", nil),
			component: fixtureGPUOperator,
			want:      "v25.3.3",
		},
		{
			name:      "an unstamped wrapper with no upstream chart reports nothing",
			record:    helmRec("dra-node-labeler", "kube-system", "deployed", "0.1.0", nil),
			component: fixtureDRALabeler,
			want:      "",
		},
		{
			name: "a generated-by stamp alone does not answer the version",
			record: helmRec("gpu-operator", "nvidia-gpu-operator", "deployed", "0.1.0",
				map[string]string{header.AnnotationGeneratedBy: "v0.23.0"}),
			component: fixtureGPUOperator,
			want:      "0.1.0",
		},
		{
			name: "an empty stamp is not a fall-through to the chart version",
			record: helmRec("gpu-operator", "nvidia-gpu-operator", "deployed", "v25.3.3",
				map[string]string{header.AnnotationComponentVersion: ""}),
			component: fixtureGPUOperator,
			want:      "",
		},
		{
			// localformat.stampFor writes the AICR build version to both
			// annotations when a component pins neither a chart version nor
			// a Kustomize tag. That agreement is the fallback's signature,
			// and reading it as a payload version makes an unchanged
			// component report as changed: the artifact side answers "" for
			// the same component.
			name: "a stamp that repeats the generated-by version is no payload version",
			record: helmRec("dra-node-labeler", "kube-system", "deployed", "0.0.0-dev",
				map[string]string{
					header.AnnotationComponentVersion: "0.0.0-dev",
					header.AnnotationGeneratedBy:      "0.0.0-dev",
				}),
			component: fixtureDRALabeler,
			want:      "",
		},
		{
			// The discriminator is not equality alone. A component pinned to
			// the string AICR happens to be released at would collide; an
			// upstream chart pin is exactly what the fallback is not.
			name: "an upstream pin that coincides with the AICR version still answers",
			record: helmRec("gpu-operator", "nvidia-gpu-operator", "deployed", "0.1.0",
				map[string]string{
					header.AnnotationComponentVersion: "0.23.0",
					header.AnnotationGeneratedBy:      "0.23.0",
				}),
			component: fixtureGPUOperator,
			want:      "0.23.0",
		},
		{
			name:      "an argo application ignores annotations it could not have carried",
			record:    argoRec("gpu-operator", "nvidia-gpu-operator", "v25.3.3", stamp("v9.9.9")),
			component: fixtureGPUOperator,
			want:      "v25.3.3",
		},
		{
			name:      "an argo path source reports nothing for a component with no chart",
			record:    argoRec("dra-node-labeler", "kube-system", "0.1.0", nil),
			component: fixtureDRALabeler,
			want:      "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := versionFor(tt.record, tt.component); got != tt.want {
				t.Errorf("versionFor(%q) = %q, want %q", tt.record.Name, got, tt.want)
			}
		})
	}
}

// TestInstalledVersions covers the rules that need more than one record to be
// visible: status exclusion, the injected folder's silence, and the namespace
// tiebreak between two tenants' installs of one chart.
func TestInstalledVersions(t *testing.T) {
	comps := []Component{fixtureGPUOperator, fixtureCertManager, fixtureDRALabeler}

	unreadableApp := installedRelease{Source: sourceArgo, Name: "tenant-a-gpu-operator", Unproven: true}

	tests := []struct {
		name         string
		deployer     Deployer
		comps        []Component
		records      []installedRelease
		want         map[string]string
		wantStamped  map[string]bool
		wantOwned    map[string]bool
		wantPassed   map[string][]Record
		wantUnproven map[string][]UnprovenRecord
		counts       mappingCounts
		wantErr      bool
	}{
		{
			name: "an uninstalled release is excluded and counted", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("gpu-operator", "nvidia-gpu-operator", "uninstalled", "v25.3.3", nil),
				helmRec("cert-manager", "cert-manager-system", "deployed", "1.20.2", nil),
			},
			want:   map[string]string{"cert-manager": "1.20.2"},
			counts: mappingCounts{uninstalled: 1},
		},
		// A newest revision that is not deployed keeps the component installed,
		// so it is never read as added, and establishes no version for it.
		{
			name: "a failed release is reported without a version, not excluded", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("gpu-operator", "nvidia-gpu-operator", "failed", "v25.3.3", nil),
			},
			want: map[string]string{"gpu-operator": ""},
		},
		{
			name: "a pending-upgrade release is reported without a version, not excluded", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("gpu-operator", "nvidia-gpu-operator", "pending-upgrade", "v25.3.3", nil),
			},
			want: map[string]string{"gpu-operator": ""},
		},
		{
			name: "an uninstalling release is reported without a version, not excluded", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("gpu-operator", "nvidia-gpu-operator", "uninstalling", "v25.3.3", nil),
			},
			want: map[string]string{"gpu-operator": ""},
		},
		{
			name: "an injected folder never supplies the version", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("gpu-operator-post", "nvidia-gpu-operator", "deployed", "0.1.0", stamp("v0.23.0")),
				helmRec("gpu-operator", "nvidia-gpu-operator", "deployed", "0.1.0", stamp("v25.3.3")),
			},
			want:        map[string]string{"gpu-operator": "v25.3.3"},
			wantStamped: map[string]bool{"gpu-operator": true},
		},
		{
			name: "an injected folder alone leaves the component unanswered", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("gpu-operator-readiness", "nvidia-gpu-operator", "deployed", "0.1.0", stamp("v0.23.0")),
			},
			want: map[string]string{},
		},
		{
			// A stamped injected folder in the component's namespace records
			// provenance for the unstamped chosen install beside it
			// (recorded, unverified). It still never supplies the version.
			name: "a stamped injected folder in the namespace stamps an unstamped chosen install", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("cert-manager-post", "cert-manager-system", "deployed", "0.1.0", stamp("v0.23.0")),
				helmRec("cert-manager", "cert-manager-system", "deployed", "1.20.2", nil),
			},
			want:        map[string]string{"cert-manager": "1.20.2"},
			wantStamped: map[string]bool{"cert-manager": true},
		},
		{
			// An unstamped folder records no provenance at all: only a
			// stamped folder beside the chosen install counts.
			name: "an unstamped injected folder does not stamp the chosen install", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("cert-manager-post", "cert-manager-system", "deployed", "0.1.0", nil),
				helmRec("cert-manager", "cert-manager-system", "deployed", "1.20.2", nil),
			},
			want: map[string]string{"cert-manager": "1.20.2"},
		},
		{
			// The same injected stamp in another namespace records nothing
			// about the chosen install in the component's namespace.
			name: "a stamped injected folder elsewhere does not stamp the chosen install", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("cert-manager-post", "tenant-a", "deployed", "0.1.0", stamp("v0.23.0")),
				helmRec("cert-manager", "cert-manager-system", "deployed", "1.20.2", nil),
			},
			want: map[string]string{"cert-manager": "1.20.2"},
		},
		{
			// The label counts only for the component name attribution
			// already chose, so a matching value marks ownership.
			name: "a matching component label marks the component owned", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				{Source: sourceHelm, Name: "cert-manager", Namespace: "cert-manager-system", Status: "deployed",
					ChartVersion: "1.20.2", ComponentLabel: "cert-manager"},
			},
			want:      map[string]string{"cert-manager": "1.20.2"},
			wantOwned: map[string]bool{"cert-manager": true},
		},
		{
			// A failed upgrade merges the label into its newest revision,
			// but it installed nothing: an existing unstamped release must
			// not become owned from an unfinished attempt.
			name: "a failed revision with a matching label does not mark ownership", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				{Source: sourceHelm, Name: "cert-manager", Namespace: "cert-manager-system", Status: "failed",
					ChartVersion: "1.20.2", ComponentLabel: "cert-manager"},
			},
			want: map[string]string{"cert-manager": ""},
		},
		{
			name: "a pending revision with a matching label does not mark ownership", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				{Source: sourceHelm, Name: "cert-manager", Namespace: "cert-manager-system", Status: "pending-upgrade",
					ChartVersion: "1.20.2", ComponentLabel: "cert-manager"},
			},
			want: map[string]string{"cert-manager": ""},
		},
		{
			// A value naming another component is ignored: it never
			// re-attributes the record or marks the attributed one.
			name: "a label naming another component is ignored", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				{Source: sourceHelm, Name: "cert-manager", Namespace: "cert-manager-system", Status: "deployed",
					ChartVersion: "1.20.2", ComponentLabel: "gpu-operator"},
			},
			want: map[string]string{"cert-manager": "1.20.2"},
		},
		{
			// Only the chosen record decides ownership: a labeled record
			// passed over for the unlabeled chosen install marks nothing.
			name: "a labeled record passed over for an unlabeled chosen install does not mark ownership", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				{Source: sourceHelm, Name: "cert-manager", Namespace: "tenant-a", Status: "deployed",
					ChartVersion: "1.19.0", ComponentLabel: "cert-manager"},
				{Source: sourceHelm, Name: "cert-manager", Namespace: "cert-manager-system", Status: "deployed",
					ChartVersion: "1.20.2"},
			},
			want: map[string]string{"cert-manager": "1.20.2"},
		},
		{
			// The stored value is the escaped form, since Helm would read a
			// literal null as a removal request, and the reader decodes it
			// back before comparing.
			name: "an escaped label for a component named null marks ownership", deployer: DeployerHelm,
			comps: []Component{{Name: "null", Namespace: "null-system", HasUpstreamChart: true}},
			records: []installedRelease{
				{Source: sourceHelm, Name: "null", Namespace: "null-system", Status: "deployed",
					ChartVersion: "1.0.0", ComponentLabel: header.LabelComponentValue("null")},
			},
			want:      map[string]string{"null": "1.0.0"},
			wantOwned: map[string]bool{"null": true},
		},
		{
			// A raw value that merely looks escaped is not canonical: the
			// comparison is against LabelComponentValue of the attributed
			// component, never a stripped prefix.
			name: "a raw x- prefixed label is not canonical and does not mark ownership", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				{Source: sourceHelm, Name: "cert-manager", Namespace: "cert-manager-system", Status: "deployed",
					ChartVersion: "1.20.2", ComponentLabel: "x-cert-manager"},
			},
			want: map[string]string{"cert-manager": "1.20.2"},
		},
		{
			// The mirror case: the chosen record carries the label and the
			// passed-over one does not, so ownership is marked.
			name: "a labeled chosen install marks ownership beside an unlabeled record in another namespace", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				{Source: sourceHelm, Name: "cert-manager", Namespace: "tenant-a", Status: "deployed",
					ChartVersion: "1.19.0"},
				{Source: sourceHelm, Name: "cert-manager", Namespace: "cert-manager-system", Status: "deployed",
					ChartVersion: "1.20.2", ComponentLabel: "cert-manager"},
			},
			want:      map[string]string{"cert-manager": "1.20.2"},
			wantOwned: map[string]bool{"cert-manager": true},
		},
		{
			// The mirror case: the stamp sits in the component's namespace,
			// but the chosen install is a lone one elsewhere, so the folder
			// records nothing about the record that supplied the version.
			name: "a stamped injected folder in the component namespace does not stamp an install chosen elsewhere", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("cert-manager-post", "cert-manager-system", "deployed", "0.1.0", stamp("v0.23.0")),
				helmRec("cert-manager", "team-x", "deployed", "1.20.2", nil),
			},
			want: map[string]string{"cert-manager": "1.20.2"},
		},
		{
			// An uninstalled folder left its record behind like any other
			// uninstalled release, so its stamp records no install beside
			// the chosen one in the same namespace.
			name: "an uninstalled stamped injected folder does not stamp the chosen install", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("cert-manager-post", "cert-manager-system", "uninstalled", "0.1.0", stamp("v0.23.0")),
				helmRec("cert-manager", "cert-manager-system", "deployed", "1.20.2", nil),
			},
			want: map[string]string{"cert-manager": "1.20.2"},
		},
		{
			// Flux stores its records in its own namespace and names the
			// target in the payload, so folder provenance keys on the
			// namespace the workload runs in, not the storage namespace
			// the record sits in.
			name: "a stamped flux injected folder stamps beside the chosen install in its target namespace", deployer: DeployerFlux, comps: comps,
			records: []installedRelease{
				fluxRec("cert-manager-system-cert-manager-post", "cert-manager-system", stamp("v0.23.0")),
				fluxRec("cert-manager-system-cert-manager", "cert-manager-system", nil),
			},
			want:        map[string]string{"cert-manager": "v25.3.3"},
			wantStamped: map[string]bool{"cert-manager": true},
		},
		{
			// The same stamped folder targeting another namespace records
			// nothing about this install, even though both records sit in
			// the same flux storage namespace.
			name: "a stamped flux injected folder targeting another namespace does not stamp the chosen install", deployer: DeployerFlux, comps: comps,
			records: []installedRelease{
				fluxRec("tenant-a-cert-manager-post", "tenant-a", stamp("v0.23.0")),
				fluxRec("cert-manager-system-cert-manager", "cert-manager-system", nil),
			},
			want: map[string]string{"cert-manager": "v25.3.3"},
		},
		{
			name: "two tenants resolve against the component namespace", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("gpu-operator", "tenant-a", "deployed", "v24.9.0", nil),
				helmRec("gpu-operator", "nvidia-gpu-operator", "deployed", "v25.3.3", nil),
				helmRec("gpu-operator", "tenant-b", "deployed", "v23.6.0", nil),
			},
			want: map[string]string{"gpu-operator": "v25.3.3"},
		},
		{
			name: "two tenants and no expected namespace is an error", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("gpu-operator", "tenant-a", "deployed", "v24.9.0", nil),
				helmRec("gpu-operator", "tenant-b", "deployed", "v23.6.0", nil),
			},
			wantErr: true,
		},
		{
			name: "a lone install in an unexpected namespace still answers", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("gpu-operator", "tenant-a", "deployed", "v25.3.3", nil),
			},
			want: map[string]string{"gpu-operator": "v25.3.3"},
		},
		{
			name: "an uninstalled tenant does not create an ambiguity", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("gpu-operator", "tenant-a", "uninstalled", "v24.9.0", nil),
				helmRec("gpu-operator", "tenant-b", "deployed", "v23.6.0", nil),
			},
			want:   map[string]string{"gpu-operator": "v23.6.0"},
			counts: mappingCounts{uninstalled: 1},
		},
		{
			name: "a stamped record matching no component is counted", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				// The flux shape, read with the helm rule: exactly the
				// mis-mapping this counter exists to surface.
				helmRec("nvidia-gpu-operator-gpu-operator", "nvidia-gpu-operator", "deployed", "0.1.0",
					stamp("v25.3.3")),
			},
			want:   map[string]string{},
			counts: mappingCounts{stampedUnmatched: 1},
		},
		{
			name: "an unstamped record matching no component is not counted", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("prometheus-gpu-operator", "monitoring", "deployed", "1.0.0", nil),
			},
			want: map[string]string{},
		},
		{
			name: "a matched stamped record is not counted as unmatched", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("gpu-operator", "nvidia-gpu-operator", "deployed", "0.1.0", stamp("v25.3.3")),
			},
			want:        map[string]string{"gpu-operator": "v25.3.3"},
			wantStamped: map[string]bool{"gpu-operator": true},
		},
		{
			name: "a stamped injected folder is matched, not counted", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("gpu-operator-pre", "nvidia-gpu-operator", "deployed", "0.1.0", stamp("v0.23.0")),
			},
			want: map[string]string{},
		},
		{
			// The stamp is recorded provenance, not proof AICR wrote the
			// record. An unstamped record still answers the version
			// here, because a cluster installed before stamping shipped,
			// or one a bundle installed directly from an upstream chart,
			// has no other evidence; deciding what that provenance means
			// for a removed row is the comparison's job, not this mapping's.
			name: "a stamped primary record marks its component stamped", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("cert-manager", "cert-manager-system", "deployed", "0.1.0", stamp("1.20.2")),
			},
			want:        map[string]string{"cert-manager": "1.20.2"},
			wantStamped: map[string]bool{"cert-manager": true},
		},
		{
			name: "a generated-by stamp alone marks its component stamped", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("cert-manager", "cert-manager-system", "deployed", "1.20.2",
					map[string]string{header.AnnotationGeneratedBy: "v0.23.0"}),
			},
			want:        map[string]string{"cert-manager": "1.20.2"},
			wantStamped: map[string]bool{"cert-manager": true},
		},
		{
			name: "an unstamped same-named record answers but is not stamped", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("cert-manager", "cert-manager-system", "deployed", "1.20.2", nil),
			},
			want: map[string]string{"cert-manager": "1.20.2"},
		},
		{
			// Two tenants' installs: the stamped one in the component's
			// namespace wins the version, and it is the chosen record, so
			// its stamp is the component's provenance.
			name: "a stamped tenant install marks the component stamped", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("cert-manager", "tenant-a", "deployed", "1.19.0", nil),
				helmRec("cert-manager", "cert-manager-system", "deployed", "0.1.0", stamp("1.20.2")),
			},
			want:        map[string]string{"cert-manager": "1.20.2"},
			wantStamped: map[string]bool{"cert-manager": true},
		},
		{
			// The same pair in the other record order: selection is by
			// namespace, not by arrival order, so the stamped record in
			// the component's namespace is still the chosen install.
			name: "a stamped tenant install listed first still marks the component stamped", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("cert-manager", "cert-manager-system", "deployed", "0.1.0", stamp("1.20.2")),
				helmRec("cert-manager", "tenant-a", "deployed", "1.19.0", nil),
			},
			want:        map[string]string{"cert-manager": "1.20.2"},
			wantStamped: map[string]bool{"cert-manager": true},
		},
		{
			// The mirror case: the unstamped record in the component's
			// namespace wins the version, so the stamped record in
			// another tenant's namespace must not stamp the component.
			// Sharing a component name across namespaces does not transfer
			// provenance to a foreign chosen install.
			name: "a stamped tenant install does not stamp a foreign chosen install", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("cert-manager", "tenant-a", "deployed", "0.1.0", stamp("1.19.0")),
				helmRec("cert-manager", "cert-manager-system", "deployed", "1.20.2", nil),
			},
			want: map[string]string{"cert-manager": "1.20.2"},
			wantPassed: map[string][]Record{"cert-manager": {
				{Source: "helm", Name: "cert-manager", Namespace: "tenant-a", InstallNamespace: "tenant-a", Status: "deployed"},
			}},
		},
		{
			// The same pair in the other record order: the foreign record
			// in the component's namespace still wins selection, and the
			// stamped record listed after it still does not stamp it.
			name: "a stamped tenant install listed last does not stamp a foreign chosen install", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("cert-manager", "cert-manager-system", "deployed", "1.20.2", nil),
				helmRec("cert-manager", "tenant-a", "deployed", "0.1.0", stamp("1.19.0")),
			},
			want: map[string]string{"cert-manager": "1.20.2"},
			wantPassed: map[string][]Record{"cert-manager": {
				{Source: "helm", Name: "cert-manager", Namespace: "tenant-a", InstallNamespace: "tenant-a", Status: "deployed"},
			}},
		},
		{
			// Two stamped candidates passed over for the same unstamped
			// chosen install are both kept, in record order.
			name: "two stamped tenant installs passed over are both named", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("cert-manager", "tenant-a", "deployed", "0.1.0", stamp("1.19.0")),
				helmRec("cert-manager", "cert-manager-system", "deployed", "1.20.2", nil),
				helmRec("cert-manager", "tenant-b", "deployed", "0.1.0", stamp("1.18.0")),
			},
			want: map[string]string{"cert-manager": "1.20.2"},
			wantPassed: map[string][]Record{"cert-manager": {
				{Source: "helm", Name: "cert-manager", Namespace: "tenant-a", InstallNamespace: "tenant-a", Status: "deployed"},
				{Source: "helm", Name: "cert-manager", Namespace: "tenant-b", InstallNamespace: "tenant-b", Status: "deployed"},
			}},
		},
		{
			// Reader-built unproven records carry no annotations, so no
			// stamp provenance exists to name: with no chosen install the
			// component is unversioned and unstamped.
			name: "an all-unproven component is not stamped", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				unprovenRelease(releaseID{namespace: "cert-manager-system", name: "cert-manager"}, UnprovenDualDriver),
			},
			want: map[string]string{"cert-manager": ""},
			wantUnproven: map[string][]UnprovenRecord{"cert-manager": {
				{Source: "helm", Name: "cert-manager", Namespace: "cert-manager-system", Reason: UnprovenDualDriver},
			}},
		},
		{
			// No install could be chosen here, and an injected folder never
			// supplies one, so its stamp has no chosen install to count
			// beside.
			name: "a stamped injected folder does not stamp an all-unproven component", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				unprovenRelease(releaseID{namespace: "cert-manager-system", name: "cert-manager"}, UnprovenDualDriver),
				helmRec("cert-manager-post", "cert-manager-system", "deployed", "0.1.0", stamp("v0.23.0")),
			},
			want: map[string]string{"cert-manager": ""},
			wantUnproven: map[string][]UnprovenRecord{"cert-manager": {
				{Source: "helm", Name: "cert-manager", Namespace: "cert-manager-system", Reason: UnprovenDualDriver},
			}},
		},
		{
			// A stamped record whose newest revision never deployed still
			// records provenance, so the component remains marked
			// stamped, at no version. A stamp is recorded provenance,
			// not proof AICR installed it.
			name: "a stamped failed release marks its component stamped", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				helmRec("cert-manager", "cert-manager-system", "failed", "0.1.0", stamp("1.20.2")),
			},
			want:        map[string]string{"cert-manager": ""},
			wantStamped: map[string]bool{"cert-manager": true},
		},
		{
			// Two reader-built unproven records and no chosen install, in
			// either order: none carries a stamp, so the component stays
			// unstamped.
			name: "all-unproven records in any order do not stamp the component", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				unprovenRelease(releaseID{namespace: "cert-manager-system", name: "cert-manager"}, UnprovenDualDriver),
				unprovenRelease(releaseID{namespace: "tenant-a", name: "cert-manager"}, UnprovenUnreadable),
			},
			want: map[string]string{"cert-manager": ""},
			wantUnproven: map[string][]UnprovenRecord{"cert-manager": {
				{Source: "helm", Name: "cert-manager", Namespace: "cert-manager-system", Reason: UnprovenDualDriver},
				{Source: "helm", Name: "cert-manager", Namespace: "tenant-a", Reason: UnprovenUnreadable},
			}},
		},
		{
			// An Application carries no chart annotations, so annotations on
			// one are not AICR's stamp even when a fixture sets them.
			name: "an argo application is never stamped", deployer: DeployerArgoCD, comps: comps,
			records: []installedRelease{
				argoRec("cert-manager", "cert-manager-system", "1.20.2", stamp("1.20.2")),
			},
			want: map[string]string{"cert-manager": "1.20.2"},
		},
		{
			// An Application carries no chart annotations, so annotations on
			// one are not AICR's stamp and counting them would report a
			// mapping failure that did not happen.
			name: "an unmatched argo application is never a stamp finding", deployer: DeployerArgoCD, comps: comps,
			records: []installedRelease{
				argoRec("grafana-dashboards", "monitoring", "1.0.0", stamp("v9.9.9")),
			},
			want: map[string]string{},
		},
		{
			// The uninstalled exclusion is Helm's alone: an Application has no
			// release status, so a Status set on one must not be read.
			name: "an argo application is not excluded on a status", deployer: DeployerArgoCD, comps: comps,
			records: []installedRelease{
				{
					Source: sourceArgo, Name: "aicr-gpu-operator", Namespace: "nvidia-gpu-operator",
					Status: helmStatusUninstalled, ChartVersion: "v25.3.3",
				},
			},
			want: map[string]string{"gpu-operator": "v25.3.3"},
		},
		{
			name: "an unplaced application is counted and named", deployer: DeployerArgoCD, comps: comps,
			records: []installedRelease{
				argoRec("teamfoo-gpu-operator", "team-foo", "v25.3.3", nil),
			},
			want: map[string]string{"gpu-operator": ""},
			wantUnproven: map[string][]UnprovenRecord{"gpu-operator": {
				{Source: "argocd", Name: "teamfoo-gpu-operator", Namespace: "team-foo", Reason: UnprovenUnplaced},
			}},
			counts: mappingCounts{unplaced: 1},
		},
		{
			// The reader already counted it as unreadable.
			name: "an unreadable application outside the namespaces stays unreadable", deployer: DeployerArgoCD,
			comps:   comps,
			records: []installedRelease{unreadableApp},
			want:    map[string]string{"gpu-operator": ""},
			wantUnproven: map[string][]UnprovenRecord{"gpu-operator": {
				{Source: "argocd", Name: "tenant-a-gpu-operator", Reason: UnprovenUnreadable},
			}},
		},
		{
			name: "every record behind an unversioned component is named, in reader order", deployer: DeployerArgoCD,
			comps: comps,
			records: []installedRelease{
				argoRec("blue-gpu-operator", "team-blue", "v25.3.3", nil),
				{Source: sourceArgo, Name: "green-gpu-operator", Namespace: "nvidia-gpu-operator", Unproven: true},
			},
			want: map[string]string{"gpu-operator": ""},
			wantUnproven: map[string][]UnprovenRecord{"gpu-operator": {
				{Source: "argocd", Name: "blue-gpu-operator", Namespace: "team-blue", Reason: UnprovenUnplaced},
				{
					Source: "argocd", Name: "green-gpu-operator", Namespace: "nvidia-gpu-operator",
					Reason: UnprovenUnreadable,
				},
			}},
			counts: mappingCounts{unplaced: 1},
		},
		{
			// The placed Application versions the component, so nothing is
			// named.
			name: "an unplaced application beside a placed one is counted, not named", deployer: DeployerArgoCD,
			comps: comps,
			records: []installedRelease{
				argoRec("teamfoo-gpu-operator", "team-foo", "v24.9.0", nil),
				argoRec("aicr-gpu-operator", "nvidia-gpu-operator", "v25.3.3", nil),
			},
			want:   map[string]string{"gpu-operator": "v25.3.3"},
			counts: mappingCounts{unplaced: 1},
		},
		{
			name: "an unplaced application beside an unversioned placed one is named alone", deployer: DeployerArgoCD,
			comps: comps,
			records: []installedRelease{
				argoRec("teamfoo-gpu-operator", "team-foo", "v24.9.0", nil),
				argoRec("aicr-gpu-operator", "nvidia-gpu-operator", "", nil),
			},
			want: map[string]string{"gpu-operator": ""},
			wantUnproven: map[string][]UnprovenRecord{"gpu-operator": {
				{Source: "argocd", Name: "teamfoo-gpu-operator", Namespace: "team-foo", Reason: UnprovenUnplaced},
			}},
			counts: mappingCounts{unplaced: 1},
		},
		{
			name: "an unreadable helm record is named", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				{Source: sourceHelm, Name: "gpu-operator", Namespace: "nvidia-gpu-operator", Unproven: true},
			},
			want: map[string]string{"gpu-operator": ""},
			wantUnproven: map[string][]UnprovenRecord{"gpu-operator": {
				{Source: "helm", Name: "gpu-operator", Namespace: "nvidia-gpu-operator", Reason: UnprovenUnreadable},
			}},
		},
		{
			name: "an unproven install chosen over a healthy tenant is named", deployer: DeployerHelm, comps: comps,
			records: []installedRelease{
				{
					Source: sourceHelm, Name: "gpu-operator", Namespace: "nvidia-gpu-operator",
					Unproven: true, UnprovenReason: UnprovenDualDriver,
				},
				helmRec("gpu-operator", "tenant-a", "deployed", "v24.9.0", nil),
			},
			want: map[string]string{"gpu-operator": ""},
			wantUnproven: map[string][]UnprovenRecord{"gpu-operator": {
				{Source: "helm", Name: "gpu-operator", Namespace: "nvidia-gpu-operator", Reason: UnprovenDualDriver},
			}},
		},
		{
			name: "an unproven tenant passed over for a failed install is not named", deployer: DeployerHelm,
			comps: comps,
			records: []installedRelease{
				{
					Source: sourceHelm, Name: "gpu-operator", Namespace: "tenant-a",
					Unproven: true, UnprovenReason: UnprovenDualDriver,
				},
				helmRec("gpu-operator", "nvidia-gpu-operator", "failed", "v25.3.3", nil),
			},
			want: map[string]string{"gpu-operator": ""},
		},
		{
			// The reader already counted it as unreadable.
			name: "an unreadable flux record matched loosely is not counted unplaced", deployer: DeployerFlux,
			comps: comps,
			records: []installedRelease{
				{Source: sourceHelm, Name: "legacy-gpu-operator", Namespace: "tenant-a", Unproven: true},
			},
			want: map[string]string{"gpu-operator": ""},
			wantUnproven: map[string][]UnprovenRecord{"gpu-operator": {
				{Source: "helm", Name: "legacy-gpu-operator", Namespace: "tenant-a", Reason: UnprovenUnreadable},
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := installedVersions(tt.deployer, tt.comps, tt.records)
			if (err != nil) != tt.wantErr {
				t.Fatalf("installedVersions() error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				if errorstest.ReportedCode(err) != errors.ErrCodeConflict {
					t.Errorf("installedVersions() error code = %v, want CONFLICT", err)
				}
				return
			}
			if !reflect.DeepEqual(got.versions, tt.want) {
				t.Errorf("installedVersions() = %v, want %v", got.versions, tt.want)
			}
			if !reflect.DeepEqual(got.stamped, tt.wantStamped) {
				t.Errorf("installedVersions() stamped = %v, want %v", got.stamped, tt.wantStamped)
			}
			if !reflect.DeepEqual(got.owned, tt.wantOwned) {
				t.Errorf("installedVersions() owned = %v, want %v", got.owned, tt.wantOwned)
			}
			if !reflect.DeepEqual(got.passedOverStamped, tt.wantPassed) {
				t.Errorf("installedVersions() passedOverStamped = %v, want %v", got.passedOverStamped, tt.wantPassed)
			}
			if !reflect.DeepEqual(got.unproven, tt.wantUnproven) {
				t.Errorf("installedVersions() unproven = %+v, want %+v", got.unproven, tt.wantUnproven)
			}
			if got.counts != tt.counts {
				t.Errorf("installedVersions() counts = %+v, want %+v", got.counts, tt.counts)
			}
		})
	}
}

// TestCombineMergesHelmFirst pins the merge order argocd-helm depends on: its
// app-of-apps is a Helm release and its per-component Applications are the
// per-component truth, so Argo may only fill what Helm left unanswered.
func TestCombineMergesHelmFirst(t *testing.T) {
	comps := []Component{fixtureGPUOperator, fixtureCertManager}

	helmRead := inventoryRead{
		Records:      7,
		Unattributed: 2,
		Unreadable:   1,
		Releases: []installedRelease{
			helmRec("gpu-operator", "nvidia-gpu-operator", "deployed", "v25.3.3", nil),
		},
	}
	argoRead := inventoryRead{
		Records:      4,
		Unattributed: 3,
		Unreadable:   2,
		Releases: []installedRelease{
			// Same component, a different version: Helm's answer must stand.
			argoRec("aicr-gpu-operator", "nvidia-gpu-operator", "v24.9.0", nil),
			argoRec("aicr-cert-manager", "cert-manager-system", "1.20.2", nil),
		},
	}

	got, err := combine(DeployerArgoCDHelm, comps, helmRead, argoRead)
	if err != nil {
		t.Fatalf("combine() error = %v", err)
	}

	want := Result{
		Versions: map[string]string{"gpu-operator": "v25.3.3", "cert-manager": "1.20.2"},
		Source: SourceInfo{
			Helm: HelmInfo{Records: 7, Unattributed: 2, Unreadable: 1},
			Argo: ArgoInfo{Read: true, Applications: 4, Unattributed: 3, Unreadable: 2},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("combine() = %+v, want %+v", got, want)
	}
}

// TestCombineCarriesStampProvenance pins that combine surfaces both halves
// of the provenance split: the component whose chosen install is stamped
// is stamped, and the component whose chosen install is unstamped instead
// names the stamped candidate selection passed over, with the selected
// (unstamped) record's version in the table.
func TestCombineCarriesStampProvenance(t *testing.T) {
	comps := []Component{fixtureGPUOperator, fixtureCertManager}

	helmRead := inventoryRead{
		Records: 3,
		Releases: []installedRelease{
			helmRec("gpu-operator", "nvidia-gpu-operator", "deployed", "0.1.0", stamp("v25.3.3")),
			helmRec("cert-manager", "tenant-a", "deployed", "0.1.0", stamp("1.19.0")),
			helmRec("cert-manager", "cert-manager-system", "deployed", "1.20.2", nil),
		},
	}

	got, err := combine(DeployerHelm, comps, helmRead, inventoryRead{})
	if err != nil {
		t.Fatalf("combine() error = %v", err)
	}
	wantVersions := map[string]string{"gpu-operator": "v25.3.3", "cert-manager": "1.20.2"}
	if !reflect.DeepEqual(got.Versions, wantVersions) {
		t.Errorf("Versions = %v, want %v", got.Versions, wantVersions)
	}
	wantStamped := map[string]bool{"gpu-operator": true}
	if !reflect.DeepEqual(got.Stamped, wantStamped) {
		t.Errorf("Stamped = %v, want %v", got.Stamped, wantStamped)
	}
	wantPassed := map[string][]Record{"cert-manager": {
		{Source: "helm", Name: "cert-manager", Namespace: "tenant-a", InstallNamespace: "tenant-a", Status: "deployed"},
	}}
	if !reflect.DeepEqual(got.PassedOverStamped, wantPassed) {
		t.Errorf("PassedOverStamped = %+v, want %+v", got.PassedOverStamped, wantPassed)
	}
}

// TestCombineCarriesComponentLabelOwnership pins that combine surfaces the
// component-label ownership from the Helm half, the only one that can carry it.
func TestCombineCarriesComponentLabelOwnership(t *testing.T) {
	comps := []Component{fixtureCertManager}

	labeled := helmRec("cert-manager", "cert-manager-system", "deployed", "1.20.2", nil)
	labeled.ComponentLabel = "cert-manager"

	got, err := combine(DeployerHelm, comps, inventoryRead{Records: 1, Releases: []installedRelease{labeled}}, inventoryRead{})
	if err != nil {
		t.Fatalf("combine() error = %v", err)
	}
	want := map[string]bool{"cert-manager": true}
	if !reflect.DeepEqual(got.Owned, want) {
		t.Errorf("Owned = %v, want %v", got.Owned, want)
	}
}

// TestCombineAccountsForUnplacedApplications pins the unplaced count and the
// unversioned component's record names. A component Helm answered keeps
// Helm's answer.
func TestCombineAccountsForUnplacedApplications(t *testing.T) {
	comps := []Component{fixtureGPUOperator, fixtureCertManager}

	helmRead := inventoryRead{Releases: []installedRelease{
		helmRec("cert-manager", "cert-manager-system", "deployed", "1.20.2", nil),
	}}
	argoRead := inventoryRead{
		Records: 2,
		Releases: []installedRelease{
			argoRec("teamfoo-cert-manager", "team-foo", "1.19.0", nil),
			argoRec("teamfoo-gpu-operator", "team-foo", "v25.3.3", nil),
		},
	}

	got, err := combine(DeployerArgoCDHelm, comps, helmRead, argoRead)
	if err != nil {
		t.Fatalf("combine() error = %v", err)
	}

	want := Result{
		Versions: map[string]string{"gpu-operator": "", "cert-manager": "1.20.2"},
		Unproven: map[string][]UnprovenRecord{"gpu-operator": {
			{Source: "argocd", Name: "teamfoo-gpu-operator", Namespace: "team-foo", Reason: UnprovenUnplaced},
		}},
		Source: SourceInfo{
			Argo: ArgoInfo{Read: true, Applications: 2, Unplaced: 2},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("combine() = %+v, want %+v", got, want)
	}
}

// TestReadOptionsValidation refuses a request that cannot be answered before
// any cluster is contacted.
func TestReadOptionsValidation(t *testing.T) {
	tests := []struct {
		name string
		opts Options
		code errors.ErrorCode
	}{
		{
			name: "no deployer",
			opts: Options{Components: []Component{fixtureGPUOperator}},
			code: errors.ErrCodeInvalidRequest,
		},
		{
			name: "unknown deployer",
			opts: Options{Deployer: "kustomize", Components: []Component{fixtureGPUOperator}},
			code: errors.ErrCodeInvalidRequest,
		},
		{
			name: "no components",
			opts: Options{Deployer: DeployerHelm},
			code: errors.ErrCodeInvalidRequest,
		},
		{
			name: "an unnamed component",
			opts: Options{Deployer: DeployerHelm, Components: []Component{{Namespace: "x"}}},
			code: errors.ErrCodeInvalidRequest,
		},
		{
			name: "a duplicate component",
			opts: Options{Deployer: DeployerHelm, Components: []Component{fixtureGPUOperator, fixtureGPUOperator}},
			code: errors.ErrCodeInvalidRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.opts.validate()
			if err == nil {
				t.Fatal("validate() = nil, want an error")
			}
			if errorstest.ReportedCode(err) != tt.code {
				t.Errorf("validate() error = %v, want code %v", err, tt.code)
			}
		})
	}

	valid := Options{Deployer: DeployerFlux, Components: []Component{fixtureGPUOperator, fixtureCertManager}}
	if err := valid.validate(); err != nil {
		t.Errorf("validate() on a well-formed request = %v, want nil", err)
	}
}

// TestReadRefusesBeforeContactingAnyCluster pins that the request is checked
// before a client is built. The test suite has no cluster, so a Read that
// reached the client would fail on that instead — and in production the order
// is what keeps an operator's typo from being reported as a connection
// problem.
func TestReadRefusesBeforeContactingAnyCluster(t *testing.T) {
	_, err := Read(context.Background(), Options{Components: []Component{fixtureGPUOperator}})
	if err == nil {
		t.Fatal("Read() with no deployer = nil, want an error")
	}
	if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Errorf("Read() error = %v, want INVALID_REQUEST", err)
	}
}

// stampedSecret is a Helm storage record whose chart version and stamped
// payload version disagree, which is the shape every generated bundle has.
func stampedSecret(t *testing.T, namespace, release, chartVersion, payloadVersion string) *corev1.Secret {
	t.Helper()
	annotations := ""
	if payloadVersion != "" {
		annotations = fmt.Sprintf(`,"annotations":{%q:%q,%q:"v0.23.0"}`,
			header.AnnotationComponentVersion, payloadVersion, header.AnnotationGeneratedBy)
	}
	payload := encodeReleaseFixture(t, fmt.Sprintf(
		`{"info":{"status":"deployed"},"chart":{"metadata":{"name":%q,"version":%q,"appVersion":"1.0.0"%s}}}`,
		release, chartVersion, annotations))

	return helmSecret(namespace, release, 1, "deployed", payload)
}

// TestReadWiresBothReaders drives the whole mapping layer through the two
// readers, so the record counts, the scope the readers are given, and the
// merge are all exercised against objects rather than against hand-built
// projections.
func TestReadWiresBothReaders(t *testing.T) {
	comps := []Component{fixtureGPUOperator, fixtureCertManager, fixtureDRALabeler}

	// Flux names the release "<targetNamespace>-<name>", so the Helm reader
	// sees nvidia-gpu-operator-gpu-operator and the mapping layer has to undo
	// exactly that transform.
	client := fake.NewSimpleClientset(
		stampedSecret(t, "nvidia-gpu-operator", "nvidia-gpu-operator-gpu-operator", "0.1.0", "v25.3.3"),
		stampedSecret(t, "kube-system", "kube-system-dra-node-labeler", "0.1.0", ""),
		// A foreign release that names no component: dropped, but its record
		// still counts toward what was read.
		stampedSecret(t, "monitoring", "prometheus", "70.1.0", ""),
	)
	dyn := argoClient()

	got, err := read(context.Background(), client, dyn, Options{Deployer: DeployerFlux, Components: comps})
	if err != nil {
		t.Fatalf("read() error = %v", err)
	}

	// dra-node-labeler is present with no comparable version: the wrapper
	// chart carrying it is unstamped and the component has no upstream chart,
	// so the only version in the cluster is the wrapper's own.
	want := map[string]string{"gpu-operator": "v25.3.3", "dra-node-labeler": ""}
	if !reflect.DeepEqual(got.Versions, want) {
		t.Errorf("read() versions = %v, want %v", got.Versions, want)
	}
	if got.Source.Helm.Records != 3 {
		t.Errorf("read() helm records = %d, want 3", got.Source.Helm.Records)
	}
	if got.Source.Argo != (ArgoInfo{}) {
		t.Errorf("read() argo info = %+v, want zero", got.Source.Argo)
	}
}

// TestReadNamesUnplacedApplication drives a prefixed Application deploying
// outside its component's namespaces through the whole read.
func TestReadNamesUnplacedApplication(t *testing.T) {
	comps := []Component{fixtureGPUOperator, fixtureCertManager}
	dyn := argoClient(
		argoAppWith(t, gpuOperatorApp, func(app *unstructured.Unstructured) {
			app.SetName("teamfoo-gpu-operator")
			if err := unstructured.SetNestedField(app.Object, "team-foo", "spec", "destination", "namespace"); err != nil {
				t.Fatalf("set destination namespace: %v", err)
			}
		}),
		argoApp(t, certManagerApp),
	)

	got, err := read(context.Background(), fake.NewSimpleClientset(), dyn,
		Options{Deployer: DeployerArgoCD, Components: comps})
	if err != nil {
		t.Fatalf("read() error = %v", err)
	}

	wantVersions := map[string]string{"gpu-operator": "", "cert-manager": "1.20.2"}
	if !reflect.DeepEqual(got.Versions, wantVersions) {
		t.Errorf("read() versions = %v, want %v", got.Versions, wantVersions)
	}
	wantUnproven := map[string][]UnprovenRecord{"gpu-operator": {
		{Source: "argocd", Name: "teamfoo-gpu-operator", Namespace: "team-foo", Reason: UnprovenUnplaced},
	}}
	if !reflect.DeepEqual(got.Unproven, wantUnproven) {
		t.Errorf("read() unproven = %+v, want %+v", got.Unproven, wantUnproven)
	}
	if want := (ArgoInfo{Read: true, Applications: 2, Unplaced: 1}); got.Source.Argo != want {
		t.Errorf("read() argo info = %+v, want %+v", got.Source.Argo, want)
	}
}

// TestReadNamesDualDriverRelease drives a release whose records both decode,
// one under each storage driver, through the whole read.
func TestReadNamesDualDriverRelease(t *testing.T) {
	comps := []Component{fixtureGPUOperator, fixtureCertManager}
	client := fake.NewSimpleClientset(
		helmSecret("nvidia-gpu-operator", "gpu-operator", 1, "deployed",
			releasePayload(t, "gpu-operator", "nvidia-gpu-operator", "deployed", "gpu-operator", "v25.3.3", 1)),
		helmConfigMap("nvidia-gpu-operator", "gpu-operator", 7, "deployed",
			releasePayload(t, "gpu-operator", "nvidia-gpu-operator", "deployed", "gpu-operator", "v24.9.0", 7)),
	)

	got, err := read(context.Background(), client, argoClient(), Options{Deployer: DeployerHelm, Components: comps})
	if err != nil {
		t.Fatalf("read() error = %v", err)
	}

	if want := map[string]string{"gpu-operator": ""}; !reflect.DeepEqual(got.Versions, want) {
		t.Errorf("read() versions = %v, want %v", got.Versions, want)
	}
	wantUnproven := map[string][]UnprovenRecord{"gpu-operator": {
		{Source: "helm", Name: "gpu-operator", Namespace: "nvidia-gpu-operator", Reason: UnprovenDualDriver},
	}}
	if !reflect.DeepEqual(got.Unproven, wantUnproven) {
		t.Errorf("read() unproven = %+v, want %+v", got.Unproven, wantUnproven)
	}
	if got.Source.Helm.Unreadable != 1 {
		t.Errorf("read() helm unreadable = %d, want 1 for the withheld release", got.Source.Helm.Unreadable)
	}
}

// TestDeployersMatchBundlerConfig fails when a deployer is added to the
// bundler without a name transform here.
//
// The constants in read.go are declared rather than imported, for the reason
// pkg/upgrade's canonicalDeployers gives: pkg/bundler/config is the wrong
// dependency for a package that reads a cluster. This test carries the import
// instead, so the copy cannot drift silently — and a new deployer that nobody
// taught this package would otherwise map every one of its releases to
// nothing, which reads as a cluster with no components installed.
func TestDeployersMatchBundlerConfig(t *testing.T) {
	canonical := config.GetDeployerTypes()

	got := make([]string, 0, len(allDeployers))
	for _, d := range allDeployers {
		got = append(got, string(d))
	}
	sort.Strings(got)

	if !reflect.DeepEqual(got, canonical) {
		t.Errorf("allDeployers = %v, want %v", got, canonical)
	}
}

// TestAttributeRecordGuards covers the branches a validated Options cannot
// reach but the function still has to hold: an unknown deployer, a component
// with no name, and a worse match arriving after a better one.
func TestAttributeRecordGuards(t *testing.T) {
	postNamed := Component{Name: "gpu-operator-post", Namespace: "nvidia-gpu-operator", HasUpstreamChart: true}

	tests := []struct {
		name     string
		deployer Deployer
		comps    []Component
		record   installedRelease
		want     string
		wantKind matchKind
	}{
		{
			name:     "a deployer with no transform matches nothing",
			deployer: Deployer("kustomize"), comps: []Component{fixtureGPUOperator},
			record:   helmRec("gpu-operator", "nvidia-gpu-operator", "deployed", "v25.3.3", nil),
			wantKind: matchNone,
		},
		{
			// strings.HasSuffix(anything, "") is true, so an unnamed component
			// would otherwise claim every Application in its namespace.
			name:     "a component with no name does not match every record",
			deployer: DeployerArgoCD, comps: []Component{{Namespace: "nvidia-gpu-operator"}},
			record:   argoRec("tenant-a-gpu-operator", "nvidia-gpu-operator", "v25.3.3", nil),
			wantKind: matchNone,
		},
		{
			// The reverse declaration order of the phase-precedence case
			// above: here the primary match is found first and the injected
			// one has to be rejected rather than merely not preferred.
			name:     "a later injected match does not displace an earlier primary",
			deployer: DeployerHelm, comps: []Component{postNamed, fixtureGPUOperator},
			record: helmRec("gpu-operator-post", "nvidia-gpu-operator", "deployed", "3.0.0", nil),
			want:   "gpu-operator-post", wantKind: matchPrimary,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, kind := attributeRecord(tt.deployer, tt.comps, tt.record)
			if kind != tt.wantKind {
				t.Fatalf("attributeRecord(%q, %q) kind = %v, want %v",
					tt.deployer, tt.record.Name, kind, tt.wantKind)
			}
			name := ""
			if got >= 0 {
				name = tt.comps[got].Name
			}
			if name != tt.want {
				t.Errorf("attributeRecord(%q, %q) component = %q, want %q",
					tt.deployer, tt.record.Name, name, tt.want)
			}
		})
	}
}

// TestCombineSurfacesAmbiguityFromEitherReader pins that neither side can
// swallow the conflict. The Argo side is the one worth stating: its versions
// only fill what Helm left unanswered, so a merge that skipped them would also
// skip the error they carry.
func TestCombineSurfacesAmbiguityFromEitherReader(t *testing.T) {
	comps := []Component{fixtureGPUOperator}

	helmAmbiguous := inventoryRead{Releases: []installedRelease{
		helmRec("gpu-operator", "tenant-a", "deployed", "v24.9.0", nil),
		helmRec("gpu-operator", "tenant-b", "deployed", "v23.6.0", nil),
	}}
	argoAmbiguous := inventoryRead{Releases: []installedRelease{
		argoRec("blue-gpu-operator", "nvidia-gpu-operator", "v24.9.0", nil),
		argoRec("green-gpu-operator", "nvidia-gpu-operator", "v23.6.0", nil),
	}}

	tests := []struct {
		name              string
		deployer          Deployer
		helm, argo        inventoryRead
		wantErrContains   []string
		rejectErrContains []string
	}{
		{
			name: "from the helm reader", deployer: DeployerHelm, helm: helmAmbiguous,
			wantErrContains: []string{"tenant-a, tenant-b"},
		},
		{
			// One destination namespace, two Applications. The count of
			// installs and the list of namespaces are different facts here.
			name: "from the argo reader", deployer: DeployerArgoCD, argo: argoAmbiguous,
			wantErrContains:   []string{"blue-gpu-operator, green-gpu-operator", "(nvidia-gpu-operator)"},
			rejectErrContains: []string{"nvidia-gpu-operator, nvidia-gpu-operator"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := combine(tt.deployer, comps, tt.helm, tt.argo)
			if err == nil {
				t.Fatal("combine() = nil, want an error")
			}
			if errorstest.ReportedCode(err) != errors.ErrCodeConflict {
				t.Errorf("combine() error = %v, want CONFLICT", err)
			}
			for _, want := range tt.wantErrContains {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
			for _, reject := range tt.rejectErrContains {
				if strings.Contains(err.Error(), reject) {
					t.Errorf("error %q unexpectedly contains %q", err, reject)
				}
			}
		})
	}
}

// TestResolveInstallReportsNamespacesOnce is the Argo shape from the test
// above, read for what it says rather than only for its code.
//
// Two Applications under different name prefixes share one destination
// namespace. Listing a namespace per record made that read "installed in 2
// namespaces (nvidia-gpu-operator, nvidia-gpu-operator)", which asserts a
// namespace conflict that does not exist and points an operator at the wrong
// thing: the discriminator is the two Application names.
func TestResolveInstallReportsNamespacesOnce(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		records []installedRelease
		want    []string
		reject  []string
	}{
		{
			name: "two installs sharing one namespace",
			records: []installedRelease{
				argoRec("green-gpu-operator", "nvidia-gpu-operator", "v23.6.0", nil),
				argoRec("blue-gpu-operator", "nvidia-gpu-operator", "v24.9.0", nil),
			},
			want: []string{
				"2 installs (blue-gpu-operator, green-gpu-operator)",
				"in namespaces (nvidia-gpu-operator)",
				"2 of them are in the \"nvidia-gpu-operator\"",
			},
			reject: []string{"nvidia-gpu-operator, nvidia-gpu-operator"},
		},
		{
			name: "two installs in two namespaces",
			records: []installedRelease{
				helmRec("gpu-operator", "tenant-b", "deployed", "v23.6.0", nil),
				helmRec("gpu-operator", "tenant-a", "deployed", "v24.9.0", nil),
			},
			want: []string{
				"2 installs (gpu-operator, gpu-operator)",
				"in namespaces (tenant-a, tenant-b)",
				"0 of them are in the \"nvidia-gpu-operator\"",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := resolveInstall(fixtureGPUOperator, tt.records)
			if err == nil {
				t.Fatal("resolveInstall() = nil, want an error")
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not say %q", err, want)
				}
			}
			for _, reject := range tt.reject {
				if strings.Contains(err.Error(), reject) {
					t.Errorf("error %q repeats a namespace: %q", err, reject)
				}
			}
		})
	}
}

// TestReadPropagatesReaderFailures pins that a reader's error ends the read.
// An inventory assembled from a partial answer reports the components it could
// not see as newly installed, which is the verdict this command exists to get
// right.
func TestReadPropagatesReaderFailures(t *testing.T) {
	opts := Options{Deployer: DeployerHelm, Components: []Component{fixtureGPUOperator}}

	t.Run("the helm reader", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		client.PrependReactor("list", "secrets", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(
				schema.GroupResource{Resource: "secrets"}, "", stderrors.New("denied"))
		})

		if _, err := read(context.Background(), client, argoClient(), opts); err == nil {
			t.Fatal("read() = nil, want an error")
		}
	})

	t.Run("the argo reader", func(t *testing.T) {
		dyn := argoClient()
		dyn.PrependReactor("list", "applications", func(_ k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(
				schema.GroupResource{Group: "argoproj.io", Resource: "applications"}, "",
				stderrors.New("denied"))
		})

		argoOpts := Options{Deployer: DeployerArgoCD, Components: []Component{fixtureGPUOperator}}
		if _, err := read(context.Background(), fake.NewSimpleClientset(), dyn, argoOpts); err == nil {
			t.Fatal("read() = nil, want an error")
		}
	})
}

// TestReadFindsAComponentOutsideItsRegistryNamespace pins the attribution of
// a component installed somewhere other than the registry default: a recipe
// overlay or mixin moved it (os-talos moves gpu-operator to
// privileged-gpu-operator), --inherit-from kept it where it was, or the
// default itself moved since. Missing it reports the component as newly
// installed, which drops its transition and steps and exits zero.
func TestReadFindsAComponentOutsideItsRegistryNamespace(t *testing.T) {
	moved := Component{Name: "gpu-operator", Namespace: "gpu-operator",
		Namespaces: []string{"privileged-gpu-operator"}, HasUpstreamChart: true}
	registryOnly := Component{Name: "gpu-operator", Namespace: "gpu-operator", HasUpstreamChart: true}

	tests := []struct {
		name     string
		deployer Deployer
		comp     Component
		helm     []runtime.Object
		argo     []runtime.Object
		want     map[string]string
	}{
		{
			name:     "flux, in the recipe's namespace",
			deployer: DeployerFlux, comp: moved,
			helm: []runtime.Object{helmSecret("flux-system", "privileged-gpu-operator-gpu-operator", 1, "deployed",
				releasePayload(t, "privileged-gpu-operator-gpu-operator", "privileged-gpu-operator", "deployed",
					"gpu-operator", "v26.7.0", 1))},
			want: map[string]string{"gpu-operator": "v26.7.0"},
		},
		{
			// Neither namespace the caller knows: the release's own target,
			// from its payload, is what helm-controller composed the name from.
			name:     "flux, in a namespace only the release records",
			deployer: DeployerFlux, comp: registryOnly,
			helm: []runtime.Object{helmSecret("flux-system", "custom-ns-gpu-operator", 1, "deployed",
				releasePayload(t, "custom-ns-gpu-operator", "custom-ns", "deployed", "gpu-operator", "v26.7.0", 1))},
			want: map[string]string{"gpu-operator": "v26.7.0"},
		},
		{
			// The bundle writes this exact name and nothing else does, so it is
			// the component's wherever it deploys.
			name:     "argocd, an exact name in any namespace",
			deployer: DeployerArgoCD, comp: registryOnly,
			argo: []runtime.Object{argoAppWith(t, gpuOperatorApp, func(app *unstructured.Unstructured) {
				if err := unstructured.SetNestedField(app.Object, "custom-ns",
					"spec", "destination", "namespace"); err != nil {
					t.Fatalf("set destination namespace: %v", err)
				}
			})},
			want: map[string]string{"gpu-operator": "v25.10.0"},
		},
		{
			name:     "argocd, a prefixed name in the recipe's namespace",
			deployer: DeployerArgoCD, comp: moved,
			argo: []runtime.Object{argoAppWith(t, gpuOperatorApp, func(app *unstructured.Unstructured) {
				app.SetName("team-gpu-operator")
				if err := unstructured.SetNestedField(app.Object, "privileged-gpu-operator",
					"spec", "destination", "namespace"); err != nil {
					t.Fatalf("set destination namespace: %v", err)
				}
			})},
			want: map[string]string{"gpu-operator": "v25.10.0"},
		},
		{
			// Too loose to take a version from, too close to drop.
			name:     "argocd, a prefixed name in a namespace nobody named",
			deployer: DeployerArgoCD, comp: registryOnly,
			argo: []runtime.Object{argoAppWith(t, gpuOperatorApp, func(app *unstructured.Unstructured) {
				app.SetName("team-gpu-operator")
				if err := unstructured.SetNestedField(app.Object, "custom-ns",
					"spec", "destination", "namespace"); err != nil {
					t.Fatalf("set destination namespace: %v", err)
				}
			})},
			want: map[string]string{"gpu-operator": ""},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := read(t.Context(), fake.NewSimpleClientset(tt.helm...), argoClient(tt.argo...),
				Options{Deployer: tt.deployer, Components: []Component{tt.comp}})
			if err != nil {
				t.Fatalf("read() error = %v", err)
			}
			if !reflect.DeepEqual(got.Versions, tt.want) {
				t.Errorf("read() versions = %v, want %v", got.Versions, tt.want)
			}
		})
	}
}

// TestReadNeverLetsAnUnreadableReleaseVanish pins that a release the read
// found and could not read keeps its component in the table. Withholding it
// reported the component as newly installed: under flux, where no bare name
// is the deployer's own, an undecodable newest revision turned a manual or
// blocked transition into "added" and the run exited zero.
func TestReadNeverLetsAnUnreadableReleaseVanish(t *testing.T) {
	moved := Component{Name: "gpu-operator", Namespace: "gpu-operator",
		Namespaces: []string{"privileged-gpu-operator"}, HasUpstreamChart: true}

	t.Run("the deployer's own name fails the run", func(t *testing.T) {
		client := fake.NewSimpleClientset(
			helmSecret("flux-system", "gpu-operator-gpu-operator", 2, "deployed", undecodablePayload))
		_, err := read(t.Context(), client, argoClient(), Options{Deployer: DeployerFlux, Components: []Component{moved}})
		if err == nil {
			t.Fatal("read() = nil, want the undecodable record to fail the run")
		}
	})

	t.Run("a looser name reads as installed with no version", func(t *testing.T) {
		// tenant-a is no namespace the caller named, so this is only possible.
		client := fake.NewSimpleClientset(
			helmSecret("tenant-a", "tenant-a-gpu-operator", 2, "deployed", undecodablePayload),
			helmSecret("tenant-a", "tenant-a-gpu-operator", 1, "deployed",
				releasePayload(t, "tenant-a-gpu-operator", "tenant-a", "deployed", "gpu-operator", "v25.3.3", 1)))
		got, err := read(t.Context(), client, argoClient(), Options{Deployer: DeployerFlux, Components: []Component{moved}})
		if err != nil {
			t.Fatalf("read() error = %v", err)
		}
		if want := map[string]string{"gpu-operator": ""}; !reflect.DeepEqual(got.Versions, want) {
			t.Errorf("read() versions = %v, want %v", got.Versions, want)
		}
		if got.Source.Helm.Unreadable != 1 {
			t.Errorf("read() unreadable = %d, want 1", got.Source.Helm.Unreadable)
		}
	})
}

// TestReadRunsOnlyTheDeployersReader pins that a read touches only the source
// the deployer writes: a cluster with no Argo CD, or a principal with no
// grant on its CRD, must not fail a helm read.
func TestReadRunsOnlyTheDeployersReader(t *testing.T) {
	deny := func(_ k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "denied"}, "", stderrors.New("denied"))
	}
	comps := []Component{fixtureGPUOperator}

	for _, d := range []Deployer{DeployerHelm, DeployerHelmfile, DeployerTerraform, DeployerFlux, DeployerFleet} {
		t.Run(string(d), func(t *testing.T) {
			dyn := argoClient()
			dyn.PrependReactor("list", "applications", deny)
			got, err := read(t.Context(), fake.NewSimpleClientset(), dyn, Options{Deployer: d, Components: comps})
			if err != nil {
				t.Fatalf("read() error = %v, want the Argo CD source untouched", err)
			}
			if !got.Source.Helm.Read || got.Source.Argo.Read {
				t.Errorf("read() source = %+v, want Helm read and Argo CD not", got.Source)
			}
		})
	}
	for _, d := range []Deployer{DeployerArgoCD, DeployerArgoCDHelm} {
		t.Run(string(d), func(t *testing.T) {
			client := fake.NewSimpleClientset()
			client.PrependReactor("list", "secrets", deny)
			client.PrependReactor("list", "configmaps", deny)
			got, err := read(t.Context(), client, argoClient(), Options{Deployer: d, Components: comps})
			if err != nil {
				t.Fatalf("read() error = %v, want the Helm source untouched", err)
			}
			if got.Source.Helm.Read || !got.Source.Argo.Read {
				t.Errorf("read() source = %+v, want Argo CD read and Helm not", got.Source)
			}
		})
	}
}

// TestReadKeepsAnUnreadablePrefixedApplication is the Argo CD half of the
// rule above: a namePrefix makes every child Application only a possible
// match, so one that cannot be read is tolerated, and dropping it read the
// component as newly installed.
func TestReadKeepsAnUnreadablePrefixedApplication(t *testing.T) {
	broken := argoAppWith(t, gpuOperatorApp, func(app *unstructured.Unstructured) {
		app.SetName("tenant-a-gpu-operator")
		unstructured.RemoveNestedField(app.Object, "spec", "destination", "namespace")
	})
	comp := Component{Name: "gpu-operator", Namespace: "gpu-operator", HasUpstreamChart: true}

	got, err := read(t.Context(), fake.NewSimpleClientset(), argoClient(broken),
		Options{Deployer: DeployerArgoCD, Components: []Component{comp}})
	if err != nil {
		t.Fatalf("read() error = %v", err)
	}
	if want := map[string]string{"gpu-operator": ""}; !reflect.DeepEqual(got.Versions, want) {
		t.Errorf("read() versions = %v, want %v", got.Versions, want)
	}
}
