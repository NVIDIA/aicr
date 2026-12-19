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

// siteDir is the generator output dir the workflow publishes as the Pages
// artifact; the build step's -out and upload-pages-artifact path must agree.
const siteDir = "_site"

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

	// The generator must write to exactly the dir upload-pages-artifact
	// publishes, so the deployed site is the freshly generated one.
	var genWritesSite bool
	var artifactPath string
	for _, step := range build.Steps {
		if strings.Contains(step.Run, "./bin/corroborate -in") && stepWritesTo(step.Run, siteDir) {
			genWritesSite = true
		}
		if strings.HasPrefix(step.Uses, "actions/upload-pages-artifact@") {
			artifactPath = step.With["path"]
		}
	}
	if !genWritesSite {
		t.Errorf("generator must write to %s", siteDir)
	}
	if artifactPath != siteDir {
		t.Errorf("upload-pages-artifact path = %q, want generator output %q", artifactPath, siteDir)
	}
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
	if build.Env["DASHBOARD_DOMAIN"] != "${{ vars.EVIDENCE_DASHBOARD_DOMAIN || 'validation.aicr.run' }}" {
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
				"GCP_WIF_PROVIDER=" + tt.provider, "GRANTED=" + granted,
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
