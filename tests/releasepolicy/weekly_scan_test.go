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
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/distribution/reference"
	"gopkg.in/yaml.v3"

	"aicr.run/pkg/digestform"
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
		want := map[string]any{"IMAGE": "${{ matrix.image }}", "SCAN_NAME": "${{ matrix.name }}", "AUTH_GATED": "${{ matrix.auth_gated }}"}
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
			out, err := runExtract(t, run, work, grypeJSON, tt.image, tt.scanName, false)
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
// scan fails here instead of leaving the new image unscanned.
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
	matrix := mapValue(t, mapValue(t, scan, "strategy"), "matrix")
	if problems := workloadClosureScanProblems(matrix, want); len(problems) > 0 {
		t.Errorf("weekly scan matrix against the NVCRE workload closures:\n%s", strings.Join(problems, "\n"))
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
		if leg == nil || leg["closure"] == nil {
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
	// Scanned closure legs reach the scanner only through matrix.tag, from the
	// registry, on the large runner; an auth_gated leg is not scanned and
	// takes the default runner.
	if got, want := fmt.Sprint(scan["runs-on"]), "${{ matrix.large && 'linux-amd64-cpu16' || 'ubuntu-24.04' }}"; got != want {
		t.Errorf("scan job runs-on = %q, want %q", got, want)
	}
	if got, want := stringValue(t, mapValue(t, weeklyScanStep(t, "Scan container image"), "with"), "image"),
		"${{ matrix.large && 'registry:' || '' }}${{ matrix.image }}:${{ matrix.tag || env.SCAN_TAG }}"; got != want {
		t.Errorf("scan step image = %q, want %q", got, want)
	}
	// An auth_gated leg skips grype; the extract and upload steps report it
	// instead, so they must run for every leg.
	if got, want := fmt.Sprint(weeklyScanStep(t, "Scan container image")["if"]), "${{ !matrix.auth_gated }}"; got != want {
		t.Errorf("scan step if = %q, want %q", got, want)
	}
	for _, name := range []string{"Extract severity counts and IDs", "Upload scan result"} {
		if cond, ok := weeklyScanStep(t, name)["if"]; ok {
			t.Errorf("%q step has if: %v; it must run for every leg, auth_gated ones included", name, cond)
		}
	}
	// An auth_gated leg skips the steps it does not use, so their failure
	// cannot stop it from writing its not-scanned record.
	for _, name := range []string{"Authenticate to registry", "Load versions"} {
		if got, want := fmt.Sprint(weeklyScanStep(t, name)["if"]), "${{ !matrix.auth_gated }}"; got != want {
			t.Errorf("%q step if = %q, want %q", name, got, want)
		}
	}
	// Each leg scans, then extracts, then uploads; a reordered step would
	// upload nothing.
	scanSteps := sliceValue(t, scan, "steps")
	if s, e, u := stepIndex(scanSteps, "Scan container image"), stepIndex(scanSteps, "Extract severity counts and IDs"),
		stepIndex(scanSteps, "Upload scan result"); s < 0 || e < s || u < e {
		t.Errorf("scan step order: scan %d, extract %d, upload %d; want scan, then extract, then upload", s, e, u)
	}
	// The summary reads every leg's result file, the not-scanned line
	// included, only through this artifact hand-off.
	upload := mapValue(t, weeklyScanStep(t, "Upload scan result"), "with")
	if got := fmt.Sprint(upload["path"]); got != "scan-results/" {
		t.Errorf("upload path = %q, want scan-results/, where the extract step writes", got)
	}
	// One artifact per leg: a shared name would make the legs collide.
	if got, want := fmt.Sprint(upload["name"]), "scan-${{ strategy.job-index }}"; got != want {
		t.Errorf("upload name = %q, want %q, unique per leg and matched by the notify download", got, want)
	}
	notify := mapValue(t, mapValue(t, loadYAML(t, ".github/workflows/vuln-scan-images.yaml"), "jobs"), "notify")
	steps := sliceValue(t, notify, "steps")
	i := stepIndex(steps, "Download all scan results")
	if i < 0 {
		t.Fatal("the notify job has no Download all scan results step")
	}
	if cond, ok := steps[i].(map[string]any)["if"]; ok {
		t.Errorf("download step has if: %v; it must run whenever the notify job does", cond)
	}
	post := stepIndex(steps, "Post to Slack")
	if post < 0 || post < i {
		t.Errorf("notify step order: download at %d, Post to Slack at %d; the summary must run after the download", i, post)
	} else {
		postStep, _ := steps[post].(map[string]any)
		if cond, ok := postStep["if"]; ok {
			// It also writes the job summary, which manual runs without Slack rely on.
			t.Errorf("Post to Slack step has if: %v; it writes the job summary and must run whenever the notify job does", cond)
		}
		// The --markdown form lists not-scanned legs by name, and it reaches
		// the job summary only through this redirect.
		summary := "tools/vuln-scan-summary --markdown scan-results <<< \"${INCOMPLETE}\"\n          } >> \"${GITHUB_STEP_SUMMARY}\""
		if run, _ := postStep["run"].(string); !strings.Contains(run, strings.ReplaceAll(summary, "\n          ", "\n")) {
			t.Error("Post to Slack step does not write tools/vuln-scan-summary --markdown scan-results into GITHUB_STEP_SUMMARY")
		}
	}
	download := mapValue(t, steps[i].(map[string]any), "with")
	if want := (map[string]any{"pattern": "scan-*", "merge-multiple": true, "path": "scan-results"}); !maps.Equal(download, want) {
		t.Errorf("download with = %v, want %v", download, want)
	}
	env := mapValue(t, weeklyScanExtractStep(t), "env")
	if want := (map[string]any{"IMAGE": "${{ matrix.image }}", "SCAN_NAME": "${{ matrix.name }}", "AUTH_GATED": "${{ matrix.auth_gated }}"}); !maps.Equal(env, want) {
		t.Errorf("extract step env = %v, want %v", env, want)
	}
}

// The weekly report lists every NVCRE workload leg on its own row with its own
// counts. The legs share result directories once the notify job merges the
// artifacts, so two legs keyed alike would overwrite one another.
func TestWeeklyScanReportsEachWorkloadImage(t *testing.T) {
	t.Parallel()
	matrix := mapValue(t, mapValue(t, mapValue(t, mapValue(t, loadYAML(t, ".github/workflows/vuln-scan-images.yaml"), "jobs"), "scan"), "strategy"), "matrix")
	var legs []map[string]any
	for _, raw := range sliceValue(t, matrix, "include") {
		if leg, _ := raw.(map[string]any); leg != nil && leg["closure"] != nil {
			legs = append(legs, leg)
		}
	}
	if len(legs) == 0 {
		t.Fatal("the weekly scan has no NVCRE workload legs")
	}
	run := stringValue(t, weeklyScanExtractStep(t), "run")
	work := t.TempDir()
	wantFiles := make([]string, 0, len(legs))
	wantRows := make([]string, 0, len(legs))
	var wantNotScanned []string
	for i, leg := range legs {
		name := stringValue(t, leg, "name")
		grypeJSON := filepath.Join(work, fmt.Sprintf("grype-%d.json", i))
		gated := leg["auth_gated"] == true
		if gated {
			// The scan step is skipped, so its output is empty.
			grypeJSON = ""
		} else {
			writeGrypeJSON(t, grypeJSON, i+1)
		}
		if out, err := runExtract(t, run, work, grypeJSON, stringValue(t, leg, "image"), &name, gated); err != nil {
			t.Fatalf("extract %s: %v\n%s", name, err, out)
		}
		wantFiles = append(wantFiles, filepath.Join(work, "scan-results", name+".txt"))
		if gated {
			wantNotScanned = append(wantNotScanned, "- "+name+": auth-gated registry")
			continue
		}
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
	for _, line := range wantNotScanned {
		if !strings.Contains(string(out), "### Not scanned\n") || !strings.Contains(string(out), line+"\n") {
			t.Errorf("summary does not list %q under Not scanned\n%s", line, out)
		}
	}
}

const nvcreClosureDir = "recipes/components/nvcre"

// authGatedRegistry is the only registry a scan leg may mark auth_gated.
const authGatedRegistry = "us-docker.pkg.dev/gce-ai-infra/"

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
		// auth_gated skips the scan, so every leg on the registry this
		// workflow holds no credentials for needs it, and no other leg may
		// carry it.
		switch gated, onGated := l.values["auth_gated"], strings.HasPrefix(image, authGatedRegistry); {
		case onGated && gated != true:
			report("leg %s: auth_gated is %#v, want true: this workflow cannot pull from %s", ref, gated, authGatedRegistry)
		case !onGated && gated != nil:
			report("leg %s: auth_gated is allowed only on %s, which this workflow cannot pull from", ref, authGatedRegistry)
		}
		// An auth_gated leg pulls nothing, so it takes the default runner.
		gated := l.values["auth_gated"] == true
		if large := l.values["large"]; gated && large != nil {
			report("leg %s: large is %#v on an auth_gated leg, which scans nothing; drop it", ref, large)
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
			report("leg %s: scans an image no NVCRE closure records; copy the closures' current pins, or remove the leg if no closure records its image", ref)
		}
		closureRefs[ref]++
		// Without a version there is no name to derive; the stale-leg
		// problem above already reports the tag.
		version, _, _ := strings.Cut(tag, "@")
		if wantName := path.Base(image) + "-" + version; version != "" && key != wantName {
			report("leg %s: result key (name, else repository basename) is %q, want %q", ref, key, wantName)
		}
		if large := l.values["large"]; !gated && large != true {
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
			report("closure image %s (%s) has no scan leg: add or correct an include with image, name, tag, closure: nvcre and large: true (on "+authGatedRegistry+", auth_gated: true in place of large)",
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

func weeklyScanExtractStep(t *testing.T) map[string]any {
	t.Helper()
	return weeklyScanStep(t, "Extract severity counts and IDs")
}

func weeklyScanStep(t *testing.T, name string) map[string]any {
	t.Helper()
	scan := mapValue(t, mapValue(t, loadYAML(t, ".github/workflows/vuln-scan-images.yaml"), "jobs"), "scan")
	steps := sliceValue(t, scan, "steps")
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
func runExtract(t *testing.T, run, dir, grypeJSON, image string, scanName *string, authGated bool) (string, error) {
	t.Helper()
	budget := scriptBudget(t)
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", strings.ReplaceAll(run, "${{ steps.scan.outputs.json }}", grypeJSON))
	cmd.Dir = dir
	cmd.WaitDelay = scriptPipeWaitDelay
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		return strings.HasPrefix(kv, "IMAGE=") || strings.HasPrefix(kv, "SCAN_NAME=") || strings.HasPrefix(kv, "AUTH_GATED=")
	})
	// GitHub expands a leg with no auth_gated key to an empty string.
	gated := ""
	if authGated {
		gated = "true"
	}
	cmd.Env = append(cmd.Env, "IMAGE="+image, "AUTH_GATED="+gated)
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
	return fmt.Sprintf("closure image %s (%s) has no scan leg: add or correct an include with image, name, tag, closure: nvcre and large: true (on "+authGatedRegistry+", auth_gated: true in place of large)", ref, files)
}

func staleProblem(ref string) string {
	return fmt.Sprintf("leg %s: scans an image no NVCRE closure records; copy the closures' current pins, or remove the leg if no closure records its image", ref)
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
	refGated := authGatedRegistry + "gpudirect-tcpxo/tcpgpudmarxd-dev:v1.0.21@" + digestX
	legGated := func(marker string) string {
		return "  - {image: " + authGatedRegistry + "gpudirect-tcpxo/tcpgpudmarxd-dev, name: tcpgpudmarxd-dev-v1.0.21, tag: v1.0.21@" +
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
		{
			name:     "auth_gated off the gated registry",
			matrix:   withB(", large: true}", ", auth_gated: true}"),
			problems: []string{"leg " + refB2 + ": auth_gated is allowed only on " + authGatedRegistry + ", which this workflow cannot pull from"},
		},
		{
			name:   "auth_gated daemon leg",
			matrix: clean + legGated(", auth_gated: true"),
			want:   map[string][]string{refB2: {base0}, refC2: {gb300}, refGated: {base0}},
		},
		{
			name:     "gated leg without auth_gated",
			matrix:   clean + legGated(", large: true, auth_gated: false"),
			want:     map[string][]string{refB2: {base0}, refC2: {gb300}, refGated: {base0}},
			problems: []string{"leg " + refGated + ": auth_gated is false, want true: this workflow cannot pull from " + authGatedRegistry},
		},
		{
			name:     "gated leg with no auth_gated key",
			matrix:   clean + legGated(", large: true"),
			want:     map[string][]string{refB2: {base0}, refC2: {gb300}, refGated: {base0}},
			problems: []string{"leg " + refGated + ": auth_gated is <nil>, want true: this workflow cannot pull from " + authGatedRegistry},
		},
		{
			name:     "auth_gated leg on the large runner",
			matrix:   clean + legGated(", large: true, auth_gated: true"),
			want:     map[string][]string{refB2: {base0}, refC2: {gb300}, refGated: {base0}},
			problems: []string{"leg " + refGated + ": large is true on an auth_gated leg, which scans nothing; drop it"},
		},
		{
			name:     "non-closure auth_gated leg on the large runner",
			matrix:   clean + "  - {image: " + authGatedRegistry + "example/other, tag: v1, auth_gated: true, large: true}\n",
			problems: []string{"leg " + authGatedRegistry + "example/other:v1: large is true on an auth_gated leg, which scans nothing; drop it"},
		},
		{
			name:     "auth_gated on a leg that is not a closure leg",
			matrix:   clean + "  - {image: ghcr.io/nvidia/nvsentinel/janitor, tag: v1, auth_gated: true}\n",
			problems: []string{"leg ghcr.io/nvidia/nvsentinel/janitor:v1: auth_gated is allowed only on " + authGatedRegistry + ", which this workflow cannot pull from"},
		},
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
