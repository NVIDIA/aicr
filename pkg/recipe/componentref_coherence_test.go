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
	stderrors "errors"
	"io/fs"
	"strings"
	"testing"

	"aicr.run/pkg/errors"

	"aicr.run/pkg/errors/errorstest"
)

func TestComponentRefCoherenceProblem(t *testing.T) {
	tests := []struct {
		name    string
		ref     ComponentRef
		wantBad bool
	}{
		{
			name: "helm coherent",
			ref:  ComponentRef{Name: "a", Type: ComponentTypeHelm, Source: "https://charts", Chart: "a", Version: "v1"},
		},
		{
			name:    "helm carries kustomize tag",
			ref:     ComponentRef{Name: "a", Type: ComponentTypeHelm, Source: "https://charts", Chart: "a", Version: "v1", Tag: "v2"},
			wantBad: true,
		},
		{
			name:    "helm carries kustomize path",
			ref:     ComponentRef{Name: "a", Type: ComponentTypeHelm, Source: "https://charts", Chart: "a", Version: "v1", Path: "deploy"},
			wantBad: true,
		},
		{
			name: "kustomize coherent local path",
			ref:  ComponentRef{Name: "a", Type: ComponentTypeKustomize, Path: "deploy"},
		},
		{
			name: "kustomize coherent git tag+source+path",
			ref:  ComponentRef{Name: "a", Type: ComponentTypeKustomize, Source: "https://example.com/org/repo", Tag: "v1", Path: "deploy"},
		},
		{
			name:    "kustomize missing path",
			ref:     ComponentRef{Name: "a", Type: ComponentTypeKustomize, Source: "https://example.com/org/repo", Tag: "v1"},
			wantBad: true,
		},
		{
			name:    "kustomize tag without source",
			ref:     ComponentRef{Name: "a", Type: ComponentTypeKustomize, Tag: "v1", Path: "deploy"},
			wantBad: true,
		},
		{
			name:    "kustomize with post-manifests",
			ref:     ComponentRef{Name: "a", Type: ComponentTypeKustomize, Path: "deploy", ManifestFiles: []string{"extra.yaml"}},
			wantBad: true,
		},
		{
			name: "kustomize with pre-manifests is allowed",
			ref:  ComponentRef{Name: "a", Type: ComponentTypeKustomize, Path: "deploy", PreManifestFiles: []string{"ns.yaml"}},
		},
		{
			name:    "empty type",
			ref:     ComponentRef{Name: "a", Version: "v1"},
			wantBad: true,
		},
		{
			name:    "unknown type",
			ref:     ComponentRef{Name: "a", Type: ComponentType("flux")},
			wantBad: true,
		},
		{
			// Lowercase is accepted as backward-compatible input (hand-authored
			// recipes / older clients); the canonical form is Helm. It must be
			// accepted case-insensitively, not rejected as an unsupported type.
			name: "lowercase helm is accepted",
			ref:  ComponentRef{Name: "a", Type: ComponentType("helm"), Source: "https://charts", Chart: "a", Version: "v1"},
		},
		{
			name: "lowercase kustomize is accepted",
			ref:  ComponentRef{Name: "a", Type: ComponentType("kustomize"), Path: "deploy"},
		},
		{
			// Case-insensitivity does not weaken the rules: a lowercase Helm ref
			// still may not carry Kustomize fields.
			name:    "lowercase helm still rejects tag",
			ref:     ComponentRef{Name: "a", Type: ComponentType("helm"), Source: "https://charts", Chart: "a", Version: "v1", Tag: "v2"},
			wantBad: true,
		},
		{
			// Patches are carried through resolution but applied by no deployer;
			// a ref that declares them is rejected rather than silently dropped.
			name:    "helm with patches rejected",
			ref:     ComponentRef{Name: "a", Type: ComponentTypeHelm, Source: "https://charts", Chart: "a", Version: "v1", Patches: []string{"p.yaml"}},
			wantBad: true,
		},
		{
			name:    "kustomize with patches rejected",
			ref:     ComponentRef{Name: "a", Type: ComponentTypeKustomize, Path: "deploy", Patches: []string{"p.yaml"}},
			wantBad: true,
		},
		{
			name: "kustomize documented git form",
			ref: ComponentRef{Name: "a", Type: ComponentTypeKustomize,
				Source: "https://github.com/example/my-app", Tag: "v1.0.0", Path: "deploy/production"},
		},
		{
			name: "kustomize malformed tag",
			ref: ComponentRef{Name: "a", Type: ComponentTypeKustomize,
				Source: "https://github.com/example/my-app", Tag: "v1 0", Path: "deploy"},
			wantBad: true,
		},
		{
			name: "kustomize malformed source",
			ref: ComponentRef{Name: "a", Type: ComponentTypeKustomize,
				Source: "https://github.com/example/my-app?ref=main", Path: "deploy"},
			wantBad: true,
		},
		{
			name: "kustomize path outside the repository",
			ref: ComponentRef{Name: "a", Type: ComponentTypeKustomize,
				Source: "https://github.com/example/my-app", Path: "../deploy"},
			wantBad: true,
		},
		{
			name: "lowercase kustomize malformed tag",
			ref: ComponentRef{Name: "a", Type: "kustomize",
				Source: "https://github.com/example/my-app", Tag: "v1 0", Path: "deploy"},
			wantBad: true,
		},
		{
			name: "helm chart with archive digest",
			ref: ComponentRef{Name: "a", Type: ComponentTypeHelm, Source: "https://charts", Chart: "a", Version: "v1",
				ArchiveDigest: testArchiveDigest},
		},
		{
			name: "sha512 archive digest",
			ref: ComponentRef{Name: "a", Type: ComponentTypeHelm, Source: "https://charts", Chart: "a", Version: "v1",
				ArchiveDigest: "sha512:" + strings.Repeat("a", 128)},
			wantBad: true,
		},
		{
			name: "archive digest on a manifest-only helm ref",
			ref: ComponentRef{Name: "a", Type: ComponentTypeHelm, ManifestFiles: []string{"m.yaml"},
				ArchiveDigest: testArchiveDigest},
			wantBad: true,
		},
		{
			name: "archive digest on a kustomize ref",
			ref: ComponentRef{Name: "a", Type: ComponentTypeKustomize, Source: "https://example.com/org/repo", Tag: "v1",
				Path: "deploy", ArchiveDigest: testArchiveDigest},
			wantBad: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.ref.coherenceProblem()
			if (got != "") != tt.wantBad {
				t.Fatalf("coherenceProblem() = %q, wantBad=%v", got, tt.wantBad)
			}
		})
	}
}

func TestKustomizeFieldProblem(t *testing.T) {
	const source = "https://github.com/example/my-app"
	tests := []struct {
		name    string
		source  string
		path    string
		tag     string
		wantBad string // how the problem text begins, naming the field; "" when well formed
	}{
		{name: "all empty"},
		{name: "documented git form", source: source, path: "deploy/production", tag: "v1.0.0"},
		{name: "git source without a tag", source: source, path: "deploy"},
		{name: "repository root", source: source, path: "."},
		{name: "path that climbs and returns", source: source, path: "deploy/../base"},
		{name: "path with a leading slash", source: source, path: "/deploy"},
		{name: "path that is only a slash", source: source, path: "/"},
		{name: "ssh source", source: "git@github.com:example/my-app.git", path: "deploy", tag: "v1"},
		{name: "ssh URL source", source: "ssh://git@github.com/example/my-app", path: "deploy", tag: "v1"},
		{name: "ssh URL source with a port", source: "ssh://git@example.com:2222/org/repo", path: "deploy", tag: "v1"},
		{name: "ssh address on another host", source: "git@example.com:org/repo.git", path: "deploy", tag: "v1"},
		{name: "http source", source: "http://example.com/org/repo", path: "deploy"},
		{name: "uppercase scheme", source: "HTTPS://example.com/org/repo", path: "deploy"},
		{name: "source with a user and password, which coherence refuses", source: "https://user:example@example.com/org/repo", path: "deploy"},
		{name: "source with a trailing slash", source: source + "/", path: "deploy"},
		{name: "GitHub shorthand", source: "github.com/example/my-app", path: "deploy", tag: "v1"},
		{name: "GitHub shorthand with a colon", source: "github.com:example/my-app", path: "deploy", tag: "v1"},
		{name: "file source", source: "file:///srv/git/my-app", path: "deploy", tag: "v1"},
		{name: "forced git protocol prefix", source: "git::" + source, path: "deploy", tag: "v1"},
		{name: "Azure DevOps source", source: "https://dev.azure.com/org/project/_git/repo", path: "deploy", tag: "v1"},
		{name: "Azure DevOps source with the same marker in path", source: "https://dev.azure.com/org/project/_git/repo", path: "a/_git/b"},
		{name: "Azure DevOps source with a trailing slash", source: "https://dev.azure.com/org/project/_git/repo/", path: "deploy"},
		{name: "organization name ending in the git root marker name", source: "https://example.com/my_git/repo", path: "deploy"},
		{name: "repository name ending in the git root marker name", source: "https://example.com/org/repo_git", path: "deploy"},
		{name: "ssh address with an absolute path", source: "git@example.com:/srv/git/repo.git", path: "deploy"},
		{name: "path with a space", source: source, path: "deploy dir/production"},
		{name: "path ending in the git root marker name", source: source, path: "deploy/_git"},
		{name: "local absolute path", path: "/srv/kustomize/my-app"},
		{name: "local relative path", path: "../kustomize/my-app"},
		{name: "local path with a space", path: "/srv/my kustomize/app"},
		{name: "local path with a query character", path: "what?/deploy"},
		{name: "local path with the git root marker", path: "/srv/_git/app"},
		{name: "commit ID", source: source, path: "deploy", tag: "0d5c27680a1b2c3d4e5f60718293a4b5c6d7e8f9"},
		{name: "branch with a slash", source: source, path: "deploy", tag: "release/1.4"},
		{name: "semver build metadata", source: source, path: "deploy", tag: "v1.0.0+build.5"},
		{name: "full ref name", source: source, path: "deploy", tag: "refs/tags/v1.0.0"},
		{name: "tag with an inner dash", source: source, path: "deploy", tag: "v1.0.0-rc.1"},
		{name: "tag with query separators", source: source, path: "deploy", tag: "a&b;c%2Dd=e"},
		{name: "non-ASCII tag", source: source, path: "deploy", tag: "café"},
		{name: "tag with an inner plus", source: source, path: "deploy", tag: "v1+2"},
		{name: "tag with an inner at sign", source: source, path: "deploy", tag: "team@v1"},
		{name: "tag with an inner dot", source: source, path: "deploy", tag: "a.lock.b/c.d"},
		{name: "symbolic ref", source: source, path: "deploy", tag: "HEAD"},

		{name: "source begins with a dash", source: "-github.com/example/my-app", path: "deploy", wantBad: "a source"},
		{name: "source contains a space", source: "https://github.com/example/my app", path: "deploy", wantBad: "a source"},
		{name: "source has trailing whitespace", source: source + " ", path: "deploy", wantBad: "a source"},
		{name: "source contains a line break", source: source + "\nx", path: "deploy", wantBad: "a source"},
		{name: "source contains a NUL", source: source + "\x00", path: "deploy", wantBad: "a source"},
		{name: "source carries a query", source: source + "?ref=main", path: "deploy", wantBad: "a source"},
		{name: "source is an absolute directory", source: "/srv/git/my-app", path: "deploy", wantBad: "a source"},
		{name: "source is a relative directory", source: "../my-app", path: "deploy", wantBad: "a source"},
		{name: "source is a host without a scheme", source: "gitlab.example.com/org/repo", path: "deploy", wantBad: "a source"},
		{name: "source is an ssh address without a user", source: "example.com:org/repo.git", path: "deploy", wantBad: "a source"},
		{name: "source has the git scheme", source: "git://example.com/org/repo", path: "deploy", wantBad: "a source"},
		{name: "source has the oci scheme", source: "oci://example.com/org/repo", path: "deploy", wantBad: "a source"},
		{name: "source is only a scheme", source: "https://", path: "deploy", wantBad: "a source"},
		{name: "source names no repository", source: "https://example.com", path: "deploy", wantBad: "a source"},
		{name: "source names no repository after the slash", source: "https://example.com/", path: "deploy", wantBad: "a source"},
		{name: "source has no host", source: "https:///org/repo", path: "deploy", wantBad: "a source"},
		{name: "source has a port but no host name", source: "https://:443/org/repo", path: "deploy", wantBad: "a source"},
		{name: "source has a user but no host name", source: "https://user:example@:443/org/repo", path: "deploy", wantBad: "a source"},
		{name: "source has a user and nothing after it", source: "https://user:example@/org/repo", path: "deploy", wantBad: "a source"},
		{name: "ssh address has no host name", source: "git@:org/repo.git", path: "deploy", wantBad: "a source"},
		{name: "ssh address names no repository", source: "git@example.com:", path: "deploy", wantBad: "a source"},
		{name: "file source names no repository", source: "file://", path: "deploy", wantBad: "a source"},
		{name: "file source is only a slash", source: "file:///", path: "deploy", wantBad: "a source"},
		{name: "ssh address names only a slash", source: "git@example.com:/", path: "deploy", wantBad: "a source"},
		{name: "Azure DevOps source with a path after the repository", source: "https://dev.azure.com/org/project/_git/repo/deploy", path: "prod", wantBad: "a source"},
		{name: "Azure DevOps source that leaves the repository", source: "https://dev.azure.com/org/project/_git/repo/..", path: "deploy", wantBad: "a source"},
		{name: "source ends with the git root marker", source: "https://dev.azure.com/org/project/_git/", path: "deploy", wantBad: "a source"},
		{name: "source has a double slash in its path", source: "https://example.com/org//repo", path: "deploy", wantBad: "a source"},
		{name: "file source has a double slash in its path", source: "file:///srv//git/my-app", path: "deploy", wantBad: "a source"},

		{name: "path carries a query", source: source, path: "deploy?ref=main", wantBad: "path"},
		{name: "path leaves the repository", source: source, path: "../deploy", wantBad: "path"},
		{name: "path leaves the repository after descending", source: source, path: "deploy/../../other", wantBad: "path"},
		{name: "path with a leading slash leaves the repository", source: source, path: "/../deploy", wantBad: "path"},
		{name: "path contains a line break", source: source, path: "deploy\nx", wantBad: "path"},
		{name: "path contains the git root marker", source: source, path: "overlays/team_git/prod", wantBad: "path"},
		{name: "path begins with the git root marker", source: source, path: "_git/repo/deploy", wantBad: "path"},
		{name: "git root marker in the host only", source: "https://my_git/org/repo", path: "a/_git/b", wantBad: "path"},
		{name: "local path contains a NUL", path: "/srv/kustomize\x00", wantBad: "path"},

		{name: "tag begins with a dash", source: source, path: "deploy", tag: "-v1", wantBad: "tag"},
		{name: "tag begins with a plus", source: source, path: "deploy", tag: "+v1", wantBad: "tag"},
		{name: "tag begins with a dot", source: source, path: "deploy", tag: ".v1", wantBad: "tag"},
		{name: "tag part begins with a dot", source: source, path: "deploy", tag: "release/.v1", wantBad: "tag"},
		{name: "tag ends with a dot", source: source, path: "deploy", tag: "v1.", wantBad: "tag"},
		{name: "tag ends with .lock", source: source, path: "deploy", tag: "v1.lock", wantBad: "tag"},
		{name: "tag part ends with .lock", source: source, path: "deploy", tag: "release.lock/v1", wantBad: "tag"},
		{name: "tag begins with a slash", source: source, path: "deploy", tag: "/v1", wantBad: "tag"},
		{name: "tag ends with a slash", source: source, path: "deploy", tag: "release/", wantBad: "tag"},
		{name: "tag has an empty part", source: source, path: "deploy", tag: "release//v1", wantBad: "tag"},
		{name: "tag is a lone at sign", source: source, path: "deploy", tag: "@", wantBad: "tag"},
		{name: "tag contains a DEL", source: source, path: "deploy", tag: "v1\x7f", wantBad: "tag"},
		{name: "tag contains a space", source: source, path: "deploy", tag: "v1 0", wantBad: "tag"},
		{name: "tag has trailing whitespace", source: source, path: "deploy", tag: "v1\t", wantBad: "tag"},
		{name: "tag contains a line break", source: source, path: "deploy", tag: "v1\nv2", wantBad: "tag"},
		{name: "tag contains a NUL", source: source, path: "deploy", tag: "v1\x00", wantBad: "tag"},
		{name: "tag contains a colon", source: source, path: "deploy", tag: "main:main", wantBad: "tag"},
		{name: "tag contains a double dot", source: source, path: "deploy", tag: "v1..v2", wantBad: "tag"},
		{name: "tag contains a reflog selector", source: source, path: "deploy", tag: "main@{1}", wantBad: "tag"},
		{name: "tag contains a tilde", source: source, path: "deploy", tag: "main~1", wantBad: "tag"},
		{name: "tag contains a caret", source: source, path: "deploy", tag: "main^", wantBad: "tag"},
		{name: "tag contains a question mark", source: source, path: "deploy", tag: "v1?x", wantBad: "tag"},
		{name: "tag contains an asterisk", source: source, path: "deploy", tag: "v1.*", wantBad: "tag"},
		{name: "tag contains a bracket", source: source, path: "deploy", tag: "v[1]", wantBad: "tag"},
		{name: "tag contains a backslash", source: source, path: "deploy", tag: "v1\\0", wantBad: "tag"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := KustomizeFieldProblem(tt.source, tt.path, tt.tag)
			if tt.wantBad == "" {
				if got != "" {
					t.Fatalf("KustomizeFieldProblem() = %q, want none", got)
				}
				return
			}
			if !strings.HasPrefix(got, tt.wantBad+" ") {
				t.Fatalf("KustomizeFieldProblem() = %q, want it to begin with %q", got, tt.wantBad)
			}
		})
	}
}

// A source can carry a user name and password, so no problem text repeats it,
// whichever field is at fault.
func TestKustomizeFieldProblemLeavesOutTheSource(t *testing.T) {
	const password = "example-password"
	tests := []struct {
		name   string
		source string
		path   string
		tag    string
	}{
		{name: "malformed source", source: "https://user:" + password + "@example.com/org//repo", path: "deploy"},
		{name: "source with a query", source: "https://user:" + password + "@example.com/org/repo?ref=main", path: "deploy"},
		{name: "source in a form that is not cloned", source: "git://user:" + password + "@example.com/org/repo", path: "deploy"},
		{name: "path outside the repository", source: "https://user:" + password + "@example.com/org/repo", path: "../deploy"},
		{name: "path with a query", source: "https://user:" + password + "@example.com/org/repo", path: "deploy?ref=main"},
		{name: "path with the git root marker", source: "https://user:" + password + "@example.com/org/repo", path: "a/_git/b"},
		{name: "malformed tag", source: "https://user:" + password + "@example.com/org/repo", path: "deploy", tag: "v1 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := KustomizeFieldProblem(tt.source, tt.path, tt.tag)
			if got == "" {
				t.Fatal("KustomizeFieldProblem() = none, want a problem")
			}
			if strings.Contains(got, password) || strings.Contains(got, "example.com") {
				t.Errorf("KustomizeFieldProblem() = %q, which repeats the source", got)
			}
		})
	}
}

// TestValidateCoherenceRefusesSourceCredential checks that an enabled or a
// disabled ref is refused for a source or chart that can carry a credential,
// without quoting it, and that a plain ssh login is not.
func TestValidateCoherenceRefusesSourceCredential(t *testing.T) {
	const password = "https://zuser:ZFAKESECRET@git.example.com/org/repo"
	disabled := map[string]any{"enabled": false}
	const kustomize = `Kustomize component "a" has a source with a "?"`
	const chart = `component "a" has a chart repository URL (source) or a chart with a "?"`
	tests := []struct {
		name    string
		ref     ComponentRef
		problem string
	}{
		{"enabled with a query", ComponentRef{Type: ComponentTypeKustomize, Path: "deploy",
			Source: "https://git.example.com/org/repo?token=ZFAKESECRET"}, kustomize},
		{"lowercase type", ComponentRef{Type: "kustomize", Overrides: disabled, Source: password}, kustomize},
		{"no type, with a path", ComponentRef{Overrides: disabled, Path: "deploy", Source: password}, kustomize},
		{"no type, with a tag", ComponentRef{Overrides: disabled, Tag: "v1", Source: password}, kustomize},
		{"ssh login", ComponentRef{Type: ComponentTypeKustomize, Overrides: disabled,
			Source: "git@github.com:org/repo"}, ""},
		{"Helm with a password", ComponentRef{Type: ComponentTypeHelm, Overrides: disabled, Source: password}, chart},
		{"no type, tag or path", ComponentRef{Overrides: disabled, Source: password}, chart},
		{"chart URL", ComponentRef{Type: ComponentTypeHelm, Overrides: disabled,
			Source: "https://charts.example.com", Chart: password + "/a.tgz"}, chart},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.ref.Name = "a"
			r := &RecipeResult{APIVersion: RecipeResultAPIVersion, ComponentRefs: []ComponentRef{tt.ref}}
			err := r.ValidateCoherence()
			if tt.problem == "" {
				if err != nil {
					t.Fatalf("ValidateCoherence() = %v, want nil", err)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.problem)
			if err != nil && (strings.Contains(err.Error(), "ZFAKE") || strings.Contains(err.Error(), "zuser")) {
				t.Errorf("ValidateCoherence() = %v, which holds the credential", err)
			}
		})
	}
}

// TestBuildRecipeResultRefusesChartRepositoryCredential checks that resolving
// a recipe refuses a chart repository credential that the registry or an
// overlay supplies.
func TestBuildRecipeResultRefusesChartRepositoryCredential(t *testing.T) {
	const clean, secret = "https://charts.example.com", "https://zuser:ZFAKESECRET@charts.example.com"
	for name, urls := range map[string]struct{ registry, overlay string }{
		"registry": {registry: secret},
		"overlay":  {registry: clean, overlay: "      source: " + secret + "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			provider := newInMemoryProvider("chart-credential-"+name, map[string][]byte{
				"overlays/base.yaml": []byte("kind: RecipeMetadata\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: base\n" +
					"spec:\n  componentRefs:\n    - name: demo\n" + urls.overlay),
				"registry.yaml": []byte("apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents:\n" +
					"  - name: demo\n    displayName: Demo\n    helm:\n      defaultChart: demo\n" +
					"      defaultVersion: 1.0.0\n      defaultRepository: " + urls.registry + "\n"),
			})
			t.Cleanup(func() {
				EvictCachedStore(provider)
				EvictCachedRegistry(provider)
				EvictCachedCriteriaRegistry(provider)
			})
			store, err := LoadMetadataStoreFor(t.Context(), provider)
			if err != nil {
				t.Fatalf("LoadMetadataStoreFor() = %v", err)
			}
			_, err = store.BuildRecipeResult(t.Context(), NewCriteria())
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, `component "demo" has a chart repository URL`)
			if err != nil && (strings.Contains(err.Error(), "ZFAKE") || strings.Contains(err.Error(), "zuser")) {
				t.Errorf("BuildRecipeResult() = %v, which holds the credential", err)
			}
		})
	}
}

// TestComponentRefCoherenceProblemLeavesOutCredentials checks that no refusal
// repeats a path or tag that can carry a credential, as a URL given there can.
func TestComponentRefCoherenceProblemLeavesOutCredentials(t *testing.T) {
	const gitURL = "https://zuser:ZFAKESECRET@example.com/org/repo"
	tests := []struct {
		name string
		ref  ComponentRef
	}{
		{"URL as the tag without a source", ComponentRef{Name: "a", Type: ComponentTypeKustomize, Tag: gitURL, Path: "deploy"}},
		{"URL as the tag", ComponentRef{Name: "a", Type: ComponentTypeKustomize,
			Source: "https://example.com/org/repo", Tag: gitURL, Path: "deploy"}},
		{"URL with a control character as the path", ComponentRef{Name: "a", Type: ComponentTypeKustomize, Path: gitURL + "\x01"}},
		{"URL as the path of a Helm ref", ComponentRef{Name: "a", Type: ComponentTypeHelm,
			Source: "https://charts.example.com", Version: "1.0.0", Path: gitURL}},
		{"URL with a query as the path", ComponentRef{Name: "a", Type: ComponentTypeKustomize,
			Source: "https://example.com/org/repo", Path: "https://example.com/org/repo?token=ZFAKESECRET"}},
		{"URL as a path outside the repository", ComponentRef{Name: "a", Type: ComponentTypeKustomize,
			Source: "https://example.com/org/repo", Path: "../" + gitURL}},
		{"URL with a git root marker as the path", ComponentRef{Name: "a", Type: ComponentTypeKustomize,
			Source: "https://example.com/org/repo", Path: gitURL + "/_git/b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.ref.coherenceProblem()
			if !strings.Contains(got, `(not shown because it can carry a credential)`) {
				t.Errorf("coherenceProblem() = %q, want the value left out", got)
			}
			if strings.Contains(got, "ZFAKESECRET") || strings.Contains(got, "zuser") {
				t.Errorf("coherenceProblem() = %q, which holds the credential", got)
			}
		})
	}
}

func TestRecipeResultValidateCoherence(t *testing.T) {
	// Coherent set → no error.
	ok := &RecipeResult{APIVersion: RecipeResultAPIVersion, ComponentRefs: []ComponentRef{
		{Name: "h", Type: ComponentTypeHelm, Source: "https://charts", Chart: "h", Version: "v1"},
		{Name: "k", Type: ComponentTypeKustomize, Path: "deploy"},
	}}
	if err := ok.ValidateCoherence(); err != nil {
		t.Fatalf("coherent refs returned error: %v", err)
	}

	// Two incoherent refs → single ErrCodeInvalidRequest naming both.
	bad := &RecipeResult{APIVersion: RecipeResultAPIVersion, ComponentRefs: []ComponentRef{
		{Name: "h", Type: ComponentTypeHelm, Source: "https://charts", Chart: "h", Version: "v1", Tag: "v2"},
		{Name: "k", Type: ComponentTypeKustomize, Source: "https://example.com/org/repo", Tag: "v1"}, // no path
	}}
	err := bad.ValidateCoherence()
	if err == nil {
		t.Fatal("expected error for incoherent refs, got nil")
	}
	if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Errorf("want ErrCodeInvalidRequest, got %v", err)
	}
	for _, want := range []string{"\"h\"", "\"k\""} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should name offending ref %s", err.Error(), want)
		}
	}

	// A DISABLED incoherent ref is skipped (excluded from the bundle).
	disabled := &RecipeResult{APIVersion: RecipeResultAPIVersion, ComponentRefs: []ComponentRef{
		{Name: "h", Type: ComponentTypeHelm, Tag: "v2", Overrides: map[string]any{"enabled": false}},
	}}
	if err := disabled.ValidateCoherence(); err != nil {
		t.Errorf("disabled incoherent ref should be skipped, got: %v", err)
	}

	// nil receiver is safe.
	var nilResult *RecipeResult
	if err := nilResult.ValidateCoherence(); err != nil {
		t.Errorf("nil RecipeResult should validate clean, got: %v", err)
	}
}

// failingRegistryProvider errors on the registry.yaml read, to verify that a
// registry load failure during type back-fill is propagated (as ErrCodeInternal)
// rather than swallowed into a misleading "unsupported type" INVALID_REQUEST.
type failingRegistryProvider struct{}

func (failingRegistryProvider) ReadFile(_ context.Context, path string) ([]byte, error) {
	return nil, errors.New(errors.ErrCodeInternal, "boom: cannot read "+path)
}
func (failingRegistryProvider) WalkDir(_ context.Context, _ string, _ fs.WalkDirFunc) error {
	return errors.New(errors.ErrCodeInternal, "boom: walk")
}
func (failingRegistryProvider) Source(path string) string { return path }

func TestPrepareAndValidate_PropagatesRegistryError(t *testing.T) {
	// A type-less ref needs the registry; if the registry read fails, the
	// caller must see the underlying (retryable) internal error, not a
	// non-retryable "unsupported type" rejection.
	r := &RecipeResult{
		APIVersion:    RecipeResultAPIVersion,
		provider:      failingRegistryProvider{},
		ComponentRefs: []ComponentRef{{Name: "gpu-operator", Source: "https://charts", Chart: "gpu-operator", Version: "v1"}}, // type-less
	}
	err := r.PrepareAndValidate()
	if err == nil {
		t.Fatal("expected an error when the registry read fails during back-fill")
	}
	var se *errors.StructuredError
	if !stderrors.As(err, &se) {
		t.Fatalf("expected *errors.StructuredError, got %T: %v", err, err)
	}
	if se.Code != errors.ErrCodeInternal {
		t.Errorf("expected ErrCodeInternal (registry failure), got %s: %v", se.Code, err)
	}

	// When no ref needs back-fill, the registry is never touched, so a failing
	// provider does not cause an error.
	ok := &RecipeResult{
		APIVersion:    RecipeResultAPIVersion,
		provider:      failingRegistryProvider{},
		ComponentRefs: []ComponentRef{{Name: "gpu-operator", Type: ComponentTypeHelm, Source: "https://charts", Chart: "gpu-operator", Version: "v1"}},
	}
	if err := ok.PrepareAndValidate(); err != nil {
		t.Errorf("no back-fill needed, but got error (registry should not be read): %v", err)
	}

	// An archiveDigest is checked against the registry's, so a registry
	// failure must fail the load rather than let the digest through unchecked.
	digested := &RecipeResult{
		APIVersion: RecipeResultAPIVersion,
		provider:   failingRegistryProvider{},
		ComponentRefs: []ComponentRef{{Name: "gpu-operator", Type: ComponentTypeHelm, Source: "https://charts",
			Chart: "gpu-operator", Version: "v1", ArchiveDigest: testArchiveDigest}},
	}
	errorstest.WantReportedCode(t, digested.PrepareAndValidate(), errors.ErrCodeInternal)

	// A type-less DISABLED stub must not force a registry load. ValidateCoherence
	// checks a disabled ref only for a source or chart that carries a
	// credential, so a registry failure caused solely by an irrelevant disabled
	// ref must not fail an otherwise-usable recipe.
	disabledStub := &RecipeResult{
		APIVersion: RecipeResultAPIVersion,
		provider:   failingRegistryProvider{},
		ComponentRefs: []ComponentRef{
			{Name: "enabled-helm", Type: ComponentTypeHelm, Source: "https://charts", Chart: "enabled-helm", Version: "v1"},
			{Name: "legacy-stub", Overrides: map[string]any{"enabled": false}}, // type-less + disabled
		},
	}
	if err := disabledStub.PrepareAndValidate(); err != nil {
		t.Errorf("disabled type-less stub should not trigger registry back-fill, got: %v", err)
	}
}

// TestPrepareAndValidate_BackfillLoopSkipsDisabled exercises the back-fill LOOP
// (not just the pre-scan): with a working registry, an enabled type-less ref is
// back-filled while a disabled type-less ref in the same result is left
// untouched and does not cause a rejection.
func TestPrepareAndValidate_BackfillLoopSkipsDisabled(t *testing.T) {
	dp := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	r := &RecipeResult{
		APIVersion: RecipeResultAPIVersion,
		provider:   dp,
		ComponentRefs: []ComponentRef{
			{Name: "gpu-operator", Source: "https://charts", Chart: "gpu-operator", Version: "v1"}, // enabled + type-less -> back-filled
			{Name: "network-operator", Overrides: map[string]any{"enabled": false}},                // disabled + type-less registry component -> loop must skip
		},
	}
	if err := r.PrepareAndValidate(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := r.ComponentRefs[0].Type; got != ComponentTypeHelm {
		t.Errorf("enabled type-less ref not back-filled: got %q, want %q", got, ComponentTypeHelm)
	}
	if got := r.ComponentRefs[1].Type; got != "" {
		t.Errorf("disabled type-less ref should be left untouched, got type %q", got)
	}
}

// TestPrepareAndValidate_RejectsReservedDeployerName verifies the common
// validation boundary fails closed on a hand-authored componentRef named
// with the reserved deployer override key. Registry loads are guarded
// separately, but a recipe passed to `aicr bundle -r` or POST /v1/bundle
// bypasses the registry guard — and a component named "deployer" would
// make `--set deployer:*` ambiguous between component Helm values and
// deployer-level Argo options. Disabled refs are rejected too. See #1625.
func TestPrepareAndValidate_RejectsReservedDeployerName(t *testing.T) {
	tests := []struct {
		name    string
		refs    []ComponentRef
		wantErr bool
	}{
		{
			name: "enabled deployer ref rejected",
			refs: []ComponentRef{
				{Name: ReservedDeployerKey, Type: ComponentTypeHelm, Version: "v1",
					Source: "https://charts.example.com", Chart: "deployer"},
			},
			wantErr: true,
		},
		{
			name: "disabled deployer ref rejected",
			refs: []ComponentRef{
				{Name: "gpu-operator", Type: ComponentTypeHelm, Version: "v1"},
				{Name: ReservedDeployerKey, Overrides: map[string]any{"enabled": false}},
			},
			wantErr: true,
		},
		{
			name: "non-reserved names pass",
			refs: []ComponentRef{
				{Name: "gpu-operator", Type: ComponentTypeHelm, Version: "v1",
					Source: "https://charts", Chart: "gpu-operator"},
			},
			wantErr: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RecipeResult{APIVersion: RecipeResultAPIVersion, ComponentRefs: tt.refs}
			err := r.PrepareAndValidate()
			if (err != nil) != tt.wantErr {
				t.Fatalf("PrepareAndValidate() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr {
				return
			}
			if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
				t.Errorf("expected ErrCodeInvalidRequest, got: %v", err)
			}
			if !strings.Contains(err.Error(), "reserved") {
				t.Errorf("error should mention the reservation, got: %v", err)
			}
		})
	}
}

// TestPrepareAndValidate_RejectsDuplicateNames verifies the common
// validation boundary fails closed on a recipe with two component refs
// sharing the same non-empty Name. Component names key value
// materialization, override routing, validation, filtering, and deployment
// ordering throughout the bundler/validations/deployer paths, all of which
// assume a unique name -> ref mapping. Disabled refs participate too, so a
// disabled duplicate can't silently mask an enabled ref of the same name
// (or vice versa). See #1874.
func TestPrepareAndValidate_RejectsDuplicateNames(t *testing.T) {
	tests := []struct {
		name    string
		refs    []ComponentRef
		wantErr bool
	}{
		{
			name: "adjacent duplicate",
			refs: []ComponentRef{
				{Name: "gpu-operator", Type: ComponentTypeHelm, Source: "https://charts.example.com", Version: "1.0.0"},
				{Name: "gpu-operator", Type: ComponentTypeHelm, Source: "https://charts.example.com", Version: "1.0.0"},
			},
			wantErr: true,
		},
		{
			name: "non-adjacent duplicate",
			refs: []ComponentRef{
				{Name: "a", Type: ComponentTypeHelm, Source: "https://charts.example.com", Version: "1.0.0"},
				{Name: "b", Type: ComponentTypeHelm, Source: "https://charts.example.com", Version: "1.0.0"},
				{Name: "a", Type: ComponentTypeHelm, Source: "https://charts.example.com", Version: "1.0.0"},
			},
			wantErr: true,
		},
		{
			name: "disabled duplicate still rejected",
			refs: []ComponentRef{
				{Name: "a", Type: ComponentTypeHelm, Source: "https://charts.example.com", Version: "1.0.0"},
				{Name: "a", Overrides: map[string]any{"enabled": false}},
			},
			wantErr: true,
		},
		{
			// Both refs are enabled and nameless — the actual shape that
			// reaches the deployers if the name=="" exemption were ever
			// removed. Disabled nameless refs would pass trivially for an
			// unrelated reason (backfillComponentTypes skips disabled refs and
			// ValidateCoherence does not check their shape), so this must use
			// enabled ones to pin the exemption it's named for.
			name: "empty names not flagged",
			refs: []ComponentRef{
				{Name: "", Type: ComponentTypeHelm, Source: "https://charts.example.com", Version: "1.0.0"},
				{Name: "", Type: ComponentTypeHelm, Source: "https://charts.example.com", Version: "1.0.0"},
			},
			wantErr: false,
		},
		{
			name: "unique names ok",
			refs: []ComponentRef{
				{Name: "a", Type: ComponentTypeHelm, Source: "https://charts.example.com", Version: "1.0.0"},
				{Name: "b", Type: ComponentTypeHelm, Source: "https://charts.example.com", Version: "1.0.0"},
			},
			wantErr: false,
		},
		{
			// Reserved-key rejection runs before the duplicate check, so
			// two refs both named ReservedDeployerKey must surface the
			// "reserved" message, never the "duplicate" one. Deliberate
			// precedence; pinned here so an inversion is caught.
			name: "reserved-key precedence over duplicate check",
			refs: []ComponentRef{
				{Name: ReservedDeployerKey, Overrides: map[string]any{"enabled": false}},
				{Name: ReservedDeployerKey, Overrides: map[string]any{"enabled": false}},
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RecipeResult{APIVersion: RecipeResultAPIVersion, ComponentRefs: tt.refs}
			err := r.PrepareAndValidate()
			if (err != nil) != tt.wantErr {
				t.Fatalf("PrepareAndValidate() error = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr {
				return
			}
			if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
				t.Errorf("expected ErrCodeInvalidRequest, got: %v", err)
			}
			if tt.name == "reserved-key precedence over duplicate check" {
				if !strings.Contains(err.Error(), "reserved") {
					t.Errorf("error should mention the reservation, got: %v", err)
				}
				return
			}
			if !strings.Contains(err.Error(), "duplicate") {
				t.Errorf("error should mention the duplicate, got: %v", err)
			}
		})
	}
}
