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

package localformat

import (
	"context"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

const kustomizeFixture = "testdata/kustomize_input"

func TestKustomizeTarget(t *testing.T) {
	fixture, err := filepath.Abs(kustomizeFixture)
	if err != nil {
		t.Fatalf("abs path: %v", err)
	}
	notADir := filepath.Join(fixture, "cm.yaml")
	spaced := filepath.Join(t.TempDir(), "my app")
	if mkErr := os.Mkdir(spaced, 0o755); mkErr != nil {
		t.Fatalf("mkdir: %v", mkErr)
	}

	tests := []struct {
		name      string
		component Component
		want      string
		wantErr   string // substring of the ErrCodeInvalidRequest message
	}{
		{
			name:      "git source without a tag builds the default branch",
			component: Component{Name: "c", Repository: "https://example.com/org/repo", Path: "deploy/production"},
			want:      "https://example.com/org/repo//deploy/production",
		},
		{
			name:      "git source with a tag",
			component: Component{Name: "c", Repository: "https://example.com/org/repo", Path: "deploy", Tag: "v1.0.0"},
			want:      "https://example.com/org/repo//deploy?ref=v1.0.0",
		},
		{
			name:      "commit ID",
			component: Component{Name: "c", Repository: "https://example.com/org/repo", Path: "deploy", Tag: "0d5c27680a1b2c3d4e5f60718293a4b5c6d7e8f9"},
			want:      "https://example.com/org/repo//deploy?ref=0d5c27680a1b2c3d4e5f60718293a4b5c6d7e8f9",
		},
		{
			name:      "tag with a slash is escaped",
			component: Component{Name: "c", Repository: "https://example.com/org/repo", Path: "deploy", Tag: "release/1.4"},
			want:      "https://example.com/org/repo//deploy?ref=release%2F1.4",
		},
		{
			name:      "tag with semver build metadata is escaped",
			component: Component{Name: "c", Repository: "https://example.com/org/repo", Path: "deploy", Tag: "v1.0.0+build.5"},
			want:      "https://example.com/org/repo//deploy?ref=v1.0.0%2Bbuild.5",
		},
		{
			name:      "tag with query separators is escaped",
			component: Component{Name: "c", Repository: "https://example.com/org/repo", Path: "deploy", Tag: "a&b;c%2Dd=e"},
			want:      "https://example.com/org/repo//deploy?ref=a%26b%3Bc%252Dd%3De",
		},
		{
			name:      "path with a leading slash",
			component: Component{Name: "c", Repository: "https://example.com/org/repo", Path: "/deploy", Tag: "v1"},
			want:      "https://example.com/org/repo///deploy?ref=v1",
		},
		{
			name:      "path with a space",
			component: Component{Name: "c", Repository: "https://example.com/org/repo", Path: "deploy dir/production"},
			want:      "https://example.com/org/repo//deploy dir/production",
		},
		{
			name:      "ssh source",
			component: Component{Name: "c", Repository: "git@example.com:org/repo.git", Path: "deploy", Tag: "v1"},
			want:      "git@example.com:org/repo.git//deploy?ref=v1",
		},
		{
			name:      "ssh URL source with a port",
			component: Component{Name: "c", Repository: "ssh://git@example.com:2222/org/repo", Path: "deploy", Tag: "v1"},
			want:      "ssh://git@example.com:2222/org/repo//deploy?ref=v1",
		},
		{
			name:      "local directory with a space",
			component: Component{Name: "c", Path: spaced},
			want:      spaced,
		},
		{
			name:      "absolute local directory",
			component: Component{Name: "c", Path: fixture},
			want:      fixture,
		},
		{
			name:      "relative local directory is made absolute",
			component: Component{Name: "c", Path: kustomizeFixture},
			want:      fixture,
		},
		{
			name:      "tag without a path",
			component: Component{Name: "c", Repository: "https://example.com/org/repo", Tag: "v1"},
			wantErr:   "no Path",
		},
		{
			name:      "tag without a source",
			component: Component{Name: "c", Path: fixture, Tag: "v1"},
			wantErr:   "no Repository",
		},
		{
			name:      "malformed tag",
			component: Component{Name: "c", Repository: "https://example.com/org/repo", Path: "deploy", Tag: "v1 0"},
			wantErr:   "not a git ref name",
		},
		{
			name:      "path that leaves the repository",
			component: Component{Name: "c", Repository: "https://example.com/org/repo", Path: "../deploy"},
			wantErr:   "does not stay inside the repository",
		},
		{
			name:      "local path that does not exist",
			component: Component{Name: "c", Path: filepath.Join(fixture, "missing")},
			wantErr:   "not a local directory",
		},
		{
			name:      "local path that is a file",
			component: Component{Name: "c", Path: notADir},
			wantErr:   "not a local directory",
		},
		{
			name:      "local path under a file",
			component: Component{Name: "c", Path: filepath.Join(notADir, "deploy")},
			wantErr:   "not a local directory",
		},
		{
			name:      "local directory in source",
			component: Component{Name: "c", Repository: fixture, Path: "."},
			wantErr:   "does not read as a git repository",
		},
		{
			name:      "git URL in path without a source",
			component: Component{Name: "c", Path: "https://example.com/org/repo//deploy"},
			wantErr:   "set a source",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := kustomizeTarget(tt.component)
			if tt.wantErr != "" {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				if err != nil && !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("error = %q, want it to contain %q", err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("kustomizeTarget() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("kustomizeTarget() = %q, want %q", got, tt.want)
			}
		})
	}
}

// The ref kustomize reads back from the target's query must be the tag the
// component set, whatever characters it carries.
func TestKustomizeTargetTagRoundTrip(t *testing.T) {
	for _, tag := range []string{"v1.0.0", "release/1.4", "v1.0.0+build.5", "a&b;c%2Dd=e", "100%", "café"} {
		t.Run(tag, func(t *testing.T) {
			target, err := kustomizeTarget(Component{
				Name: "c", Repository: "https://example.com/org/repo", Path: "deploy", Tag: tag,
			})
			if err != nil {
				t.Fatalf("kustomizeTarget() error = %v", err)
			}
			_, query, found := strings.Cut(target, "?")
			if !found {
				t.Fatalf("target %q has no query", target)
			}
			values, err := url.ParseQuery(query)
			if err != nil {
				t.Fatalf("query %q does not parse: %v", query, err)
			}
			if len(values) != 1 || values.Get("ref") != tag {
				t.Errorf("query %q decodes to %v, want only ref=%q", query, values, tag)
			}
		})
	}
}

// writeKustomize bundles one Kustomize component and returns the rendered
// manifest.
func writeKustomize(t *testing.T, c Component) (string, error) {
	t.Helper()
	outDir := t.TempDir()
	c.Name, c.Namespace = "k", "k"
	if _, err := Write(context.Background(), Options{OutputDir: outDir, Components: []Component{c}}); err != nil {
		return "", err
	}
	manifest, err := os.ReadFile(filepath.Join(outDir, "001-k", "templates", "manifest.yaml"))
	if err != nil {
		t.Fatalf("read rendered manifest: %v", err)
	}
	return string(manifest), nil
}

// newKustomizeRepo creates a git repository holding the kustomize fixture
// under deploy/, tagged and branched with each of refs, and returns its
// file:// URL.
func newKustomizeRepo(t *testing.T, refs ...string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	// Keep the developer's git setup out of the fixture repository and of the
	// clone kustomize makes from it: the configuration (signing, hooks,
	// templates), and the variables a git hook exports, which point git at
	// the repository the hook runs in.
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	for _, name := range []string{
		"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_COMMON_DIR", "GIT_TEMPLATE_DIR",
	} {
		t.Setenv(name, "") // restores the caller's value at cleanup
		if err := os.Unsetenv(name); err != nil {
			t.Fatalf("unset %s: %v", name, err)
		}
	}

	repo := filepath.Join(t.TempDir(), "repo")
	deploy := filepath.Join(repo, "deploy")
	if err := os.MkdirAll(deploy, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	for _, name := range []string{"kustomization.yaml", "cm.yaml"} {
		data, err := os.ReadFile(filepath.Join(kustomizeFixture, name))
		if err != nil {
			t.Fatalf("read fixture: %v", err)
		}
		if err := os.WriteFile(filepath.Join(deploy, name), data, 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
	}

	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{
			"-C", repo,
			"-c", "user.name=test", "-c", "user.email=test@example.com",
			"-c", "init.defaultBranch=main",
		}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "--quiet")
	git("add", ".")
	git("commit", "--quiet", "--message", "fixture")
	for _, ref := range refs {
		git("tag", ref)
	}
	return "file://" + filepath.ToSlash(repo)
}

func TestWrite_KustomizeGitSource(t *testing.T) {
	tags := []string{"v1.0.0", "release/1.4", "v1.0.0+build.5"}
	source := newKustomizeRepo(t, tags...)

	for _, tag := range []string{"", "release/1.4", "v1.0.0+build.5"} {
		name := tag
		if name == "" {
			name = "no tag"
		}
		t.Run(name, func(t *testing.T) {
			manifest, err := writeKustomize(t, Component{Repository: source, Path: "deploy", Tag: tag})
			if err != nil {
				t.Fatalf("Write: %v", err)
			}
			if !strings.Contains(manifest, "name: example") {
				t.Errorf("rendered manifest does not carry the fixture ConfigMap:\n%s", manifest)
			}
		})
	}

	t.Run("path with a leading slash", func(t *testing.T) {
		manifest, err := writeKustomize(t, Component{Repository: source, Path: "/deploy", Tag: "v1.0.0"})
		if err != nil {
			t.Fatalf("Write: %v", err)
		}
		if !strings.Contains(manifest, "name: example") {
			t.Errorf("rendered manifest does not carry the fixture ConfigMap:\n%s", manifest)
		}
	})

	t.Run("tag the repository does not have", func(t *testing.T) {
		if _, err := writeKustomize(t, Component{Repository: source, Path: "deploy", Tag: "v9.9.9"}); err == nil {
			t.Fatal("Write succeeded for a tag the repository does not have")
		}
	})
}

// stubGit puts a git that records its arguments, one per line, ahead of every
// other program, and returns the file it records them in. The stub fails at
// fetch, so a build that reaches it stops there without a network call.
func stubGit(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("sh not available")
	}
	bin := t.TempDir()
	recorded := filepath.Join(t.TempDir(), "git-args")
	stub := "#!/bin/sh\nprintf '%s\\n' \"$@\" >> '" + recorded + "'\n" +
		"case \"$1\" in fetch) exit 1 ;; esac\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(stub), 0o700); err != nil { //nolint:gosec // test stub must be executable
		t.Fatalf("write git stub: %v", err)
	}
	t.Setenv("PATH", bin)
	return recorded
}

// gitArgs returns what the git stub recorded and clears it, or nil when git
// did not run.
func gitArgs(t *testing.T, recorded string) []string {
	t.Helper()
	data, err := os.ReadFile(recorded)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("read git stub record: %v", err)
	}
	if err := os.Remove(recorded); err != nil {
		t.Fatalf("reset git stub record: %v", err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

// The repository and ref kustomize hands to git must be the component's source
// and tag, for every source form the recipe documentation lists. kustomize
// takes the joined target apart again, so this pins that the parts come back
// out where they went in.
func TestWrite_KustomizeGitFetchArguments(t *testing.T) {
	recorded := stubGit(t)

	tests := []struct {
		name      string
		component Component
		wantRepo  string
		wantRef   string
	}{
		{
			name:      "https source",
			component: Component{Repository: "https://example.com/org/repo", Path: "deploy/production", Tag: "v1.0.0"},
			wantRepo:  "https://example.com/org/repo",
			wantRef:   "v1.0.0",
		},
		{
			name:      "no tag fetches the default branch",
			component: Component{Repository: "https://example.com/org/repo", Path: "deploy"},
			wantRepo:  "https://example.com/org/repo",
			wantRef:   "HEAD",
		},
		{
			name:      "tag with semver build metadata",
			component: Component{Repository: "https://example.com/org/repo", Path: "deploy", Tag: "v1.0.0+build.5"},
			wantRepo:  "https://example.com/org/repo",
			wantRef:   "v1.0.0+build.5",
		},
		{
			name:      "tag with query separators",
			component: Component{Repository: "https://example.com/org/repo", Path: "deploy", Tag: "a&b;c%2Dd=e"},
			wantRepo:  "https://example.com/org/repo",
			wantRef:   "a&b;c%2Dd=e",
		},
		{
			name:      "path with a leading slash",
			component: Component{Repository: "https://example.com/org/repo", Path: "/deploy", Tag: "release/1.4"},
			wantRepo:  "https://example.com/org/repo",
			wantRef:   "release/1.4",
		},
		{
			name:      "path with a .git element",
			component: Component{Repository: "https://example.com/org/repo", Path: "vendor/tool.git/deploy", Tag: "v1"},
			wantRepo:  "https://example.com/org/repo",
			wantRef:   "v1",
		},
		{
			name:      "source with a trailing slash",
			component: Component{Repository: "https://example.com/org/repo/", Path: "deploy", Tag: "v1"},
			wantRepo:  "https://example.com/org/repo",
			wantRef:   "v1",
		},
		{
			name:      "source with a .git suffix",
			component: Component{Repository: "https://example.com/org/repo.git", Path: "deploy", Tag: "v1"},
			wantRepo:  "https://example.com/org/repo.git",
			wantRef:   "v1",
		},
		{
			name:      "source with more than two path elements",
			component: Component{Repository: "https://example.com/group/subgroup/repo", Path: "deploy", Tag: "v1"},
			wantRepo:  "https://example.com/group/subgroup/repo",
			wantRef:   "v1",
		},
		{
			name:      "ssh URL source with a port",
			component: Component{Repository: "ssh://git@example.com:2222/org/repo", Path: "deploy", Tag: "v1"},
			wantRepo:  "ssh://git@example.com:2222/org/repo",
			wantRef:   "v1",
		},
		{
			name:      "ssh address",
			component: Component{Repository: "git@example.com:org/repo.git", Path: "deploy", Tag: "v1"},
			wantRepo:  "git@example.com:org/repo.git",
			wantRef:   "v1",
		},
		{
			name:      "file source",
			component: Component{Repository: "file:///srv/git/repo", Path: "deploy", Tag: "v1"},
			wantRepo:  "file:///srv/git/repo",
			wantRef:   "v1",
		},
		{
			name:      "Azure DevOps source",
			component: Component{Repository: "https://dev.azure.com/org/project/_git/repo", Path: "deploy", Tag: "v1"},
			wantRepo:  "https://dev.azure.com/org/project/_git/repo",
			wantRef:   "v1",
		},
		{
			name:      "Azure DevOps source with the same marker in path",
			component: Component{Repository: "https://dev.azure.com/org/project/_git/repo", Path: "a/_git/b", Tag: "v1"},
			wantRepo:  "https://dev.azure.com/org/project/_git/repo",
			wantRef:   "v1",
		},
		{
			name:      "GitHub shorthand",
			component: Component{Repository: "github.com/example/my-app", Path: "deploy", Tag: "v1"},
			wantRepo:  "https://github.com/example/my-app",
			wantRef:   "v1",
		},
		{
			name:      "forced git protocol prefix",
			component: Component{Repository: "git::https://example.com/org/repo", Path: "deploy", Tag: "v1"},
			wantRepo:  "https://example.com/org/repo",
			wantRef:   "v1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := writeKustomize(t, tt.component); err == nil {
				t.Fatal("Write succeeded against a git stub that fails at fetch")
			}
			args := gitArgs(t, recorded)
			want := []string{"fetch", "--depth=1", tt.wantRepo, tt.wantRef}
			at := slices.Index(args, "fetch")
			if at < 0 || !slices.Equal(args[at:], want) {
				t.Errorf("git ran with %q, want it to end with %q", args, want)
			}
		})
	}
}

// A malformed field is reported before the build starts, so no git process
// runs for it.
func TestWrite_KustomizeMalformedFieldsStopBeforeBuild(t *testing.T) {
	recorded := stubGit(t)
	const source = "https://example.com/org/repo"
	fixture, err := filepath.Abs(kustomizeFixture)
	if err != nil {
		t.Fatalf("abs path: %v", err)
	}

	// The stub is what a build of a well-formed git source reaches; without
	// this the absence checked below would prove nothing.
	if _, err := writeKustomize(t, Component{Repository: source, Path: "deploy", Tag: "v1.0.0"}); err == nil {
		t.Fatal("Write succeeded against the git stub")
	}
	if gitArgs(t, recorded) == nil {
		t.Fatal("a well-formed git source did not reach the git stub")
	}

	tests := []struct {
		name      string
		component Component
		wantErr   string // substring of the message; "" when any INVALID_REQUEST will do
	}{
		{name: "tag begins with a dash", component: Component{Repository: source, Path: "deploy", Tag: "-v1"}},
		{name: "tag begins with a plus", component: Component{Repository: source, Path: "deploy", Tag: "+v1"}},
		{name: "tag contains a space", component: Component{Repository: source, Path: "deploy", Tag: "v1 0"}},
		{name: "tag contains a line break", component: Component{Repository: source, Path: "deploy", Tag: "v1\nv2"}},
		{name: "tag contains a colon", component: Component{Repository: source, Path: "deploy", Tag: "main:main"}},
		{name: "tag contains a query separator", component: Component{Repository: source, Path: "deploy", Tag: "v1?x"}},
		{name: "tag contains a double dot", component: Component{Repository: source, Path: "deploy", Tag: "v1..v2"}},
		{name: "tag ends with .lock", component: Component{Repository: source, Path: "deploy", Tag: "v1.lock"}},
		{name: "source begins with a dash", component: Component{Repository: "-example.com/org/repo", Path: "deploy"}},
		{name: "source contains a space", component: Component{Repository: "https://example.com/org/my repo", Path: "deploy"}},
		{name: "source carries a query", component: Component{Repository: source + "?ref=main", Path: "deploy"}},
		{name: "source is a local directory", component: Component{Repository: fixture, Path: "."}},
		{name: "source is a host without a scheme", component: Component{Repository: "example.com/org/repo", Path: "deploy"}},
		{name: "source has the oci scheme", component: Component{Repository: "oci://example.com/org/repo", Path: "deploy"}},
		{name: "source has a double slash in its path", component: Component{Repository: "https://example.com/org//repo", Path: "deploy"}},
		{name: "path carries a query", component: Component{Repository: source, Path: "deploy?ref=main"}},
		{name: "path leaves the repository", component: Component{Repository: source, Path: "deploy/../../other"}},
		{name: "path with a leading slash leaves the repository", component: Component{Repository: source, Path: "/../deploy"}},
		{name: "path contains the git root marker", component: Component{Repository: source, Path: "a/_git/b"}},
		{name: "path contains a control character", component: Component{Repository: source, Path: "deploy\x00"}},
		{
			name:      "local path ends with a line break",
			component: Component{Path: fixture + "\n"},
			wantErr:   "control character",
		},
		{name: "git URL in path without a source", component: Component{Path: source + "//deploy?ref=main"}},
		{name: "git ssh address in path without a source", component: Component{Path: "git@example.com:org/repo.git//deploy"}},
		{name: "file URL in path without a source", component: Component{Path: "file://" + fixture}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := writeKustomize(t, tt.component)
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			if err != nil && !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %q, want it to contain %q", err.Error(), tt.wantErr)
			}
			if args := gitArgs(t, recorded); args != nil {
				t.Errorf("git ran for a malformed field: %q", args)
			}
		})
	}

	// Every Kustomize component is checked before the first one is built, so
	// a malformed component stops the bundle with the output directory as it
	// was.
	t.Run("malformed component after a well-formed one", func(t *testing.T) {
		outDir := t.TempDir()
		stale := filepath.Join(outDir, "001-stale")
		if err := os.Mkdir(stale, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		result, err := Write(context.Background(), Options{OutputDir: outDir, Components: []Component{
			{Name: "first", Namespace: "k", Repository: source, Path: "deploy", Tag: "v1.0.0"},
			{Name: "second", Namespace: "k", Repository: source, Path: "deploy", Tag: "v1 0"},
		}})
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		if len(result.Folders) != 0 {
			t.Errorf("Write reported %d folders for a bundle it rejected", len(result.Folders))
		}
		if args := gitArgs(t, recorded); args != nil {
			t.Errorf("git ran before the malformed component was reported: %q", args)
		}
		if _, statErr := os.Stat(stale); statErr != nil {
			t.Errorf("output directory was pruned before the malformed component was reported: %v", statErr)
		}
	})
}

// TestWrite_KustomizePathRefusalWithholdsCredential checks that a git URL
// given as the path of a component with no source is refused without its
// credential.
func TestWrite_KustomizePathRefusalWithholdsCredential(t *testing.T) {
	_, err := writeKustomize(t, Component{Path: "https://zuser:ZFAKESECRET@127.0.0.1:1/org/repo//deploy"})
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest,
		`kustomize component "k" path "(not shown because it can carry a credential)" is not a local directory`)
	if err != nil && strings.Contains(err.Error(), "ZFAKESECRET") {
		t.Errorf("error %q holds the credential", err)
	}
}
