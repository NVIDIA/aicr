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

package bundler

import (
	"context"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/chainsaw"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
	"github.com/stretchr/testify/require"
)

func TestOLMReadinessHonoursManualPin(t *testing.T) {
	const (
		ns      = "custom-nfd"
		sub     = "nfd"
		old     = "nfd.4.20.0-1"
		pin     = "nfd.4.20.0-2"
		subKind = "Subscription"
		csvKind = "ClusterServiceVersion"
	)

	gate := renderNFDReadiness(t, "Manual", true, nil)
	// Keep negative cases fast while exercising the same assertion execution.
	gate = strings.Replace(gate, "assert: 30s", "assert: 100ms", 1)

	for _, tc := range []struct {
		name, declared, installed, phase, reason string
		wantPass                                 bool
	}{
		{name: "old CSV alone", declared: pin, installed: old},
		{name: "pinned CSV pending", declared: pin, installed: pin, phase: "Pending"},
		{name: "pinned CSV is a copy", declared: pin, installed: pin, phase: "Succeeded", reason: "Copied"},
		{name: "subscription changed", declared: old, installed: pin, phase: "Succeeded"},
		{name: "approved pin succeeded", declared: pin, installed: pin, phase: "Succeeded", wantPass: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fetcher := olmReadinessFetcher{
				subKind + "/" + ns + "/" + sub: olmResource(subKind, ns, sub, map[string]any{"installedCSV": tc.installed}),
				csvKind + "/" + ns + "/" + old: olmResource(csvKind, ns, old, map[string]any{"phase": "Succeeded"}),
			}
			fetcher[subKind+"/"+ns+"/"+sub]["spec"] = map[string]any{"startingCSV": tc.declared}
			if tc.phase != "" {
				status := map[string]any{"phase": tc.phase}
				if tc.reason != "" {
					status["reason"] = tc.reason
				}
				fetcher[csvKind+"/"+ns+"/"+pin] = olmResource(csvKind, ns, pin, status)
			}
			got := chainsaw.Run(t.Context(), []chainsaw.ComponentAssert{{Name: sub, AssertYAML: gate}}, time.Second, fetcher)
			require.Len(t, got, 1)
			require.Equal(t, tc.wantPass, got[0].Passed, got[0].Output)
		})
	}
}

func TestOLMReadinessPreservesUnpinnedAndExternalTests(t *testing.T) {
	for _, tc := range []struct {
		name, approval string
		pin, external  bool
	}{
		{name: "automatic with a starting version", approval: "Automatic", pin: true},
		{name: "manual without a pin", approval: "Manual"},
		{name: "custom data owns the gate", approval: "Manual", pin: true, external: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const gatePath = "components/nfd-ocp-olm/readiness.yaml"
			stock, err := recipe.GetEmbeddedFS().ReadFile(gatePath)
			require.NoError(t, err)
			if tc.external {
				stock = append(stock, []byte("\n# custom gate\n")...)
			}
			require.Equal(t, string(stock), renderNFDReadiness(t, tc.approval, tc.pin, stock))
		})
	}
}

func renderNFDReadiness(t *testing.T, approval string, pin bool, gate []byte) string {
	t.Helper()
	const component = "nfd-ocp-olm"
	const gatePath = "components/" + component + "/readiness.yaml"
	const subscriptionPath = "components/" + component + "/manifests/subscription.yaml"
	if gate == nil {
		var err error
		gate, err = recipe.GetEmbeddedFS().ReadFile(gatePath)
		require.NoError(t, err)
	}
	subscription, err := recipe.GetEmbeddedFS().ReadFile(subscriptionPath)
	require.NoError(t, err)
	values := map[string]any{
		"namespace": "custom-nfd",
		"subscription": map[string]any{
			"name": "nfd", "channel": "stable", "source": "redhat-operators",
			"sourceNamespace": "openshift-marketplace", "installPlanApproval": approval,
			"pins": map[string]any{"4.20": "nfd.4.20.0-2"},
		},
	}
	if pin {
		values["openshiftVersion"] = "4.20"
	}
	got, err := pinOLMReadiness(recipe.ComponentRef{Name: component, Namespace: "custom-nfd"}, gatePath, gate, values,
		map[string][]byte{subscriptionPath: subscription})
	require.NoError(t, err)
	return string(got)
}

type olmReadinessFetcher map[string]map[string]any

func (f olmReadinessFetcher) Fetch(_ context.Context, _, kind, namespace, name string) (map[string]any, error) {
	if obj := f[kind+"/"+namespace+"/"+name]; obj != nil {
		return obj, nil
	}
	return nil, errors.New(errors.ErrCodeNotFound, "fixture resource missing")
}

func (olmReadinessFetcher) List(context.Context, string, string, string, map[string]string) ([]map[string]any, error) {
	return nil, errors.New(errors.ErrCodeInvalidRequest, "expected a named fetch")
}

func olmResource(kind, namespace, name string, status map[string]any) map[string]any {
	return map[string]any{
		"apiVersion": "operators.coreos.com/v1alpha1",
		"kind":       kind,
		"metadata":   map[string]any{"namespace": namespace, "name": name},
		"status":     status,
	}
}
