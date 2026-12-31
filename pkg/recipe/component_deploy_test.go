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
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/providertest"
)

func boolPtr(b bool) *bool { return &b }

var componentDeployCases = []struct {
	name    string
	deploy  ComponentDeployConfig
	wantErr string // empty: valid
}{
	{name: "unset"},
	{name: "async with a timeout and retries",
		deploy: ComponentDeployConfig{Wait: boolPtr(false), Timeout: "20m", MaxRetries: 1,
			CRDGroups: []string{"example.com", "scheduling.example.io"}}},
	{name: "timeout that does not parse", deploy: ComponentDeployConfig{Timeout: "twenty minutes"},
		wantErr: `deploy.timeout "twenty minutes" must be a positive Go duration in whole seconds`},
	{name: "zero timeout", deploy: ComponentDeployConfig{Timeout: "0s"},
		wantErr: `deploy.timeout "0s" must be a positive Go duration in whole seconds`},
	{name: "fractional seconds", deploy: ComponentDeployConfig{Timeout: "1500ms"},
		wantErr: `deploy.timeout "1500ms" must be a positive Go duration in whole seconds`},
	{name: "negative retries", deploy: ComponentDeployConfig{MaxRetries: -1},
		wantErr: "deploy.maxRetries must not be negative, got -1"},
	{name: "group without a dot", deploy: ComponentDeployConfig{CRDGroups: []string{"example"}},
		wantErr: `deploy.crdGroups entry "example" must be a unique lowercase DNS subdomain with at least one dot`},
	{name: "uppercase group", deploy: ComponentDeployConfig{CRDGroups: []string{"Example.com"}},
		wantErr: `deploy.crdGroups entry "Example.com" must be a unique lowercase DNS subdomain with at least one dot`},
	{name: "duplicate group", deploy: ComponentDeployConfig{CRDGroups: []string{"example.com", "example.com"}},
		wantErr: `deploy.crdGroups entry "example.com" must be a unique lowercase DNS subdomain with at least one dot`},
	{name: "readiness reads",
		deploy: ComponentDeployConfig{ReadinessReads: []ReadinessRead{
			{Group: "example.com", Resources: []string{"widgets", "gadgets"}},
			{Group: "scheduling.example.io", Resources: []string{"queues"}},
		}}},
	{name: "readiness read of a built-in group", deploy: ComponentDeployConfig{ReadinessReads: []ReadinessRead{
		{Group: "apps", Resources: []string{"deployments"}}}},
		wantErr: `deploy.readinessReads group "apps" must be a unique lowercase DNS subdomain with at least one dot`},
	{name: "readiness read of the core group", deploy: ComponentDeployConfig{ReadinessReads: []ReadinessRead{
		{Group: "", Resources: []string{"secrets"}}}},
		wantErr: `deploy.readinessReads group "" must be a unique lowercase DNS subdomain with at least one dot`},
	{name: "readiness read group twice", deploy: ComponentDeployConfig{ReadinessReads: []ReadinessRead{
		{Group: "example.com", Resources: []string{"widgets"}}, {Group: "example.com", Resources: []string{"gadgets"}}}},
		wantErr: `deploy.readinessReads group "example.com" must be a unique lowercase DNS subdomain with at least one dot`},
	{name: "readiness read without resources", deploy: ComponentDeployConfig{ReadinessReads: []ReadinessRead{
		{Group: "example.com"}}},
		wantErr: `deploy.readinessReads group "example.com" must name at least one resource`},
	{name: "readiness read of every resource", deploy: ComponentDeployConfig{ReadinessReads: []ReadinessRead{
		{Group: "example.com", Resources: []string{"*"}}}},
		wantErr: `deploy.readinessReads resource "*" of group "example.com" must be a unique lowercase resource name`},
	{name: "readiness read of a subresource", deploy: ComponentDeployConfig{ReadinessReads: []ReadinessRead{
		{Group: "example.com", Resources: []string{"widgets/status"}}}},
		wantErr: `deploy.readinessReads resource "widgets/status" of group "example.com" must be a unique lowercase resource name`},
	{name: "readiness read resource twice", deploy: ComponentDeployConfig{ReadinessReads: []ReadinessRead{
		{Group: "example.com", Resources: []string{"widgets", "widgets"}}}},
		wantErr: `deploy.readinessReads resource "widgets" of group "example.com" must be a unique lowercase resource name`},
}

func TestComponentRegistryValidate_Deploy(t *testing.T) {
	for _, tt := range componentDeployCases {
		t.Run(tt.name, func(t *testing.T) {
			registry := &ComponentRegistry{Components: []ComponentConfig{
				{Name: "example", DisplayName: "example", Deploy: tt.deploy},
			}}
			errs := registry.Validate()
			if tt.wantErr == "" {
				if len(errs) != 0 {
					t.Errorf("Validate() = %v, want no errors", errs)
				}
				return
			}
			if len(errs) != 1 || !strings.Contains(errs[0].Error(), tt.wantErr) {
				t.Errorf("Validate() = %v, want one error containing %q", errs, tt.wantErr)
			}
		})
	}
}

// TestLoadRegistry_Deploy pins that an external registry is held to the
// deploy rules at load, and that a valid block reaches the loaded entry.
func TestLoadRegistry_Deploy(t *testing.T) {
	for _, tt := range componentDeployCases {
		t.Run(tt.name, func(t *testing.T) {
			embedded, err := GetComponentRegistry()
			if err != nil {
				t.Fatalf("load embedded registry: %v", err)
			}
			external := ComponentRegistry{
				APIVersion: embedded.APIVersion, Kind: embedded.Kind,
				Components: []ComponentConfig{{
					Name: "example-operator", DisplayName: "Example Operator", Deploy: tt.deploy,
					Helm: HelmConfig{DefaultRepository: "https://charts.example.com",
						DefaultChart: "example/operator", DefaultVersion: "v1.0.0"},
				}},
			}
			data, err := yaml.Marshal(&external)
			if err != nil {
				t.Fatalf("marshal registry: %v", err)
			}
			provider, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), ""),
				LayeredProviderConfig{ExternalDir: providertest.WriteDir(t, map[string][]byte{RegistryFileName: data})})
			if err != nil {
				t.Fatalf("layer registry: %v", err)
			}
			t.Cleanup(func() { EvictCachedRegistry(provider) })

			registry, err := GetComponentRegistryFor(provider)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("GetComponentRegistryFor() error = %v, want one containing %q", err, tt.wantErr)
				}
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				return
			}
			if err != nil {
				t.Fatalf("GetComponentRegistryFor() error = %v", err)
			}
			got := registry.Get("example-operator").Deploy
			if got.Timeout != tt.deploy.Timeout || got.MaxRetries != tt.deploy.MaxRetries ||
				!slices.Equal(got.CRDGroups, tt.deploy.CRDGroups) || got.Waits() != tt.deploy.Waits() ||
				!reflect.DeepEqual(got.ReadinessReads, tt.deploy.ReadinessReads) {

				t.Errorf("loaded deploy = %+v, want %+v", got, tt.deploy)
			}
		})
	}
}

func TestComponentDeployConfig_Accessors(t *testing.T) {
	if !(ComponentDeployConfig{}).Waits() {
		t.Error("an unset wait must keep the deployer's default, which waits")
	}
	if (ComponentDeployConfig{Wait: boolPtr(false)}).Waits() {
		t.Error("wait: false must not wait")
	}
	if got := (ComponentDeployConfig{Timeout: "20m"}).TimeoutDuration(); got != 20*time.Minute {
		t.Errorf("TimeoutDuration() = %v, want 20m", got)
	}
	if got := (ComponentDeployConfig{}).TimeoutDuration(); got != 0 {
		t.Errorf("TimeoutDuration() of an unset timeout = %v, want 0", got)
	}
}
