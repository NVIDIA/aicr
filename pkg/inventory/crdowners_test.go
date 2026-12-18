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
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/k8s/labels"
)

var crdGVK = schema.GroupVersionKind{Group: "apiextensions.k8s.io", Version: "v1", Kind: "CustomResourceDefinition"}

// helmOwnedCRD is a CRD carrying the metadata Helm checks before it adopts an
// object into release, installed in namespace.
func helmOwnedCRD(name, release, namespace string) *metav1.PartialObjectMetadata {
	return partialObject(crdGVK, "", name,
		map[string]string{labels.ManagedBy: helmManagedByValue},
		map[string]string{helmReleaseNameAnnotation: release, helmReleaseNamespaceAnnotation: namespace})
}

func gatewayOwner() CRDOwner {
	return CRDOwner{
		Name:      "gateways.gateway.networking.k8s.io",
		Component: "gateway-api-crds",
		Release:   "gateway-api-crds",
		Namespace: "gateway-api-system",
	}
}

func TestScanCRDOwners(t *testing.T) {
	t.Parallel()

	want := gatewayOwner()
	tests := []struct {
		name          string
		crd           *metav1.PartialObjectMetadata
		wantInstalled int
		wantFindings  []CRDOwnerMismatch
	}{
		{name: "the CRD is not installed"},
		{
			name:          "the release that installs it already owns it",
			crd:           helmOwnedCRD(want.Name, want.Release, want.Namespace),
			wantInstalled: 1,
		},
		{
			name:          "another release owns it",
			crd:           helmOwnedCRD(want.Name, "agentgateway-crds-post", "agentgateway-system"),
			wantInstalled: 1,
			wantFindings: []CRDOwnerMismatch{{
				CRDOwner: want, LiveRelease: "agentgateway-crds-post", LiveNamespace: "agentgateway-system",
			}},
		},
		{
			name:          "another release in the same namespace owns it",
			crd:           helmOwnedCRD(want.Name, "gateway-api-crds-old", want.Namespace),
			wantInstalled: 1,
			wantFindings: []CRDOwnerMismatch{{
				CRDOwner: want, LiveRelease: "gateway-api-crds-old", LiveNamespace: want.Namespace,
			}},
		},
		{
			name:          "the same release name in another namespace owns it",
			crd:           helmOwnedCRD(want.Name, want.Release, "default"),
			wantInstalled: 1,
			wantFindings:  []CRDOwnerMismatch{{CRDOwner: want, LiveRelease: want.Release, LiveNamespace: "default"}},
		},
		{
			name:          "nothing Helm recognizes owns it",
			crd:           partialObject(crdGVK, "", want.Name, nil, nil),
			wantInstalled: 1,
			wantFindings:  []CRDOwnerMismatch{{CRDOwner: want}},
		},
		{
			name: "the release annotations are there without Helm's label",
			crd: partialObject(crdGVK, "", want.Name, nil, map[string]string{
				helmReleaseNameAnnotation: want.Release, helmReleaseNamespaceAnnotation: want.Namespace,
			}),
			wantInstalled: 1,
			wantFindings:  []CRDOwnerMismatch{{CRDOwner: want}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// A CRD nobody asked about is never a finding.
			objects := []runtime.Object{partialObject(crdGVK, "", "widgets.example.io", nil, nil)}
			if tt.crd != nil {
				objects = append(objects, tt.crd)
			}
			got, err := scanCRDOwners(t.Context(), scanClient(objects...), []CRDOwner{want})
			if err != nil {
				t.Fatalf("scanCRDOwners() error = %v", err)
			}
			if got.Installed != tt.wantInstalled {
				t.Errorf("Installed = %d, want %d", got.Installed, tt.wantInstalled)
			}
			if !reflect.DeepEqual(got.Findings, tt.wantFindings) {
				t.Errorf("Findings = %+v, want %+v", got.Findings, tt.wantFindings)
			}
		})
	}
}

// Two components listing one CRD is the duplicate CRD owner case resolution
// warns about, and each is still told what the cluster holds.
func TestScanCRDOwnersFindingsFollowRequestOrder(t *testing.T) {
	t.Parallel()

	routes := CRDOwner{Name: "httproutes.gateway.networking.k8s.io", Component: "gateway-api-crds",
		Release: "gateway-api-crds", Namespace: "gateway-api-system"}
	second := CRDOwner{Name: "widgets.example.io", Component: "example-crds",
		Release: "example-crds", Namespace: "gateway-api-system"}
	owners := []CRDOwner{routes, gatewayOwner(), second}
	client := scanClient(
		helmOwnedCRD(gatewayOwner().Name, "old", "old-system"),
		helmOwnedCRD(routes.Name, "old", "old-system"),
		helmOwnedCRD(second.Name, "old", "old-system"),
	)

	got, err := scanCRDOwners(t.Context(), client, owners)
	if err != nil {
		t.Fatalf("scanCRDOwners() error = %v", err)
	}
	want := make([]CRDOwnerMismatch, 0, len(owners))
	for _, owner := range owners {
		want = append(want, CRDOwnerMismatch{CRDOwner: owner, LiveRelease: "old", LiveNamespace: "old-system"})
	}
	if !reflect.DeepEqual(got.Findings, want) {
		t.Errorf("Findings = %+v, want %+v", got.Findings, want)
	}
	if got.Installed != len(owners) {
		t.Errorf("Installed = %d, want one per owner, %d", got.Installed, len(owners))
	}
}

// TestScanCRDOwnersSetsAsideConflictingDestinations keeps a CRD the request
// installs from two releases out of the findings, since no single owner
// satisfies both, and compares an owner requested twice once.
func TestScanCRDOwnersSetsAsideConflictingDestinations(t *testing.T) {
	t.Parallel()

	first := gatewayOwner()
	second := gatewayOwner()
	second.Component, second.Release = "example-crds", "example-crds"
	sameRelease := gatewayOwner()
	sameRelease.Component = "gateway-api-crds-again"
	routes := CRDOwner{Name: "httproutes.gateway.networking.k8s.io", Component: "gateway-api-crds",
		Release: "gateway-api-crds", Namespace: "gateway-api-system"}
	client := scanClient(
		helmOwnedCRD(first.Name, "old", "old-system"),
		helmOwnedCRD(routes.Name, "old", "old-system"),
	)

	got, err := scanCRDOwners(t.Context(), client, []CRDOwner{first, routes, second, sameRelease, routes})
	if err != nil {
		t.Fatalf("scanCRDOwners() error = %v", err)
	}
	want := CRDOwnersResult{
		Compared:  1,
		Installed: 1,
		Findings:  []CRDOwnerMismatch{{CRDOwner: routes, LiveRelease: "old", LiveNamespace: "old-system"}},
		Conflicts: []CRDOwnerConflict{{Name: first.Name, Owners: []CRDOwner{first, second}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("scanCRDOwners() =\n%+v\nwant\n%+v", got, want)
	}

	// With every CRD in conflict nothing is left to compare, so no cluster
	// is read, here through a kubeconfig that does not exist.
	got, err = ScanCRDOwners(t.Context(),
		CRDOwnersOptions{Kubeconfig: "/nonexistent/kubeconfig", Owners: []CRDOwner{first, second}})
	if err != nil || got.Compared != 0 || len(got.Conflicts) != 1 {
		t.Errorf("ScanCRDOwners() of conflicts only = %+v, %v, want the conflict and no read", got, err)
	}
}

func TestScanCRDOwnersWithNoOwnersContactsNothing(t *testing.T) {
	t.Parallel()

	client := scanClient()
	got, err := scanCRDOwners(t.Context(), client, nil)
	if err != nil {
		t.Fatalf("scanCRDOwners() error = %v", err)
	}
	if got.Installed != 0 || got.Findings != nil {
		t.Errorf("result = %+v, want it empty", got)
	}
	if actions := client.Actions(); len(actions) != 0 {
		t.Errorf("actions = %v, want none", actions)
	}
	// Before any client is built, as ScanAtRisk does.
	if _, err = ScanCRDOwners(t.Context(), CRDOwnersOptions{Kubeconfig: "/does/not/exist"}); err != nil {
		t.Errorf("ScanCRDOwners() with no owners error = %v, want no cluster contacted", err)
	}
}

// The kubeconfig names nothing, so a request that reached a client would fail
// on it: nothing to look for is answered without one, and a malformed owner
// is reported as that and not as a broken kubeconfig.
func TestScanCRDOwnersAnswersBeforeDialing(t *testing.T) {
	t.Parallel()

	complete := CRDOwner{Component: "widgets", Name: "widgets.example.io", Release: "r", Namespace: "n"}
	tests := []struct {
		name     string
		owners   []CRDOwner
		wantCode errors.ErrorCode
		wantText string
	}{
		{name: "nothing to look for"},
		{name: "an incomplete owner", owners: []CRDOwner{{Component: "widgets", Release: "r", Namespace: "n"}},
			wantCode: errors.ErrCodeInvalidRequest, wantText: "component widgets"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := ScanCRDOwners(t.Context(), CRDOwnersOptions{Kubeconfig: "/nonexistent/kubeconfig", Owners: tt.owners})
			if tt.wantText == "" {
				if err != nil || got.Installed != 0 || got.Findings != nil {
					t.Errorf("ScanCRDOwners() = %+v, %v, want an empty result", got, err)
				}
				return
			}
			errorstest.WantError(t, err, tt.wantCode, tt.wantText)
		})
	}

	if _, err := ScanCRDOwners(t.Context(),
		CRDOwnersOptions{Kubeconfig: "/nonexistent/kubeconfig", Owners: []CRDOwner{complete}}); err == nil {
		t.Error("ScanCRDOwners() read a cluster through a kubeconfig that does not exist")
	}
}

func TestScanCRDOwnersRejectsAnIncompleteOwner(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		owner CRDOwner
	}{
		{"no CRD name", CRDOwner{Component: "widgets", Release: "r", Namespace: "n"}},
		{"no release", CRDOwner{Component: "widgets", Name: "widgets.example.io", Namespace: "n"}},
		{"no namespace", CRDOwner{Component: "widgets", Name: "widgets.example.io", Release: "r"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := scanClient()
			_, err := scanCRDOwners(t.Context(), client, []CRDOwner{tt.owner})
			// The message is all the report shows, so it names the component.
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "component widgets")
			if actions := client.Actions(); len(actions) != 0 {
				t.Errorf("actions = %v, want the request refused before any read", actions)
			}
		})
	}
}

func TestScanCRDOwnersFailsOnAListDenial(t *testing.T) {
	t.Parallel()

	client := scanClient()
	client.PrependReactor("list", "customresourcedefinitions",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(
				schema.GroupResource{Group: crdGVK.Group, Resource: "customresourcedefinitions"}, "",
				stderrors.New("User cannot list resource at the cluster scope"))
		})

	_, err := scanCRDOwners(t.Context(), client, []CRDOwner{gatewayOwner()})
	errorstest.WantError(t, err, errors.ErrCodeUnavailable, crdOwnersSubject)
}

// Every apiserver serves CRDs, so a 404 on the list is a broken endpoint and
// not a cluster that holds none of them.
func TestScanCRDOwnersFailsWhenCRDsAreNotServed(t *testing.T) {
	t.Parallel()

	client := scanClient()
	client.PrependReactor("list", "customresourcedefinitions",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewNotFound(
				schema.GroupResource{Group: crdGVK.Group, Resource: "customresourcedefinitions"}, "")
		})

	_, err := scanCRDOwners(t.Context(), client, []CRDOwner{gatewayOwner()})
	errorstest.WantError(t, err, errors.ErrCodeUnavailable, "does not serve")
}

// Installed counts what Expected counts, so the two agree when nothing is
// missing even if one CRD was asked about twice.
// TestScanCRDOwnersCountsInstalledOfCompared counts each compared CRD the
// cluster holds once, however often it was requested.
func TestScanCRDOwnersCountsInstalledOfCompared(t *testing.T) {
	t.Parallel()

	first, second := gatewayOwner(), gatewayOwner()
	second.Name = "httproutes.gateway.networking.k8s.io"
	absent := gatewayOwner()
	absent.Name = "absent.example.io"

	got, err := scanCRDOwners(t.Context(),
		scanClient(helmOwnedCRD(first.Name, first.Release, first.Namespace),
			helmOwnedCRD(second.Name, "old", "old-system")),
		[]CRDOwner{first, second, absent, first})
	if err != nil {
		t.Fatalf("scanCRDOwners() error = %v", err)
	}
	if got.Compared != 3 || got.Installed != 2 {
		t.Errorf("Compared, Installed = %d, %d, want 2 of the 3 CRDs installed", got.Compared, got.Installed)
	}
}

// crdPage is a CRD list page as the apiserver serves it, with each item named
// by names and helm-owned by release old in namespace old-system.
func crdPage(continueToken string, names ...string) string {
	items := make([]string, 0, len(names))
	for _, name := range names {
		items = append(items, fmt.Sprintf(`{"kind":"PartialObjectMetadata","apiVersion":"meta.k8s.io/v1",`+
			`"metadata":{"name":%q,"labels":{%q:%q},"annotations":{%q:"old",%q:"old-system"}}}`,
			name, labels.ManagedBy, helmManagedByValue, helmReleaseNameAnnotation, helmReleaseNamespaceAnnotation))
	}

	return fmt.Sprintf(`{"kind":"PartialObjectMetadataList","apiVersion":"meta.k8s.io/v1",`+
		`"metadata":{"continue":%q},"items":[%s]}`, continueToken, strings.Join(items, ","))
}

// expiredCRDList is the 410 the apiserver answers an expired continue token
// with, carrying fresh, a token into its latest snapshot.
func expiredCRDList(fresh string) string {
	return fmt.Sprintf(`{"kind":"Status","apiVersion":"v1","metadata":{"continue":%q},"status":"Failure",`+
		`"message":"The provided continue parameter is too old","reason":"Expired","code":410}`, fresh)
}

func TestScanCRDOwnersPages(t *testing.T) {
	t.Parallel()

	want := gatewayOwner()
	var mu sync.Mutex
	var tokens []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := r.URL.Query().Get("continue")
		mu.Lock()
		tokens = append(tokens, token)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if token == "" {
			_, _ = w.Write([]byte(crdPage("page-2", "widgets.example.io")))

			return
		}
		_, _ = w.Write([]byte(crdPage("", want.Name)))
	}))
	t.Cleanup(srv.Close)

	got, err := scanCRDOwners(t.Context(), metadataClient(t, srv), []CRDOwner{want})
	if err != nil {
		t.Fatalf("scanCRDOwners() error = %v", err)
	}
	if len(got.Findings) != 1 || got.Findings[0].LiveRelease != "old" {
		t.Errorf("Findings = %+v, want the CRD on the second page", got.Findings)
	}
	mu.Lock()
	defer mu.Unlock()
	if wantTokens := []string{"", "page-2"}; !reflect.DeepEqual(tokens, wantTokens) {
		t.Errorf("continue tokens sent = %q, want %q", tokens, wantTokens)
	}
}

// A 410 for an expired continue token offers a token into a later snapshot.
// Following it would join two snapshots, so the scan reads the list again
// from its first page, a bounded number of times.
func TestScanCRDOwnersRestartsAnExpiredList(t *testing.T) {
	t.Parallel()

	want := gatewayOwner()
	// dropped is on the first page of the abandoned snapshot only. The
	// restarted list no longer holds it, so it is neither installed nor found.
	dropped := want
	dropped.Name = "dropped.example.io"
	tests := []struct {
		name string
		// expiries is how many times the second page answers with a 410.
		expiries    int
		wantErr     bool
		wantRestart int
	}{
		{"an expired page restarts the list", 1, false, 1},
		{"expiring on every restart fails the scan", defaults.CRDOwnersListRestarts + 1, true,
			defaults.CRDOwnersListRestarts},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var mu sync.Mutex
			var tokens []string
			expired, firsts := 0, 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				token := r.URL.Query().Get("continue")
				mu.Lock()
				defer mu.Unlock()
				tokens = append(tokens, token)
				w.Header().Set("Content-Type", "application/json")
				switch token {
				case "":
					firsts++
					if firsts == 1 {
						_, _ = w.Write([]byte(crdPage("page-2", "widgets.example.io", dropped.Name)))

						return
					}
					_, _ = w.Write([]byte(crdPage("page-2", "widgets.example.io")))
				case "page-2":
					if expired < tt.expiries {
						expired++
						w.WriteHeader(http.StatusGone)
						_, _ = w.Write([]byte(expiredCRDList("later-snapshot")))

						return
					}
					_, _ = w.Write([]byte(crdPage("", want.Name)))
				default:
					t.Errorf("request sent continue token %q, which joins two snapshots", token)
					w.WriteHeader(http.StatusBadRequest)
				}
			}))
			t.Cleanup(srv.Close)

			got, err := scanCRDOwners(t.Context(), metadataClient(t, srv), []CRDOwner{want, dropped})
			mu.Lock()
			restarts := 0
			for _, token := range tokens[1:] {
				if token == "" {
					restarts++
				}
			}
			mu.Unlock()
			if restarts != tt.wantRestart {
				t.Errorf("restarts = %d, want %d (tokens sent: %q)", restarts, tt.wantRestart, tokens)
			}
			if tt.wantErr {
				errorstest.WantError(t, err, errors.ErrCodeUnavailable, "times in a row")

				return
			}
			if err != nil {
				t.Fatalf("scanCRDOwners() error = %v", err)
			}
			if got.Installed != 1 || len(got.Findings) != 1 || got.Findings[0].Name != want.Name {
				t.Errorf("result = %+v, want only %s installed and found, nothing from the abandoned snapshot",
					got, want.Name)
			}
		})
	}
}

func TestScanCRDOwnersHonorsCancellation(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	client := scanClient()
	_, err := scanCRDOwners(ctx, client, []CRDOwner{gatewayOwner()})
	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
	if actions := client.Actions(); len(actions) != 0 {
		t.Errorf("actions = %v, want none after cancellation", actions)
	}
}

// TestScanCRDOwnersNamesItsReadOnAnAbortMidList covers the abort that lands
// while the List is in flight: the message has to name this read, not the
// at-risk scan that shares the list helper.
func TestScanCRDOwnersNamesItsReadOnAnAbortMidList(t *testing.T) {
	t.Parallel()

	client := scanClient()
	client.PrependReactor("list", "customresourcedefinitions",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, stderrors.Join(stderrors.New("get customresourcedefinitions"), context.Canceled)
		})
	_, err := scanCRDOwners(t.Context(), client, []CRDOwner{gatewayOwner()})
	errorstest.WantError(t, err, errors.ErrCodeCanceled, crdOwnersSubject)
}

func TestCRDOwners(t *testing.T) {
	t.Parallel()

	comps := []ManifestCRDs{
		{Component: "gateway-api-crds", Namespace: "gateway-api-system",
			Post: []string{"gateways.gateway.networking.k8s.io", "httproutes.gateway.networking.k8s.io"}},
		{Component: "agentgateway-crds", Namespace: "agentgateway-system", WithChart: true,
			Pre: []string{"early.example.io"}, Post: []string{"late.example.io"}},
		{Component: "no-crds", Namespace: "default", WithChart: true},
		{Component: "chart-only", Namespace: "default", ChartOnly: true, Post: []string{"only.example.io"}},
	}
	owner := func(name, component, release, namespace string) CRDOwner {
		return CRDOwner{Name: name, Component: component, Release: release, Namespace: namespace}
	}
	tests := []struct {
		deployer Deployer
		want     []CRDOwner
		wantOK   bool
	}{
		// A component with no chart of its own carries its manifests in its
		// one release; beside a chart they go to the injected -post release.
		{DeployerHelm, []CRDOwner{
			owner("gateways.gateway.networking.k8s.io", "gateway-api-crds", "gateway-api-crds", "gateway-api-system"),
			owner("httproutes.gateway.networking.k8s.io", "gateway-api-crds", "gateway-api-crds", "gateway-api-system"),
			owner("early.example.io", "agentgateway-crds", "agentgateway-crds-pre", "agentgateway-system"),
			owner("late.example.io", "agentgateway-crds", "agentgateway-crds-post", "agentgateway-system"),
			owner("only.example.io", "chart-only", "chart-only", "default"),
		}, true},
		{DeployerFlux, []CRDOwner{
			owner("gateways.gateway.networking.k8s.io", "gateway-api-crds",
				"gateway-api-system-gateway-api-crds", "gateway-api-system"),
			owner("httproutes.gateway.networking.k8s.io", "gateway-api-crds",
				"gateway-api-system-gateway-api-crds", "gateway-api-system"),
			owner("early.example.io", "agentgateway-crds",
				"agentgateway-system-agentgateway-crds-pre", "agentgateway-system"),
			owner("late.example.io", "agentgateway-crds",
				"agentgateway-system-agentgateway-crds-post", "agentgateway-system"),
			// Flux alone gives a chart named without a repository a release
			// of its own, and the manifests a -post release beside it.
			owner("only.example.io", "chart-only", "default-chart-only-post", "default"),
		}, true},
		// Argo CD applies manifests without Helm's ownership check.
		{DeployerArgoCD, nil, false},
		{DeployerArgoCDHelm, nil, false},
	}
	for _, tt := range tests {
		t.Run(string(tt.deployer), func(t *testing.T) {
			t.Parallel()

			got, unknown, ok := CRDOwners(tt.deployer, comps)
			if !reflect.DeepEqual(got, tt.want) || unknown != nil || ok != tt.wantOK {
				t.Errorf("CRDOwners() = %+v, %v, want %+v, %v", got, ok, tt.want, tt.wantOK)
			}
			// A deployer that checks ownership says so with nothing to check.
			if _, _, ok = CRDOwners(tt.deployer, nil); ok != tt.wantOK {
				t.Errorf("CRDOwners() with no components ok = %v, want %v", ok, tt.wantOK)
			}
		})
	}
}

// TestCRDOwnersReportsUnknownReleases names the release a phase whose CRDs
// could not be read installs from, and leaves the component's other phase
// compared. With no namespace a flux release's name is not known either, and
// a release with no namespace is listed even when its CRDs were all read,
// while its phase with no CRDs is not.
func TestCRDOwnersReportsUnknownReleases(t *testing.T) {
	t.Parallel()

	comps := []ManifestCRDs{
		{Component: "agentgateway-crds", Namespace: "agentgateway-system", WithChart: true,
			Pre: []string{"static.example.io"}, PreUnknown: "pre does not render", Post: []string{"late.example.io"}},
		{Component: "loose", Post: []string{"loose.example.io"}, PostUnknown: "no namespace"},
		{Component: "bare", Post: []string{"bare.example.io"}},
	}
	const bareReason = "component bare sets no namespace, so the CRDs its manifest files install cannot be " +
		"compared with the cluster"
	tests := []struct {
		deployer    Deployer
		wantOwners  []CRDOwner
		wantUnknown []UnknownRelease
	}{
		{DeployerHelm,
			[]CRDOwner{
				// A CRD known in a phase that is also partly unknown is compared.
				{Name: "static.example.io", Component: "agentgateway-crds",
					Release: "agentgateway-crds-pre", Namespace: "agentgateway-system"},
				{Name: "late.example.io", Component: "agentgateway-crds",
					Release: "agentgateway-crds-post", Namespace: "agentgateway-system"},
				// No namespace to compare loose.example.io in.
			},
			[]UnknownRelease{
				{Component: "agentgateway-crds", Release: "agentgateway-crds-pre", Namespace: "agentgateway-system",
					Reason: "pre does not render"},
				{Component: "loose", Release: "loose", Reason: "no namespace"},
				{Component: "bare", Release: "bare", Reason: bareReason},
			}},
		{DeployerFlux,
			[]CRDOwner{
				{Name: "static.example.io", Component: "agentgateway-crds",
					Release: "agentgateway-system-agentgateway-crds-pre", Namespace: "agentgateway-system"},
				{Name: "late.example.io", Component: "agentgateway-crds",
					Release: "agentgateway-system-agentgateway-crds-post", Namespace: "agentgateway-system"},
				// No release to compare loose.example.io with.
			},
			[]UnknownRelease{
				{Component: "agentgateway-crds", Release: "agentgateway-system-agentgateway-crds-pre",
					Namespace: "agentgateway-system", Reason: "pre does not render"},
				{Component: "loose", Reason: "no namespace"},
				{Component: "bare", Reason: bareReason},
			}},
	}
	for _, tt := range tests {
		t.Run(string(tt.deployer), func(t *testing.T) {
			t.Parallel()

			owners, unknown, ok := CRDOwners(tt.deployer, comps)
			if !ok || !reflect.DeepEqual(owners, tt.wantOwners) || !reflect.DeepEqual(unknown, tt.wantUnknown) {
				t.Errorf("CRDOwners() =\n%+v\n%+v, %v\nwant\n%+v\n%+v", owners, unknown, ok,
					tt.wantOwners, tt.wantUnknown)
			}
		})
	}
}
