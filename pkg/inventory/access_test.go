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
	"encoding/json"
	stderrors "errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestReadReleasesInjectedClients(t *testing.T) {
	tests := []struct {
		name     string
		deployer Deployer
		typed    bool
		dynamic  bool
		wantErr  bool
	}{
		{"Helm needs only the typed client", DeployerHelm, true, false, false},
		{"Argo needs only the dynamic client", DeployerArgoCD, false, true, false},
		{"both clients supplied", DeployerHelm, true, true, false},
		{"Helm refuses an incomplete injection", DeployerHelm, false, true, true},
		{"Argo refuses an incomplete injection", DeployerArgoCD, true, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			typed := fake.NewSimpleClientset(helmSecret("tenant-a", "gpu-operator", 1, "deployed",
				releasePayload(t, "gpu-operator", "tenant-a", "deployed", "gpu-operator", "v25.3.3", 1)))
			dyn := argoClient(argoApp(t, gpuOperatorApp))
			opts := Options{Kubeconfig: "/nonexistent/do-not-resolve-kubeconfig", Deployer: tt.deployer,
				Components: []Component{fixtureGPUOperator}}
			if tt.typed {
				opts.Client = typed
			}
			if tt.dynamic {
				opts.DynamicClient = dyn
			}
			got, err := ReadReleases(context.Background(), opts)
			if tt.wantErr {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				field := "Options.DynamicClient"
				if readsHelm(tt.deployer) {
					field = "Options.Client"
				}
				for _, want := range []string{string(tt.deployer), field} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error = %v, want %q", err, want)
					}
				}
				if len(typed.Actions())+len(dyn.Actions()) != 0 {
					t.Fatal("invalid injection contacted the API")
				}
				return
			}
			if err != nil {
				t.Fatalf("ReadReleases() error = %v", err)
			}
			if len(got.Components["gpu-operator"]) != 1 {
				t.Fatalf("injected client was not read: %+v", got)
			}
			if readsHelm(tt.deployer) {
				if len(typed.Actions()) != 2 || len(dyn.Actions()) != 0 {
					t.Fatalf("unexpected API calls: %v / %v", typed.Actions(), dyn.Actions())
				}
			} else if len(typed.Actions()) != 0 || len(dyn.Actions()) != 1 {
				t.Fatalf("unexpected API calls: %v / %v", typed.Actions(), dyn.Actions())
			}
		})
	}
}

func TestReadReleasesNamespaceScope(t *testing.T) {
	tests := []struct {
		name       string
		namespaces []string
		want       []string
	}{
		{"default remains cluster-wide", nil, []string{"tenant-a", "tenant-b", "tenant-c"}},
		{"empty remains cluster-wide", []string{}, []string{"tenant-a", "tenant-b", "tenant-c"}},
		{"one namespace", []string{"tenant-a"}, []string{"tenant-a"}},
		{"multiple namespaces", []string{"tenant-b", "tenant-a"}, []string{"tenant-a", "tenant-b"}},
	}
	for _, tt := range tests {
		for _, deployer := range []Deployer{DeployerHelm, DeployerArgoCD} {
			t.Run(tt.name+"/"+string(deployer), func(t *testing.T) {
				var objects []runtime.Object
				for _, ns := range []string{"tenant-a", "tenant-b", "tenant-c"} {
					payload := releasePayload(t, "gpu-operator", ns, "deployed", "gpu-operator", "v25.3.3", 1)
					if ns == "tenant-b" {
						objects = append(objects, helmConfigMap(ns, "gpu-operator", 1, "deployed", payload))
					} else {
						objects = append(objects, helmSecret(ns, "gpu-operator", 1, "deployed", payload))
					}
				}
				typed := fake.NewSimpleClientset(objects...)
				apps := make([]runtime.Object, 0, 3)
				for _, ns := range []string{"tenant-a", "tenant-b", "tenant-c"} {
					apps = append(apps, argoAppWith(t, gpuOperatorApp, func(app *unstructured.Unstructured) {
						app.SetNamespace(ns)
						if err := unstructured.SetNestedField(app.Object, ns, "spec", "destination", "namespace"); err != nil {
							t.Fatal(err)
						}
					}))
				}
				dyn := argoClient(apps...)
				got, err := ReadReleases(context.Background(), Options{Client: typed, DynamicClient: dyn,
					Deployer: deployer, Components: []Component{fixtureGPUOperator}, Namespaces: tt.namespaces})
				if err != nil {
					t.Fatal(err)
				}
				var namespaces []string
				for _, r := range got.Components["gpu-operator"] {
					namespaces = append(namespaces, r.Namespace)
				}
				if !slices.Equal(namespaces, tt.want) {
					t.Errorf("namespaces = %v, want %v", namespaces, tt.want)
				}
				actions := append(typed.Actions(), dyn.Actions()...)
				wantNamespaces := tt.namespaces
				if len(wantNamespaces) == 0 {
					wantNamespaces = []string{metav1.NamespaceAll}
				}
				multiplier := 1
				if readsHelm(deployer) {
					multiplier = 2
				}
				if len(actions) != multiplier*len(wantNamespaces) {
					t.Fatalf("API calls = %v", actions)
				}
				for _, action := range actions {
					if action.GetVerb() != "list" || !slices.Contains(wantNamespaces, action.GetNamespace()) {
						t.Errorf("unexpected API call: %v", action)
					}
				}
			})
		}
	}
}

func TestReadReleasesPageBudget(t *testing.T) {
	tests := []struct {
		name           string
		maxPages       int
		namespaces     []string
		secretPages    int
		configMapPages int
		wantCalls      int
		wantErr        bool
	}{
		{"unlimited default", 0, nil, 3, 2, 5, false},
		{"exact budget", 3, nil, 2, 1, 3, false},
		{"stops between Secret pages", 1, nil, 2, 1, 1, true},
		{"shared across storage drivers", 2, nil, 2, 1, 2, true},
		{"stops between ConfigMap pages", 2, nil, 1, 2, 2, true},
		{"shared across namespaces", 3, []string{"tenant-a", "tenant-b"}, 1, 1, 3, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			calls := map[string]int{}
			for resource, pages := range map[string]int{"secrets": tt.secretPages, "configmaps": tt.configMapPages} {
				client.PrependReactor("list", resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
					key := resource + "/" + action.GetNamespace()
					calls[key]++
					next := ""
					if calls[key] < pages {
						next = fmt.Sprintf("page-%d", calls[key]+1)
					}
					if resource == "secrets" {
						secret := helmSecret("tenant-a", "gpu-operator", calls[key], "deployed",
							releasePayload(t, "gpu-operator", "tenant-a", "deployed", "gpu-operator", "v25.3.3", calls[key]))
						return true, &corev1.SecretList{ListMeta: metav1.ListMeta{Continue: next}, Items: []corev1.Secret{*secret}}, nil
					}
					return true, &corev1.ConfigMapList{ListMeta: metav1.ListMeta{Continue: next}}, nil
				})
			}
			got, err := ReadReleases(context.Background(), Options{Client: client, Deployer: DeployerHelm,
				Components: []Component{fixtureGPUOperator}, MaxPages: tt.maxPages, Namespaces: tt.namespaces})
			switch {
			case tt.wantErr:
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				if !reflect.DeepEqual(got, Releases{}) {
					t.Fatalf("partial result leaked: %+v", got)
				}
			case err != nil:
				t.Fatal(err)
			case len(got.Components["gpu-operator"]) != 1:
				t.Fatalf("lost the release: %+v", got)
			}
			if len(client.Actions()) != tt.wantCalls {
				t.Errorf("calls = %d, want %d", len(client.Actions()), tt.wantCalls)
			}
		})
	}
}

func TestReadReleasesInvalidAccess(t *testing.T) {
	tests := []struct {
		name       string
		namespaces []string
		maxPages   int
	}{
		{"empty namespace cannot widen access", []string{""}, 0},
		{"mixed scope cannot widen access", []string{"tenant-a", ""}, 0},
		{"invalid namespace", []string{"Tenant_A"}, 0},
		{"duplicate namespace", []string{"tenant-a", "tenant-a"}, 0},
		{"negative budget", nil, -1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			got, err := ReadReleases(context.Background(), Options{Client: client, Deployer: DeployerHelm,
				Components: []Component{fixtureGPUOperator}, Namespaces: tt.namespaces, MaxPages: tt.maxPages})
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			if len(client.Actions()) != 0 || !reflect.DeepEqual(got, Releases{}) {
				t.Fatalf("invalid request performed work: %+v, %v", got, client.Actions())
			}
		})
	}
}

func TestReadReleasesKeepsOnlyPublicMetadata(t *testing.T) {
	for _, driver := range []string{"secrets", "configmaps"} {
		t.Run(driver, func(t *testing.T) {
			payload := encodeReleaseFixture(t, `{"namespace":"tenant-a","info":{"status":"deployed"},
				"chart":{"metadata":{"name":"gpu-operator","version":"v25.3.3","appVersion":"25.3.3",
				"annotations":{"private":"private-annotation"}},"values":{"password":"private-chart-value"}},
				"config":{"password":"private-release-value"},"manifest":"private-manifest","hooks":[{"manifest":"private-hook"}]}`)
			var object runtime.Object = helmSecret("tenant-a", "gpu-operator", 1, "deployed", payload)
			if driver == "configmaps" {
				object = helmConfigMap("tenant-a", "gpu-operator", 1, "deployed", payload)
			}
			got, err := ReadReleases(context.Background(), Options{Client: fake.NewSimpleClientset(object),
				Deployer: DeployerHelm, Components: []Component{fixtureGPUOperator}})
			if err != nil {
				t.Fatal(err)
			}
			want := Releases{Components: map[string][]Record{"gpu-operator": {{Source: "helm", Name: "gpu-operator",
				Namespace: "tenant-a", InstallNamespace: "tenant-a", Status: "deployed"}}}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("metadata = %+v, want %+v", got, want)
			}
			encoded, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(encoded), "private-") {
				t.Fatal("release contents escaped the metadata projection")
			}
		})
	}
}

func TestReadReleasesArgoAuxiliaryScope(t *testing.T) {
	tests := []struct {
		name     string
		maxPages int
		appName  string
		wantErr  bool
	}{
		{"scoped named destination", 0, "cert-manager", false},
		{"budget includes cluster Secrets", 1, "cert-manager", true},
		{"budget failure is fatal for loose matches", 1, "team-cert-manager", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := destinedTo(t, tt.appName, "", "local-cluster")
			secret := clusterSecret("local", "local-cluster", argoInClusterServer)
			// A conflicting registration outside the allowed namespace must
			// never be requested or influence the scoped read.
			foreign := clusterSecret("foreign", "local-cluster", "https://other.example.com")
			foreign.SetNamespace("forbidden")
			dyn := argoClient(app, secret, foreign)
			got, err := ReadReleases(context.Background(), Options{DynamicClient: dyn, Deployer: DeployerArgoCD,
				Components: []Component{fixtureCertManager}, Namespaces: []string{"argocd"}, MaxPages: tt.maxPages})
			if tt.wantErr {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				if !reflect.DeepEqual(got, Releases{}) {
					t.Fatalf("partial result: %+v", got)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if len(got.Components["cert-manager"]) != 1 {
					t.Fatalf("named destination was not resolved: %+v", got)
				}
				if len(dyn.Actions()) != 2 {
					t.Fatalf("API calls = %v", dyn.Actions())
				}
			}
			for _, action := range dyn.Actions() {
				if action.GetNamespace() != "argocd" {
					t.Errorf("out-of-scope API call: %v", action)
				}
			}
		})
	}
}

func TestReadRemembersClusterSecretDenial(t *testing.T) {
	tests := []struct {
		name             string
		laterName        string
		laterDestination string
		wantUnauthorized bool
	}{
		{"unresolved loose matches", "c-cert-manager", "local-cluster", false},
		{"later in-cluster loose match", "c-cert-manager", argoInClusterName, false},
		{"later confident match", "cert-manager", "remote-cluster", true},
	}
	for _, tt := range tests {
		for _, maxPages := range []int{0, 3} {
			t.Run(fmt.Sprintf("%s/MaxPages=%d", tt.name, maxPages), func(t *testing.T) {
				dyn := argoClient(
					destinedTo(t, "a-cert-manager", "", "local-cluster"),
					destinedTo(t, "b-cert-manager", "", "local-cluster"),
					destinedTo(t, tt.laterName, "", tt.laterDestination))
				dyn.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, forbidden("secrets")
				})
				got, err := Read(t.Context(), Options{DynamicClient: dyn, Deployer: DeployerArgoCD,
					Components: []Component{fixtureCertManager}, MaxPages: maxPages})
				if tt.wantUnauthorized {
					errorstest.WantReportedCode(t, err, errors.ErrCodeUnauthorized)
					if !reflect.DeepEqual(got, Result{}) {
						t.Fatalf("partial result: %+v", got)
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					version, present := got.Versions["cert-manager"]
					if !present || version != "" || len(got.Unproven["cert-manager"]) != 3 || got.Source.Argo.Unreadable != 3 {
						t.Fatalf("loose Applications must remain unproven: %+v", got)
					}
				}
				lists := 0
				for _, action := range dyn.Actions() {
					if action.GetVerb() == "list" && action.GetResource().Resource == "secrets" {
						lists++
					}
				}
				if lists != 1 {
					t.Errorf("cluster Secret Lists = %d, want 1", lists)
				}
			})
		}
	}
}

func TestReadReleasesArgoInstanceNamespaceValidation(t *testing.T) {
	tests := []struct {
		name          string
		namespaces    []string
		appNamespaces []string
	}{
		{"empty cannot widen access", []string{""}, []string{"apps-only"}},
		{"invalid namespace", []string{"Argo_Custom"}, []string{"apps-only"}},
		{"duplicate namespace", []string{"apps-only", "apps-only"}, []string{"apps-only"}},
		{"ArgoNamespaces requires Namespaces", []string{"gitops"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := destinedTo(t, "cert-manager", "", "local-cluster")
			app.SetNamespace("apps-only")
			dyn := argoClient(app)
			got, err := ReadReleases(t.Context(), Options{DynamicClient: dyn, Deployer: DeployerArgoCD,
				Components: []Component{fixtureCertManager}, Namespaces: tt.appNamespaces, ArgoNamespaces: tt.namespaces})
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			if !reflect.DeepEqual(got, Releases{}) {
				t.Fatalf("partial result: %+v", got)
			}
			if len(dyn.Actions()) != 0 {
				t.Errorf("invalid instance namespace contacted the API: %v", dyn.Actions())
			}
		})
	}
}

func TestReadReleasesArgoSplitNamespaceAccess(t *testing.T) {
	tests := []struct {
		name       string
		instance   string
		namespaces []string
	}{
		{"default instance", "argocd", nil},
		{"explicit instance", "argocd", []string{"argocd"}},
		{"custom instance", "argocd-custom", []string{"argocd-custom"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			app := destinedTo(t, "cert-manager", "", "local-cluster")
			app.SetNamespace("apps")
			secret := clusterSecret("local", "local-cluster", argoInClusterServer)
			secret.SetNamespace(tt.instance)
			dyn := argoClient(app, secret)
			dyn.PrependReactor("*", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
				resource, namespace := action.GetResource().Resource, action.GetNamespace()
				if action.GetVerb() == "list" &&
					(resource == argoApplicationGVR.Resource && namespace == "apps" || resource == resourceSecrets && namespace == tt.instance) {

					return false, nil, nil
				}
				return true, nil, forbidden(resource)
			})
			got, err := ReadReleases(t.Context(), Options{DynamicClient: dyn, Deployer: DeployerArgoCD,
				Components: []Component{fixtureCertManager}, Namespaces: []string{"apps"}, ArgoNamespaces: tt.namespaces})
			if err != nil {
				t.Fatal(err)
			}
			want := []Record{{Source: "argocd", Name: "cert-manager", Namespace: "cert-manager", InstallNamespace: "cert-manager"}}
			if !reflect.DeepEqual(got.Components["cert-manager"], want) {
				t.Fatalf("named destination was not resolved: %+v", got)
			}
			actions := dyn.Actions()
			if len(actions) != 2 || actions[0].GetResource().Resource != argoApplicationGVR.Resource || actions[0].GetNamespace() != "apps" ||
				actions[1].GetResource().Resource != resourceSecrets || actions[1].GetNamespace() != tt.instance {

				t.Fatalf("unexpected API calls: %v", actions)
			}
		})
	}
}

func TestReadReleasesNamedDestinationUsesOnlyInstanceSecrets(t *testing.T) {
	for _, instance := range []string{"argocd", "argocd-custom"} {
		for _, namespaces := range [][]string{{"apps-only", instance}, {instance, "apps-only"}} {
			for _, deny := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/deny=%t", strings.Join(namespaces, "/"), deny), func(t *testing.T) {
					app := destinedTo(t, "cert-manager", "", "local-cluster")
					app.SetNamespace("apps-only")
					local := clusterSecret("local", "local-cluster", argoInClusterServer)
					local.SetNamespace(instance)
					foreign := clusterSecret("foreign", "local-cluster", "https://other.example.com")
					foreign.SetNamespace("apps-only")
					dyn := argoClient(app, local, foreign)
					dyn.PrependReactor("list", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
						if deny && action.GetNamespace() == "apps-only" {
							return true, nil, forbidden("secrets")
						}
						return false, nil, nil
					})
					opts := Options{DynamicClient: dyn, Deployer: DeployerArgoCD,
						Components: []Component{fixtureCertManager}, Namespaces: namespaces}
					if instance != "argocd" {
						opts.ArgoNamespaces = []string{instance}
					}
					got, err := ReadReleases(t.Context(), opts)
					if err != nil {
						t.Fatal(err)
					}
					if len(got.Components["cert-manager"]) != 1 {
						t.Fatalf("Application-only Secret changed resolution: %+v", got)
					}
					lists := 0
					for _, action := range dyn.Actions() {
						if action.GetResource().Resource == "secrets" {
							lists++
							if action.GetNamespace() != instance {
								t.Errorf("cluster Secrets read outside instance namespace: %v", action)
							}
						}
					}
					if lists != 1 {
						t.Errorf("cluster Secret Lists = %d, want 1", lists)
					}
				})
			}
		}
	}
}

// Check the Continue token each namespace sends over the wire.
func TestReadReleasesPagingAcrossNamespaces(t *testing.T) {
	tests := []struct {
		name     string
		deployer Deployer
		resource string
	}{
		{"Helm Secrets", DeployerHelm, "secrets"},
		{"Helm ConfigMaps", DeployerHelm, "configmaps"},
		{"Applications", DeployerArgoCD, "applications"},
		{"cluster Secrets", DeployerArgoCD, "secrets"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			queries := map[string][]url.Values{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				parts := strings.Split(r.URL.Path, "/")
				if len(parts) < 3 || parts[len(parts)-3] != "namespaces" {
					t.Errorf("unexpected request: %s", r.URL.Path)
					http.NotFound(w, r)
					return
				}
				namespace, resource := parts[len(parts)-2], parts[len(parts)-1]
				mu.Lock()
				queries[namespace+"/"+resource] = append(queries[namespace+"/"+resource], r.URL.Query())
				mu.Unlock()
				page := &unstructured.UnstructuredList{}
				page.SetAPIVersion("v1")
				switch resource {
				case "applications":
					page.SetAPIVersion("argoproj.io/v1alpha1")
					page.SetKind("ApplicationList")
					if tt.resource == "secrets" && namespace == "tenant-a" {
						app := destinedTo(t, "cert-manager", "", "local-cluster")
						app.SetNamespace(namespace)
						page.Items = []unstructured.Unstructured{*app}
					}
				case "secrets":
					page.SetKind("SecretList")
					if tt.deployer == DeployerArgoCD && namespace == "tenant-b" {
						secret := clusterSecret("local", "local-cluster", argoInClusterServer)
						secret.SetNamespace(namespace)
						page.Items = []unstructured.Unstructured{*secret}
					}
				default:
					page.SetKind("ConfigMapList")
				}
				if resource == tt.resource && namespace == "tenant-a" && r.URL.Query().Get("continue") == "" {
					page.SetContinue("page-2")
				}
				w.Header().Set("Content-Type", "application/json")
				if err := json.NewEncoder(w).Encode(page); err != nil {
					t.Errorf("encode page: %v", err)
				}
			}))
			defer server.Close()
			typed, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			dyn, err := dynamic.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			got, err := ReadReleases(t.Context(), Options{Client: typed, DynamicClient: dyn, Deployer: tt.deployer,
				Components: []Component{fixtureCertManager}, Namespaces: []string{"tenant-a", "tenant-b"},
				ArgoNamespaces: []string{"tenant-a", "tenant-b"}, MaxPages: 5})
			if err != nil {
				t.Fatal(err)
			}
			if tt.deployer == DeployerArgoCD && tt.resource == "secrets" && len(got.Components["cert-manager"]) != 1 {
				t.Fatalf("cluster Secret in later namespace did not resolve the destination: %+v", got)
			}
			mu.Lock()
			defer mu.Unlock()
			for namespace, wantTokens := range map[string][]string{"tenant-a": {"", "page-2"}, "tenant-b": {""}} {
				requests := queries[namespace+"/"+tt.resource]
				if len(requests) != len(wantTokens) {
					t.Fatalf("%s requests = %v, want Continue tokens %v", namespace, requests, wantTokens)
				}
				for i, token := range wantTokens {
					if got := requests[i].Get("continue"); got != token {
						t.Errorf("%s request %d Continue = %q, want %q", namespace, i, got, token)
					}
				}
			}
		})
	}
}

func TestReadReleasesArgoNotFoundBetweenNamespaces(t *testing.T) {
	for _, firstPageEmpty := range []bool{false, true} {
		t.Run(fmt.Sprintf("first page empty=%t", firstPageEmpty), func(t *testing.T) {
			dyn := argoClient()
			dyn.PrependReactor("list", "applications", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if action.GetNamespace() == "tenant-b" {
					return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: "argoproj.io", Resource: "applications"}, "")
				}
				page := &unstructured.UnstructuredList{}
				if !firstPageEmpty {
					page.Items = []unstructured.Unstructured{*argoApp(t, gpuOperatorApp)}
				}
				return true, page, nil
			})
			got, err := ReadReleases(context.Background(), Options{DynamicClient: dyn, Deployer: DeployerArgoCD,
				Components: []Component{fixtureGPUOperator}, Namespaces: []string{"tenant-a", "tenant-b"}})
			errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
			if !reflect.DeepEqual(got, Releases{}) {
				t.Fatalf("partial result: %+v", got)
			}
		})
	}
}

func TestReadUsesCallerAccess(t *testing.T) {
	tests := []struct {
		name              string
		operatorNamespace string
		maxPages          int
		denyPlans         bool
		wantCode          errors.ErrorCode
		wantCalls         int
	}{
		{"default operator namespace", "", 0, false, "", 2},
		{"custom operator namespace", "aicr-ops", 0, false, "", 2},
		{"exact page budget", "", 2, false, "", 2},
		{"operator plans share the page budget", "", 1, false, errors.ErrCodeInvalidRequest, 1},
		{"plan denial stays in operator namespace", "aicr-ops", 0, true, errors.ErrCodeUnauthorized, 2},
	}
	for _, tt := range tests {
		for _, deployer := range []Deployer{DeployerArgoCD, DeployerArgoCDHelm} {
			t.Run(tt.name+"/"+string(deployer), func(t *testing.T) {
				app := syncedAt(t, operatorApp("gpu-operator", "gpu-operator", opDigestDeployed, opPlanDigestA), opDigestDeployed)
				app.SetNamespace("apps")
				plan := planConfigMap(t, "plan", opRelease{id: "gpu-operator", digest: opDigestDeployed, version: "v25.3.3"})
				if tt.operatorNamespace != "" {
					plan.SetNamespace(tt.operatorNamespace)
				}
				// A conflicting plan in the Application namespace must not be read.
				foreign := inNamespace(planConfigMap(t, "foreign",
					opRelease{id: "gpu-operator", digest: opDigestDeployed, version: "v26.7.2"}), "apps")
				dyn := argoClient(app, plan, foreign)
				dyn.PrependReactor("*", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
					resource, namespace := action.GetResource().Resource, action.GetNamespace()
					if action.GetVerb() == "list" && (resource == argoApplicationGVR.Resource && namespace == "apps" ||
						resource == resourceConfigMaps && namespace == plan.GetNamespace() && !tt.denyPlans &&
							action.(k8stesting.ListAction).GetListRestrictions().Labels.String() == operatorPlanSelector) {

						return false, nil, nil
					}
					return true, nil, forbidden(resource)
				})
				got, err := Read(t.Context(), Options{Kubeconfig: "/nonexistent/do-not-resolve-kubeconfig",
					DynamicClient: dyn, Deployer: deployer, Components: []Component{fixtureGPUOperator},
					OperatorNamespace: tt.operatorNamespace, Namespaces: []string{"apps"}, MaxPages: tt.maxPages})
				switch {
				case tt.wantCode != "":
					errorstest.WantReportedCode(t, err, tt.wantCode)
					if !reflect.DeepEqual(got, Result{}) {
						t.Fatalf("partial result: %+v", got)
					}
				case err != nil:
					t.Fatal(err)
				case got.Versions["gpu-operator"] != "v25.3.3":
					t.Fatalf("versions = %v", got.Versions)
				}
				actions := dyn.Actions()
				if len(actions) != tt.wantCalls {
					t.Fatalf("API calls = %v, want %d", actions, tt.wantCalls)
				}
				for i, action := range actions {
					resource, namespace := argoApplicationGVR.Resource, "apps"
					if i > 0 {
						resource, namespace = resourceConfigMaps, plan.GetNamespace()
					}
					if action.GetVerb() != "list" || action.GetResource().Resource != resource || action.GetNamespace() != namespace {
						t.Errorf("unexpected API call: %v", action)
					}
				}
			})
		}
	}
}

func TestReadReleasesScopedDenials(t *testing.T) {
	tests := []struct {
		deployer Deployer
		resource string
	}{
		{DeployerHelm, "secrets"},
		{DeployerHelm, "configmaps"},
		{DeployerArgoCD, "applications"},
		{DeployerArgoCD, "secrets"},
	}
	for _, tt := range tests {
		for _, namespace := range []string{"", "argocd"} {
			t.Run(string(tt.deployer)+"/"+tt.resource+"/"+namespace, func(t *testing.T) {
				typed := fake.NewSimpleClientset()
				dyn := argoClient(destinedTo(t, "cert-manager", "", "local-cluster"))
				deny := func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, forbidden(tt.resource)
				}
				typed.PrependReactor("list", tt.resource, deny)
				dyn.PrependReactor("list", tt.resource, deny)
				opts := Options{Client: typed, DynamicClient: dyn, Deployer: tt.deployer,
					Components: []Component{fixtureCertManager}}
				if namespace != "" {
					opts.Namespaces = []string{namespace}
				}
				got, err := ReadReleases(context.Background(), opts)
				errorstest.WantReportedCode(t, err, errors.ErrCodeUnauthorized)
				if !reflect.DeepEqual(got, Releases{}) {
					t.Fatalf("partial result: %+v", got)
				}
				want := "at cluster scope"
				if namespace != "" {
					want = `in namespace "argocd"`
				}
				resource := tt.resource
				if resource == "applications" {
					resource = argoApplicationResource
				}
				if !strings.Contains(err.Error(), "grant 'list "+resource+"' "+want) {
					t.Errorf("denial suggests the wrong scope: %v", err)
				}
				listScope := "across all namespaces"
				if namespace != "" {
					listScope = `in namespace "argocd"`
				}
				if !strings.Contains(err.Error(), "cannot list "+resource+" "+listScope) {
					t.Errorf("denial describes the wrong scope: %v", err)
				}
				for _, action := range append(typed.Actions(), dyn.Actions()...) {
					if action.GetNamespace() != namespace {
						t.Errorf("denial caused an out-of-scope fallback: %v", action)
					}
				}
			})
		}
	}
}

func TestReadAccessBeforeListIn(t *testing.T) {
	tests := []struct {
		name       string
		access     *readAccess
		namespace  string
		namespaces []string
		wantCode   errors.ErrorCode
		wantBudget bool
		wantPages  int
	}{
		{"nil access", nil, "other", []string{"tenant-a"}, "", false, 0},
		{"cluster scope", &readAccess{}, "other", []string{metav1.NamespaceAll}, "", false, 1},
		{"admitted namespace", &readAccess{}, "tenant-a", []string{"tenant-a"}, "", false, 1},
		{"out of scope", &readAccess{}, "other", []string{"tenant-a"}, errors.ErrCodeInvalidRequest, false, 0},
		{"exhausted budget", &readAccess{maxPages: 1, pages: 1}, "tenant-a", []string{"tenant-a"}, errors.ErrCodeInvalidRequest, true, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.access.beforeListIn(tt.namespace, resourceSecrets, tt.namespaces)
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
			} else if err != nil {
				t.Fatal(err)
			}
			if stderrors.Is(err, errPageBudgetExceeded) != tt.wantBudget {
				t.Errorf("budget error = %v, want budget=%t", err, tt.wantBudget)
			}
			if errors.IsTransient(err) {
				t.Errorf("access rejection must not be retryable: %v", err)
			}
			if tt.access != nil && tt.access.pages != tt.wantPages {
				t.Errorf("pages = %d, want %d", tt.access.pages, tt.wantPages)
			}
		})
	}
}

func TestReadReleasesScopedDestinationDiagnostics(t *testing.T) {
	for _, namespaces := range [][]string{nil, {"gitops", "gitops-alt"}} {
		for _, deny := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v/deny=%t", namespaces, deny), func(t *testing.T) {
				app := destinedTo(t, "cert-manager", "", "local-cluster")
				app.SetNamespace("apps")
				secret := clusterSecret("local", "local-cluster", argoInClusterServer)
				secret.SetNamespace("elsewhere")
				dyn := argoClient(app, secret)
				if deny {
					dyn.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
						return true, nil, forbidden("secrets")
					})
				}
				got, err := ReadReleases(t.Context(), Options{DynamicClient: dyn, Deployer: DeployerArgoCD,
					Components: []Component{fixtureCertManager}, Namespaces: []string{"apps"}, ArgoNamespaces: namespaces})
				code := errors.ErrCodeInternal
				if deny {
					code = errors.ErrCodeUnauthorized
				}
				errorstest.WantReportedCode(t, err, code)
				searched := namespaces
				if len(searched) == 0 {
					searched = []string{"argocd"}
				}
				for _, text := range []string{fmt.Sprintf("searched Argo CD namespaces %q", searched), "Options.ArgoNamespaces"} {
					if !strings.Contains(err.Error(), text) {
						t.Errorf("error = %v, want %q", err, text)
					}
				}
				if !reflect.DeepEqual(got, Releases{}) {
					t.Fatalf("partial result: %+v", got)
				}
			})
		}
	}
}

func TestReadReleasesUnscopedDestinationDiagnostics(t *testing.T) {
	for _, deny := range []bool{false, true} {
		t.Run(fmt.Sprintf("deny=%t", deny), func(t *testing.T) {
			dyn := argoClient(destinedTo(t, "cert-manager", "", "unknown-cluster"))
			if deny {
				dyn.PrependReactor("list", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, forbidden("secrets")
				})
			}
			got, err := ReadReleases(t.Context(), Options{DynamicClient: dyn, Deployer: DeployerArgoCD,
				Components: []Component{fixtureCertManager}})
			code := errors.ErrCodeInternal
			if deny {
				code = errors.ErrCodeUnauthorized
			}
			errorstest.WantReportedCode(t, err, code)
			for _, unwanted := range []string{"ArgoNamespaces", "searched Argo CD namespaces"} {
				if strings.Contains(err.Error(), unwanted) {
					t.Errorf("error = %v, unexpectedly contains %q", err, unwanted)
				}
			}
			if !reflect.DeepEqual(got, Releases{}) {
				t.Fatalf("partial result: %+v", got)
			}
		})
	}
}
