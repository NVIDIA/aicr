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

package main

import (
	"bytes"
	"cmp"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// shaPinned matches a third-party action ref pinned to a full 40-hex commit SHA
// (repo[/path]@<sha>), the repo norm — a tag or branch ref must NOT match.
var shaPinned = regexp.MustCompile(`@[0-9a-fA-F]{40}$`)

// workflowPath is the GP5 Pages publish workflow relative to this package.
const workflowPath = "../../.github/workflows/evidence-dashboard-publish.yaml"
const ingestPath = "../../.github/workflows/evidence-ingest.yaml"

// siteDir is the Pages artifact the workflow uploads. The generator writes the
// dashboard to dashboardDir inside it, and a later step copies the landing
// page from landingDir, the repo's site/, to its root.
const (
	siteDir      = "_site"
	dashboardDir = siteDir + "/validation"
	landingDir   = "../../site"
)

// publishWorkflow is the subset of the workflow YAML the security-critical
// invariants are asserted against. The full file is linted for syntax by the
// repo actionlint gate (merge-gate.yaml); this test pins the contract the
// linter cannot express: the publish identity is read-only and the Pages
// permissions are scoped to the job that needs them.
type publishWorkflow struct {
	On          map[string]any         `yaml:"on"`
	Permissions map[string]string      `yaml:"permissions"`
	Jobs        map[string]workflowJob `yaml:"jobs"`
}

type workflowJob struct {
	If          string            `yaml:"if"`
	Needs       string            `yaml:"needs"`
	Permissions map[string]string `yaml:"permissions"`
	Environment struct {
		Name string `yaml:"name"`
	} `yaml:"environment"`
	Env   map[string]string `yaml:"env"`
	Steps []workflowStep    `yaml:"steps"`
}

type workflowStep struct {
	Name            string            `yaml:"name"`
	ID              string            `yaml:"id"`
	If              string            `yaml:"if"`
	ContinueOnError string            `yaml:"continue-on-error"`
	Env             map[string]string `yaml:"env"`
	Uses            string            `yaml:"uses"`
	Run             string            `yaml:"run"`
	With            map[string]string `yaml:"with"`
}

func loadPublishWorkflow(t *testing.T) publishWorkflow {
	t.Helper()
	return loadWorkflow(t, workflowPath)
}

func loadWorkflow(t *testing.T, path string) publishWorkflow {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatalf("read workflow: %v", err)
	}
	var wf publishWorkflow
	if err := yaml.Unmarshal(data, &wf); err != nil {
		t.Fatalf("parse workflow: %v", err)
	}
	return wf
}

// job returns the named job or fails the test if it is absent.
func (wf publishWorkflow) job(t *testing.T, name string) workflowJob {
	t.Helper()
	j, ok := wf.Jobs[name]
	if !ok {
		t.Fatalf("missing %s job", name)
	}
	return j
}

// TestPublishWorkflowPagesPermissions asserts the deploy job declares the
// Pages write + OIDC permissions the deploy-pages action requires, and that
// the top-level default stays least-privilege (contents: read).
func TestPublishWorkflowPagesPermissions(t *testing.T) {
	wf := loadPublishWorkflow(t)

	// Exact maps, not selected keys: an accidentally-added scope (e.g. a stray
	// contents: write or packages: write) must fail the least-privilege split.
	if want := (map[string]string{"contents": "read"}); !reflect.DeepEqual(wf.Permissions, want) {
		t.Errorf("top-level permissions = %v, want %v", wf.Permissions, want)
	}

	build := wf.job(t, "build")
	if want := (map[string]string{"contents": "read", "id-token": "write"}); !reflect.DeepEqual(build.Permissions, want) {
		t.Errorf("build job permissions = %v, want %v", build.Permissions, want)
	}

	deploy := wf.job(t, "deploy")
	if want := (map[string]string{"pages": "write", "id-token": "write"}); !reflect.DeepEqual(deploy.Permissions, want) {
		t.Errorf("deploy job permissions = %v, want %v", deploy.Permissions, want)
	}
	if deploy.Environment.Name != "github-pages" {
		t.Errorf("deploy environment = %q, want github-pages", deploy.Environment.Name)
	}
}

// TestPublishWorkflowUsesPagesActions asserts the canonical Pages publish
// chain is present and the build job does not silently hold pages: write.
func TestPublishWorkflowUsesPagesActions(t *testing.T) {
	wf := loadPublishWorkflow(t)

	// Map each third-party action's repo path to its full uses ref so we can
	// assert both presence and that it is pinned to a commit SHA (not a tag or
	// branch, which are mutable). Local ./ actions are exempt.
	uses := map[string]string{}
	for _, job := range wf.Jobs {
		for _, step := range job.Steps {
			if step.Uses == "" || strings.HasPrefix(step.Uses, "./") {
				continue
			}
			uses[strings.SplitN(step.Uses, "@", 2)[0]] = step.Uses
		}
	}
	for _, want := range []string{
		"actions/configure-pages",
		"actions/upload-pages-artifact",
		"actions/deploy-pages",
	} {
		ref, ok := uses[want]
		if !ok {
			t.Errorf("workflow does not use %s", want)
			continue
		}
		if !shaPinned.MatchString(ref) {
			t.Errorf("%s must be pinned to a full commit SHA, got %q", want, ref)
		}
	}

	build := wf.job(t, "build")

	// The build job carries GCS read creds and must NOT also hold pages: write.
	if _, has := build.Permissions["pages"]; has {
		t.Error("build job must not declare pages permission (separation of duties)")
	}

	// The generator must write exactly dashboardDir, inside the dir
	// upload-pages-artifact publishes, so the deployed site is the freshly
	// generated one.
	var genWritesSite bool
	var artifactPath string
	for _, step := range build.Steps {
		if strings.Contains(step.Run, "./bin/corroborate -in") && stepWritesTo(step.Run, dashboardDir) {
			genWritesSite = true
		}
		if strings.HasPrefix(step.Uses, "actions/upload-pages-artifact@") {
			artifactPath = step.With["path"]
		}
	}
	if !genWritesSite {
		t.Errorf("generator must write to %s", dashboardDir)
	}
	if artifactPath != siteDir {
		t.Errorf("upload-pages-artifact path = %q, want %q", artifactPath, siteDir)
	}
}

// Run the build's shell steps from generation to upload with a stand-in
// generator and the repo's site/, in workflow order and each in its own shell,
// as Actions does. The landing page must be the site root and the dashboard
// must stay under /validation/.
func TestPublishWorkflowSiteLayout(t *testing.T) {
	build := loadPublishWorkflow(t).job(t, "build")
	var scripts []string
	var started, copied, configured, hostChecked bool
	for _, step := range build.Steps {
		if step.Name == "Generate site (with determinism gate)" {
			started = true
		}
		if strings.HasPrefix(step.Uses, "actions/upload-pages-artifact@") {
			break
		}
		if !started {
			continue
		}
		// A skipped root copy publishes a site with nothing at the root, and a
		// non-fatal gate publishes a build that is not reproducible.
		if step.If != "" || step.ContinueOnError != "" {
			t.Errorf("step %q must always run and fail the job when it fails", step.Name)
		}
		if step.Uses != "" && !strings.HasPrefix(step.Uses, "actions/configure-pages@") {
			t.Errorf("step %q runs an action between generation and upload, which this test cannot run", step.Name)
		}
		configured = configured || (strings.HasPrefix(step.Uses, "actions/configure-pages@") && step.ID == "pages")
		// The test supplies PAGES_HOST itself, so the workflow must take it
		// from the domain Pages actually serves.
		if strings.Contains(step.Run, "PAGES_HOST") {
			hostChecked = configured && step.Env["PAGES_HOST"] == "${{ steps.pages.outputs.host }}"
		}
		if step.Run != "" {
			copied = copied || step.Name == "Copy landing page to site root"
			scripts = append(scripts, step.Run)
		}
	}
	if !copied {
		t.Fatal("the site root must get the landing page after generation and before upload")
	}
	if !hostChecked {
		t.Fatal("before upload, a step must compare PAGES_HOST, set from the configure-pages step with id pages, to the domain")
	}
	landing := listFiles(t, landingDir)
	if !slices.Contains(landing, "index.html") || !slices.Contains(landing, "404.html") {
		t.Fatalf("%s must hold index.html and 404.html, has %v", landingDir, landing)
	}
	// Like the generator, the stand-in replaces its output dir; the content
	// differs per run when NONDETERMINISTIC is set.
	const generator = `#!/bin/sh
while [ $# -gt 0 ]; do
  if [ "$1" = -out ]; then out=$2; fi
  shift
done
rm -rf "${out:?}"
mkdir -p "$out/data/series"
printf '<html>\n' >"$out/index.html"
printf '{"run": "%s"}\n' "${NONDETERMINISTIC:+$out}" >"$out/data/index.json"
printf '{}\n' >"$out/data/series/eks.json"
if [ -n "${GENERATOR_LINK:-}" ]; then ln -s index.html "$out/leak.html"; fi
if [ -n "${GENERATOR_HARDLINK:-}" ]; then ln "$out/index.html" "$out/copy.html"; fi
`
	symlinkErr := "::error::site/ must not contain symlinks"
	treeErr := "::error::_site must not contain symlinks, hard links or dotfiles"
	for _, tt := range []struct {
		name    string
		env     []string
		setup   func(t *testing.T, site string)
		wantErr string
		// absent is a file under _site the failing step must stop before.
		absent string
	}{
		{name: "publishes"},
		{name: "not reproducible", env: []string{"NONDETERMINISTIC=1"}, wantErr: "::error::corroborate output is not reproducible",
			absent: "index.html"},
		{
			name: "site/validation would replace the dashboard",
			setup: func(t *testing.T, site string) {
				if err := os.Mkdir(filepath.Join(site, "validation"), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(site, "validation", "index.html"), []byte("landing\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "::error::site/validation would overwrite the dashboard",
			absent:  "index.html",
		},
		{
			// Packing the artifact follows symlinks, so this would publish the target.
			name: "symlink in site",
			setup: func(t *testing.T, site string) {
				if err := os.Symlink(filepath.Join("..", "bin", "corroborate"), filepath.Join(site, "leak")); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: symlinkErr,
			absent:  "index.html",
		},
		{
			name: "directory symlink below site",
			setup: func(t *testing.T, site string) {
				if err := os.Symlink(filepath.Join("..", ".."), filepath.Join(site, "images", "ws")); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: symlinkErr,
			absent:  "index.html",
		},
		{
			// cp copies what site/ points to, as regular files.
			name: "site is a symlink",
			setup: func(t *testing.T, site string) {
				if err := os.Rename(site, site+"-real"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("site-real", site); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: symlinkErr,
			absent:  "index.html",
		},
		{
			name:    "Pages serves another domain",
			env:     []string{"PAGES_HOST=Validation.Example.org"},
			wantErr: "::error::Pages serves Validation.Example.org, not lab.example.org",
			absent:  "CNAME",
		},
		{
			name:    "Pages has no custom domain",
			env:     []string{"PAGES_HOST="},
			wantErr: "::error::Pages serves no custom domain, not lab.example.org",
			absent:  "CNAME",
		},
		{name: "symlink in generated output", env: []string{"GENERATOR_LINK=1"}, wantErr: treeErr},
		{name: "hard link in generated output", env: []string{"GENERATOR_HARDLINK=1"}, wantErr: treeErr},
		{
			// upload-pages-artifact drops dotfiles, so this would never deploy.
			name: "dotfile in site",
			setup: func(t *testing.T, site string) {
				if err := os.Mkdir(filepath.Join(site, ".well-known"), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(site, ".well-known", "security.txt"), []byte("x\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: treeErr,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "bin", "corroborate"), []byte(generator), 0o755); err != nil { //nolint:gosec // test stand-in must be executable
				t.Fatal(err)
			}
			site := filepath.Join(dir, "site")
			if err := os.CopyFS(site, os.DirFS(landingDir)); err != nil {
				t.Fatal(err)
			}
			if tt.setup != nil {
				tt.setup(t, site)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			// Pages matches the domain in a different case: hostnames are
			// case-insensitive. A later entry wins, so tt.env overrides.
			env := append([]string{"PATH=/usr/bin:/bin", "DASHBOARD_DOMAIN=lab.example.org", "PAGES_HOST=Lab.Example.org",
				"PROJECT_URL=", "DOCS_URL=", "INSTALL_COMMAND=", "COMMIT_BASE_URL="}, tt.env...)
			var out []byte
			var err error
			for _, script := range scripts {
				// Actions runs a step with bash -eo pipefail. With -u as well, a
				// variable that only an earlier step set fails here instead of
				// expanding to nothing.
				cmd := exec.CommandContext(ctx, "bash", "--noprofile", "--norc", "-euo", "pipefail", "-c", script)
				cmd.Dir = dir
				cmd.Env = env
				var stepOut []byte
				stepOut, err = cmd.CombinedOutput()
				out = append(out, stepOut...)
				if err != nil {
					break
				}
			}
			root := filepath.Join(dir, siteDir)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(string(out), tt.wantErr) {
					t.Fatalf("expected %q, got %v: %s", tt.wantErr, err, out)
				}
				if tt.absent != "" {
					if _, statErr := os.Lstat(filepath.Join(root, tt.absent)); !os.IsNotExist(statErr) {
						t.Errorf("the failed check must stop before %s is written: %v", tt.absent, statErr)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("build steps failed: %v: %s", err, out)
			}
			want := append([]string{"CNAME", "validation/data/index.json", "validation/data/series/eks.json",
				"validation/index.html"}, landing...)
			slices.Sort(want)
			if files := listFiles(t, root); !slices.Equal(files, want) {
				t.Fatalf("site files = %v, want %v", files, want)
			}
			for f, content := range map[string]string{
				"CNAME":                           "lab.example.org\n",
				"validation/index.html":           "<html>\n",
				"validation/data/index.json":      "{\"run\": \"\"}\n",
				"validation/data/series/eks.json": "{}\n",
			} {
				if got, readErr := os.ReadFile(filepath.Join(root, f)); readErr != nil || string(got) != content {
					t.Errorf("published %s = %q, %v; want %q", f, got, readErr, content)
				}
			}
			for _, f := range landing {
				published, readErr := os.ReadFile(filepath.Join(root, f))
				if readErr != nil {
					t.Fatal(readErr)
				}
				source, readErr := os.ReadFile(filepath.Join(landingDir, f))
				if readErr != nil {
					t.Fatal(readErr)
				}
				if !bytes.Equal(published, source) {
					t.Errorf("published %s differs from %s/%s", f, landingDir, f)
				}
			}
			if _, statErr := os.Stat(filepath.Join(dir, "_site_check")); !os.IsNotExist(statErr) {
				t.Errorf("the determinism check output must not remain: %v", statErr)
			}
		})
	}
}

// The landing page loads nothing from another host and runs no script, which
// each page's Content Security Policy enforces in the browser. A browser
// applies the policy only from a meta tag in <head>, and only to what loads
// after it. GitHub serves 404.html at any depth, so it refers to the site's
// files from the root. An SVG opened on its own is not covered by any page's
// policy, so it holds no script and refers only to itself.
func TestLandingPage(t *testing.T) {
	const policy = `<meta http-equiv="Content-Security-Policy" content="default-src 'none'; img-src 'self'; style-src 'self'; base-uri 'none'; form-action 'none'">`
	comment := regexp.MustCompile(`(?s)<!--.*?-->`)
	ref := regexp.MustCompile(`(?i)\s(?:href|src|srcset|poster|action)\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'<>=` + "`" + `]+))`)
	refs := func(page string) []string {
		var targets []string
		for _, m := range ref.FindAllStringSubmatch(page, -1) {
			for _, candidate := range strings.Split(m[1]+m[2]+m[3], ",") {
				if fields := strings.Fields(candidate); len(fields) > 0 {
					targets = append(targets, fields[0])
				}
			}
		}
		return targets
	}
	active := regexp.MustCompile(`(?i)<script|<foreignobject|\son[a-z]+\s*=|javascript:`)
	for _, f := range listFiles(t, landingDir) {
		data, err := os.ReadFile(filepath.Join(landingDir, f))
		if err != nil {
			t.Fatal(err)
		}
		page := comment.ReplaceAllString(string(data), "")
		switch filepath.Ext(f) {
		case ".svg":
			if active.MatchString(page) {
				t.Errorf("%s must hold no script or event handler", f)
			}
			for _, target := range refs(page) {
				if !strings.HasPrefix(target, "#") {
					t.Errorf("%s refers to %q outside itself", f, target)
				}
			}
			continue
		case ".html":
		case ".css", ".jpg":
			continue
		default:
			t.Errorf("%s: add checks for %s files to this test before publishing one", f, filepath.Ext(f))
			continue
		}
		head, _, found := strings.Cut(page, "</head>")
		_, head, inHead := strings.Cut(head, "<head>")
		at := strings.Index(head, policy)
		if !found || !inHead || at < 0 || strings.Count(page, policy) != 1 {
			t.Errorf("%s must carry the policy %s once, in <head>", f, policy)
			continue
		}
		for _, tag := range []string{"<base", "<link", "<script", "<style", "<img", "<iframe", "<object", "<embed"} {
			if i := strings.Index(head, tag); i >= 0 && i < at {
				t.Errorf("%s loads %s before the policy", f, tag)
			}
		}
		if f != "404.html" {
			continue
		}
		for _, target := range refs(page) {
			fromRoot := strings.HasPrefix(target, "/") && !strings.HasPrefix(target, "//")
			if !fromRoot && !strings.HasPrefix(target, "https://") && !strings.HasPrefix(target, "#") {
				t.Errorf("404.html refers to %q, which breaks below the root; use a path from /", target)
			}
		}
	}
}

// listFiles returns the regular files under root as sorted slash paths.
func listFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	if err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		files = append(files, filepath.ToSlash(rel))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(files)
	return files
}

// stepWritesTo reports whether a run script passes `-out <dir>` as an exact
// token (so `_site` does not spuriously match `_site_check`).
func stepWritesTo(run, dir string) bool {
	fields := strings.Fields(run)
	for i, f := range fields {
		if f == "-out" && i+1 < len(fields) && fields[i+1] == dir {
			return true
		}
	}
	return false
}

func TestEvidenceWorkflowDestinations(t *testing.T) {
	build := loadPublishWorkflow(t).job(t, "build")
	publish := loadWorkflow(t, ingestPath).job(t, "publish")
	if build.Env["DASHBOARD_DOMAIN"] != "${{ vars.EVIDENCE_DASHBOARD_DOMAIN || 'www.aicr.run' }}" {
		t.Error("unexpected Pages domain setting")
	}
	const (
		readerSetting = "${{ vars.EVIDENCE_READ_SERVICE_ACCOUNT || 'evidence-read@eidosx.iam.gserviceaccount.com' }}"
		writerSetting = "${{ vars.EVIDENCE_WRITE_SERVICE_ACCOUNT || 'github-actions@eidosx.iam.gserviceaccount.com' }}"
	)
	for _, tt := range []struct {
		name, account, setting, other, otherSetting string
		job                                         workflowJob
	}{
		{"reader", "GCS_READ_SERVICE_ACCOUNT", readerSetting, "EVIDENCE_WRITER", writerSetting, build},
		{"writer", "GCP_WIF_SERVICE_ACCOUNT", writerSetting, "EVIDENCE_READER", readerSetting, publish},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for key, want := range map[string]string{
				"BUCKET":           "${{ vars.EVIDENCE_BUCKET || 'aicr-testgrid-staging' }}",
				"GCP_WIF_PROVIDER": "${{ vars.EVIDENCE_WIF_PROVIDER || 'projects/116689922666/locations/global/workloadIdentityPools/github-actions-pool/providers/github-actions-provider' }}",
				tt.account:         tt.setting,
				tt.other:           tt.otherSetting,
			} {
				if got := tt.job.Env[key]; got != want {
					t.Errorf("%s = %q, want %q", key, got, want)
				}
			}
			var checked, authed bool
			for _, step := range tt.job.Steps {
				if step.Name == "Check evidence destination" {
					checked = step.If == "" && step.ContinueOnError == ""
				}
				if strings.HasPrefix(step.Uses, "google-github-actions/auth@") {
					if !checked || step.If != "" || step.ContinueOnError != "" || len(step.Env) != 0 {
						t.Fatal("destination check and WIF authentication must be mandatory and ordered")
					}
					if step.With["service_account"] != "${{ env."+tt.account+" }}" ||
						step.With["workload_identity_provider"] != "${{ env.GCP_WIF_PROVIDER }}" {

						t.Errorf("unexpected WIF inputs: %v", step.With)
					}
					authed = true
				}
			}
			if !authed {
				t.Fatal("missing WIF authentication")
			}
			if tt.name == "reader" {
				var after, writeChecked bool
				for _, step := range tt.job.Steps {
					after = after || strings.HasPrefix(step.Uses, "google-github-actions/auth@")
					if step.Name == "Check reader cannot write" {
						writeChecked = after && step.If == "" && step.ContinueOnError == "" && len(step.Env) == 0
					}
					if step.Name == "Sync evidence tree from GCS" && !writeChecked {
						t.Fatal("the reader write check must run after authentication and before sync")
					}
				}
			}
		})
	}
}

func (j workflowJob) step(t *testing.T, name string) workflowStep {
	t.Helper()
	for _, s := range j.Steps {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("missing step %q", name)
	return workflowStep{}
}

// GCS rejects a bucket permission test that names an object IAM permission
// when the bucket has uniform bucket-level access. The curl stand-in below
// accepts whatever query it is given to match, so it cannot catch that.
func TestReaderCheckNamesNoObjectIAMPermission(t *testing.T) {
	run := loadPublishWorkflow(t).job(t, "build").step(t, "Check reader cannot write").Run
	for _, p := range []string{"storage.objects.getIamPolicy", "storage.objects.setIamPolicy"} {
		if strings.Contains(run, "permissions="+p) {
			t.Errorf("%s cannot be tested on a bucket with uniform bucket-level access", p)
		}
	}
}

// Run the actual shell checks and sync commands in isolation. Only the local
// gcloud stand-in sees the sync arguments; no cloud credentials are available.
func TestEvidenceWorkflowAlternateDeployment(t *testing.T) {
	build := loadPublishWorkflow(t).job(t, "build")
	publish := loadWorkflow(t, ingestPath).job(t, "publish")
	const (
		provider = "projects/42/locations/global/workloadIdentityPools/lab-pool/providers/lab-provider"
		reader   = "lab-reader@lab-project.iam.gserviceaccount.com"
		writer   = "lab-writer@lab-project.iam.gserviceaccount.com"
	)
	read := build.step(t, "Check evidence destination").Run + "\nmkdir _site\n" +
		build.step(t, "Assert custom domain").Run + "\n" + build.step(t, "Check reader cannot write").Run + "\n" +
		build.step(t, "Sync evidence tree from GCS").Run
	write := publish.step(t, "Check evidence destination").Run + "\nmkdir -p out/results/run\n: > out/results/run/meta.json\n" +
		publish.step(t, "Sync source-keyed tree to GCS").Run
	for _, tt := range []struct {
		name, script, provider, reader, writer, bucket, domain string
		wantSync, wantError, granted                           string
	}{
		{"read", read, provider, reader, writer, "lab-results", "lab.example.org", "gs://lab-results/results evidence/results", "", ""},
		{"write", write, provider, reader, writer, "lab-results", "", "out/results/run gs://lab-results/results/run", "", ""},
		{"writer as reader", read, provider, writer, writer, "lab-results", "lab.example.org", "", "EVIDENCE_READ_SERVICE_ACCOUNT", ""},
		{"reader as writer", write, provider, reader, reader, "lab-results", "", "", "EVIDENCE_WRITE_SERVICE_ACCOUNT", ""},
		{"missing reader", read, provider, "", writer, "lab-results", "lab.example.org", "", "EVIDENCE_READ_SERVICE_ACCOUNT", ""},
		{"missing writer", write, provider, reader, "", "lab-results", "", "", "EVIDENCE_WRITE_SERVICE_ACCOUNT", ""},
		{"padded writer", read, provider, writer, writer + " ", "lab-results", "lab.example.org", "", "EVIDENCE_READ_SERVICE_ACCOUNT", ""},
		{"shared as reader", read, provider, "github-actions@eidosx.iam.gserviceaccount.com", writer, "lab-results", "lab.example.org", "", "EVIDENCE_READ_SERVICE_ACCOUNT", ""},
		{"malformed reader", write, provider, strings.ToUpper(reader), writer, "lab-results", "", "out/results/run gs://lab-results/results/run", "", ""},
		{"reader can write", read, provider, reader, writer, "lab-results", "lab.example.org", "", "EVIDENCE_READ_SERVICE_ACCOUNT", `{"kind": "storage#testIamPermissionsResponse", "permissions": ["storage.objects.delete"]}`},
		{"reader can set folder IAM", read, provider, reader, writer, "lab-results", "lab.example.org", "", "EVIDENCE_READ_SERVICE_ACCOUNT", `{"kind": "storage#testIamPermissionsResponse", "permissions": ["storage.managedFolders.setIamPolicy"]}`},
		{"IAM check fails", read, provider, reader, writer, "lab-results", "lab.example.org", "", "EVIDENCE_READ_SERVICE_ACCOUNT", "fail"},
		{"IAM unexpected response", read, provider, reader, writer, "lab-results", "lab.example.org", "", "EVIDENCE_READ_SERVICE_ACCOUNT", "{}"},
		{"provider URL", read, "https://iam.googleapis.com/" + provider, reader, writer, "lab-results", "lab.example.org", "", "EVIDENCE_WIF_PROVIDER", ""},
		{"bucket path", write, provider, reader, writer, "lab-results/other", "", "", "EVIDENCE_BUCKET", ""},
		{"read bucket path", read, provider, reader, writer, "lab-results/other", "lab.example.org", "", "EVIDENCE_BUCKET", ""},
		{"write provider URL", write, "https://iam.googleapis.com/" + provider, reader, writer, "lab-results", "", "", "EVIDENCE_WIF_PROVIDER", ""},
		{"domain URL", read, provider, reader, writer, "lab-results", "https://lab.example.org", "", "EVIDENCE_DASHBOARD_DOMAIN", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Stand-ins for the token, the IAM permission test and the sync.
			script := `gcloud() { if [[ "$1" == auth ]]; then echo tok-7f3a9c; else echo "sync: $*"; fi; }
curl() {
  local q=permissions=storage.objects.create\&permissions=storage.objects.delete\&permissions=storage.objects.update
  q+=\&permissions=storage.buckets.delete
  q+=\&permissions=storage.buckets.setIamPolicy\&permissions=storage.buckets.update
  q+=\&permissions=storage.managedFolders.create\&permissions=storage.managedFolders.delete
  q+=\&permissions=storage.managedFolders.setIamPolicy
  [[ "$*" != *tok-7f3a9c* && " $* " == *" --max-time 30 "* && " $* " == *" --retry 3 "* ]] || return 22
  [[ " $* " == *" -sS "* && " $* " == *" --fail-with-body "* && " $* " == *" -K - "* ]] || return 22
  [[ " $* " == *" -o ${response} "* && "$*" == *"/b/${BUCKET}/iam/testPermissions?${q}" ]] || return 22
  [[ "$(cat)" == 'header = "Authorization: Bearer tok-7f3a9c"' ]] || return 22
  [[ "$GRANTED" != fail ]] || { printf 'rejected\r\n::error::by ##[error]gcs%0500d' 0 >"$response"; return 22; }
  printf '%s' "$GRANTED" >"$response"
}
` + tt.script
			granted := cmp.Or(tt.granted, `{"kind": "storage#testIamPermissionsResponse"}`)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "bash", "-c", script)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"PATH=/usr/bin:/bin", "TMPDIR=" + t.TempDir(), "BUCKET=" + tt.bucket, "DASHBOARD_DOMAIN=" + tt.domain,
				"PAGES_HOST=" + tt.domain, "GCP_WIF_PROVIDER=" + tt.provider, "GRANTED=" + granted,
				"GCS_READ_SERVICE_ACCOUNT=" + tt.reader, "EVIDENCE_READER=" + tt.reader,
				"GCP_WIF_SERVICE_ACCOUNT=" + tt.writer, "EVIDENCE_WRITER=" + tt.writer}
			out, err := cmd.CombinedOutput()
			if tt.wantError != "" {
				if err == nil || !strings.Contains(string(out), "::error::"+tt.wantError) || strings.Contains(string(out), "sync:") {
					t.Fatalf("expected rejection before sync, got %v: %s", err, out)
				}
				// The stand-in's body carries a line break and both command forms.
				want := "response: " + ("rejected::error::by errorgcs" + strings.Repeat("0", 500))[:400] + "\n"
				if tt.granted == "fail" && !strings.Contains(string(out), want) {
					t.Errorf("a rejected request must print the start of the response on one line: %s", out)
				}
				return
			}
			if err != nil || !strings.Contains(string(out), tt.wantSync) {
				t.Fatalf("expected sync with %q, got %v: %s", tt.wantSync, err, out)
			}
			if tt.script == read && !strings.Contains(string(out), "::add-mask::tok-7f3a9c\n") {
				t.Errorf("token not masked: %s", out)
			}
			if tt.domain != "" {
				if data, err := os.ReadFile(filepath.Join(cmd.Dir, "_site", "CNAME")); err != nil || string(data) != tt.domain+"\n" {
					t.Errorf("CNAME = %q, %v", data, err)
				}
			}
		})
	}
}

// TestPublishWorkflowDeterminismGate asserts the in-job determinism gate is
// wired: the generator runs twice and the outputs are diffed so a
// non-reproducible build fails loudly instead of publishing.
func TestPublishWorkflowDeterminismGate(t *testing.T) {
	wf := loadPublishWorkflow(t)

	build := wf.job(t, "build")
	step := build.step(t, "Generate site (with determinism gate)")
	gen := step.Run
	for _, key := range []string{"PROJECT_URL", "DOCS_URL", "INSTALL_COMMAND", "COMMIT_BASE_URL"} {
		flag := "-" + strings.ToLower(strings.ReplaceAll(key, "_", "-"))
		if step.Env[key] != "${{ vars.EVIDENCE_"+key+" }}" || !strings.Contains(gen, flag+` "$`+key+`"`) {
			t.Errorf("missing repository variable or quoted flag for %s", key)
		}
	}
	if strings.Count(gen, "./bin/corroborate -in") != 2 || strings.Count(gen, `"${options[@]}"`) != 2 ||
		!strings.Contains(gen, "-allowlist recipes/evidence/allowlist.yaml") {

		t.Error("determinism gate requires two generator builds with the same options and signer allowlist")
	}
	if !strings.Contains(gen, "diff -r") {
		t.Error("determinism gate must diff the two builds")
	}
}

// Match whole conditions: a substring check would allow an "|| vars..." bypass.
func TestEvidenceWorkflowGates(t *testing.T) {
	const canonical = "github.repository == 'nvidia/aicr'"
	dashboard := loadPublishWorkflow(t)
	ingest := loadWorkflow(t, ingestPath)
	if len(dashboard.Jobs) != 2 || len(ingest.Jobs) != 3 {
		t.Fatal("check repository and credential gates for every job")
	}
	// A pull_request_target or workflow_run trigger would run with repository variables.
	for _, tt := range []struct {
		wf   publishWorkflow
		want []string
	}{
		{dashboard, []string{"push", "workflow_dispatch"}},
		{ingest, []string{"push", "workflow_call", "workflow_dispatch"}},
	} {
		got := make([]string, 0, len(tt.wf.On))
		for k := range tt.wf.On {
			got = append(got, k)
		}
		slices.Sort(got)
		if !slices.Equal(got, tt.want) {
			t.Errorf("triggers = %v, want %v", got, tt.want)
		}
		if push, _ := tt.wf.On["push"].(map[string]any); !reflect.DeepEqual(push["branches"], []any{"main"}) {
			t.Errorf("push branches = %v, want [main]", push["branches"])
		}
	}
	for _, tt := range []struct {
		wf                publishWorkflow
		job, needs, guard string
	}{
		{dashboard, "build", "", canonical},
		{dashboard, "deploy", "build", canonical + " && github.ref == 'refs/heads/main'"},
		{ingest, "verify", "", canonical},
		{ingest, "publish", "verify", canonical + " && needs.verify.outputs.produced == 'true'"},
		{ingest, "trigger-publishes", "publish", canonical},
	} {
		j := tt.wf.job(t, tt.job)
		if j.If != tt.guard || j.Needs != tt.needs {
			t.Errorf("%s: unexpected guard %q or needs %q", tt.job, j.If, j.Needs)
		}
	}
	for name, want := range map[string]map[string]string{
		"verify":            {"contents": "read", "packages": "read"},
		"publish":           {"contents": "read", "id-token": "write"},
		"trigger-publishes": {"contents": "read", "actions": "write"},
	} {
		if got := ingest.job(t, name).Permissions; !reflect.DeepEqual(got, want) {
			t.Errorf("%s permissions = %v, want %v", name, got, want)
		}
	}
}
