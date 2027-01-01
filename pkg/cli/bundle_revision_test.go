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

package cli

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

const revisionTestRepo = "https://github.com/example/gitops.git"

// gitRevisions returns every revision field the bundle sets for the user's Git
// repository, parsed with the YAML 1.1 rules that Argo CD, Flux and Fleet use.
func gitRevisions(t *testing.T, dir, deployer string) []map[string]any {
	t.Helper()
	read := func(path string) map[string]any {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		var doc map[string]any
		if err := yaml.Unmarshal(data, &doc); err != nil {
			t.Fatalf("parse %s: %v\n%s", path, err, data)
		}
		return doc
	}
	glob := func(pattern string) []string {
		paths, err := filepath.Glob(filepath.Join(dir, pattern))
		if err != nil || len(paths) == 0 {
			t.Fatalf("no %s in the bundle: %v", pattern, err)
		}
		return paths
	}

	var out []map[string]any
	switch deployer {
	case "argocd":
		for _, path := range append(glob("app-of-apps.yaml"), glob("*/application.yaml")...) {
			spec, _ := read(path)["spec"].(map[string]any)
			sources, _ := spec["sources"].([]any)
			if source, ok := spec["source"]; ok {
				sources = append(sources, source)
			}
			for _, s := range sources {
				source, _ := s.(map[string]any)
				if source["repoURL"] == revisionTestRepo {
					out = append(out, map[string]any{"targetRevision": source["targetRevision"]})
				}
			}
		}
	case "flux":
		for _, path := range glob("sources/gitrepo-*.yaml") {
			spec, _ := read(path)["spec"].(map[string]any)
			ref, _ := spec["ref"].(map[string]any)
			out = append(out, ref)
		}
	case "fleet":
		spec, _ := read(glob("gitrepo.yaml")[0])["spec"].(map[string]any)
		fields := map[string]any{}
		for _, key := range []string{"branch", "revision"} {
			if value, ok := spec[key]; ok {
				fields[key] = value
			}
		}
		out = append(out, fields)
	}
	if len(out) == 0 {
		t.Fatalf("%s bundle names no revision of %s", deployer, revisionTestRepo)
	}
	return out
}

func assertRevisions(t *testing.T, dir, deployer string, want map[string]any) {
	t.Helper()
	for _, got := range gitRevisions(t, dir, deployer) {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("revision = %#v, want %#v", got, want)
		}
	}
}

func bundleFile(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(data)
}

// localChartRecipe adds a raw manifest to the layout fixture, so that an Argo CD
// bundle also has an Application whose source is a path in the user's
// repository.
func localChartRecipe(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(layoutTestRecipe(t))
	if err != nil {
		t.Fatalf("read recipe fixture: %v", err)
	}
	const after = "  version: 0.19.0\n"
	if !strings.Contains(string(data), after) {
		t.Fatalf("recipe fixture has no %q", after)
	}
	return writeYAML(t, "recipe.yaml", strings.Replace(string(data), after,
		after+"  manifestFiles:\n  - components/gpu-operator/manifests/kernel-module-params.yaml\n", 1))
}

func TestBundleCommandRepoRevision(t *testing.T) {
	recipe := localChartRecipe(t)
	// Values a YAML parser would read as another type, or that need quoting.
	values := []string{"release/1.2", "1.10", "true", "on", "null", "2027-01-01", "{v1}", `v'1"`, "a\u2028b", "a\u2029b"}
	// The field each deployer writes a branch and a tag to.
	fields := map[string]map[string]string{
		"argocd": {"--repo-branch": "targetRevision", "--repo-tag": "targetRevision"},
		"flux":   {"--repo-branch": "branch", "--repo-tag": "tag"},
		"fleet":  {"--repo-branch": "branch", "--repo-tag": "revision"},
	}

	for deployer, byFlag := range fields {
		for flag, field := range byFlag {
			for _, value := range values {
				t.Run(deployer+" "+flag+" "+value, func(t *testing.T) {
					dir := filepath.Join(realTempDir(t), "bundle")
					if err := runBundleInWorkDir(t, realTempDir(t), defaultBundleCommandDependencies(),
						"--recipe", recipe, "--deployer", deployer, "--repo", revisionTestRepo,
						flag, value, "--output", dir); err != nil {
						t.Fatalf("bundle: %v", err)
					}
					assertRevisions(t, dir, deployer, map[string]any{field: value})
					info := map[string]any{}
					if err := yaml.Unmarshal([]byte(bundleFile(t, dir, "bundle-info.yaml")), &info); err != nil {
						t.Fatalf("parse bundle-info.yaml: %v", err)
					}
					if !slices.Contains(nestedStrings(info, "targetRevision"), value) {
						t.Errorf("bundle-info.yaml does not record %q: %v", value, info)
					}
				})
			}
		}
	}
}

// nestedStrings returns the string values of every key named name.
func nestedStrings(doc map[string]any, name string) []string {
	var out []string
	for key, value := range doc {
		switch v := value.(type) {
		case map[string]any:
			out = append(out, nestedStrings(v, name)...)
		case string:
			if key == name {
				out = append(out, v)
			}
		}
	}
	return out
}

// The commands and the example a bundle prints must follow the pinned
// revision: pushing to "main" would leave the tracked revision without the
// bundle.
func TestBundleCommandRepoRevisionReadme(t *testing.T) {
	recipe := layoutTestRecipe(t)
	tests := []struct {
		deployer string
		args     []string
		want     []string
	}{
		{"argocd", nil, []string{"git push -u origin main\n", "--repo YOUR_ACTUAL_REPO_URL ...\n"}},
		{"argocd", []string{"--repo-branch", "release"}, []string{"taken over too.\n\nStart from a fresh clone:\n", "git clone YOUR_REPO_URL gitops\ncd gitops\n", "git checkout -B release origin/release\n", "git switch --orphan release\n", "cp -r /path/to/argocd-bundle/* .\n", "git push origin HEAD:refs/heads/release\n", "--repo YOUR_ACTUAL_REPO_URL --repo-branch release ...\n", "Use a branch name that no tag of the repository has"}},
		{"argocd", []string{"--repo-tag", "v1"}, []string{"git remote add origin YOUR_REPO_URL\ngit tag v1\ngit push origin tag v1\n", "--repo YOUR_ACTUAL_REPO_URL --repo-tag v1 ...\n", "Only the tag is pushed", "Use a tag name that no branch of the repository has"}},
		{"argocd", []string{"--repo-tag", `v'1`}, []string{`git push origin tag 'v'\''1'`}},
		{"flux", nil, []string{"       branch: main\n", "bundle\" && git push\n", "/<your-gitops-repo>.git\n"}},
		{"flux", []string{"--repo-branch", "release"}, []string{"       branch: release\n", "git push origin HEAD:refs/heads/release\n", ".git --repo-branch release\n", "   git clone https://github.com/<your-org>/<your-gitops-repo>.git\n   cd <your-gitops-repo>\n", "   git checkout -B release origin/release\n", "   git checkout -b release\n"}},
		{"flux", []string{"--repo-tag", "1.10"}, []string{"       tag: \"1.10\"\n", "bundle\" && git tag 1.10 && git push origin tag 1.10\n", ".git --repo-tag 1.10\n"}},
		// A value with shell syntax stays one word in every command.
		{"argocd", []string{"--repo-branch", "x$(id)"}, []string{"git checkout -B 'x$(id)' origin/'x$(id)'\n", "git push origin HEAD:refs/heads/'x$(id)'\n"}},
		{"argocd", []string{"--repo-tag", "x$(id)"}, []string{"git tag 'x$(id)'\ngit push origin tag 'x$(id)'\n"}},
		{"flux", []string{"--repo-branch", "x$(id)"}, []string{"git push origin HEAD:refs/heads/'x$(id)'\n", ".git --repo-branch 'x$(id)'\n"}},
		{"flux", []string{"--repo-tag", "x$(id)"}, []string{"git tag 'x$(id)' && git push origin tag 'x$(id)'\n"}},
		// A tag named like a branch is ambiguous unless it is pushed as a tag.
		{"argocd", []string{"--repo-tag", "main"}, []string{"git push origin tag main\n"}},
		{"flux", []string{"--repo-tag", "main"}, []string{"git push origin tag main\n"}},
		{"fleet", nil, []string{"repository and branch named in", "`spec.branch`"}},
		{"fleet", []string{"--repo-tag", "v1"}, []string{"repository and tag named in", "`spec.revision`"}},
	}
	for _, tt := range tests {
		t.Run(tt.deployer+" "+strings.Join(tt.args, " "), func(t *testing.T) {
			dir := filepath.Join(realTempDir(t), "bundle")
			args := append([]string{"--recipe", recipe, "--deployer", tt.deployer, "--output", dir}, tt.args...)
			if err := runBundleInWorkDir(t, realTempDir(t), defaultBundleCommandDependencies(), args...); err != nil {
				t.Fatalf("bundle: %v", err)
			}
			readme := bundleFile(t, dir, "README.md")
			for _, want := range tt.want {
				if !strings.Contains(readme, want) {
					t.Errorf("README.md does not contain %q", want)
				}
			}
			// The advice for a pinned push stays out of an unpinned README.
			if len(tt.args) == 0 {
				for _, advice := range []string{"git clone", "git checkout", "git switch", "Only the tag is pushed"} {
					if strings.Contains(readme, advice) {
						t.Errorf("README.md contains %q without a pinned revision", advice)
					}
				}
			}
		})
	}
}

// Nothing pinned keeps tracking "main".
func TestBundleCommandRepoRevisionDefault(t *testing.T) {
	recipe := layoutTestRecipe(t)
	for deployer, field := range map[string]string{"argocd": "targetRevision", "flux": "branch", "fleet": "branch"} {
		t.Run(deployer, func(t *testing.T) {
			dir := filepath.Join(realTempDir(t), "bundle")
			if err := runBundleInWorkDir(t, realTempDir(t), defaultBundleCommandDependencies(),
				"--recipe", recipe, "--deployer", deployer, "--repo", revisionTestRepo, "--output", dir); err != nil {
				t.Fatalf("bundle: %v", err)
			}
			assertRevisions(t, dir, deployer, map[string]any{field: "main"})
		})
	}
}

func revisionConfig(t *testing.T, deployer string, deployment ...string) string {
	t.Helper()
	return writeYAML(t, "config.yaml", `kind: AICRConfig
apiVersion: aicr.run/v1beta1
spec:
  bundle:
    deployment:
      deployer: `+deployer+`
      repo: `+revisionTestRepo+`
      `+strings.Join(deployment, "\n      ")+"\n")
}

func TestBundleCommandRepoRevisionFromConfig(t *testing.T) {
	recipe := layoutTestRecipe(t)
	for _, tt := range []struct {
		deployer, line string
		want           map[string]any
	}{
		{"argocd", "repoTag: v2", map[string]any{"targetRevision": "v2"}},
		{"flux", "repoBranch: release", map[string]any{"branch": "release"}},
		{"fleet", `repoTag: "1.10"`, map[string]any{"revision": "1.10"}},
		// An unquoted number or boolean keeps its text.
		{"flux", "repoTag: 1.10", map[string]any{"tag": "1.10"}},
		{"argocd", "repoBranch: on", map[string]any{"targetRevision": "on"}},
	} {
		t.Run(tt.deployer, func(t *testing.T) {
			dir := filepath.Join(realTempDir(t), "bundle")
			if err := runBundleInWorkDir(t, realTempDir(t), defaultBundleCommandDependencies(),
				"--config", revisionConfig(t, tt.deployer, tt.line), "--recipe", recipe, "--output", dir); err != nil {
				t.Fatalf("bundle: %v", err)
			}
			assertRevisions(t, dir, tt.deployer, tt.want)
		})
	}
}

func TestBundleCommandRepoRevisionRejected(t *testing.T) {
	// A pin is refused before the recipe is loaded: this one cannot be.
	recipe := writeYAML(t, "recipe.yaml", "{")
	ociOutput := "oci://registry.example.com/team/aicr-bundle:v1"
	both := []string{"repoBranch: a", "repoTag: b"}
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"both flags", []string{"-d", "flux", "--repo-branch", "a", "--repo-tag", "b"}, "mutually exclusive"},
		{"flag and config", []string{"--config", revisionConfig(t, "flux", "repoBranch: a"), "--repo-tag", "b"}, "mutually exclusive"},
		{"both in config", []string{"--config", revisionConfig(t, "flux", both...)}, "mutually exclusive"},
		{"config and another deployer", []string{"--config", revisionConfig(t, "helm", "repoTag: b")}, "is only valid"},
		{"default deployer", []string{"--repo-branch", "a"}, "is only valid"},
		{"argocd-helm", []string{"-d", "argocd-helm", "--repo-tag", "a"}, "is only valid"},
		{"argocd OCI", []string{"-d", "argocd", "--repo-tag", "a", "-o", ociOutput}, "not supported with OCI output"},
		{"flux OCI", []string{"-d", "flux", "--repo-branch", "a", "-o", ociOutput}, "not supported with OCI output"},
		{"config and OCI", []string{"--config", revisionConfig(t, "flux", "repoTag: b"), "-o", ociOutput}, "not supported with OCI output"},
		{"fleet helmop", []string{"-d", "fleet", "--fleet-mode", "helmop", "--repo-tag", "a"}, "--fleet-mode helmop"},
		{"empty branch", []string{"-d", "flux", "--repo-branch", ""}, "--repo-branch needs a value"},
		{"empty tag over config", []string{"--config", revisionConfig(t, "flux", "repoTag: b"), "--repo-tag", ""}, "--repo-tag needs a value"},
		{"empty branch in config", []string{"--config", revisionConfig(t, "flux", `repoBranch: ""`)}, "repoBranch is empty"},
		{"empty tag in config", []string{"--config", revisionConfig(t, "fleet", `repoTag: ""`)}, "repoTag is empty"},
		{"full ref", []string{"-d", "flux", "--repo-branch", "refs/heads/release"}, `short name "release"`},
		{"argocd OCI repository", []string{"-d", "argocd", "--repo", "oci://registry.example.com/team/repo", "--repo-tag", "a"}, "OCI repository"},
		{"flux OCI repository", []string{"-d", "flux", "--repo", "oci://registry.example.com/team/repo", "--repo-branch", "a"}, "OCI repository"},
		{"helm OCI layout", []string{"-d", "helm", "--repo-tag", "a", "-o", "oci-layout:layout:v1"}, "not supported with OCI output"},
		{"invalid name", []string{"-d", "argocd", "--repo-tag", "a b"}, "not a valid Git ref name"},
		{"repeated flag", []string{"-d", "argocd", "--repo-tag", "a", "--repo-tag", "b"}, "repo-tag"},
		{"repeated branch", []string{"-d", "argocd", "--repo-branch", "a", "--repo-branch", "b"}, "repo-branch"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := runBundleInWorkDir(t, realTempDir(t), defaultBundleCommandDependencies(),
				append([]string{"--recipe", recipe}, tt.args...)...)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}
