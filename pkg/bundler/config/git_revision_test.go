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

package config

import (
	"strings"
	"testing"
)

func TestValidateRepoRevision(t *testing.T) {
	const branchFlag, tagFlag = "--repo-branch", "--repo-tag"
	const ociRepo = "oci://registry.example.com/team/repo"
	tests := []struct {
		name     string
		deployer DeployerType
		repo     string
		branch   string
		tag      string
		want     string
	}{
		{name: "nothing pinned on a deployer without Git", deployer: DeployerHelm},
		{name: "nothing pinned with an OCI repository", deployer: DeployerArgoCD, repo: ociRepo},
		{name: "argocd branch", deployer: DeployerArgoCD, branch: "release/1.2"},
		{name: "flux tag", deployer: DeployerFlux, tag: "v1.0.0+build.1"},
		{name: "fleet tag that reads as a number", deployer: DeployerFleet, tag: "1.10"},
		{name: "quotes are legal in a ref", deployer: DeployerFlux, tag: `v'1"`},
		{name: "a branch named refs", deployer: DeployerFlux, branch: "refs"},
		{name: "both", deployer: DeployerFlux, branch: "a", tag: "b", want: "mutually exclusive"},
		{name: "helm", deployer: DeployerHelm, branch: "a", want: branchFlag + " is only valid"},
		{name: "argocd-helm", deployer: DeployerArgoCDHelm, tag: "a", want: tagFlag + " is only valid"},
		{name: "helmfile", deployer: DeployerHelmfile, tag: "a", want: "is only valid"},
		{name: "terraform", deployer: DeployerTerraform, branch: "a", want: "is only valid"},
		{name: "full branch ref", deployer: DeployerFlux, branch: "refs/heads/release/1", want: `short name "release/1"`},
		{name: "full tag ref", deployer: DeployerFleet, tag: "refs/tags/v1", want: `short name "v1"`},
		{name: "full ref on argocd", deployer: DeployerArgoCD, tag: "refs/tags/v1", want: `short name "v1"`},
		{name: "argocd OCI repository", deployer: DeployerArgoCD, repo: ociRepo, tag: "v1", want: "OCI repository"},
		{name: "flux OCI repository", deployer: DeployerFlux, repo: ociRepo, branch: "a", want: "OCI repository"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := NewConfig(
				WithDeployer(tt.deployer),
				WithRepoURL(tt.repo),
				WithRepoBranch(tt.branch),
				WithRepoTag(tt.tag),
			).ValidateRepoRevision()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}

func TestValidateRepoRevisionRefNames(t *testing.T) {
	for _, name := range []string{
		"@", "-x", "x.", "a..b", "a@{1}", "a b", "a~1", "a^", "a:b", "a?", "a*", "a[", `a\b`,
		"a\nb", "a\x00", "/a", "a/", "a//b", ".a", "a/.b", "a.lock", "a.lock/b",
	} {
		t.Run(name, func(t *testing.T) {
			err := NewConfig(WithDeployer(DeployerArgoCD), WithRepoBranch(name)).ValidateRepoRevision()
			if err == nil || !strings.Contains(err.Error(), "not a valid Git ref name") {
				t.Fatalf("error = %v, want an invalid ref name", err)
			}
		})
	}
}

// The bundler validates its Config too, so a library caller cannot pin a
// revision that no file of the bundle would carry.
func TestConfigValidateRepoRevision(t *testing.T) {
	tests := []struct {
		name string
		opts []Option
		want string
	}{
		{name: "flux tag", opts: []Option{WithDeployer(DeployerFlux), WithRepoTag("v1")}},
		{name: "default deployer", opts: []Option{WithRepoBranch("a")}, want: "is only valid"},
		{
			name: "flux with an OCI source",
			opts: []Option{WithDeployer(DeployerFlux), WithOCISourceName("aicr"), WithRepoTag("v1")},
			want: "OCI repository",
		},
		{
			name: "fleet helmop",
			opts: []Option{WithDeployer(DeployerFleet), WithFleetMode(FleetModeHelmOp), WithRepoBranch("a")},
			want: "--fleet-mode helmop",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := NewConfig(tt.opts...).Validate()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}
