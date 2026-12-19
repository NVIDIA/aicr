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

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
)

func declareInferenceGateway(fields map[string]any) map[string]any {
	return map[string]any{recipe.InferenceGatewayOverrideKey: fields}
}

func TestResolveInferenceGatewayProfile(t *testing.T) {
	agentgateway := InferenceGatewayProfile{
		Component: "agentgateway", GatewayClass: "agentgateway", GatewayName: "inference-gateway",
		Namespace: "agentgateway-system", Probe: GatewayProbeServiceEndpoints,
	}
	// The registry declares agentgateway; recipe resolution and
	// recipe.InferenceGatewayRefs copy that declaration onto its ref.
	agentgatewayRef := func(namespace string) recipe.ComponentRef {
		return recipe.ComponentRef{Name: "agentgateway", Namespace: namespace,
			InferenceGateway: &recipe.InferenceGatewayConfig{GatewayClass: "agentgateway"}}
	}
	exampleDeclared := recipe.ComponentRef{
		Name: "example-gateway", Namespace: "example-gateway-system",
		Overrides: declareInferenceGateway(map[string]any{"gatewayClass": "example-gateway-class", "dataPlane": "gateway-address"}),
	}

	tests := []struct {
		name    string
		refs    []recipe.ComponentRef
		want    *InferenceGatewayProfile
		wantErr string
	}{
		{name: "no refs"},
		{name: "no gateway component", refs: []recipe.ComponentRef{{Name: "gpu-operator"}}},
		{name: "declared agentgateway", refs: []recipe.ComponentRef{agentgatewayRef("agentgateway-system")}, want: &agentgateway},
		{
			name: "a declaration takes the resolved ref namespace",
			refs: []recipe.ComponentRef{agentgatewayRef("gw-system")},
			want: func() *InferenceGatewayProfile { p := agentgateway; p.Namespace = "gw-system"; return &p }(),
		},
		{
			// A gateway is found by its declaration, never by its name.
			name: "agentgateway without a declaration is not a gateway",
			refs: []recipe.ComponentRef{{Name: "agentgateway", Namespace: "agentgateway-system"}},
		},
		{
			name: "disabled gateway is not a gateway",
			refs: []recipe.ComponentRef{func() recipe.ComponentRef {
				r := agentgatewayRef("agentgateway-system")
				r.Overrides = map[string]any{"enabled": false}
				return r
			}()},
		},
		{
			name: "typed declaration sets the Gateway name and probe",
			refs: []recipe.ComponentRef{{Name: "edge", Namespace: "edge-system",
				InferenceGateway: &recipe.InferenceGatewayConfig{GatewayClass: "edge-class", Gateway: "edge-gateway",
					DataPlane: "gateway-address"}}},
			want: &InferenceGatewayProfile{Component: "edge", GatewayClass: "edge-class", GatewayName: "edge-gateway",
				Namespace: "edge-system", Probe: GatewayProbeGatewayAddress},
		},
		{
			name: "typed declaration with an unknown probe",
			refs: []recipe.ComponentRef{{Name: "edge", Namespace: "edge-system",
				InferenceGateway: &recipe.InferenceGatewayConfig{GatewayClass: "edge-class", DataPlane: "tcp-dial"}}},
			wantErr: `inferenceGateway.dataPlane "tcp-dial" is not one of`,
		},
		{
			name: "typed declaration without gatewayClass",
			refs: []recipe.ComponentRef{{Name: "edge", Namespace: "edge-system",
				InferenceGateway: &recipe.InferenceGatewayConfig{Gateway: "edge-gateway"}}},
			wantErr: "declares inferenceGateway without gatewayClass",
		},
		{
			name: "declared gateway with the address probe",
			refs: []recipe.ComponentRef{exampleDeclared},
			want: &InferenceGatewayProfile{
				Component: "example-gateway", GatewayClass: "example-gateway-class", GatewayName: "inference-gateway",
				Namespace: "example-gateway-system", Probe: GatewayProbeGatewayAddress,
			},
		},
		{
			name: "declared gateway renames the Gateway object",
			refs: []recipe.ComponentRef{{
				Name: "edge", Namespace: "edge-system",
				Overrides: declareInferenceGateway(map[string]any{"gatewayClass": "edge-class", "gateway": "edge-gateway"}),
			}},
			want: &InferenceGatewayProfile{
				Component: "edge", GatewayClass: "edge-class", GatewayName: "edge-gateway",
				Namespace: "edge-system", Probe: GatewayProbeServiceEndpoints,
			},
		},
		{
			name: "the deprecated override applies over a typed declaration",
			refs: []recipe.ComponentRef{func() recipe.ComponentRef {
				r := agentgatewayRef("agentgateway-system")
				r.Overrides = declareInferenceGateway(map[string]any{"gatewayClass": "agentgateway-v2"})
				return r
			}()},
			want: func() *InferenceGatewayProfile { p := agentgateway; p.GatewayClass = "agentgateway-v2"; return &p }(),
		},
		{
			name: "declared without gatewayClass",
			refs: []recipe.ComponentRef{{
				Name: "example-gateway", Namespace: "example-gateway-system",
				Overrides: declareInferenceGateway(map[string]any{"dataPlane": "gateway-address"}),
			}},
			wantErr: "without gatewayClass",
		},
		{
			name: "declared without a resolved namespace",
			refs: []recipe.ComponentRef{{
				Name: "example-gateway", Overrides: declareInferenceGateway(map[string]any{"gatewayClass": "example-gateway-class"}),
			}},
			wantErr: "no resolved namespace",
		},
		{
			name: "empty gateway name",
			refs: []recipe.ComponentRef{{
				Name: "example-gateway", Namespace: "example-gateway-system",
				Overrides: declareInferenceGateway(map[string]any{"gatewayClass": "example-gateway-class", "gateway": ""}),
			}},
			wantErr: "may not be empty",
		},
		{
			// The evidence collector passes the name to kubectl as a bare
			// argument, where a leading dash reads as a flag.
			name: "gateway name that would read as a kubectl flag",
			refs: []recipe.ComponentRef{{
				Name: "example-gateway", Namespace: "example-gateway-system",
				Overrides: declareInferenceGateway(map[string]any{"gatewayClass": "example-gateway-class", "gateway": "--server=http://attacker:8080"}),
			}},
			wantErr: `overrides.inferenceGateway.gateway "--server=http://attacker:8080" is not a valid Kubernetes name`,
		},
		{
			name: "gateway name with a newline",
			refs: []recipe.ComponentRef{{
				Name: "example-gateway", Namespace: "example-gateway-system",
				Overrides: declareInferenceGateway(map[string]any{"gatewayClass": "example-gateway-class", "gateway": "pool-vip\nother"}),
			}},
			wantErr: "is not a valid Kubernetes name",
		},
		{
			name: "gateway class that would read as a kubectl flag",
			refs: []recipe.ComponentRef{{
				Name: "example-gateway", Namespace: "example-gateway-system",
				Overrides: declareInferenceGateway(map[string]any{"gatewayClass": "-kubeconfig=/tmp/x"}),
			}},
			wantErr: `overrides.inferenceGateway.gatewayClass "-kubeconfig=/tmp/x" is not a valid Kubernetes name`,
		},
		{
			name:    "namespace that is not a DNS-1123 label",
			refs:    []recipe.ComponentRef{agentgatewayRef("-n=kube-system")},
			wantErr: `namespace "-n=kube-system" is not a valid Kubernetes name`,
		},
		{
			name: "unknown dataPlane probe",
			refs: []recipe.ComponentRef{{
				Name: "example-gateway", Namespace: "example-gateway-system",
				Overrides: declareInferenceGateway(map[string]any{"gatewayClass": "example-gateway-class", "dataPlane": "tcp-dial"}),
			}},
			wantErr: "is not one of",
		},
		{
			name: "unknown key",
			refs: []recipe.ComponentRef{{
				Name: "example-gateway", Namespace: "example-gateway-system",
				Overrides: declareInferenceGateway(map[string]any{"gatewayClass": "example-gateway-class", "port": "80"}),
			}},
			wantErr: "unknown overrides.inferenceGateway key",
		},
		{
			name: "unknown keys are reported in a stable order",
			refs: []recipe.ComponentRef{{
				Name: "example-gateway", Namespace: "example-gateway-system",
				Overrides: map[string]any{recipe.InferenceGatewayOverrideKey: map[string]any{
					"gatewayClass": "example-gateway-class", "zeta": "x", "alpha": "y",
				}},
			}},
			wantErr: `unknown overrides.inferenceGateway key "alpha"`,
		},
		{
			name: "near-miss key is an error, not a chart value",
			refs: []recipe.ComponentRef{{
				Name: "example-gateway", Namespace: "example-gateway-system",
				Overrides: map[string]any{"inference-gateway": map[string]any{"gatewayClass": "example-gateway-class"}},
			}},
			wantErr: `override key "inference-gateway" is not recognised`,
		},
		{
			name: "snake_case near miss is an error too",
			refs: []recipe.ComponentRef{{
				Name: "example-gateway", Namespace: "example-gateway-system",
				Overrides: map[string]any{"inference_gateway": map[string]any{"gatewayClass": "example-gateway-class"}},
			}},
			wantErr: `override key "inference_gateway" is not recognised`,
		},
		{
			name: "declaration is not a mapping",
			refs: []recipe.ComponentRef{{
				Name: "example-gateway", Namespace: "example-gateway-system",
				Overrides: map[string]any{recipe.InferenceGatewayOverrideKey: "yes"},
			}},
			wantErr: "must be a mapping",
		},
		{
			name: "field is not a string",
			refs: []recipe.ComponentRef{{
				Name: "example-gateway", Namespace: "example-gateway-system",
				Overrides: declareInferenceGateway(map[string]any{"gatewayClass": 3}),
			}},
			wantErr: "must be a string",
		},
		{
			name:    "two enabled gateways",
			refs:    []recipe.ComponentRef{agentgatewayRef("agentgateway-system"), exampleDeclared},
			wantErr: "more than one inference gateway component [agentgateway, example-gateway]",
		},
		{
			name: "a disabled second gateway does not collide",
			refs: []recipe.ComponentRef{agentgatewayRef("agentgateway-system"), {
				Name: "example-gateway", Namespace: "example-gateway-system",
				Overrides: map[string]any{
					"enabled":                          false,
					recipe.InferenceGatewayOverrideKey: map[string]any{"gatewayClass": "example-gateway-class"},
				},
			}},
			want: &agentgateway,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, found, err := ResolveInferenceGatewayProfile(tt.refs)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil (profile %+v)", tt.wantErr, got)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error %q does not contain %q", err.Error(), tt.wantErr)
				}
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if found != (tt.want != nil) {
				t.Fatalf("found = %v, profile %+v, want %+v", found, got, tt.want)
			}
			if found && got != *tt.want {
				t.Errorf("got %+v, want %+v", got, *tt.want)
			}
		})
	}
}

func TestInferenceGatewayProfile_IsProxyName(t *testing.T) {
	tests := []struct {
		name    string
		gateway string
		in      string
		want    bool
	}{
		{"exact proxy name", "inference-gateway", "inference-gateway", true},
		{"proxy with suffix", "inference-gateway", "inference-gateway-proxy", true},
		{"controller-manager excluded", "inference-gateway", "inference-gateway-controller-manager", false},
		{"webhook excluded", "inference-gateway", "inference-gateway-webhook", false},
		{"metrics excluded", "inference-gateway", "inference-gateway-metrics", false},
		{"gateway named after a marker matches itself", "metrics-gateway", "metrics-gateway", true},
		{"gateway named after a marker matches its proxy suffix", "metrics-gateway", "metrics-gateway-proxy", true},
		{"gateway named after a marker still excludes its control plane", "metrics-gateway", "metrics-gateway-metrics", false},
		{"unrelated name without the prefix", "inference-gateway", "agentgateway-controller-manager", false},
		{"substring inside another word is not a match", "gw", "legacy-gw-ingress", false},
		{"short name matches only itself or its own suffixes", "gw", "gw-proxy", true},
		{"short name is not a prefix without the dash", "api", "apiserver", false},
		{"renamed gateway matches its own name", "edge-gateway", "edge-gateway-proxy", true},
		{"renamed gateway ignores the conventional name", "edge-gateway", "inference-gateway", false},
		{"empty name", "inference-gateway", "", false},
		{"empty gateway name matches nothing", "", "inference-gateway", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := InferenceGatewayProfile{GatewayName: tt.gateway}
			if got := p.IsProxyName(tt.in); got != tt.want {
				t.Errorf("IsProxyName(%q) with gateway %q = %v, want %v", tt.in, tt.gateway, got, tt.want)
			}
		})
	}
}

func TestDefaultInferenceGatewayProfile(t *testing.T) {
	got := DefaultInferenceGatewayProfile()
	if got.Component != "agentgateway" || got.Namespace != "agentgateway-system" ||
		got.GatewayName != DefaultInferenceGatewayName || got.Probe != GatewayProbeServiceEndpoints {

		t.Errorf("unexpected default profile %+v", got)
	}
	// The default is a copy: mutating it must not change what the next caller sees.
	got.Namespace = "elsewhere"
	if DefaultInferenceGatewayProfile().Namespace != "agentgateway-system" {
		t.Error("DefaultInferenceGatewayProfile returned shared state")
	}
}

// Through v1.x agentgateway is recognized by name, as v1.5 did, for an input
// older than InferenceGatewayInputVersion and for one in which no enabled ref
// carries recipe.InferenceGatewayConfig.
func TestResolveInputInferenceGatewayProfile(t *testing.T) {
	agentgateway := recipe.ComponentRef{Name: "agentgateway", Namespace: "gw-system"}
	custom := recipe.ComponentRef{Name: "edge", Namespace: "edge-system",
		InferenceGateway: &recipe.InferenceGatewayConfig{GatewayClass: "edge-class"}}
	legacyRename := recipe.ComponentRef{Name: "agentgateway", Namespace: "gw-system",
		Overrides: declareInferenceGateway(map[string]any{"gateway": "edge-gateway"})}
	tests := []struct {
		name      string
		input     *ValidationInput
		wantFound bool
		want      InferenceGatewayProfile
		wantErr   string
	}{
		{name: "no input"},
		{
			name:      "older input: agentgateway by name",
			input:     &ValidationInput{InputVersion: InferenceGatewayInputVersion - 1, ComponentRefs: []recipe.ComponentRef{agentgateway}},
			wantFound: true,
			want: InferenceGatewayProfile{Component: "agentgateway", GatewayClass: "agentgateway",
				GatewayName: DefaultInferenceGatewayName, Namespace: "gw-system", Probe: GatewayProbeServiceEndpoints},
		},
		{
			name:      "unversioned input: agentgateway by name",
			input:     &ValidationInput{ComponentRefs: []recipe.ComponentRef{agentgateway}},
			wantFound: true,
			want: InferenceGatewayProfile{Component: "agentgateway", GatewayClass: "agentgateway",
				GatewayName: DefaultInferenceGatewayName, Namespace: "gw-system", Probe: GatewayProbeServiceEndpoints},
		},
		{
			name:      "older input: its override still renames the Gateway",
			input:     &ValidationInput{InputVersion: InferenceGatewayInputVersion - 1, ComponentRefs: []recipe.ComponentRef{legacyRename}},
			wantFound: true,
			want: InferenceGatewayProfile{Component: "agentgateway", GatewayClass: "agentgateway",
				GatewayName: "edge-gateway", Namespace: "gw-system", Probe: GatewayProbeServiceEndpoints},
		},
		{
			// The by-name fallback fills only a ref that declares nothing.
			name: "older input: agentgateway's typed declaration is kept",
			input: &ValidationInput{InputVersion: InferenceGatewayInputVersion - 1, ComponentRefs: []recipe.ComponentRef{
				{Name: "agentgateway", Namespace: "gw-system", InferenceGateway: &recipe.InferenceGatewayConfig{
					GatewayClass: "agentgateway", Gateway: "edge-gateway"}}}},
			wantFound: true,
			want: InferenceGatewayProfile{Component: "agentgateway", GatewayClass: "agentgateway",
				GatewayName: "edge-gateway", Namespace: "gw-system", Probe: GatewayProbeServiceEndpoints},
		},
		{
			name:    "older input: agentgateway beside a declared gateway is two gateways",
			input:   &ValidationInput{InputVersion: InferenceGatewayInputVersion - 1, ComponentRefs: []recipe.ComponentRef{agentgateway, custom}},
			wantErr: "more than one inference gateway component",
		},
		{
			// A standalone catalog or an input built without the registry
			// fill declares nothing; through v1.x that reads as v1.5 did.
			name:      "current input declaring no gateway: agentgateway by name",
			input:     &ValidationInput{InputVersion: InferenceGatewayInputVersion, ComponentRefs: []recipe.ComponentRef{agentgateway}},
			wantFound: true,
			want: InferenceGatewayProfile{Component: "agentgateway", GatewayClass: "agentgateway",
				GatewayName: DefaultInferenceGatewayName, Namespace: "gw-system", Probe: GatewayProbeServiceEndpoints},
		},
		{
			name:      "current input: agentgateway's own override renames its Gateway",
			input:     &ValidationInput{InputVersion: InferenceGatewayInputVersion, ComponentRefs: []recipe.ComponentRef{legacyRename}},
			wantFound: true,
			want: InferenceGatewayProfile{Component: "agentgateway", GatewayClass: "agentgateway",
				GatewayName: "edge-gateway", Namespace: "gw-system", Probe: GatewayProbeServiceEndpoints},
		},
		{
			name: "current input: agentgateway's own complete override applies over the default",
			input: &ValidationInput{InputVersion: InferenceGatewayInputVersion, ComponentRefs: []recipe.ComponentRef{
				{Name: "agentgateway", Namespace: "gw-system", Overrides: declareInferenceGateway(map[string]any{
					"gatewayClass": "custom", "dataPlane": string(GatewayProbeGatewayAddress)})}}},
			wantFound: true,
			want: InferenceGatewayProfile{Component: "agentgateway", GatewayClass: "custom",
				GatewayName: DefaultInferenceGatewayName, Namespace: "gw-system", Probe: GatewayProbeGatewayAddress},
		},
		{
			name:      "current input: a declared gateway is the only gateway",
			input:     &ValidationInput{InputVersion: InferenceGatewayInputVersion, ComponentRefs: []recipe.ComponentRef{agentgateway, custom}},
			wantFound: true,
			want: InferenceGatewayProfile{Component: "edge", GatewayClass: "edge-class",
				GatewayName: DefaultInferenceGatewayName, Namespace: "edge-system", Probe: GatewayProbeServiceEndpoints},
		},
		{
			// The v1.5 shape: agentgateway was a gateway by name beside it.
			name: "current input: a deprecated override elsewhere is a second gateway",
			input: &ValidationInput{InputVersion: InferenceGatewayInputVersion, ComponentRefs: []recipe.ComponentRef{agentgateway,
				{Name: "edge", Namespace: "edge-system", Overrides: declareInferenceGateway(map[string]any{"gatewayClass": "edge-class"})}}},
			wantErr: "more than one inference gateway component",
		},
		{
			name: "current input: a disabled declaration declares nothing",
			input: &ValidationInput{InputVersion: InferenceGatewayInputVersion, ComponentRefs: []recipe.ComponentRef{agentgateway,
				{Name: "edge", Namespace: "edge-system", Overrides: map[string]any{"enabled": false}, InferenceGateway: custom.InferenceGateway}}},
			wantFound: true,
			want: InferenceGatewayProfile{Component: "agentgateway", GatewayClass: "agentgateway",
				GatewayName: DefaultInferenceGatewayName, Namespace: "gw-system", Probe: GatewayProbeServiceEndpoints},
		},
		{
			name:      "unversioned input, by name without a namespace",
			input:     &ValidationInput{ComponentRefs: []recipe.ComponentRef{{Name: "agentgateway"}}},
			wantFound: true,
			want: InferenceGatewayProfile{Component: "agentgateway", GatewayClass: "agentgateway",
				GatewayName: DefaultInferenceGatewayName, Namespace: "agentgateway-system", Probe: GatewayProbeServiceEndpoints},
		},
		{
			name:      "by name without a namespace: the namespace agentgateway installs to",
			input:     &ValidationInput{InputVersion: InferenceGatewayInputVersion, ComponentRefs: []recipe.ComponentRef{{Name: "agentgateway"}}},
			wantFound: true,
			want: InferenceGatewayProfile{Component: "agentgateway", GatewayClass: "agentgateway",
				GatewayName: DefaultInferenceGatewayName, Namespace: "agentgateway-system", Probe: GatewayProbeServiceEndpoints},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A serialized snapshot shares no pointer or map with the input.
			var before []byte
			if tt.input != nil {
				var err error
				if before, err = json.Marshal(tt.input.ComponentRefs); err != nil {
					t.Fatalf("snapshot: %v", err)
				}
			}
			got, found, err := ResolveInputInferenceGatewayProfile(tt.input)
			if tt.input != nil {
				if after, _ := json.Marshal(tt.input.ComponentRefs); !bytes.Equal(after, before) {
					t.Errorf("the input's refs were changed: %s, want %s", after, before)
				}
			}
			if tt.wantErr != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
				return
			}
			if err != nil || found != tt.wantFound || got != tt.want {
				t.Errorf("ResolveInputInferenceGatewayProfile() = %+v, %v, %v; want %+v, %v", got, found, err, tt.want, tt.wantFound)
			}
		})
	}
}

// A field's error names the declaration that set it, not the last one read.
func TestResolveInferenceGatewayProfileNamesTheFieldsSource(t *testing.T) {
	refs := []recipe.ComponentRef{{Name: "edge", Namespace: "edge-system",
		InferenceGateway: &recipe.InferenceGatewayConfig{Gateway: "Bad_Name"},
		Overrides:        declareInferenceGateway(map[string]any{"gatewayClass": "edge-class"})}}
	_, _, err := ResolveInferenceGatewayProfile(refs)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, `component "edge": inferenceGateway.gateway "Bad_Name"`)
}

// An image that predates InferenceGatewayInputVersion reads agentgateway by
// name and the deprecated override, never the typed declaration.
func TestOlderImageResolvesAnotherInferenceGateway(t *testing.T) {
	agentgateway := func(cfg *recipe.InferenceGatewayConfig) recipe.ComponentRef {
		return recipe.ComponentRef{Name: "agentgateway", Namespace: "agentgateway-system", InferenceGateway: cfg}
	}
	tests := []struct {
		name string
		in   *ValidationInput
		want bool
	}{
		{name: "no input"},
		{name: "no gateway", in: &ValidationInput{InputVersion: InferenceGatewayInputVersion,
			ComponentRefs: []recipe.ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator"}}}},
		{name: "agentgateway as the registry declares it", in: &ValidationInput{InputVersion: InferenceGatewayInputVersion,
			ComponentRefs: []recipe.ComponentRef{agentgateway(&recipe.InferenceGatewayConfig{GatewayClass: "agentgateway"})}}},
		{name: "agentgateway renamed by the deprecated override", in: &ValidationInput{InputVersion: InferenceGatewayInputVersion,
			ComponentRefs: []recipe.ComponentRef{{Name: "agentgateway", Namespace: "agentgateway-system",
				InferenceGateway: &recipe.InferenceGatewayConfig{GatewayClass: "agentgateway"},
				Overrides:        declareInferenceGateway(map[string]any{"gateway": "edge-gateway"})}}}},
		{name: "agentgateway renamed by the typed field", in: &ValidationInput{InputVersion: InferenceGatewayInputVersion,
			ComponentRefs: []recipe.ComponentRef{agentgateway(&recipe.InferenceGatewayConfig{GatewayClass: "agentgateway", Gateway: "edge-gateway"})}},
			want: true},
		{
			// The orchestrator's input is unstamped until the ConfigMap copy;
			// the Jobs read it at ValidationInputVersion.
			name: "unstamped input: a typed declaration beside agentgateway", in: &ValidationInput{
				ComponentRefs: []recipe.ComponentRef{agentgateway(nil), {Name: "edge", Namespace: "edge-system",
					InferenceGateway: &recipe.InferenceGatewayConfig{GatewayClass: "edge-class"},
					Overrides:        declareInferenceGateway(map[string]any{"gatewayClass": "edge-class"})}}},
			want: true,
		},
		{
			// Only this image reads the typed field and fails on it; an older
			// image finds no gateway and would credit its skip.
			name: "a malformed typed declaration an older image cannot see", in: &ValidationInput{
				InputVersion: InferenceGatewayInputVersion, ComponentRefs: []recipe.ComponentRef{{Name: "edge",
					Namespace: "edge-system", InferenceGateway: &recipe.InferenceGatewayConfig{
						GatewayClass: "edge-class", DataPlane: "tcp-dial"}}}},
			want: true,
		},
		{name: "another component declared by the typed field", in: &ValidationInput{InputVersion: InferenceGatewayInputVersion,
			ComponentRefs: []recipe.ComponentRef{{Name: "edge", Namespace: "edge-system",
				InferenceGateway: &recipe.InferenceGatewayConfig{GatewayClass: "edge-class"}}}},
			want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := OlderImageResolvesAnotherInferenceGateway(tt.in); got != tt.want {
				t.Errorf("OlderImageResolvesAnotherInferenceGateway() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestInferencePerfReadsInferenceGateway(t *testing.T) {
	withMode := func(mode string) *ValidationInput {
		return &ValidationInput{Config: ValidationConfig{Performance: &ValidationPhase{
			Constraints: []recipe.Constraint{{Name: InferenceRoutingModeConstraint, Value: mode}}}}}
	}
	tests := []struct {
		name string
		in   *ValidationInput
		want bool
	}{
		{name: "no input"},
		{name: "no performance phase", in: &ValidationInput{}},
		{name: "no routing mode", in: &ValidationInput{Config: ValidationConfig{Performance: &ValidationPhase{}}}},
		{name: "empty routing mode", in: withMode("")},
		{name: "dynamo-router", in: withMode(" " + InferenceRoutingModeDynamoRouter + " ")},
		{name: "gateway-epp", in: withMode(InferenceRoutingModeGatewayEPP), want: true},
		{name: "a mode every image rejects", in: withMode("bogus")},
		{name: "gateway-epp with spaces", in: withMode(" " + InferenceRoutingModeGatewayEPP + " "), want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := InferencePerfReadsInferenceGateway(tt.in); got != tt.want {
				t.Errorf("InferencePerfReadsInferenceGateway() = %v, want %v", got, tt.want)
			}
		})
	}
}
