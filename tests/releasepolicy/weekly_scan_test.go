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

package releasepolicy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/distribution/reference"
	"gopkg.in/yaml.v3"

	"aicr.run/pkg/digestform"
	"aicr.run/pkg/manifest"
)

// The weekly scan's extract step writes one result file per leg, named for the
// leg's matrix.name or else the image's basename, with the severity counts the
// summary reads from its first line.
func TestWeeklyScanExtractWritesOneResultPerImage(t *testing.T) {
	t.Parallel()
	extract := weeklyScanExtractStep(t)
	run := stringValue(t, extract, "run")
	t.Run("env", func(t *testing.T) {
		t.Parallel()
		env := mapValue(t, extract, "env")
		want := map[string]any{"IMAGE": "${{ matrix.image }}", "SCAN_NAME": "${{ matrix.name }}"}
		if !maps.Equal(env, want) {
			t.Errorf("extract step env = %v, want %v", env, want)
		}
	})
	tests := []struct {
		name       string
		image      string
		scanName   *string
		writeJSON  bool
		wantFile   string
		wantHeader string
		wantError  string
	}{
		{
			name: "legacy leg", image: "ghcr.io/nvidia/aicr", scanName: ptr(""), writeJSON: true,
			wantFile: "aicr.txt", wantHeader: "aicr: 0 critical, 1 high, 0 medium, 0 low, 0 negligible (0 VEX-suppressed)",
		},
		{
			name: "SCAN_NAME unset", image: "ghcr.io/nvidia/aicr", writeJSON: true,
			wantFile: "aicr.txt", wantHeader: "aicr: 0 critical, 1 high, 0 medium, 0 low, 0 negligible (0 VEX-suppressed)",
		},
		{
			name: "named leg", image: "nvcr.io/nvidia/pytorch", scanName: ptr("pytorch-26.01-py3"), writeJSON: true,
			wantFile:   "pytorch-26.01-py3.txt",
			wantHeader: "pytorch-26.01-py3: 0 critical, 1 high, 0 medium, 0 low, 0 negligible (0 VEX-suppressed)",
		},
		{
			name: "legacy leg without scan output", image: "ghcr.io/nvidia/aicr", scanName: ptr(""),
			wantError: "::error::aicr: scan output missing",
		},
		{
			name: "named leg without scan output", image: "nvcr.io/nvidia/pytorch", scanName: ptr("pytorch-26.01-py3"),
			wantError: "::error::pytorch-26.01-py3: scan output missing",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			work := t.TempDir()
			grypeJSON := filepath.Join(work, "grype.json")
			if tt.writeJSON {
				writeGrypeJSON(t, grypeJSON, 1)
			}
			out, err := runExtract(t, run, work, grypeJSON, tt.image, tt.scanName)
			results, globErr := filepath.Glob(filepath.Join(work, "scan-results", "*"))
			if globErr != nil {
				t.Fatal(globErr)
			}
			if tt.wantError != "" {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || !strings.Contains(out, tt.wantError) {
					t.Fatalf("extract error = %v, output %q, want exit status 1 printing %q", err, out, tt.wantError)
				}
				if len(results) != 0 {
					t.Errorf("extract wrote %v after failing, want nothing", results)
				}
				return
			}
			if err != nil {
				t.Fatalf("extract: %v\n%s", err, out)
			}
			want := filepath.Join(work, "scan-results", tt.wantFile)
			if !slices.Equal(results, []string{want}) {
				t.Fatalf("extract wrote %v, want only %s", results, want)
			}
			header, _, _ := strings.Cut(string(readFileAt(t, want)), "\n")
			if header != tt.wantHeader {
				t.Errorf("result header = %q, want %q", header, tt.wantHeader)
			}
		})
	}
}

// Every image an NVCRE workload closure records has its own scan leg, pinned
// to the recorded digest, so a closure refresh that is not copied into the
// scan fails here instead of leaving the new image unscanned. The TCPXO plugin
// installer, which no closure records, is held to its manifest pin the same way.
func TestWeeklyScanCoversWorkloadClosures(t *testing.T) {
	t.Parallel()
	want, problems := readWorkloadClosures(filepath.Join(repositoryRoot(t), filepath.FromSlash(nvcreClosureDir)))
	if len(problems) > 0 {
		t.Fatalf("NVCRE workload closures:\n%s", strings.Join(problems, "\n"))
	}
	if len(want) == 0 {
		t.Fatal("the NVCRE workload closures record no images")
	}
	scan := mapValue(t, mapValue(t, loadYAML(t, ".github/workflows/vuln-scan-images.yaml"), "jobs"), "scan")
	scanMatrix, googleMatrix, matrix := weeklyScanMatrices(t)
	if problems = workloadClosureScanProblems(matrix, want); len(problems) > 0 {
		t.Errorf("weekly scan matrix against the NVCRE workload closures (include indexes count scan's include entries, then scan-google's):\n%s", strings.Join(problems, "\n"))
	}
	installer, problems := tcpxoInstallerPin(readFileAt(t, filepath.Join(repositoryRoot(t), filepath.FromSlash(tcpxoInstallerManifest))))
	if len(problems) > 0 {
		t.Fatalf("%s:\n%s", tcpxoInstallerManifest, strings.Join(problems, "\n"))
	}
	if problems = googleScanProblems(scanMatrix, googleMatrix, installer); len(problems) > 0 {
		t.Errorf("weekly scan legs on %s:\n%s", googleRegistry, strings.Join(problems, "\n"))
	}
	// The job name, the incomplete-scan line the notify job derives from it
	// and the result file must all use the same key.
	if got, want := fmt.Sprint(scan["name"]), "Scan (${{ matrix.name || matrix.image }})"; got != want {
		t.Errorf("scan job name = %q, want %q", got, want)
	}
	if got, want := fmt.Sprint(scan["timeout-minutes"]), "${{ matrix.timeout_minutes || 30 }}"; got != want {
		t.Errorf("scan job timeout-minutes = %q, want %q", got, want)
	}
	// The PyTorch legs carry the provisional 60-minute budget the job comment
	// describes; every other closure leg takes the job's 30-minute default.
	for _, raw := range sliceValue(t, matrix, "include") {
		leg, _ := raw.(map[string]any)
		// googleScanProblems checks the installer leg's timeout.
		if closure, _ := leg["closure"].(string); closure == "" || leg["image"] == tcpxoInstallerRepository {
			continue
		}
		wantTimeout := any(nil)
		if leg["image"] == "nvcr.io/nvidia/pytorch" {
			wantTimeout = 60
		}
		if got := leg["timeout_minutes"]; got != wantTimeout {
			t.Errorf("closure leg %v: timeout_minutes = %#v, want %#v", leg["name"], got, wantTimeout)
		}
	}
	// Closure legs reach the scanner only through matrix.tag, from the
	// registry, on the large runner.
	if got, want := fmt.Sprint(scan["runs-on"]), "${{ matrix.large && 'linux-amd64-cpu16' || 'ubuntu-24.04' }}"; got != want {
		t.Errorf("scan job runs-on = %q, want %q", got, want)
	}
	if got, want := stringValue(t, mapValue(t, weeklyScanStep(t, "Scan container image"), "with"), "image"),
		"${{ matrix.large && 'registry:' || '' }}${{ matrix.image }}:${{ matrix.tag || env.SCAN_TAG }}"; got != want {
		t.Errorf("scan step image = %q, want %q", got, want)
	}
	// The job and its steps set neither key, except that the NVSentinel VEX
	// fetch is conditional on the images it covers.
	for _, key := range []string{"if", "continue-on-error"} {
		if value, ok := scan[key]; ok {
			t.Errorf("scan job has %s: %#v", key, value)
		}
		for i, raw := range sliceValue(t, scan, "steps") {
			step, _ := raw.(map[string]any)
			if value, ok := step[key]; ok && (key != "if" || step["name"] != "Fetch NVSentinel OpenVEX") {
				t.Errorf("scan step %d (%v) has %s: %#v; remove the key", i, step["name"], key, value)
			}
		}
	}
	if got, want := fmt.Sprint(weeklyScanStep(t, "Authenticate to registry")["uses"]), "./.github/actions/ghcr-login"; got != want {
		t.Errorf("GHCR login step uses = %q, want %q", got, want)
	}
	if value, ok := scan["environment"]; ok {
		t.Errorf("scan job has environment: %#v; only scan-google needs one", value)
	}
	if got := mapValue(t, scan, "strategy")["fail-fast"]; got != false {
		t.Errorf("scan job fail-fast = %#v, want false, so one leg's failure leaves the others running", got)
	}
	// Each leg scans, then extracts, then uploads; a reordered step would
	// upload nothing.
	scanSteps := sliceValue(t, scan, "steps")
	if s, e, u := stepIndex(scanSteps, "Scan container image"), stepIndex(scanSteps, "Extract severity counts and IDs"),
		stepIndex(scanSteps, "Upload scan result"); s < 0 || e < s || u < e {
		t.Errorf("scan step order: scan %d, extract %d, upload %d; want scan, then extract, then upload", s, e, u)
	}
	// The summary reads every leg's result file only through this artifact
	// hand-off.
	upload := mapValue(t, weeklyScanStep(t, "Upload scan result"), "with")
	if got := fmt.Sprint(upload["path"]); got != "scan-results/" {
		t.Errorf("upload path = %q, want scan-results/, where the extract step writes", got)
	}
	// One artifact per leg: a shared name would make the legs collide.
	if got, want := fmt.Sprint(upload["name"]), "scan-${{ strategy.job-index }}"; got != want {
		t.Errorf("upload name = %q, want %q, unique per leg and matched by the notify download", got, want)
	}
	notify := mapValue(t, mapValue(t, loadYAML(t, ".github/workflows/vuln-scan-images.yaml"), "jobs"), "notify")
	// Without both, the report could post before a scan job's results exist.
	if got, want := sliceValue(t, notify, "needs"), []any{"scan", "scan-google"}; !slices.Equal(got, want) {
		t.Errorf("notify needs = %#v, want %#v", got, want)
	}
	// Without this condition a failed scan job would skip the report.
	if got, want := fmt.Sprint(notify["if"]), "${{ !cancelled() }}"; got != want {
		t.Errorf("notify if = %q, want %q", got, want)
	}
	steps := sliceValue(t, notify, "steps")
	i := stepIndex(steps, "Download all scan results")
	if i < 0 {
		t.Fatal("the notify job has no Download all scan results step")
	}
	if cond, ok := steps[i].(map[string]any)["if"]; ok {
		t.Errorf("download step has if: %#v; it must run whenever the notify job does", cond)
	}
	post := stepIndex(steps, "Post to Slack")
	if post < 0 || post < i {
		t.Errorf("notify step order: download at %d, Post to Slack at %d; the summary must run after the download", i, post)
	} else {
		postStep, _ := steps[post].(map[string]any)
		if cond, ok := postStep["if"]; ok {
			// It also writes the job summary, which manual runs without Slack rely on.
			t.Errorf("Post to Slack step has if: %#v; it writes the job summary and must run whenever the notify job does", cond)
		}
		// The per-image counts reach the job summary only through this redirect.
		summary := "tools/vuln-scan-summary --markdown scan-results <<< \"${INCOMPLETE}\"\n          } >> \"${GITHUB_STEP_SUMMARY}\""
		run, _ := postStep["run"].(string)
		if !strings.Contains(run, strings.ReplaceAll(summary, "\n          ", "\n")) {
			t.Error("Post to Slack step does not write tools/vuln-scan-summary --markdown scan-results into GITHUB_STEP_SUMMARY")
		}
		// A leg that uploads nothing is reported only through these: the first
		// lists every unsuccessful leg of either job, the second a build failure
		// that skipped both jobs.
		for _, fragment := range []string{
			`if ! INCOMPLETE=$(gh api --paginate \
  "repos/${REPO}/actions/runs/${RUN_ID}/attempts/${RUN_ATTEMPT}/jobs?per_page=100" \
  --jq '.jobs[]
    | select(.name | startswith("Scan ("))
    | select(.conclusion != "success" and .conclusion != "skipped")
    | "\(.name | ltrimstr("Scan (") | rtrimstr(")") | split("/") | last): scan did not complete (\(.conclusion))"'); then
  INCOMPLETE="scan completion status unavailable (jobs API lookup failed)"
fi`,
			`if [[ "${SCAN_RESULT}" == "skipped" ]]; then
  INCOMPLETE="${INCOMPLETE}"$'\n'"no image was scanned: an image build or manifest job failed"
fi`,
		} {
			if !strings.Contains(run, fragment) {
				t.Errorf("Post to Slack step lacks an expected incomplete-scan reporting fragment:\n%s", fragment)
			}
		}
		if got, want := mapValue(t, postStep, "env"), (map[string]any{
			"GH_TOKEN": "${{ github.token }}", "SLACK_SERVICE": "${{ secrets.SLACK_SERVICE }}",
			"POST_SLACK": "${{ github.event_name == 'schedule' || inputs.notify_slack }}",
			"SHA":        "${{ github.sha }}", "SERVER": "${{ github.server_url }}", "REPO": "${{ github.repository }}",
			"RUN_ID": "${{ github.run_id }}", "RUN_ATTEMPT": "${{ github.run_attempt }}",
			"SCAN_RESULT": "${{ needs.scan.result }}",
		}); !maps.Equal(got, want) {
			t.Errorf("Post to Slack step env = %#v, want %#v", got, want)
		}
		if got, want := mapValue(t, notify, "permissions"), (map[string]any{"contents": "read", "actions": "read"}); !maps.Equal(got, want) {
			t.Errorf("notify permissions = %#v, want %#v", got, want)
		}
	}
	download := mapValue(t, steps[i].(map[string]any), "with")
	if want := (map[string]any{"pattern": "scan-*", "merge-multiple": true, "path": "scan-results"}); !maps.Equal(download, want) {
		t.Errorf("download with = %#v, want %#v", download, want)
	}
	env := mapValue(t, weeklyScanExtractStep(t), "env")
	if want := (map[string]any{"IMAGE": "${{ matrix.image }}", "SCAN_NAME": "${{ matrix.name }}"}); !maps.Equal(env, want) {
		t.Errorf("extract step env = %#v, want %#v", env, want)
	}
}

// Only scan-google may request an OIDC token, so its settings are
// held to scan's and its steps to an exact list: the ones it shares with scan
// plus the Google login. Environment, permissions, matrix, VEX document and
// artifact name differ on purpose.
func TestWeeklyScanGoogleRegistryLogin(t *testing.T) {
	t.Parallel()
	const account = "image-scan-read"
	workflow := loadYAML(t, ".github/workflows/vuln-scan-images.yaml")
	jobs := mapValue(t, workflow, "jobs")

	if got, want := workflow["permissions"], any(map[string]any{"contents": "read"}); !reflect.DeepEqual(got, want) {
		t.Errorf("workflow permissions = %#v, want %#v", got, want)
	}
	for _, name := range slices.Sorted(maps.Keys(jobs)) {
		permissions, set := mapValue(t, jobs, name)["permissions"]
		if !set {
			continue
		}
		scopes, ok := permissions.(map[string]any)
		if !ok {
			t.Errorf("job %s permissions = %#v, want a map of scopes", name, permissions)
			continue
		}
		if value, ok := scopes["id-token"]; ok && name != "scan-google" {
			t.Errorf("job %s has id-token: %#v; only scan-google may set it", name, value)
		}
	}

	describe := func(m map[string]any, key string) string {
		if value, ok := m[key]; ok {
			return fmt.Sprintf("%#v", value)
		}
		return "unset"
	}
	scan, google := mapValue(t, jobs, "scan"), mapValue(t, jobs, "scan-google")
	want := maps.Clone(scan)
	want["permissions"] = map[string]any{"contents": "read", "id-token": "write"}
	// The environment gives the job's OIDC token a subject that the AWS and
	// Azure CI trusts, which name branches, do not accept.
	want["environment"] = "image-scan"
	for _, key := range slices.Sorted(maps.Keys(google)) {
		if _, ok := want[key]; !ok {
			t.Errorf("scan-google has %s: %v, which scan does not", key, google[key])
		}
	}
	for _, key := range slices.Sorted(maps.Keys(want)) {
		if key == "strategy" || key == "steps" {
			continue
		}
		if !reflect.DeepEqual(google[key], want[key]) {
			t.Errorf("scan-google %s = %s, want %s", key, describe(google, key), describe(want, key))
		}
	}
	withoutMatrix := func(job map[string]any) map[string]any {
		strategy := maps.Clone(mapValue(t, job, "strategy"))
		delete(strategy, "matrix")
		return strategy
	}
	if got, want := withoutMatrix(google), withoutMatrix(scan); !reflect.DeepEqual(got, want) {
		t.Errorf("scan-google strategy, matrix aside = %#v, want %#v", got, want)
	}

	scanStep := func(name string, with map[string]any) map[string]any {
		step := maps.Clone(weeklyScanStep(t, name))
		if with != nil {
			merged := maps.Clone(mapValue(t, step, "with"))
			maps.Copy(merged, with)
			step["with"] = merged
		}
		return step
	}
	wantSteps := []map[string]any{
		scanStep("Checkout Code", nil),
		scanStep("Load versions", nil),
		{
			"name": "Authenticate to Google Cloud", "id": "google-auth", "uses": "google-github-actions/auth",
			"with": map[string]any{
				"workload_identity_provider": "projects/116689922666/locations/global/workloadIdentityPools/" +
					"github-actions-pool/providers/github-actions-provider",
				"service_account":              account + "@eidosx.iam.gserviceaccount.com",
				"token_format":                 "access_token",
				"create_credentials_file":      false,
				"export_environment_variables": false,
			},
		},
		{
			"name": "Log in to Google's registry", "uses": "docker/login-action",
			"with": map[string]any{
				"registry": "us-docker.pkg.dev", "username": "oauth2accesstoken",
				"password": "${{ steps.google-auth.outputs.access_token }}",
			},
		},
		scanStep("Scan container image", map[string]any{"vex": ".openvex.json"}),
		scanStep("Extract severity counts and IDs", nil),
		scanStep("Upload scan result", map[string]any{"name": "scan-google-${{ strategy.job-index }}"}),
	}
	steps := sliceValue(t, google, "steps")
	if len(steps) != len(wantSteps) {
		t.Fatalf("scan-google has %d steps, want %d", len(steps), len(wantSteps))
	}
	for i, wantStep := range wantSteps {
		got, ok := steps[i].(map[string]any)
		if !ok {
			t.Errorf("scan-google step %d is not a map", i)
			continue
		}
		// The login actions' pins move with ordinary dependency updates.
		if uses, _ := wantStep["uses"].(string); uses == "google-github-actions/auth" || uses == "docker/login-action" {
			if pinned, ok := got["uses"].(string); ok {
				got = maps.Clone(got)
				got["uses"], _, _ = strings.Cut(pinned, "@")
			}
		}
		keys := maps.Clone(wantStep)
		maps.Copy(keys, got)
		for _, key := range slices.Sorted(maps.Keys(keys)) {
			_, inGot := got[key]
			_, inWant := wantStep[key]
			if inGot != inWant || !reflect.DeepEqual(got[key], wantStep[key]) {
				t.Errorf("scan-google step %d (%v) %s = %s, want %s", i, wantStep["name"], key, describe(got, key), describe(wantStep, key))
			}
		}
	}

	// The file declares the account and who may impersonate it, nothing more. A
	// role granted to the account in another file is not detected.
	const terraform = "infra/gcp-shared/image-scan.tf"
	var got []string
	for line := range strings.Lines(string(readFileAt(t, filepath.Join(repositoryRoot(t), filepath.FromSlash(terraform))))) {
		if fields := strings.Fields(line); len(fields) > 0 && !strings.HasPrefix(fields[0], "#") && fields[0] != "display_name" {
			got = append(got, strings.Join(fields, " "))
		}
	}
	wantTerraform := []string{
		`resource "google_service_account" "image_scan_read" {`,
		`account_id = "` + account + `"`,
		`}`,
		`resource "google_service_account_iam_member" "image_scan_read_impersonation" {`,
		`service_account_id = google_service_account.image_scan_read.id`,
		`role = "roles/iam.workloadIdentityUser"`,
		`member = "principalSet://iam.googleapis.com/${google_iam_workload_identity_pool.github_pool.name}/attribute.repository/image-scan"`,
		`}`,
	}
	if !slices.Equal(got, wantTerraform) {
		t.Errorf("%s, # comment lines and display_name aside =\n  %s\nwant\n  %s", terraform, strings.Join(got, "\n  "), strings.Join(wantTerraform, "\n  "))
	}

	// Without this mapping the scan workflow carries the repository's value,
	// which github-actions@ accepts.
	const federation = "infra/gcp-shared/federation.tf"
	mapping := `"attribute.repository" = "assertion.workflow_ref.startsWith('${var.git_repo}/.github/workflows/vuln-scan-images.yaml@') ? 'image-scan' : assertion.repository"`
	var mappings []string
	for line := range strings.Lines(string(readFileAt(t, filepath.Join(repositoryRoot(t), filepath.FromSlash(federation))))) {
		if line = strings.Join(strings.Fields(line), " "); strings.HasPrefix(line, `"attribute.repository"`) {
			mappings = append(mappings, line)
		}
	}
	if !slices.Equal(mappings, []string{mapping}) {
		t.Errorf("%s maps attribute.repository with\n  %s\nwant\n  %s", federation, strings.Join(mappings, "\n  "), mapping)
	}
}

// The weekly report gives each NVCRE workload and scan-google result file its
// own row with its own counts. The files share a directory once the notify job
// merges the artifacts, so two legs keyed alike would overwrite one another.
func TestWeeklyScanReportsEachWorkloadImage(t *testing.T) {
	t.Parallel()
	scan, google, _ := weeklyScanMatrices(t)
	var legs []map[string]any
	for _, raw := range sliceValue(t, scan, "include") {
		if leg, _ := raw.(map[string]any); leg != nil && leg["closure"] != nil {
			legs = append(legs, leg)
		}
	}
	if len(legs) == 0 {
		t.Fatal("the scan job has no NVCRE workload legs")
	}
	googleLegs := sliceValue(t, google, "include")
	if len(googleLegs) == 0 {
		t.Fatal("the scan-google job has no legs")
	}
	for i, raw := range googleLegs {
		leg, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("scan-google leg %d is not a map", i)
		}
		legs = append(legs, leg)
	}
	run := stringValue(t, weeklyScanExtractStep(t), "run")
	work := t.TempDir()
	wantFiles := make([]string, 0, len(legs))
	wantRows := make([]string, 0, len(legs))
	for i, leg := range legs {
		name := stringValue(t, leg, "name")
		grypeJSON := filepath.Join(work, fmt.Sprintf("grype-%d.json", i))
		writeGrypeJSON(t, grypeJSON, i+1)
		if out, err := runExtract(t, run, work, grypeJSON, stringValue(t, leg, "image"), &name); err != nil {
			t.Fatalf("extract %s: %v\n%s", name, err, out)
		}
		wantFiles = append(wantFiles, filepath.Join(work, "scan-results", name+".txt"))
		wantRows = append(wantRows, fmt.Sprintf("| %s | 0 | %d | 0 | 0 | 0 | 0 |", name, i+1))
	}
	files, err := filepath.Glob(filepath.Join(work, "scan-results", "*.txt"))
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(wantFiles)
	if !slices.Equal(files, wantFiles) {
		t.Fatalf("extract wrote %v, want one file per leg %v", files, wantFiles)
	}

	budget := scriptBudget(t)
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", filepath.Join(repositoryRoot(t), "tools", "vuln-scan-summary"), "--markdown", filepath.Join(work, "scan-results"))
	cmd.Stdin = strings.NewReader("")
	cmd.WaitDelay = scriptPipeWaitDelay
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("vuln-scan-summary exceeded its %v time budget: %v\n%s", budget, ctx.Err(), out)
	}
	if err != nil {
		t.Fatalf("vuln-scan-summary: %v\n%s", err, out)
	}
	// The severity table leads the output and ends at the first blank line;
	// the per-leg advisory details after it name the legs again.
	var rows []string
	for line := range strings.Lines(string(out)) {
		line = strings.TrimRight(line, "\n")
		if line == "" {
			break
		}
		if !strings.HasPrefix(line, "| Image |") && !strings.HasPrefix(line, "| --- |") && !strings.HasPrefix(line, "| **Total**") {
			rows = append(rows, line)
		}
	}
	slices.Sort(rows)
	slices.Sort(wantRows)
	if !slices.Equal(rows, wantRows) {
		t.Errorf("summary severity rows = %q, want %q\n%s", rows, wantRows, out)
	}
	if strings.Contains(string(out), "Not scanned") {
		t.Errorf("summary reports a leg as not scanned\n%s", out)
	}
}

const nvcreClosureDir = "recipes/components/nvcre"

// googleRegistry needs a Google login, which only the scan-google job has.
const googleRegistry = "us-docker.pkg.dev/gce-ai-infra/"

const (
	tcpxoInstallerManifest   = "recipes/components/gke-nccl-tcpxo/manifests/nccl-tcpxo-installer.yaml"
	tcpxoInstallerRepository = googleRegistry + "gpudirect-tcpxo/nccl-plugin-gpudirecttcpx-dev"
)

var tcpxoInstallerPinPattern = regexp.MustCompile(`^` + regexp.QuoteMeta(tcpxoInstallerRepository) +
	`:v[0-9]+\.[0-9]+\.[0-9]+@sha256:[0-9a-f]{64}$`)

var scanResultKeyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// readWorkloadClosures reads every workload-images*.yaml closure in dir and
// returns each recorded image as repository:tag@digest, mapped to the sorted
// closure files that record it, together with every problem found. It fails
// closed: the base closure must exist, and an unreadable, empty or malformed
// closure is a problem, never an empty contribution.
func readWorkloadClosures(dir string) (map[string][]string, []string) {
	var problems []string
	if _, err := os.Stat(filepath.Join(dir, "workload-images.yaml")); errors.Is(err, fs.ErrNotExist) {
		problems = append(problems, "workload-images.yaml: missing")
	} else if err != nil {
		problems = append(problems, fmt.Sprintf("workload-images.yaml: %v", err))
	}
	// Match entry names rather than globbing dir, which may itself contain
	// pattern characters.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, append(problems, fmt.Sprintf("list closures: %v", err))
	}
	var files []string
	for _, entry := range entries {
		if ok, _ := path.Match("workload-images*.yaml", entry.Name()); ok {
			files = append(files, filepath.Join(dir, entry.Name()))
		}
	}
	type source struct{ digest, file string }
	seen := map[string]source{}
	want := map[string][]string{}
	for _, file := range files {
		base := filepath.Base(file)
		data, err := os.ReadFile(file)
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: unreadable: %v", base, err))
			continue
		}
		var closure struct {
			Component string
			Images    []*struct{ Image, Digest string }
		}
		decoder := yaml.NewDecoder(bytes.NewReader(data))
		if err := decoder.Decode(&closure); err != nil {
			problems = append(problems, fmt.Sprintf("%s: unparsable: %v", base, err))
			continue
		}
		var extra yaml.Node
		if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
			problems = append(problems, fmt.Sprintf("%s: unparsable: holds more than one YAML document", base))
			continue
		}
		if closure.Component != "nvcre" {
			problems = append(problems, fmt.Sprintf("%s: component is %q, want nvcre", base, closure.Component))
			continue
		}
		if len(closure.Images) == 0 {
			problems = append(problems, base+": records no images")
			continue
		}
		for i, entry := range closure.Images {
			if entry == nil {
				entry = &struct{ Image, Digest string }{}
			}
			valid := true
			if !closureImageTagged(entry.Image) {
				problems = append(problems, fmt.Sprintf("%s: images[%d]: image %q is not repository:tag", base, i, entry.Image))
				valid = false
			}
			if !digestform.IsSHA256(entry.Digest) {
				problems = append(problems, fmt.Sprintf("%s: images[%d]: digest %q is not sha256:<64 lowercase hex>", base, i, entry.Digest))
				valid = false
			}
			if !valid {
				continue
			}
			if prior, ok := seen[entry.Image]; ok && prior.digest != entry.Digest {
				recorded := []source{prior, {entry.Digest, base}}
				slices.SortStableFunc(recorded, func(a, b source) int { return strings.Compare(a.file, b.file) })
				problems = append(problems, fmt.Sprintf("%s: recorded as %s in %s and as %s in %s",
					entry.Image, recorded[0].digest, recorded[0].file, recorded[1].digest, recorded[1].file))
				continue
			}
			seen[entry.Image] = source{entry.Digest, base}
			ref := entry.Image + "@" + entry.Digest
			if !slices.Contains(want[ref], base) {
				want[ref] = append(want[ref], base)
				slices.Sort(want[ref])
			}
		}
	}
	slices.Sort(problems)
	return want, slices.Compact(problems)
}

// closureImageTagged reports whether image is a digest-free name:tag under the
// distribution reference grammar; the digest is recorded separately.
func closureImageTagged(image string) bool {
	ref, err := reference.Parse(image)
	if err != nil {
		return false
	}
	if _, digested := ref.(reference.Digested); digested {
		return false
	}
	_, tagged := ref.(reference.Tagged)
	return tagged
}

// workloadClosureScanProblems checks the weekly scan matrix against want, as
// readWorkloadClosures returns it. It expands the matrix the way GitHub does
// for its single image axis: an include whose image is listed amends every leg
// of that image, later includes overwriting what earlier ones added, and any
// other include that names an image is a leg of its own. A shape it cannot expand that way is a
// problem rather than something to skip.
func workloadClosureScanProblems(matrix any, want map[string][]string) []string {
	var problems []string
	report := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	type leg struct {
		listed  bool
		include int
		values  map[string]any
	}
	var legs []*leg
	var includes []any
	wantRepositories := map[string]bool{}
	for ref := range want {
		wantRepositories[closureRepository(ref)] = true
	}

	switch typed := matrix.(type) {
	case nil:
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(typed)) {
			if key != "image" && key != "include" {
				report("matrix: unsupported key %q: the check expands only the image axis and include", key)
			}
		}
		switch images := typed["image"].(type) {
		case nil:
		case []any:
			for i, raw := range images {
				image, ok := raw.(string)
				if !ok {
					report("matrix.image[%d]: %v is not a string", i, raw)
					continue
				}
				legs = append(legs, &leg{listed: true, include: -1, values: map[string]any{"image": image}})
			}
		default:
			report("matrix.image is a %T, not a list", images)
		}
		switch list := typed["include"].(type) {
		case nil:
		case []any:
			includes = list
		default:
			report("matrix.include is a %T, not a list", list)
		}
	default:
		report("matrix is a %T, not a map", matrix)
	}

	for i, raw := range includes {
		include, ok := raw.(map[string]any)
		if !ok {
			report("matrix.include[%d]: %v is not a map", i, raw)
			continue
		}
		if bad := slices.IndexFunc([]string{"image", "name", "tag", "closure"}, func(key string) bool {
			_, isString := include[key].(string)
			return include[key] != nil && !isString
		}); bad >= 0 {
			key := []string{"image", "name", "tag", "closure"}[bad]
			report("matrix.include[%d]: %s %v is not a string", i, key, include[key])
			continue
		}
		image, _ := include["image"].(string)
		if image == "" {
			report("matrix.include[%d]: image is missing or empty; every include must name one", i)
			continue
		}
		closure, _ := include["closure"].(string)
		if wantRepositories[image] && closure == "" {
			report("matrix.include[%d]: %s is an NVCRE closure repository but the leg has no closure: nvcre", i, image)
		}
		merged := false
		for _, l := range legs {
			if l.listed && l.values["image"] == image {
				maps.Copy(l.values, include)
				merged = true
			}
		}
		if merged {
			if closure != "" {
				report("matrix.include[%d]: closure leg %s is in the image list; keep closure images include-only, or their tags collapse into one leg", i, image)
			}
			continue
		}
		legs = append(legs, &leg{include: i, values: maps.Clone(include)})
	}

	keys := map[string]int{}
	closureRefs := map[string]int{}
	for _, l := range legs {
		image, _ := l.values["image"].(string)
		if l.listed && wantRepositories[image] {
			report("matrix.image: NVCRE closure repository %s is listed; keep closure images include-only, or their tags collapse into one leg", image)
		}
		key, _ := l.values["name"].(string)
		if key == "" {
			key = image[strings.LastIndex(image, "/")+1:]
		}
		keys[key]++
		if !scanResultKeyPattern.MatchString(key) {
			report("leg %s: result key %q is not a file name of [A-Za-z0-9._-] starting with a letter or digit", image, key)
		}

		tag, _ := l.values["tag"].(string)
		ref := image + ":" + tag
		if _, ok := l.values["auth_gated"]; ok {
			report("leg %s: auth_gated is not supported; no leg may skip its scan", ref)
		}

		closure, _ := l.values["closure"].(string)
		if closure == "" {
			continue
		}
		if closure != "nvcre" {
			report("leg %s: closure is %q, want nvcre", ref, closure)
			closureRefs[ref]++
			continue
		}
		if _, ok := want[ref]; !ok {
			report("leg %s: scans an image no NVCRE closure records; copy the closures' current pins; if no closure records its image, remove the leg, or only its closure marker if it is the TCPXO installer", ref)
		}
		closureRefs[ref]++
		// Without a version there is no name to derive; the stale-leg
		// problem above already reports the tag.
		version, _, _ := strings.Cut(tag, "@")
		if wantName := path.Base(image) + "-" + version; version != "" && key != wantName {
			report("leg %s: result key (name, else repository basename) is %q, want %q", ref, key, wantName)
		}
		if large := l.values["large"]; large != true {
			report("leg %s: large is %#v, want true: the image needs the large runner", ref, large)
		}
	}
	for key, n := range keys {
		if n > 1 {
			report("result key %q is used by %d legs, whose result files would overwrite one another", key, n)
		}
	}
	for ref, n := range closureRefs {
		if n > 1 {
			report("leg %s: %d closure legs scan the same image", ref, n)
		}
	}
	for ref, files := range want {
		if closureRefs[ref] == 0 {
			report("closure image %s (%s) has no scan leg marked closure: nvcre: add or correct an include with image, name, tag, closure: nvcre, large: true and, for PyTorch, timeout_minutes: 60 (on "+googleRegistry+", in the scan-google job)",
				ref, strings.Join(files, ", "))
		}
	}
	slices.Sort(problems)
	return slices.Compact(problems)
}

// closureRepository returns the repository of a repository:tag@digest ref.
func closureRepository(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	slash := strings.LastIndex(ref, "/")
	if colon := strings.LastIndex(ref, ":"); colon > slash {
		return ref[:colon]
	}
	return ref
}

// tcpxoInstallerPin returns the repository:tag@digest of the TCPXO plugin the
// installer manifest's containers run, or the problems found. It reads a
// render with no values, so a template action, which could change the image the
// bundle deploys, is a problem.
func tcpxoInstallerPin(data []byte) (string, []string) {
	shape, err := manifest.TemplateShape("installer manifest", data)
	if err != nil {
		return "", []string{fmt.Sprintf("parse template: %v", err)}
	}
	if len(shape.Nodes) > 0 {
		return "", []string{fmt.Sprintf("holds template actions %q", shape.Nodes)}
	}
	rendered, err := manifest.Render(data, manifest.RenderInput{
		ComponentName: "gke-nccl-tcpxo", Namespace: "kube-system", ChartName: "gke-nccl-tcpxo", ChartVersion: "0.0.0",
		Values: map[string]any{},
	})
	if err != nil {
		return "", []string{fmt.Sprintf("render: %v", err)}
	}
	images, err := manifest.ContainerImages(rendered)
	if err != nil {
		return "", []string{fmt.Sprintf("read container images: %v", err)}
	}
	var pins, problems []string
	for _, image := range images {
		if path.Base(closureRepository(image)) != path.Base(tcpxoInstallerRepository) || slices.Contains(pins, image) {
			continue
		}
		pins = append(pins, image)
		if !tcpxoInstallerPinPattern.MatchString(image) {
			problems = append(problems, fmt.Sprintf("container runs %q, want %s:vX.Y.Z@sha256:<64 lowercase hex>", image, tcpxoInstallerRepository))
		}
	}
	switch {
	case len(pins) == 0:
		problems = append(problems, "no container runs "+path.Base(tcpxoInstallerRepository))
	case len(pins) > 1:
		slices.Sort(pins)
		problems = append(problems, fmt.Sprintf("containers run different plugin images %q", pins))
	}
	if len(problems) > 0 {
		slices.Sort(problems)
		return "", problems
	}
	return pins[0], nil
}

// googleScanProblems checks that the scan matrix has no image on
// googleRegistry, and that the google matrix, whose job can request an OIDC
// token, holds only legs on that registry that set closure or are installer, the
// installer exactly once. workloadClosureScanProblems checks the closure value
// and those legs' images.
func googleScanProblems(scan, google any, installer string) []string {
	var problems []string
	report := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	matrixOf := func(job string, matrix any) map[string]any {
		typed, ok := matrix.(map[string]any)
		if !ok && matrix != nil {
			report("%s: matrix is a %T, not a map", job, matrix)
		}
		return typed
	}
	listOf := func(job, key string, matrix map[string]any) []any {
		list, ok := matrix[key].([]any)
		if !ok && matrix[key] != nil {
			report("%s: matrix.%s is a %T, not a list", job, key, matrix[key])
		}
		return list
	}
	legOf := func(job string, i int, raw any) (map[string]any, string) {
		leg, ok := raw.(map[string]any)
		if !ok {
			report("%s: matrix.include[%d]: %v is not a map", job, i, raw)
			return nil, ""
		}
		image, _ := leg["image"].(string)
		if image == "" {
			report("%s: matrix.include[%d]: image %#v is not a non-empty string", job, i, leg["image"])
		}
		return leg, image
	}
	misplaced := func(image string) {
		if strings.HasPrefix(image, googleRegistry) {
			report("scan: %s is on a registry only scan-google logs in to", image)
		}
	}

	scanMatrix, googleMatrix := matrixOf("scan", scan), matrixOf("scan-google", google)
	for i, raw := range listOf("scan", "image", scanMatrix) {
		image, ok := raw.(string)
		if !ok {
			report("scan: matrix.image[%d]: %v is not a string", i, raw)
		}
		misplaced(image)
	}
	for i, raw := range listOf("scan", "include", scanMatrix) {
		_, image := legOf("scan", i, raw)
		misplaced(image)
	}

	for _, key := range slices.Sorted(maps.Keys(googleMatrix)) {
		if key != "include" {
			report("scan-google: unsupported matrix key %q: list every leg under include", key)
		}
	}
	installerLegs := 0
	for i, raw := range listOf("scan-google", "include", googleMatrix) {
		leg, image := legOf("scan-google", i, raw)
		if image == "" {
			continue
		}
		malformed := false
		for _, key := range []string{"name", "tag", "closure"} {
			if _, ok := leg[key].(string); !ok && leg[key] != nil {
				report("scan-google: matrix.include[%d]: %s %v is not a string", i, key, leg[key])
				malformed = true
			}
		}
		if malformed {
			continue
		}
		tag, _ := leg["tag"].(string)
		ref := image + ":" + tag
		if !strings.HasPrefix(image, googleRegistry) {
			report("scan-google: leg %s is not on %s; correct the image, or move the leg to scan", ref, googleRegistry)
			continue
		}
		if closure, _ := leg["closure"].(string); closure != "" {
			continue
		}
		if ref != installer {
			report("scan-google: leg %s has no closure: nvcre and is not the installer pin %s", ref, installer)
			continue
		}
		installerLegs++
		version, _, _ := strings.Cut(tag, "@")
		if want := path.Base(image) + "-" + version; leg["name"] != want {
			report("scan-google: installer leg: name is %#v, want %q", leg["name"], want)
		}
		if leg["large"] != true {
			report("scan-google: installer leg: large is %#v, want true", leg["large"])
		}
		if leg["timeout_minutes"] != 60 {
			report("scan-google: installer leg: timeout_minutes is %#v, want 60", leg["timeout_minutes"])
		}
	}
	switch {
	case installer == "":
		report("the installer pin is empty")
	case installerLegs == 0:
		report("installer pin %s has no well-formed scan-google leg without a closure marker", installer)
	case installerLegs > 1:
		report("installer pin %s has %d scan-google legs, want 1", installer, installerLegs)
	}
	slices.Sort(problems)
	return slices.Compact(problems)
}

// weeklyScanMatrices returns each scan job's matrix and one with both jobs'
// legs, whose result files share a directory and so need distinct names.
func weeklyScanMatrices(t *testing.T) (scan, google, combined map[string]any) {
	t.Helper()
	jobs := mapValue(t, loadYAML(t, ".github/workflows/vuln-scan-images.yaml"), "jobs")
	scan = mapValue(t, mapValue(t, mapValue(t, jobs, "scan"), "strategy"), "matrix")
	google = mapValue(t, mapValue(t, mapValue(t, jobs, "scan-google"), "strategy"), "matrix")
	combined = maps.Clone(scan)
	combined["include"] = slices.Concat(sliceValue(t, scan, "include"), sliceValue(t, google, "include"))
	return scan, google, combined
}

func weeklyScanExtractStep(t *testing.T) map[string]any {
	t.Helper()
	return weeklyScanStep(t, "Extract severity counts and IDs")
}

func weeklyScanStep(t *testing.T, name string) map[string]any {
	t.Helper()
	steps := sliceValue(t, mapValue(t, mapValue(t, loadYAML(t, ".github/workflows/vuln-scan-images.yaml"), "jobs"), "scan"), "steps")
	i := stepIndex(steps, name)
	if i < 0 {
		t.Fatalf("the scan job has no %q step", name)
	}
	step, ok := steps[i].(map[string]any)
	if !ok {
		t.Fatalf("the %q step is not a map", name)
	}
	return step
}

// scriptPipeWaitDelay bounds how long a killed script's output pipes stay
// open: a child it started, such as a sleep, would otherwise hold them and
// keep CombinedOutput waiting past the budget.
const scriptPipeWaitDelay = 2 * time.Second

// runExtract runs the extract step's script in dir as the leg for image would,
// with SCAN_NAME unset when scanName is nil. Neither variable is inherited
// from the test's own environment.
func runExtract(t *testing.T, run, dir, grypeJSON, image string, scanName *string) (string, error) {
	t.Helper()
	budget := scriptBudget(t)
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", strings.ReplaceAll(run, "${{ steps.scan.outputs.json }}", grypeJSON))
	cmd.Dir = dir
	cmd.WaitDelay = scriptPipeWaitDelay
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "IMAGE=") || strings.HasPrefix(kv, "SCAN_NAME=")
	})
	cmd.Env = append(cmd.Env, "IMAGE="+image)
	if scanName != nil {
		cmd.Env = append(cmd.Env, "SCAN_NAME="+*scanName)
	}
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("extract step exceeded its %v time budget: %v\n%s", budget, ctx.Err(), out)
	}
	return string(out), err
}

// writeGrypeJSON writes a grype report with n High matches, each with its own
// CVE, so a leg's High count identifies it in the summary.
func writeGrypeJSON(t *testing.T, file string, n int) {
	t.Helper()
	matches := make([]string, 0, n)
	for i := range n {
		matches = append(matches, fmt.Sprintf(`{"artifact":{"name":"pkg%d"},"vulnerability":{"id":"CVE-0000-%04d","severity":"High"}}`, i, i+1))
	}
	if err := os.WriteFile(file, []byte(`{"matches":[`+strings.Join(matches, ",")+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

func ptr[T any](value T) *T { return &value }

// The weekly scan's cleanup deletes this run's scan tags from every GHCR
// package the workflow pushes. A package's name is its path under
// ghcr.io/nvidia, so a name with an "nvidia/" prefix matches no package, and
// the step's error guards would hide the miss while scan tags accumulate.
func TestWeeklyScanCleanupNamesPushedPackages(t *testing.T) {
	t.Parallel()
	jobs := mapValue(t, loadYAML(t, ".github/workflows/vuln-scan-images.yaml"), "jobs")
	matrix := mapValue(t, mapValue(t, mapValue(t, jobs, "scan"), "strategy"), "matrix")
	pinned := map[string]bool{}
	include, listed := sliceValue(t, matrix, "include"), sliceValue(t, matrix, "image")
	images := make([]string, 0, len(include)+len(listed))
	for _, raw := range include {
		leg, _ := raw.(map[string]any)
		if _, ok := leg["tag"]; ok {
			pinned[fmt.Sprint(leg["image"])] = true
		}
		images = append(images, fmt.Sprint(leg["image"]))
	}
	for _, raw := range listed {
		images = append(images, fmt.Sprint(raw))
	}
	var want []string
	for _, image := range images {
		name, ok := strings.CutPrefix(image, "ghcr.io/nvidia/")
		if pkg := strings.ReplaceAll(name, "/", "%2F"); ok && !pinned[image] && !slices.Contains(want, pkg) {
			want = append(want, pkg)
		}
	}
	slices.Sort(want)

	steps := sliceValue(t, mapValue(t, jobs, "cleanup"), "steps")
	cleanup, ok := steps[stepIndex(steps, "Delete scan images")].(map[string]any)
	if !ok {
		t.Fatal("the cleanup step is not a map")
	}
	work := t.TempDir()
	log := filepath.Join(work, "gh.log")
	if err := os.WriteFile(filepath.Join(work, "gh"), []byte("#!/usr/bin/env bash\nprintf '%s\\n' \"$*\" >> \"${GH_LOG}\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", stringValue(t, cleanup, "run"))
	cmd.Dir = work
	cmd.Env = append(os.Environ(), "PATH="+work+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GH_LOG="+log, "SCAN_TAG=scan-test", "SHA=test")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cleanup: %v\n%s", err, out)
	}
	matches := regexp.MustCompile(`orgs/NVIDIA/packages/container/([^/ ]+)/versions\?`).FindAllStringSubmatch(string(readFileAt(t, log)), -1)
	got := make([]string, 0, len(matches))
	for _, m := range matches {
		got = append(got, m[1])
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("cleanup lists versions of packages %v, want the packages the workflow pushes %v", got, want)
	}
}

const (
	refA = "nvcr.io/nvidia/pytorch:25.08-py3"
	refB = "nvcr.io/nvidia/pytorch:26.01-py3"
	refC = "public.ecr.aws/hpc-cloud/nccl-tests:t1"
	refD = "registry.example/gcp/nccl:v1"
)

var (
	digestA = "sha256:" + strings.Repeat("a", 64)
	digestB = "sha256:" + strings.Repeat("b", 64)
	digestC = "sha256:" + strings.Repeat("c", 64)
	digestD = "sha256:" + strings.Repeat("d", 64)
	digestX = "sha256:" + strings.Repeat("e", 64)
)

// closureYAML renders a closure recording the given image, digest pairs.
func closureYAML(component string, pairs ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "component: %s\nimages:\n", component)
	for i := 0; i+1 < len(pairs); i += 2 {
		fmt.Fprintf(&b, "  - image: %q\n    digest: %q\n", pairs[i], pairs[i+1])
	}
	return b.String()
}

// wantProblems fails unless got, which is sorted, equals want once want is
// sorted. A want entry ending in "..." matches any problem with that prefix,
// for problems that quote a parser error or a temporary path.
func wantProblems(t *testing.T, got, want []string) {
	t.Helper()
	sorted := slices.Sorted(slices.Values(want))
	ok := len(got) == len(sorted)
	for i := 0; ok && i < len(got); i++ {
		if prefix, isPrefix := strings.CutSuffix(sorted[i], "..."); isPrefix {
			ok = strings.HasPrefix(got[i], prefix)
		} else {
			ok = got[i] == sorted[i]
		}
	}
	if !ok {
		t.Fatalf("problems =\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(sorted, "\n  "))
	}
}

func imageProblem(file string, i int, image string) string {
	return fmt.Sprintf("%s: images[%d]: image %q is not repository:tag", file, i, image)
}

func digestProblem(file string, i int, digest string) string {
	return fmt.Sprintf("%s: images[%d]: digest %q is not sha256:<64 lowercase hex>", file, i, digest)
}

func TestReadWorkloadClosures(t *testing.T) {
	t.Parallel()
	const base0 = "workload-images.yaml"
	base := closureYAML("nvcre", refA, digestA, refB, digestB)
	tests := []struct {
		name     string
		files    map[string]string
		problems []string
		want     map[string][]string
	}{
		{
			name:     "base closure missing",
			files:    map[string]string{"workload-images-azure.yaml": closureYAML("nvcre", refA, digestA)},
			problems: []string{"workload-images.yaml: missing"},
		},
		{name: "unparsable", files: map[string]string{base0: "images: ["}, problems: []string{"workload-images.yaml: unparsable: ..."}},
		{name: "empty file", files: map[string]string{base0: ""}, problems: []string{"workload-images.yaml: unparsable: EOF"}},
		{name: "top-level sequence", files: map[string]string{base0: "- a\n"}, problems: []string{"workload-images.yaml: unparsable: ..."}},
		{
			name:     "second document",
			files:    map[string]string{base0: base + "---\n" + closureYAML("nvcre", refC, digestC)},
			problems: []string{"workload-images.yaml: unparsable: holds more than one YAML document"},
		},
		{
			name:     "malformed second document",
			files:    map[string]string{base0: base + "---\nimages: [\n"},
			problems: []string{"workload-images.yaml: unparsable: holds more than one YAML document"},
		},
		{name: "duplicate images key", files: map[string]string{base0: base + "images: []\n"}, problems: []string{"workload-images.yaml: unparsable: ..."}},
		{
			name: "duplicate digest key",
			files: map[string]string{base0: "component: nvcre\nimages:\n  - image: " + refA +
				"\n    digest: " + digestA + "\n    digest: " + digestB + "\n"},
			problems: []string{"workload-images.yaml: unparsable: ..."},
		},
		{
			name:     "image is a mapping",
			files:    map[string]string{base0: "component: nvcre\nimages:\n  - image: {name: x}\n    digest: " + digestA + "\n"},
			problems: []string{"workload-images.yaml: unparsable: ..."},
		},
		{name: "other component", files: map[string]string{base0: closureYAML("other", refA, digestA)}, problems: []string{`workload-images.yaml: component is "other", want nvcre`}},
		{name: "no images", files: map[string]string{base0: "component: nvcre\nimages: []\n"}, problems: []string{"workload-images.yaml: records no images"}},
		{name: "null images", files: map[string]string{base0: "component: nvcre\nimages: null\n"}, problems: []string{"workload-images.yaml: records no images"}},
		{
			name:     "null entry",
			files:    map[string]string{base0: "component: nvcre\nimages:\n  - null\n  - image: " + refA + "\n    digest: " + digestA + "\n"},
			problems: []string{imageProblem(base0, 0, ""), digestProblem(base0, 0, "")},
		},
		{name: "short digest", files: map[string]string{base0: closureYAML("nvcre", refA, "sha256:abc")}, problems: []string{digestProblem(base0, 0, "sha256:abc")}},
		{
			name:     "sha512 digest",
			files:    map[string]string{base0: closureYAML("nvcre", refA, "sha512:"+strings.Repeat("a", 128))},
			problems: []string{digestProblem(base0, 0, "sha512:"+strings.Repeat("a", 128))},
		},
		{
			name: "invalid closure image references",
			files: map[string]string{base0: closureYAML("nvcre",
				"nvcr.io/nvidia/pytorch", digestA, "", digestA, "localhost:5000/nvidia/pytorch", digestA,
				"repo:tag/x", digestA, "nvcr.io/nvidia/pytorch:", digestA, refA+"@"+digestA, digestA,
				"nvcr.io/nvidia/pytorch:.bad", digestA, "nvcr.io/nvidia/PyTorch:25.08-py3", digestA,
				"nvcr.io/nvidia /pytorch:25.08-py3", digestA)},
			problems: []string{
				imageProblem(base0, 0, "nvcr.io/nvidia/pytorch"), imageProblem(base0, 1, ""), imageProblem(base0, 2, "localhost:5000/nvidia/pytorch"),
				imageProblem(base0, 3, "repo:tag/x"), imageProblem(base0, 4, "nvcr.io/nvidia/pytorch:"), imageProblem(base0, 5, refA+"@"+digestA),
				imageProblem(base0, 6, "nvcr.io/nvidia/pytorch:.bad"), imageProblem(base0, 7, "nvcr.io/nvidia/PyTorch:25.08-py3"),
				imageProblem(base0, 8, "nvcr.io/nvidia /pytorch:25.08-py3"),
			},
		},
		{
			name:  "registry port is not a tag",
			files: map[string]string{base0: closureYAML("nvcre", "localhost:5000/nvidia/pytorch:tag", digestA)},
			want:  map[string][]string{"localhost:5000/nvidia/pytorch:tag@" + digestA: {base0}},
		},
		{
			name:     "one valid entry then one invalid",
			files:    map[string]string{base0: closureYAML("nvcre", refA, digestA, refB, "sha256:x")},
			problems: []string{digestProblem(base0, 1, "sha256:x")},
		},
		{
			name:     "three bad entries in one closure",
			files:    map[string]string{base0: closureYAML("nvcre", refA, "sha256:x", "untagged", digestB, refB, "")},
			problems: []string{digestProblem(base0, 0, "sha256:x"), imageProblem(base0, 1, "untagged"), digestProblem(base0, 2, "")},
		},
		{
			name: "conflicting digests across closures",
			files: map[string]string{
				base0:                        base,
				"workload-images-gb300.yaml": closureYAML("nvcre", refB, digestX),
			},
			problems: []string{refB + ": recorded as " + digestX + " in workload-images-gb300.yaml and as " + digestB + " in workload-images.yaml"},
		},
		{
			name:     "conflicting digests in one closure",
			files:    map[string]string{base0: closureYAML("nvcre", refA, digestA, refA, digestX)},
			problems: []string{refA + ": recorded as " + digestA + " in workload-images.yaml and as " + digestX + " in workload-images.yaml"},
		},
		{
			name:  "identical duplicate in one closure",
			files: map[string]string{base0: closureYAML("nvcre", refA, digestA, refA, digestA)},
			want:  map[string][]string{refA + "@" + digestA: {base0}},
		},
		{
			name: "malformed platform closure beside a valid base",
			files: map[string]string{
				base0:                        base,
				"workload-images-azure.yaml": "component: nvcre\nimages: [\n",
			},
			problems: []string{"workload-images-azure.yaml: unparsable: ..."},
		},
		{
			name: "platform closure with a bad digest beside a valid base",
			files: map[string]string{
				base0:                        base,
				"workload-images-azure.yaml": closureYAML("nvcre", refA, "sha256:x"),
			},
			problems: []string{digestProblem("workload-images-azure.yaml", 0, "sha256:x")},
		},
		{
			name: "two closures with one problem each",
			files: map[string]string{
				base0:                        closureYAML("nvcre", refA, "sha256:x"),
				"workload-images-azure.yaml": closureYAML("nvcre", "untagged", digestA),
			},
			problems: []string{imageProblem("workload-images-azure.yaml", 0, "untagged"), digestProblem(base0, 0, "sha256:x")},
		},
		{
			name:     "directory named like a closure",
			files:    map[string]string{base0: base, "workload-images-dir.yaml/x": ""},
			problems: []string{"workload-images-dir.yaml: unreadable: ..."},
		},
		{
			name: "platform closures merge and share refs",
			files: map[string]string{
				base0:                        base,
				"workload-images-gb300.yaml": closureYAML("nvcre", refB, digestB, refC, digestC),
			},
			want: map[string][]string{
				refA + "@" + digestA: {base0},
				refB + "@" + digestB: {"workload-images-gb300.yaml", base0},
				refC + "@" + digestC: {"workload-images-gb300.yaml"},
			},
		},
		{
			name: "closure named without a hyphen",
			files: map[string]string{
				base0:                        base,
				"workload-images.gcp.yaml":   closureYAML("nvcre", refD, digestD),
				"workload-images-azure.yaml": closureYAML("nvcre", refA, digestA),
			},
			want: map[string][]string{
				refA + "@" + digestA: {"workload-images-azure.yaml", base0},
				refB + "@" + digestB: {base0},
				refD + "@" + digestD: {"workload-images.gcp.yaml"},
			},
		},
		{
			name: "files that are not closures",
			files: map[string]string{
				base0:                        base,
				"workload-images.yaml.bak":   "images: [",
				"workload-images.yml":        closureYAML("nvcre", refC, digestC),
				"workload-images.md":         "images: [",
				"workload-images.yaml~":      "images: [",
				"values.yaml":                closureYAML("nvcre", refC, digestC),
				"crds.yaml":                  "images: [",
				"upgrades.yaml":              "images: [",
				"sub/workload-images-x.yaml": closureYAML("nvcre", refC, digestC),
			},
			want: map[string][]string{refA + "@" + digestA: {base0}, refB + "@" + digestB: {base0}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// Glob metacharacters in the checkout path must not change what
			// the reader finds.
			dir := filepath.Join(t.TempDir(), "aicr[review]")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			for name, content := range tt.files {
				file := filepath.Join(dir, filepath.FromSlash(name))
				if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want, problems := readWorkloadClosures(dir)
			wantProblems(t, problems, tt.problems)
			if tt.problems == nil && !maps.EqualFunc(want, tt.want, slices.Equal) {
				t.Errorf("closure images = %v, want %v", want, tt.want)
			}
		})
	}
}

func noLegProblem(ref, files string) string {
	return fmt.Sprintf("closure image %s (%s) has no scan leg marked closure: nvcre: add or correct an include with image, name, tag, closure: nvcre, large: true and, for PyTorch, timeout_minutes: 60 (on "+googleRegistry+", in the scan-google job)", ref, files)
}

func staleProblem(ref string) string {
	return fmt.Sprintf("leg %s: scans an image no NVCRE closure records; copy the closures' current pins; if no closure records its image, remove the leg, or only its closure marker if it is the TCPXO installer", ref)
}

func gatedProblem(ref string) string {
	return fmt.Sprintf("leg %s: auth_gated is not supported; no leg may skip its scan", ref)
}

func duplicateKeyProblem(key string, n int) string {
	return fmt.Sprintf("result key %q is used by %d legs, whose result files would overwrite one another", key, n)
}

func badKeyProblem(image, key string) string {
	return fmt.Sprintf("leg %s: result key %q is not a file name of [A-Za-z0-9._-] starting with a letter or digit", image, key)
}

func nameProblem(ref, got, want string) string {
	return fmt.Sprintf("leg %s: result key (name, else repository basename) is %q, want %q", ref, got, want)
}

func largeProblem(ref string, value any) string {
	return fmt.Sprintf("leg %s: large is %#v, want true: the image needs the large runner", ref, value)
}

func unmarkedProblem(i int, image string) string {
	return fmt.Sprintf("matrix.include[%d]: %s is an NVCRE closure repository but the leg has no closure: nvcre", i, image)
}

func listedProblem(image string) string {
	return fmt.Sprintf("matrix.image: NVCRE closure repository %s is listed; keep closure images include-only, or their tags collapse into one leg", image)
}

func amendProblem(i int, image string) string {
	return fmt.Sprintf("matrix.include[%d]: closure leg %s is in the image list; keep closure images include-only, or their tags collapse into one leg", i, image)
}

func noImageProblem(i int) string {
	return fmt.Sprintf("matrix.include[%d]: image is missing or empty; every include must name one", i)
}

func unsupportedProblem(key string) string {
	return fmt.Sprintf("matrix: unsupported key %q: the check expands only the image axis and include", key)
}

func TestWorkloadClosureScanProblems(t *testing.T) {
	t.Parallel()
	const (
		gb300 = "workload-images-gb300.yaml"
		base0 = "workload-images.yaml"
	)
	refB2, refC2 := refB+"@"+digestB, refC+"@"+digestC
	want := map[string][]string{refB2: {base0}, refC2: {gb300}}
	legB := "  - {image: nvcr.io/nvidia/pytorch, name: pytorch-26.01-py3, tag: 26.01-py3@" + digestB + ", closure: nvcre, large: true}\n"
	legC := "  - {image: public.ecr.aws/hpc-cloud/nccl-tests, name: nccl-tests-t1, tag: t1@" + digestC + ", closure: nvcre, large: true}\n"
	listed := "image: [ghcr.io/nvidia/aicr, ghcr.io/nvidia/nvsentinel/janitor]\n"
	clean := listed + "include:\n" + legB + legC
	withB := func(old, new string) string { return listed + "include:\n" + strings.Replace(legB, old, new, 1) + legC }
	withC := func(old, new string) string { return listed + "include:\n" + legB + strings.Replace(legC, old, new, 1) }
	noLegB, noLegC := noLegProblem(refB2, base0), noLegProblem(refC2, gb300)
	refGoogle := googleRegistry + "gpudirect-tcpxo/tcpgpudmarxd-dev:v1.0.21@" + digestX
	wantGoogle := map[string][]string{refB2: {base0}, refC2: {gb300}, refGoogle: {base0}}
	legGoogle := func(marker string) string {
		return "  - {image: " + googleRegistry + "gpudirect-tcpxo/tcpgpudmarxd-dev, name: tcpgpudmarxd-dev-v1.0.21, tag: v1.0.21@" +
			digestX + ", closure: nvcre" + marker + "}\n"
	}
	tests := []struct {
		name     string
		matrix   string
		want     map[string][]string
		problems []string
	}{
		{name: "clean", matrix: clean},
		{name: "digest drifted", matrix: withB(digestB, digestX), problems: []string{noLegB, staleProblem(refB + "@" + digestX)}},
		{
			name:     "tag bumped with the old leg left behind",
			matrix:   clean,
			want:     map[string][]string{"nvcr.io/nvidia/pytorch:26.02-py3@" + digestB: {base0}, refC2: {gb300}},
			problems: []string{noLegProblem("nvcr.io/nvidia/pytorch:26.02-py3@"+digestB, base0), staleProblem(refB2)},
		},
		{
			name:   "synchronized digest update",
			matrix: withB(digestB, digestX),
			want:   map[string][]string{refB + "@" + digestX: {base0}, refC2: {gb300}},
		},
		{
			name:   "synchronized tag and digest update",
			matrix: listed + "include:\n" + strings.ReplaceAll(strings.Replace(legB, digestB, digestX, 1), "26.01-py3", "26.02-py3") + legC,
			want:   map[string][]string{"nvcr.io/nvidia/pytorch:26.02-py3@" + digestX: {base0}, refC2: {gb300}},
		},
		{
			name:     "tag and digest updated in the closure only",
			matrix:   clean,
			want:     map[string][]string{"nvcr.io/nvidia/pytorch:26.02-py3@" + digestX: {base0}, refC2: {gb300}},
			problems: []string{noLegProblem("nvcr.io/nvidia/pytorch:26.02-py3@"+digestX, base0), staleProblem(refB2)},
		},
		{
			name:     "tag and digest updated in the scan only",
			matrix:   listed + "include:\n" + strings.ReplaceAll(strings.Replace(legB, digestB, digestX, 1), "26.01-py3", "26.02-py3") + legC,
			problems: []string{noLegB, staleProblem("nvcr.io/nvidia/pytorch:26.02-py3@" + digestX)},
		},
		{name: "closure image without a leg", matrix: listed + "include:\n" + legB, problems: []string{noLegC}},
		{name: "auth_gated true", matrix: withB("large: true", "large: true, auth_gated: true"), problems: []string{gatedProblem(refB2)}},
		{name: "auth_gated false", matrix: withB("large: true", "large: true, auth_gated: false"), problems: []string{gatedProblem(refB2)}},
		{name: "auth_gated null", matrix: withB("large: true", "large: true, auth_gated: null"), problems: []string{gatedProblem(refB2)}},
		{
			name:     "auth_gated on a leg that is not a closure leg",
			matrix:   clean + "  - {image: r/a, tag: v1, auth_gated: true}\n",
			problems: []string{gatedProblem("r/a:v1")},
		},
		{
			name:     "auth_gated amending a listed image twice",
			matrix:   clean + "  - {image: ghcr.io/nvidia/aicr, tag: v1, auth_gated: true}\n  - {image: ghcr.io/nvidia/aicr, tag: v2, auth_gated: null}\n",
			problems: []string{gatedProblem("ghcr.io/nvidia/aicr:v2")},
		},
		{name: "Google closure leg", matrix: clean + legGoogle(", large: true"), want: wantGoogle},
		{name: "Google closure leg without large", matrix: clean + legGoogle(""), want: wantGoogle, problems: []string{largeProblem(refGoogle, nil)}},
		{name: "Google closure image without a leg", matrix: clean, want: wantGoogle, problems: []string{noLegProblem(refGoogle, base0)}},
		{name: "stale Google closure leg", matrix: clean + legGoogle(", large: true"), problems: []string{staleProblem(refGoogle)}},
		{
			name:     "stale leg whose repository left every closure",
			matrix:   clean,
			want:     map[string][]string{refB2: {base0}},
			problems: []string{staleProblem(refC2)},
		},
		{
			name:     "closure repository in the image list",
			matrix:   "image: [ghcr.io/nvidia/aicr, nvcr.io/nvidia/pytorch]\ninclude:\n" + legC,
			problems: []string{noLegB, listedProblem("nvcr.io/nvidia/pytorch")},
		},
		{
			name:     "closure include amending a listed image",
			matrix:   "image: [ghcr.io/nvidia/aicr, nvcr.io/nvidia/pytorch]\ninclude:\n" + legB + legC,
			problems: []string{listedProblem("nvcr.io/nvidia/pytorch"), amendProblem(0, "nvcr.io/nvidia/pytorch")},
		},
		{
			name:     "closure repository leg without the marker",
			matrix:   clean + "  - {image: nvcr.io/nvidia/pytorch, name: pytorch-extra, tag: x}\n",
			problems: []string{unmarkedProblem(2, "nvcr.io/nvidia/pytorch")},
		},
		{
			name:     "unmarked duplicate beside a marked leg",
			matrix:   clean + "  - {image: nvcr.io/nvidia/pytorch, name: pytorch-26.01-py3, tag: 26.01-py3@" + digestB + ", closure: null}\n",
			problems: []string{unmarkedProblem(2, "nvcr.io/nvidia/pytorch"), duplicateKeyProblem("pytorch-26.01-py3", 2)},
		},
		{name: "empty closure marker", matrix: withB("closure: nvcre", `closure: ""`), problems: []string{noLegB, unmarkedProblem(0, "nvcr.io/nvidia/pytorch")}},
		{name: "other closure value", matrix: withB("closure: nvcre", "closure: other"), problems: []string{"leg " + refB2 + `: closure is "other", want nvcre`}},
		{
			name:     "other closure value after the repository left",
			matrix:   withB("closure: nvcre", "closure: other"),
			want:     map[string][]string{refC2: {gb300}},
			problems: []string{"leg " + refB2 + `: closure is "other", want nvcre`},
		},
		{name: "two legs for one image", matrix: clean + legB, problems: []string{"leg " + refB2 + ": 2 closure legs scan the same image", duplicateKeyProblem("pytorch-26.01-py3", 2)}},
		{name: "name not derived from the tag", matrix: withB("name: pytorch-26.01-py3", "name: pytorch-26.01"), problems: []string{nameProblem(refB2, "pytorch-26.01", "pytorch-26.01-py3")}},
		{name: "second repository's name not derived from the tag", matrix: withC("name: nccl-tests-t1", "name: nccl-tests"), problems: []string{nameProblem(refC2, "nccl-tests", "nccl-tests-t1")}},
		{name: "closure leg without a name", matrix: withB("name: pytorch-26.01-py3, ", ""), problems: []string{nameProblem(refB2, "pytorch", "pytorch-26.01-py3")}},
		{name: "closure leg with an empty name", matrix: withB("name: pytorch-26.01-py3", `name: ""`), problems: []string{nameProblem(refB2, "pytorch", "pytorch-26.01-py3")}},
		{name: "closure leg without a digest", matrix: withB("@"+digestB, ""), problems: []string{noLegB, staleProblem(refB)}},
		{
			name:     "closure leg without a tag",
			matrix:   withB("tag: 26.01-py3@"+digestB+", ", ""),
			problems: []string{noLegB, staleProblem("nvcr.io/nvidia/pytorch:")},
		},
		{
			name:     "closure leg with an empty tag",
			matrix:   withB("tag: 26.01-py3@"+digestB, `tag: ""`),
			problems: []string{noLegB, staleProblem("nvcr.io/nvidia/pytorch:")},
		},
		{name: "large absent", matrix: withB(", large: true", ""), problems: []string{largeProblem(refB2, nil)}},
		{name: "large false", matrix: withB("large: true", "large: false"), problems: []string{largeProblem(refB2, false)}},
		{name: "large as a string", matrix: withB("large: true", `large: "true"`), problems: []string{largeProblem(refB2, "true")}},
		{name: "large as a number", matrix: withB("large: true", "large: 1"), problems: []string{largeProblem(refB2, 1)}},
		{name: "listed images sharing a basename", matrix: "image: [ghcr.io/nvidia/agent, ghcr.io/other/agent]\ninclude:\n" + legB + legC, problems: []string{duplicateKeyProblem("agent", 2)}},
		{
			name:     "three legs sharing a basename",
			matrix:   "image: [ghcr.io/nvidia/agent, ghcr.io/other/agent]\ninclude:\n" + legB + legC + "  - {image: quay.io/x/agent}\n",
			problems: []string{duplicateKeyProblem("agent", 3)},
		},
		{name: "listed image named like a closure leg", matrix: "image: [ghcr.io/nvidia/nccl-tests-t1]\ninclude:\n" + legB + legC, problems: []string{duplicateKeyProblem("nccl-tests-t1", 2)}},
		{name: "listed image named apart", matrix: "image: [ghcr.io/nvidia/nccl-tests-t2]\ninclude:\n" + legB + legC},
		{name: "include-only leg named like a closure leg", matrix: clean + "  - {image: ghcr.io/nvidia/other, name: nccl-tests-t1}\n", problems: []string{duplicateKeyProblem("nccl-tests-t1", 2)}},
		{name: "include-only leg named apart", matrix: clean + "  - {image: ghcr.io/nvidia/other, name: other-renamed}\n"},
		{name: "listed leg renamed like a closure leg", matrix: clean + "  - {image: ghcr.io/nvidia/aicr, name: nccl-tests-t1}\n", problems: []string{duplicateKeyProblem("nccl-tests-t1", 2)}},
		{name: "listed leg renamed apart", matrix: clean + "  - {image: ghcr.io/nvidia/aicr, name: aicr-renamed}\n"},
		{
			name:     "later include keeps an earlier include's name",
			matrix:   clean + "  - {image: ghcr.io/nvidia/aicr, name: janitor}\n  - {image: ghcr.io/nvidia/aicr, tag: v1}\n",
			problems: []string{duplicateKeyProblem("janitor", 2)},
		},
		{name: "later include renames apart", matrix: clean + "  - {image: ghcr.io/nvidia/aicr, name: janitor}\n  - {image: ghcr.io/nvidia/aicr, name: unique}\n"},
		{
			name:     "later include renames into a clash",
			matrix:   clean + "  - {image: ghcr.io/nvidia/aicr, name: unique}\n  - {image: ghcr.io/nvidia/aicr, name: janitor}\n",
			problems: []string{duplicateKeyProblem("janitor", 2)},
		},
		{name: "name with a colon", matrix: clean + "  - {image: ghcr.io/nvidia/other, name: \"a:b\"}\n", problems: []string{badKeyProblem("ghcr.io/nvidia/other", "a:b")}},
		{name: "name with a slash", matrix: clean + "  - {image: ghcr.io/nvidia/other, name: nvcr.io/x}\n", problems: []string{badKeyProblem("ghcr.io/nvidia/other", "nvcr.io/x")}},
		{
			name:   "names with a leading dot, hyphen or underscore, a space or a star",
			matrix: clean + "  - {image: r/a, name: .hidden}\n  - {image: r/b, name: -lead}\n  - {image: r/c, name: _x}\n  - {image: r/d, name: has space}\n  - {image: r/e, name: a*b}\n",
			problems: []string{
				badKeyProblem("r/a", ".hidden"), badKeyProblem("r/b", "-lead"), badKeyProblem("r/c", "_x"),
				badKeyProblem("r/d", "has space"), badKeyProblem("r/e", "a*b"),
			},
		},
		{name: "single-character name", matrix: clean + "  - {image: r/a, name: a}\n"},
		{name: "listed image with a trailing slash", matrix: "image: [registry.example/team/]\ninclude:\n" + legB + legC, problems: []string{badKeyProblem("registry.example/team/", "")}},
		{name: "empty listed image", matrix: "image: ['']\ninclude:\n" + legB + legC, problems: []string{badKeyProblem("", "")}},
		{name: "identical listed images", matrix: "image: [ghcr.io/nvidia/aicr, ghcr.io/nvidia/aicr]\ninclude:\n" + legB + legC, problems: []string{duplicateKeyProblem("aicr", 2)}},
		{name: "include without an image", matrix: clean + "  - {name: shared}\n", problems: []string{noImageProblem(2)}},
		{name: "include with an empty image", matrix: clean + "  - {image: '', name: shared}\n", problems: []string{noImageProblem(2)}},
		{name: "no include", matrix: listed, problems: []string{noLegB, noLegC}},
		{name: "no image axis", matrix: "include:\n" + legB + legC},
		{name: "null matrix", matrix: "null", problems: []string{noLegB, noLegC}},
		{name: "second axis", matrix: clean + "arch: [amd64, arm64]\n", problems: []string{unsupportedProblem("arch")}},
		{name: "exclude", matrix: clean + "exclude: [{image: x}]\n", problems: []string{unsupportedProblem("exclude")}},
		{name: "unknown matrix key", matrix: clean + "foo: bar\n", problems: []string{unsupportedProblem("foo")}},
		{name: "matrix is a list", matrix: "[a]", problems: []string{"matrix is a []interface {}, not a map", noLegB, noLegC}},
		{name: "matrix is a scalar", matrix: "a", problems: []string{"matrix is a string, not a map", noLegB, noLegC}},
		{name: "image axis is a map", matrix: "image: {a: b}\ninclude:\n" + legB + legC, problems: []string{"matrix.image is a map[string]interface {}, not a list"}},
		{name: "include is a map", matrix: listed + "include: {a: b}\n", problems: []string{"matrix.include is a map[string]interface {}, not a list", noLegB, noLegC}},
		{name: "include entry is a scalar", matrix: clean + "  - shared\n", problems: []string{"matrix.include[2]: shared is not a map"}},
		{name: "listed image is null", matrix: "image: [null]\ninclude:\n" + legB + legC, problems: []string{"matrix.image[0]: <nil> is not a string"}},
		{name: "listed image is a number", matrix: "image: [5]\ninclude:\n" + legB + legC, problems: []string{"matrix.image[0]: 5 is not a string"}},
		{name: "include image is a number", matrix: clean + "  - {image: 5}\n", problems: []string{"matrix.include[2]: image 5 is not a string"}},
		{name: "include name is a list", matrix: clean + "  - {image: r/a, name: [a]}\n", problems: []string{"matrix.include[2]: name [a] is not a string"}},
		{name: "closure leg tag is a number", matrix: withC("tag: t1@"+digestC, "tag: 1"), problems: []string{noLegC, "matrix.include[1]: tag 1 is not a string"}},
		{name: "closure marker is a number", matrix: withC("closure: nvcre", "closure: 1"), problems: []string{noLegC, "matrix.include[1]: closure 1 is not a string"}},
		{
			// Problems are found here in an order other than sorted, so only
			// the final sort puts them in order.
			name: "problems are reported sorted",
			matrix: "image: [z/zz, z/zz]\ninclude:\n" +
				"  - {image: y/y, name: \"y:y\"}\n" +
				"  - {image: nvcr.io/nvidia/pytorch, name: pytorch-x, tag: 26.01-py3@" + digestB + ", closure: nvcre}\n" +
				"  - {name: shared}\n",
			want: map[string][]string{refB2: {base0}, "public.ecr.aws/hpc-cloud/nccl-tests:t9@" + digestC: {gb300}},
			problems: []string{
				badKeyProblem("y/y", "y:y"), largeProblem(refB2, nil), nameProblem(refB2, "pytorch-x", "pytorch-26.01-py3"),
				noImageProblem(2), duplicateKeyProblem("zz", 2), noLegProblem("public.ecr.aws/hpc-cloud/nccl-tests:t9@"+digestC, gb300),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var matrix any
			if err := yaml.Unmarshal([]byte(tt.matrix), &matrix); err != nil {
				t.Fatalf("fixture: %v", err)
			}
			wantRefs := want
			if tt.want != nil {
				wantRefs = tt.want
			}
			got := workloadClosureScanProblems(matrix, wantRefs)
			wantProblems(t, got, tt.problems)
			var again any
			if err := yaml.Unmarshal([]byte(tt.matrix), &again); err != nil {
				t.Fatal(err)
			}
			if second := workloadClosureScanProblems(again, wantRefs); !slices.Equal(got, second) {
				t.Errorf("second call = %q, want the same %q", second, got)
			}
		})
	}
}

// A closure set that grows or shrinks passes as long as the scan follows it;
// only the base, workload-images.yaml, must always be there.
func TestWorkloadClosureEvolution(t *testing.T) {
	t.Parallel()
	legs := map[rune]string{
		'A': "  - {image: nvcr.io/nvidia/pytorch, name: pytorch-25.08-py3, tag: 25.08-py3@" + digestA + ", closure: nvcre, large: true}\n",
		'B': "  - {image: nvcr.io/nvidia/pytorch, name: pytorch-26.01-py3, tag: 26.01-py3@" + digestB + ", closure: nvcre, large: true}\n",
		'C': "  - {image: public.ecr.aws/hpc-cloud/nccl-tests, name: nccl-tests-t1, tag: t1@" + digestC + ", closure: nvcre, large: true}\n",
		'D': "  - {image: registry.example/gcp/nccl, name: nccl-v1, tag: v1@" + digestD + ", closure: nvcre, large: true}\n",
	}
	base := closureYAML("nvcre", refA, digestA, refB, digestB, refC, digestC)
	azure := closureYAML("nvcre", refA, digestA, refB, digestB)
	gcp := closureYAML("nvcre", refD, digestD)
	tests := []struct {
		name     string
		files    map[string]string
		legs     string
		refs     int
		files4A  []string
		problems []string
	}{
		{
			name:  "new closure with its leg",
			files: map[string]string{"workload-images.yaml": base, "workload-images-azure.yaml": azure, "workload-images.gcp.yaml": gcp},
			legs:  "ABCD", refs: 4, files4A: []string{"workload-images-azure.yaml", "workload-images.yaml"},
		},
		{
			name:  "new closure without its leg",
			files: map[string]string{"workload-images.yaml": base, "workload-images-azure.yaml": azure, "workload-images.gcp.yaml": gcp},
			legs:  "ABC", refs: 4, files4A: []string{"workload-images-azure.yaml", "workload-images.yaml"},
			problems: []string{noLegProblem(refD+"@"+digestD, "workload-images.gcp.yaml")},
		},
		{
			name:  "platform closure removed",
			files: map[string]string{"workload-images.yaml": base, "workload-images.gcp.yaml": gcp},
			legs:  "ABCD", refs: 4, files4A: []string{"workload-images.yaml"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			for name, content := range tt.files {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want, problems := readWorkloadClosures(dir)
			if len(problems) > 0 || len(want) != tt.refs {
				t.Fatalf("closures = %v with problems %q, want %d images and no problems", want, problems, tt.refs)
			}
			if got := want[refA+"@"+digestA]; !slices.Equal(got, tt.files4A) {
				t.Errorf("%s is recorded by %v, want %v", refA, got, tt.files4A)
			}
			text := "image: [ghcr.io/nvidia/aicr]\ninclude:\n"
			for _, id := range tt.legs {
				text += legs[id]
			}
			var matrix any
			if err := yaml.Unmarshal([]byte(text), &matrix); err != nil {
				t.Fatal(err)
			}
			wantProblems(t, workloadClosureScanProblems(matrix, want), tt.problems)
		})
	}
}

func TestTCPXOInstallerPin(t *testing.T) {
	t.Parallel()
	const repo = tcpxoInstallerRepository
	pinA, pinB := repo+":v1.0.15@"+digestA, repo+":v1.0.15@"+digestB
	pod := func(images ...string) string {
		text := "kind: Pod\nspec:\n  containers:\n    - image: ubuntu:24.04\n"
		for _, image := range images {
			text += "    - image: " + image + "\n"
		}
		return text
	}
	unpinned := func(image string) string {
		return fmt.Sprintf("container runs %q, want %s:vX.Y.Z@sha256:<64 lowercase hex>", image, repo)
	}
	const missing = "no container runs nccl-plugin-gpudirecttcpx-dev"
	tests := []struct {
		name     string
		manifest string
		want     string
		problems []string
	}{
		{name: "pinned", manifest: pod(pinA), want: pinA},
		{name: "same image twice", manifest: pod(pinA, pinA), want: pinA},
		{name: "second document", manifest: pod() + "---\n" + pod(pinA), want: pinA},
		{name: "template comment", manifest: "{{/* note */}}\n" + pod(pinA), want: pinA},
		{name: "annotation beside the live image", manifest: "metadata: {annotations: {image: \"" + pinB + "\"}}\n" + pod(pinA), want: pinA},
		{name: "no digest", manifest: pod(repo + ":v1.0.15"), problems: []string{unpinned(repo + ":v1.0.15")}},
		{name: "no tag", manifest: pod(repo + "@" + digestA), problems: []string{unpinned(repo + "@" + digestA)}},
		{name: "short digest", manifest: pod(pinA[:len(pinA)-1]), problems: []string{unpinned(pinA[:len(pinA)-1])}},
		{name: "long digest", manifest: pod(pinA + "a"), problems: []string{unpinned(pinA + "a")}},
		{name: "uppercase digest", manifest: pod(repo + ":v1.0.15@sha256:" + strings.Repeat("A", 64)), problems: []string{unpinned(repo + ":v1.0.15@sha256:" + strings.Repeat("A", 64))}},
		{name: "pre-release tag", manifest: pod(repo + ":v1.0.15-rc1@" + digestA), problems: []string{unpinned(repo + ":v1.0.15-rc1@" + digestA)}},
		{
			name:     "another repository",
			manifest: pod("registry.example/nccl-plugin-gpudirecttcpx-dev:v1.0.15@" + digestA),
			problems: []string{unpinned("registry.example/nccl-plugin-gpudirecttcpx-dev:v1.0.15@" + digestA)},
		},
		{name: "different digests", manifest: pod(pinB, pinA), problems: []string{fmt.Sprintf("containers run different plugin images %q", []string{pinA, pinB})}},
		{name: "only in a YAML comment", manifest: "# image: " + pinA + "\n" + pod(), problems: []string{missing}},
		{name: "only in a template comment", manifest: pod() + "{{/*\n    - image: " + pinA + "\n*/}}\n", problems: []string{missing}},
		{name: "suffixed basename", manifest: pod(repo + "2:v1.0.15@" + digestA), problems: []string{missing}},
		{name: "empty", problems: []string{missing}},
		{name: "template action", manifest: pod("{{ .Values.image }}"), problems: []string{"holds template actions ..."}},
		{name: "named template", manifest: "{{ define \"x\" }}y{{ end }}\n" + pod(pinA), problems: []string{"parse template: ..."}},
		{name: "unclosed template", manifest: pod(pinA) + "{{", problems: []string{"parse template: ..."}},
		{name: "malformed YAML", manifest: pod(pinA) + "---\nkind: [\n", problems: []string{"read container images: ..."}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, problems := tcpxoInstallerPin([]byte(tt.manifest))
			wantProblems(t, problems, tt.problems)
			if got != tt.want {
				t.Errorf("pin = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGoogleScanProblems(t *testing.T) {
	t.Parallel()
	const (
		daemonRepo = googleRegistry + "gpudirect-tcpxo/tcpgpudmarxd-dev"
		repo       = tcpxoInstallerRepository
		scan       = "image: [ghcr.io/nvidia/aicr]\ninclude:\n  - {image: r/a}\n"
	)
	pin := repo + ":v1.0.15@" + digestA
	daemon := "  - {image: " + daemonRepo + ", name: tcpgpudmarxd-dev-v1.0.21, tag: v1.0.21@" + digestB + ", closure: nvcre, large: true}\n"
	installer := "  - {image: " + repo + ", name: nccl-plugin-gpudirecttcpx-dev-v1.0.15, tag: v1.0.15@" + digestA + ", large: true, timeout_minutes: 60}\n"
	google := "include:\n" + daemon + installer
	with := func(old, new string) string { return "include:\n" + daemon + strings.Replace(installer, old, new, 1) }
	noLeg := "installer pin " + pin + " has no well-formed scan-google leg without a closure marker"
	stray := func(ref string) string {
		return "scan-google: leg " + ref + " has no closure: nvcre and is not the installer pin " + pin
	}
	field := func(key, got, want string) string {
		return "scan-google: installer leg: " + key + " is " + got + ", want " + want
	}
	misplaced := func(image string) string {
		return "scan: " + image + " is on a registry only scan-google logs in to"
	}
	tests := []struct {
		name         string
		scan, google string
		pin          *string
		problems     []string
	}{
		{name: "clean"},
		{
			name:   "synchronized bump",
			google: strings.ReplaceAll(strings.ReplaceAll(google, "v1.0.15", "v1.0.16"), digestA, digestC),
			pin:    ptr(repo + ":v1.0.16@" + digestC),
		},
		{name: "installer leg missing", google: "include:\n" + daemon, problems: []string{noLeg}},
		{name: "digest drift", google: with(digestA, digestC), problems: []string{noLeg, stray(repo + ":v1.0.15@" + digestC)}},
		{name: "tag drift", google: with("tag: v1.0.15", "tag: v1.0.16"), problems: []string{noLeg, stray(repo + ":v1.0.16@" + digestA)}},
		{name: "installer without a tag", google: with("tag: v1.0.15@"+digestA+", ", ""), problems: []string{noLeg, stray(repo + ":")}},
		{name: "installer marked as a closure image", google: with("large: true", "closure: nvcre, large: true"), problems: []string{noLeg}},
		{name: "installer with an empty closure marker", google: with("large: true", `closure: "", large: true`)},
		{name: "two installer legs", google: google + installer, problems: []string{"installer pin " + pin + " has 2 scan-google legs, want 1"}},
		{name: "name missing", google: with("name: nccl-plugin-gpudirecttcpx-dev-v1.0.15, ", ""), problems: []string{field("name", "<nil>", `"nccl-plugin-gpudirecttcpx-dev-v1.0.15"`)}},
		{name: "stale name", google: with("dev-v1.0.15", "dev-v1.0.14"), problems: []string{field("name", `"nccl-plugin-gpudirecttcpx-dev-v1.0.14"`, `"nccl-plugin-gpudirecttcpx-dev-v1.0.15"`)}},
		{name: "large missing", google: with("large: true, ", ""), problems: []string{field("large", "<nil>", "true")}},
		{name: "large as a string", google: with("large: true", `large: "true"`), problems: []string{field("large", `"true"`, "true")}},
		{name: "timeout missing", google: with(", timeout_minutes: 60", ""), problems: []string{field("timeout_minutes", "<nil>", "60")}},
		{name: "timeout as a string", google: with("timeout_minutes: 60", `timeout_minutes: "60"`), problems: []string{field("timeout_minutes", `"60"`, "60")}},
		{name: "Google image in the scan list", scan: "image: [" + daemonRepo + "]\n", problems: []string{misplaced(daemonRepo)}},
		{name: "Google image in a scan include", scan: scan + daemon, problems: []string{misplaced(daemonRepo)}},
		{name: "lookalike registry in scan", scan: "image: [us-docker.pkg.dev/gce-ai-infra-x/a]\n"},
		{
			name:     "lookalike registry in scan-google",
			google:   google + "  - {image: us-docker.pkg.dev/gce-ai-infra-x/a, tag: v1}\n",
			problems: []string{"scan-google: leg us-docker.pkg.dev/gce-ai-infra-x/a:v1 is not on " + googleRegistry + "; correct the image, or move the leg to scan"},
		},
		{
			name:     "foreign closure image in scan-google",
			google:   google + "  - {image: nvcr.io/nvidia/pytorch, tag: v1, closure: nvcre}\n",
			problems: []string{"scan-google: leg nvcr.io/nvidia/pytorch:v1 is not on " + googleRegistry + "; correct the image, or move the leg to scan"},
		},
		{
			name:     "another image on the registry",
			google:   google + "  - {image: " + googleRegistry + "gpudirect-gib/nccl-plugin-gib-arm64, tag: v1.1.2}\n",
			problems: []string{stray(googleRegistry + "gpudirect-gib/nccl-plugin-gib-arm64:v1.1.2")},
		},
		{name: "daemon without its marker", google: strings.Replace(google, "closure: nvcre, ", "", 1), problems: []string{stray(daemonRepo + ":v1.0.21@" + digestB)}},
		{name: "image axis in scan-google", google: "image: [" + daemonRepo + "]\n" + google, problems: []string{`scan-google: unsupported matrix key "image": list every leg under include`}},
		{name: "null exclude in scan-google", google: google + "exclude: null\n", problems: []string{`scan-google: unsupported matrix key "exclude": list every leg under include`}},
		{name: "null matrices", scan: "null", google: "null", problems: []string{noLeg}},
		{name: "null includes", scan: "include: null", google: "include: null", problems: []string{noLeg}},
		{name: "empty pin", google: "include:\n" + daemon, pin: ptr(""), problems: []string{"the installer pin is empty"}},
		{
			name: "matrices are not maps", scan: "[a]", google: "a",
			problems: []string{"scan: matrix is a []interface {}, not a map", "scan-google: matrix is a string, not a map", noLeg},
		},
		{
			name: "lists are not lists", scan: "image: a\ninclude: {a: b}", google: "include: a",
			problems: []string{
				"scan: matrix.image is a string, not a list", "scan: matrix.include is a map[string]interface {}, not a list",
				"scan-google: matrix.include is a string, not a list", noLeg,
			},
		},
		{
			name: "malformed scan legs", scan: "image: [5]\ninclude: [a, {image: 5}, {tag: v1}]",
			problems: []string{
				"scan: matrix.image[0]: 5 is not a string", "scan: matrix.include[0]: a is not a map",
				"scan: matrix.include[1]: image 5 is not a non-empty string", "scan: matrix.include[2]: image <nil> is not a non-empty string",
			},
		},
		{
			name:   "malformed scan-google legs",
			google: google + "  - a\n  - {image: ''}\n  - {image: " + daemonRepo + ", tag: 1}\n  - {image: " + daemonRepo + ", closure: 1}\n",
			problems: []string{
				"scan-google: matrix.include[2]: a is not a map", `scan-google: matrix.include[3]: image "" is not a non-empty string`,
				"scan-google: matrix.include[4]: tag 1 is not a string", "scan-google: matrix.include[5]: closure 1 is not a string",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			parse := func(text, fallback string) any {
				if text == "" {
					text = fallback
				}
				var matrix any
				if err := yaml.Unmarshal([]byte(text), &matrix); err != nil {
					t.Fatalf("fixture: %v", err)
				}
				return matrix
			}
			wantPin := pin
			if tt.pin != nil {
				wantPin = *tt.pin
			}
			wantProblems(t, googleScanProblems(parse(tt.scan, scan), parse(tt.google, google), wantPin), tt.problems)
		})
	}
}
