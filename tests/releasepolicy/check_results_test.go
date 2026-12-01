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
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const (
	checkResultsAction    = ".github/actions/check-results-attest/action.yml"
	testResultPredicate   = "https://in-toto.io/attestation/test-result/v0.1"
	checkResultsImage     = "ghcr.io/nvidia/aicr"
	checkResultsCommit    = "0123456789abcdef0123456789abcdef01234567"
	checkResultsReference = "refs/tags/v9.9.9"
)

var (
	checkResultsIndex    = "sha256:" + strings.Repeat("1", 64)
	checkResultsManifest = "sha256:" + strings.Repeat("2", 64)
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// imageChecksSummary is a checks.json as .github/actions/image-checks writes
// it, with one result per named check.
func imageChecksSummary(image, index, platform, manifest string, results map[string]string) []byte {
	checks := []map[string]any{}
	for _, name := range []string{"image-vulnerability-scan", "image-malware-scan", "image-secret-scan"} {
		result, ok := results[name]
		if !ok {
			continue
		}
		check := map[string]any{"name": name, "result": result}
		switch name {
		case "image-vulnerability-scan":
			check["policy"] = map[string]any{"config": "sha256:" + strings.Repeat("a", 64), "vex": "sha256:" + strings.Repeat("b", 64)}
		case "image-secret-scan":
			check["policy"] = map[string]any{"ruleset": "sha256:" + strings.Repeat("c", 64)}
		}
		checks = append(checks, check)
	}
	data, err := json.Marshal(map[string]any{
		"subject": map[string]any{"image": image, "index": index, "platform": platform, "manifest": manifest},
		"checks":  checks,
	})
	if err != nil {
		panic(err)
	}
	return data
}

func sourceChecksSummary(commit, ref string, results map[string]string) []byte {
	return sourceChecksSummaryFor("NVIDIA/aicr", commit, ref, results)
}

func sourceChecksSummaryFor(repository, commit, ref string, results map[string]string) []byte {
	checks := []map[string]any{}
	for _, name := range []string{"source-license-check", "source-codeql"} {
		result, ok := results[name]
		if !ok {
			continue
		}
		check := map[string]any{"name": name, "result": result}
		if name == "source-license-check" {
			check["policy"] = map[string]any{"makefile": "sha256:" + strings.Repeat("d", 64)}
		}
		checks = append(checks, check)
	}
	data, err := json.Marshal(map[string]any{
		"subject": map[string]any{"repository": repository, "commit": commit, "ref": ref},
		"checks":  checks,
	})
	if err != nil {
		panic(err)
	}
	return data
}

func passingImageChecks() map[string]string {
	return map[string]string{"image-vulnerability-scan": "passed", "image-malware-scan": "passed", "image-secret-scan": "passed"}
}

func passingSourceChecks() map[string]string {
	return map[string]string{"source-license-check": "passed", "source-codeql": "passed"}
}

// withPolicy returns summary with one check's policy key set to value.
func withPolicy(summary []byte, check, key, value string) []byte {
	var doc map[string]any
	if err := json.Unmarshal(summary, &doc); err != nil {
		panic(err)
	}
	for _, entry := range doc["checks"].([]any) {
		if entry := entry.(map[string]any); entry["name"] == check {
			entry["policy"].(map[string]any)[key] = value
		}
	}
	data, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}
	return data
}

// The predicate builder signs only a passing set of exactly five checks for
// the subject it was asked about, from the latest attempt of the image's
// checks, and embeds both summaries byte for byte.
func TestCheckResultsPredicate(t *testing.T) {
	t.Parallel()
	script := compositeStep(t, checkResultsAction, "Build the Test Result predicate")
	passing := imageChecksSummary(checkResultsImage, checkResultsIndex, "linux/amd64", checkResultsManifest, passingImageChecks())
	failing := map[string]string{"image-vulnerability-scan": "passed", "image-malware-scan": "failed", "image-secret-scan": "passed"}
	tests := []struct {
		name     string
		attempts map[string][]byte
		flat     []byte
		symlink  bool
		manifest string
		source   []byte
		digest   string
		push     string
		wantErr  bool
	}{
		{name: "all five passed", attempts: map[string][]byte{"1": passing}},
		{name: "a single artifact extracted without its directory", flat: passing},
		{name: "a single artifact beside an attempt directory", wantErr: true, flat: passing, attempts: map[string][]byte{"2": passing}},
		{name: "summary of another platform manifest", wantErr: true, attempts: map[string][]byte{"1": passing},
			manifest: "sha256:" + strings.Repeat("3", 64)},
		{name: "manifest input is not a digest", wantErr: true, attempts: map[string][]byte{"1": passing}, manifest: "sha256:short"},
		{name: "checks summary is a symlink", wantErr: true, attempts: map[string][]byte{"1": passing}, symlink: true},
		{name: "malformed policy digest", wantErr: true, attempts: map[string][]byte{
			"1": withPolicy(passing, "image-vulnerability-scan", "config", "sha256:short")}},
		{name: "missing policy digest", wantErr: true, attempts: map[string][]byte{
			"1": withPolicy(passing, "image-secret-scan", "ruleset", "")}},
		{name: "source checks of another repository", wantErr: true, attempts: map[string][]byte{"1": passing},
			source: sourceChecksSummaryFor("other/repo", checkResultsCommit, checkResultsReference, passingSourceChecks())},
		{name: "latest attempt is used", attempts: map[string][]byte{
			"1": imageChecksSummary(checkResultsImage, checkResultsIndex, "linux/amd64", checkResultsManifest, failing), "2": passing}},
		{name: "attempts compare as numbers", attempts: map[string][]byte{
			"9": imageChecksSummary(checkResultsImage, checkResultsIndex, "linux/amd64", checkResultsManifest, failing), "10": passing}},
		{name: "a failed latest attempt is not rescued by an earlier pass", wantErr: true, attempts: map[string][]byte{
			"1": passing, "2": imageChecksSummary(checkResultsImage, checkResultsIndex, "linux/amd64", checkResultsManifest, failing)}},
		{name: "failed image check", wantErr: true, attempts: map[string][]byte{
			"1": imageChecksSummary(checkResultsImage, checkResultsIndex, "linux/amd64", checkResultsManifest, failing)}},
		{name: "errored image check", wantErr: true, attempts: map[string][]byte{
			"1": imageChecksSummary(checkResultsImage, checkResultsIndex, "linux/amd64", checkResultsManifest,
				map[string]string{"image-vulnerability-scan": "error", "image-malware-scan": "passed", "image-secret-scan": "passed"})}},
		{name: "missing image check", wantErr: true, attempts: map[string][]byte{
			"1": imageChecksSummary(checkResultsImage, checkResultsIndex, "linux/amd64", checkResultsManifest,
				map[string]string{"image-vulnerability-scan": "passed", "image-malware-scan": "passed"})}},
		{name: "summary of another index", wantErr: true, attempts: map[string][]byte{
			"1": imageChecksSummary(checkResultsImage, "sha256:"+strings.Repeat("9", 64), "linux/amd64", checkResultsManifest, passingImageChecks())}},
		{name: "summary of another platform", wantErr: true, attempts: map[string][]byte{
			"1": imageChecksSummary(checkResultsImage, checkResultsIndex, "linux/arm64", checkResultsManifest, passingImageChecks())}},
		{name: "summary of another image", wantErr: true, attempts: map[string][]byte{
			"1": imageChecksSummary("ghcr.io/nvidia/aicrd", checkResultsIndex, "linux/amd64", checkResultsManifest, passingImageChecks())}},
		{name: "malformed manifest digest", wantErr: true, attempts: map[string][]byte{
			"1": imageChecksSummary(checkResultsImage, checkResultsIndex, "linux/amd64", "sha256:short", passingImageChecks())}},
		{name: "no image summaries", wantErr: true, attempts: map[string][]byte{}},
		{name: "failed source check", wantErr: true, attempts: map[string][]byte{"1": passing},
			source: sourceChecksSummary(checkResultsCommit, checkResultsReference, map[string]string{"source-license-check": "passed", "source-codeql": "failed"})},
		{name: "missing source check", wantErr: true, attempts: map[string][]byte{"1": passing},
			source: sourceChecksSummary(checkResultsCommit, checkResultsReference, map[string]string{"source-license-check": "passed"})},
		{name: "source checks of another commit", wantErr: true, attempts: map[string][]byte{"1": passing},
			source: sourceChecksSummary(strings.Repeat("f", 40), checkResultsReference, passingSourceChecks())},
		{name: "source checks of another ref", wantErr: true, attempts: map[string][]byte{"1": passing},
			source: sourceChecksSummary(checkResultsCommit, "refs/heads/main", passingSourceChecks())},
		{name: "source summary differs from its digest", wantErr: true, attempts: map[string][]byte{"1": passing},
			digest: "sha256:" + strings.Repeat("e", 64)},
		{name: "push_to_registry is not a boolean", wantErr: true, attempts: map[string][]byte{"1": passing}, push: "yes"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			summaries := filepath.Join(dir, "image-checks")
			if err := os.MkdirAll(summaries, 0o700); err != nil {
				t.Fatal(err)
			}
			for attempt, data := range tc.attempts {
				artifact := filepath.Join(summaries, "image-checks-aicr-amd64-attempt-"+attempt)
				if err := os.MkdirAll(artifact, 0o700); err != nil {
					t.Fatal(err)
				}
				target := filepath.Join(artifact, "checks.json")
				if tc.symlink {
					real := filepath.Join(dir, "elsewhere.json")
					if err := os.WriteFile(real, data, 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(real, target); err != nil {
						t.Fatal(err)
					}
					continue
				}
				if err := os.WriteFile(target, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.flat != nil {
				for name, data := range map[string][]byte{"checks.json": tc.flat, "grype.json": []byte("{}")} {
					if err := os.WriteFile(filepath.Join(summaries, name), data, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			source := tc.source
			if source == nil {
				source = sourceChecksSummary(checkResultsCommit, checkResultsReference, passingSourceChecks())
			}
			sourcePath := filepath.Join(dir, "source-checks.json")
			if err := os.WriteFile(sourcePath, source, 0o600); err != nil {
				t.Fatal(err)
			}
			digest := tc.digest
			if digest == "" {
				digest = "sha256:" + sha256Hex(source)
			}
			push := tc.push
			if push == "" {
				push = "true"
			}
			manifest := tc.manifest
			if manifest == "" {
				manifest = checkResultsManifest
			}
			runnerTemp := t.TempDir()
			outputs, log, err := runStep(t, script, dir,
				"INPUT_IMAGE="+checkResultsImage, "INPUT_INDEX="+checkResultsIndex, "INPUT_PLATFORM=linux/amd64", "INPUT_MANIFEST="+manifest,
				"INPUT_IMAGE_SUMMARIES="+summaries, "INPUT_SOURCE_SUMMARY="+sourcePath, "INPUT_SOURCE_DIGEST="+digest,
				"INPUT_PUSH_TO_REGISTRY="+push, "RUNNER_TEMP="+runnerTemp,
				"GITHUB_REPOSITORY=NVIDIA/aicr", "GITHUB_SHA="+checkResultsCommit, "GITHUB_REF="+checkResultsReference,
				"GITHUB_SERVER_URL=https://github.com", "GITHUB_RUN_ID=42", "GITHUB_RUN_ATTEMPT=3")
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v\n%s", err, tc.wantErr, log)
			}
			if tc.wantErr {
				if outputs["path"] != "" {
					t.Errorf("a refused summary still produced a predicate: %s", outputs["path"])
				}
				if !strings.Contains(log, "::error::") {
					t.Errorf("a refused summary gave no reason:\n%s", log)
				}
				return
			}
			if outputs["subject"] != checkResultsManifest {
				t.Errorf("subject = %q, want the platform manifest %s", outputs["subject"], checkResultsManifest)
			}
			assertTestResultPredicate(t, readFileAt(t, outputs["path"]), passing, source)
			if strings.Contains(log, "::error::") {
				t.Errorf("a passing summary reported an error:\n%s", log)
			}
		})
	}
}

func assertTestResultPredicate(t *testing.T, data, imageSummary, sourceSummary []byte) {
	t.Helper()
	var predicate struct {
		Result        string   `json:"result"`
		PassedTests   []string `json:"passedTests"`
		WarnedTests   []string `json:"warnedTests"`
		FailedTests   []string `json:"failedTests"`
		URL           string   `json:"url"`
		Configuration []struct {
			Name    string            `json:"name"`
			URI     string            `json:"uri"`
			Digest  map[string]string `json:"digest"`
			Content string            `json:"content"`
		} `json:"configuration"`
	}
	if err := json.Unmarshal(data, &predicate); err != nil {
		t.Fatalf("predicate: %v\n%s", err, data)
	}
	if predicate.Result != "PASSED" || !slices.Equal(predicate.PassedTests, allChecks) ||
		len(predicate.WarnedTests) != 0 || len(predicate.FailedTests) != 0 {

		t.Errorf("predicate result = %s passed=%v warned=%v failed=%v, want PASSED with exactly %v",
			predicate.Result, predicate.PassedTests, predicate.WarnedTests, predicate.FailedTests, allChecks)
	}
	if predicate.URL != "https://github.com/NVIDIA/aicr/actions/runs/42" {
		t.Errorf("url = %q, want the run, not the signing attempt", predicate.URL)
	}
	want := map[string]struct {
		digest  string
		content []byte
	}{
		"checks.json":        {sha256Hex(imageSummary), imageSummary},
		"source-checks.json": {sha256Hex(sourceSummary), sourceSummary},
		".grype.yaml":        {strings.Repeat("a", 64), nil},
		".openvex.json":      {strings.Repeat("b", 64), nil},
		".gitleaks.toml":     {strings.Repeat("c", 64), nil},
		"Makefile":           {strings.Repeat("d", 64), nil},
	}
	seen := map[string]bool{}
	for _, descriptor := range predicate.Configuration {
		expected, ok := want[descriptor.Name]
		if !ok {
			t.Errorf("unexpected configuration descriptor %q", descriptor.Name)
			continue
		}
		seen[descriptor.Name] = true
		if descriptor.Digest["sha256"] != expected.digest {
			t.Errorf("%s digest = %v, want %s", descriptor.Name, descriptor.Digest, expected.digest)
		}
		if expected.content != nil {
			content, err := base64.StdEncoding.DecodeString(descriptor.Content)
			if err != nil || string(content) != string(expected.content) {
				t.Errorf("%s content is not the summary byte for byte (%v)", descriptor.Name, err)
			}
		} else if descriptor.URI != "https://github.com/NVIDIA/aicr/blob/"+checkResultsCommit+"/"+descriptor.Name {
			t.Errorf("%s uri = %q, want the file at the checked commit", descriptor.Name, descriptor.URI)
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("predicate does not bind %s", name)
		}
	}
}

// The attestation is the predicate the builder wrote, on the platform
// manifest it named, signed by actions/attest pinned by commit.
func TestCheckResultsAttestStep(t *testing.T) {
	t.Parallel()
	steps := sliceValue(t, mapValue(t, loadYAML(t, checkResultsAction), "runs"), "steps")
	attest := steps[stepIndex(steps, "Attest the check results")].(map[string]any)
	if !regexp.MustCompile(`^actions/attest@[0-9a-f]{40}$`).MatchString(fmt.Sprint(attest["uses"])) {
		t.Errorf("attest step uses %v, want actions/attest pinned by commit", attest["uses"])
	}
	with := mapValue(t, attest, "with")
	for key, want := range map[string]string{
		"subject-name":          "${{ inputs.image }}",
		"subject-digest":        "${{ steps.predicate.outputs.subject }}",
		"predicate-type":        testResultPredicate,
		"predicate-path":        "${{ steps.predicate.outputs.path }}",
		"push-to-registry":      "${{ inputs.push_to_registry }}",
		"create-storage-record": "false",
	} {
		if fmt.Sprint(with[key]) != want {
			t.Errorf("attest %s = %v, want %s", key, with[key], want)
		}
	}
}

// check-images.yaml runs all five checks and attests every AICR platform
// digest after they pass; check-operator.yaml attests the operator's from the
// same source summary, by digest, without pushing to the registry.
func TestCheckResultsAttestationWiring(t *testing.T) {
	t.Parallel()
	images := loadYAML(t, ".github/workflows/check-images.yaml")
	imageJobs := mapValue(t, images, "jobs")
	outputs := mapValue(t, mapValue(t, mapValue(t, images, "on"), "workflow_call"), "outputs")
	for key, want := range map[string]string{
		"source_checks_artifact": "${{ jobs.source-summary.outputs.artifact }}",
		"source_checks_digest":   "${{ jobs.source-summary.outputs.digest }}",
	} {
		if fmt.Sprint(mapValue(t, outputs, key)["value"]) != want {
			t.Errorf("check-images.yaml output %s must be %s", key, want)
		}
	}
	if needs := stringSlice(mapValue(t, imageJobs, "source-summary")["needs"]); !slices.Equal(needs, []string{"license-check", "codeql"}) {
		t.Errorf("source-summary needs %v, want both source checks", needs)
	}

	for _, tc := range []struct {
		workflow    string
		needs       []string
		push        string
		index       string
		manifest    string
		digest      string
		permissions map[string]string
	}{
		{
			workflow: ".github/workflows/check-images.yaml",
			needs:    []string{"validate-inputs", "check", "source-summary"},
			push:     "true",
			index:    "${{ fromJSON(needs.validate-inputs.outputs.digest_map)[matrix.image.key] }}",
			manifest: "${{ steps.manifest.outputs.digest }}",
			digest:   "${{ needs.source-summary.outputs.digest }}",
			permissions: map[string]string{
				"contents": "read", "id-token": "write", "attestations": "write", "packages": "write",
			},
		},
		{
			workflow: ".github/workflows/check-operator.yaml",
			needs:    []string{"validate-inputs", "check"},
			push:     "false",
			index:    "${{ steps.digest.outputs.index }}",
			manifest: "${{ steps.digest.outputs.manifest }}",
			digest:   "${{ needs.validate-inputs.outputs.source_checks_digest }}",
			permissions: map[string]string{
				"contents": "read", "id-token": "write", "attestations": "write",
			},
		},
	} {
		jobs := mapValue(t, loadYAML(t, tc.workflow), "jobs")
		attest := mapValue(t, jobs, "attest")
		if needs := stringSlice(attest["needs"]); !slices.Equal(needs, tc.needs) {
			t.Errorf("%s attest needs %v, want %v", tc.workflow, needs, tc.needs)
		}
		permissions := mapValue(t, attest, "permissions")
		if len(permissions) != len(tc.permissions) {
			t.Errorf("%s attest permissions = %v, want %v", tc.workflow, permissions, tc.permissions)
		}
		for scope, level := range tc.permissions {
			if fmt.Sprint(permissions[scope]) != level {
				t.Errorf("%s attest permission %s = %v, want %s", tc.workflow, scope, permissions[scope], level)
			}
		}
		checkMatrix := mapValue(t, mapValue(t, mapValue(t, jobs, "check"), "strategy"), "matrix")
		attestMatrix := mapValue(t, mapValue(t, attest, "strategy"), "matrix")
		if !slices.Equal(matrixKeys(t, checkMatrix), matrixKeys(t, attestMatrix)) ||
			!slices.Equal(matrixPlatforms(t, checkMatrix), matrixPlatforms(t, attestMatrix)) {

			t.Errorf("%s attests %v %v, but checks %v %v", tc.workflow,
				matrixKeys(t, attestMatrix), matrixPlatforms(t, attestMatrix), matrixKeys(t, checkMatrix), matrixPlatforms(t, checkMatrix))
		}
		uses := jobUses(t, attest, "./.github/actions/check-results-attest")
		if len(uses) != 1 {
			t.Fatalf("%s attest must run check-results-attest once", tc.workflow)
		}
		with := mapValue(t, uses[0], "with")
		for key, want := range map[string]string{
			"image":            "${{ matrix.image.ref }}",
			"index":            tc.index,
			"platform":         "${{ matrix.platform.name }}",
			"manifest":         tc.manifest,
			"image_summaries":  "${{ runner.temp }}/image-checks",
			"source_summary":   "${{ runner.temp }}/source-checks/source-checks.json",
			"source_digest":    tc.digest,
			"push_to_registry": tc.push,
		} {
			if fmt.Sprint(with[key]) != want {
				t.Errorf("%s check-results-attest %s = %v, want %s", tc.workflow, key, with[key], want)
			}
		}
		steps := sliceValue(t, attest, "steps")
		download := mapValue(t, steps[stepIndex(steps, "Download the image checks summaries")].(map[string]any), "with")
		if fmt.Sprint(download["pattern"]) != "image-checks-${{ matrix.image.key }}-${{ matrix.platform.arch }}-attempt-*" ||
			download["name"] != nil {

			t.Errorf("%s must download every attempt of this leg's checks summary: %v", tc.workflow, download)
		}
	}

	// The subject is resolved from the index (or candidate.json), never read
	// from the summary.
	imageAttest := sliceValue(t, mapValue(t, imageJobs, "attest"), "steps")
	resolve := stepIndex(imageAttest, "Resolve the platform manifest")
	if resolve < 0 || resolve > stepIndex(imageAttest, "Attest ${{ matrix.image.key }} ${{ matrix.platform.name }}") {
		t.Error("check-images attest must resolve the platform manifest from the index before attesting")
	} else {
		step := imageAttest[resolve].(map[string]any)
		env := mapValue(t, step, "env")
		if !strings.Contains(stringValue(t, step, "run"), `crane digest --platform "${PLATFORM}" "${IMAGE}@${INDEX}"`) ||
			fmt.Sprint(env["INDEX"]) != "${{ fromJSON(needs.validate-inputs.outputs.digest_map)[matrix.image.key] }}" ||
			fmt.Sprint(env["PLATFORM"]) != "${{ matrix.platform.name }}" {

			t.Errorf("check-images must resolve the subject from the digest map's index: %v", step)
		}
	}
	operatorJobs := mapValue(t, loadYAML(t, ".github/workflows/check-operator.yaml"), "jobs")
	operatorMatrix := mapValue(t, mapValue(t, mapValue(t, operatorJobs, "attest"), "strategy"), "matrix")
	for _, platform := range sliceValue(t, operatorMatrix, "platform") {
		entry := platform.(map[string]any)
		want := map[string]string{"linux/amd64": "linux/amd64", "linux/arm64": "linux/arm64/v8"}[fmt.Sprint(entry["name"])]
		if fmt.Sprint(entry["candidate"]) != want {
			t.Errorf("check-operator %v must read candidate.json platform %q", entry["name"], want)
		}
	}

	onTag := mapValue(t, loadYAML(t, ".github/workflows/on-tag.yaml"), "jobs")
	imageChecks := mapValue(t, mapValue(t, onTag, "image-checks"), "permissions")
	for scope, level := range map[string]string{"attestations": "write", "id-token": "write", "packages": "write"} {
		if fmt.Sprint(imageChecks[scope]) != level {
			t.Errorf("image-checks must grant %s: %s for the attest job", scope, level)
		}
	}
	operatorChecks := mapValue(t, onTag, "operator-checks")
	if !slices.Contains(stringSlice(operatorChecks["needs"]), "image-checks") {
		t.Error("operator-checks must wait for image-checks, which produces the source summary it binds")
	}
	operatorWith := mapValue(t, operatorChecks, "with")
	for key, want := range map[string]string{
		"source_checks_artifact": "${{ needs.image-checks.outputs.source_checks_artifact }}",
		"source_checks_digest":   "${{ needs.image-checks.outputs.source_checks_digest }}",
	} {
		if fmt.Sprint(operatorWith[key]) != want {
			t.Errorf("operator-checks %s = %v, want %s", key, operatorWith[key], want)
		}
	}
	operatorPermissions := mapValue(t, operatorChecks, "permissions")
	for scope, level := range map[string]string{"attestations": "write", "id-token": "write"} {
		if fmt.Sprint(operatorPermissions[scope]) != level {
			t.Errorf("operator-checks must grant %s: %s for the attest job", scope, level)
		}
	}
}

func matrixPlatforms(t *testing.T, matrix map[string]any) []string {
	t.Helper()
	platforms := sliceValue(t, matrix, "platform")
	names := make([]string, 0, len(platforms))
	for _, platform := range platforms {
		entry := platform.(map[string]any)
		names = append(names, fmt.Sprint(entry["name"])+"/"+fmt.Sprint(entry["arch"]))
	}
	return names
}

func matrixKeys(t *testing.T, matrix map[string]any) []string {
	t.Helper()
	images := sliceValue(t, matrix, "image")
	keys := make([]string, 0, len(images))
	for _, image := range images {
		keys = append(keys, fmt.Sprint(image.(map[string]any)["key"]))
	}
	return keys
}

// Each source check reports passed, failed or error from its own outcome,
// and its job fails unless the check and its summary both succeeded.
func TestSourceCheckSummaries(t *testing.T) {
	t.Parallel()
	jobs := mapValue(t, loadYAML(t, ".github/workflows/check-images.yaml"), "jobs")
	step := func(job, name string) string {
		steps := sliceValue(t, mapValue(t, jobs, job), "steps")
		index := stepIndex(steps, name)
		if index < 0 {
			t.Fatalf("%s has no step %q", job, name)
		}
		return stringValue(t, steps[index].(map[string]any), "run")
	}
	// The check steps continue on error, so the summary and enforce steps
	// must read each one's outcome; its conclusion is always success.
	for _, tc := range []struct{ job, check, id, summary, enforce string }{
		{"license-check", "Check dependency licenses", "license", "Write the license check summary", "Enforce the license check"},
		{"codeql", "Block on open High or Critical alerts", "gate", "Write the CodeQL summary", "Enforce the CodeQL gate"},
	} {
		steps := sliceValue(t, mapValue(t, jobs, tc.job), "steps")
		check := steps[stepIndex(steps, tc.check)].(map[string]any)
		if fmt.Sprint(check["id"]) != tc.id || fmt.Sprint(check["continue-on-error"]) != "true" {
			t.Errorf("%s step must be id %s with continue-on-error, so its summary is written", tc.check, tc.id)
		}
		want := "${{ steps." + tc.id + ".outcome }}"
		if got := fmt.Sprint(mapValue(t, steps[stepIndex(steps, tc.summary)].(map[string]any), "env")["OUTCOME"]); got != want {
			t.Errorf("%s OUTCOME = %s, want %s", tc.summary, got, want)
		}
		enforce := mapValue(t, steps[stepIndex(steps, tc.enforce)].(map[string]any), "env")
		if fmt.Sprint(enforce["OUTCOME"]) != want || fmt.Sprint(enforce["SUMMARY"]) != "${{ steps.summary.outcome }}" {
			t.Errorf("%s must enforce %s and the summary's outcome: %v", tc.enforce, want, enforce)
		}
	}

	root := repositoryRoot(t)
	makefile := "sha256:" + sha256Hex(readFileAt(t, filepath.Join(root, "Makefile")))
	analyses := filepath.Join(t.TempDir(), "analyses.json")
	if err := os.WriteFile(analyses, fmt.Appendf(nil, `[{"id":7,"commit_sha":%q,"ref":%q,"category":".github/workflows/on-tag.yaml:codeql",`+
		`"rules_count":42,"results_count":3,"warning":"","tool":{"name":"CodeQL"}}]`, checkResultsCommit, checkResultsReference), 0o600); err != nil {
		t.Fatal(err)
	}
	analysesGH := fakeBin(t, "gh", fmt.Sprintf(`[[ "$2" == "repos/NVIDIA/aicr/code-scanning/analyses?sarif_id=abc" ]] || exit 3
while [[ $# -gt 0 ]]; do if [[ "$1" == --jq ]]; then expr="$2"; fi; shift; done
jq -c "${expr}" %q
`, analyses))
	for outcome, want := range map[string]string{"success": "passed", "failure": "failed", "skipped": "error"} {
		outputs, log, err := runStep(t, step("license-check", "Write the license check summary"), root,
			"OUTCOME="+outcome, "STARTED=2026-12-01T00:00:00Z", "VERSION=v2.0.1")
		if err != nil {
			t.Fatalf("license summary (%s): %v\n%s", outcome, err, log)
		}
		var summary struct {
			Name    string `json:"name"`
			Result  string `json:"result"`
			Scanner struct {
				Version string `json:"version"`
			} `json:"scanner"`
			Policy struct {
				Makefile        string   `json:"makefile"`
				AllowedLicenses []string `json:"allowedLicenses"`
			} `json:"policy"`
			Scope struct {
				IgnoredModules         []string `json:"ignoredModules"`
				StandardLibraryIgnored bool     `json:"standardLibraryIgnored"`
			} `json:"scope"`
		}
		if jsonErr := json.Unmarshal([]byte(outputs["summary"]), &summary); jsonErr != nil {
			t.Fatalf("license summary output: %v\n%s", jsonErr, outputs["summary"])
		}
		if summary.Name != "source-license-check" || summary.Result != want || summary.Scanner.Version != "2.0.1" ||
			summary.Policy.Makefile != makefile || !slices.Contains(summary.Policy.AllowedLicenses, "Apache-2.0") {

			t.Errorf("license summary for %s = %+v, want result %s, version 2.0.1, Makefile %s and the allowlist", outcome, summary, want, makefile)
		}
		if !slices.Contains(summary.Scope.IgnoredModules, "github.com/hashicorp/vault/api") || !summary.Scope.StandardLibraryIgnored ||
			slices.ContainsFunc(summary.Scope.IgnoredModules, func(module string) bool { return strings.HasPrefix(module, "$") }) {

			t.Errorf("license summary scope = %+v, want the target's ignored modules and the standard library exclusion", summary.Scope)
		}

		outputs, log, err = runStep(t, step("codeql", "Write the CodeQL summary"), t.TempDir(),
			"OUTCOME="+outcome, "STARTED=2026-12-01T00:00:00Z", "VERSION=2.23.1", "SARIF_ID=abc",
			"PATH="+analysesGH, "GH_TOKEN=x", "REPO=NVIDIA/aicr")
		if err != nil {
			t.Fatalf("CodeQL summary (%s): %v\n%s", outcome, err, log)
		}
		var codeql struct {
			Name     string         `json:"name"`
			Result   string         `json:"result"`
			Analysis map[string]any `json:"analysis"`
		}
		if err := json.Unmarshal([]byte(outputs["summary"]), &codeql); err != nil {
			t.Fatalf("CodeQL summary output: %v\n%s", err, outputs["summary"])
		}
		if codeql.Name != "source-codeql" || codeql.Result != want {
			t.Errorf("CodeQL summary for %s = %+v, want result %s", outcome, codeql, want)
		}
		if fmt.Sprint(codeql.Analysis["sarifId"]) != "abc" || fmt.Sprint(codeql.Analysis["id"]) != "7" ||
			fmt.Sprint(codeql.Analysis["commit"]) != checkResultsCommit || fmt.Sprint(codeql.Analysis["rules"]) != "42" ||
			fmt.Sprint(codeql.Analysis["category"]) != ".github/workflows/on-tag.yaml:codeql" {

			t.Errorf("CodeQL summary analysis = %v, want this upload's analysis", codeql.Analysis)
		}
	}
	for name, tc := range map[string]struct {
		sarif, path string
		wantErr     bool
	}{
		"no upload records no analysis": {sarif: "", path: "/nonexistent"},
		"analysis lookup fails":         {sarif: "abc", path: fakeBin(t, "gh", "exit 1\n"), wantErr: true},
		"no analysis for the upload":    {sarif: "abc", path: fakeBin(t, "gh", "echo null\n"), wantErr: true},
	} {
		outputs, log, err := runStep(t, step("codeql", "Write the CodeQL summary"), t.TempDir(),
			"OUTCOME=failure", "STARTED=2026-12-01T00:00:00Z", "VERSION=2.23.1", "SARIF_ID="+tc.sarif,
			"PATH="+tc.path+string(os.PathListSeparator)+os.Getenv("PATH"), "GH_TOKEN=x", "REPO=NVIDIA/aicr")
		if (err != nil) != tc.wantErr {
			t.Errorf("CodeQL summary, %s: err = %v, wantErr %v\n%s", name, err, tc.wantErr, log)
		}
		if !tc.wantErr && !strings.Contains(outputs["summary"], `"analysis":{"sarifId":null}`) {
			t.Errorf("CodeQL summary, %s = %s, want no analysis", name, outputs["summary"])
		}
	}

	for _, job := range []struct{ name, step string }{
		{"license-check", "Enforce the license check"},
		{"codeql", "Enforce the CodeQL gate"},
	} {
		for _, tc := range []struct {
			check, summary string
			wantErr        bool
		}{
			{"success", "success", false},
			{"failure", "success", true},
			{"success", "failure", true},
			{"skipped", "skipped", true},
		} {
			_, log, err := runStep(t, step(job.name, job.step), t.TempDir(), "OUTCOME="+tc.check, "SUMMARY="+tc.summary)
			if (err != nil) != tc.wantErr {
				t.Errorf("%s with check %s and summary %s: err = %v, wantErr %v\n%s", job.step, tc.check, tc.summary, err, tc.wantErr, log)
			}
		}
	}

	merge := step("source-summary", "Write the source checks summary")
	license := `{"name":"source-license-check","result":"passed"}`
	codeql := `{"name":"source-codeql","result":"passed"}`
	for _, tc := range []struct {
		name, license, codeql string
		wantErr               bool
	}{
		{"both passed", license, codeql, false},
		{"license failed", `{"name":"source-license-check","result":"failed"}`, codeql, true},
		{"codeql missing", license, "", true},
		{"codeql malformed", license, "{", true},
		{"same check twice", license, license, true},
	} {
		runnerTemp := t.TempDir()
		outputs, log, err := runStep(t, merge, t.TempDir(), "LICENSE="+tc.license, "CODEQL="+tc.codeql,
			"RUNNER_TEMP="+runnerTemp, "GITHUB_REPOSITORY=NVIDIA/aicr", "GITHUB_SHA="+checkResultsCommit,
			"GITHUB_REF="+checkResultsReference, "GITHUB_RUN_ATTEMPT=2")
		if (err != nil) != tc.wantErr {
			t.Errorf("%s: err = %v, wantErr %v\n%s", tc.name, err, tc.wantErr, log)
			continue
		}
		if tc.wantErr {
			if outputs["digest"] != "" {
				t.Errorf("%s: a refused summary still published a digest", tc.name)
			}
			continue
		}
		data := readFileAt(t, filepath.Join(runnerTemp, "source-checks", "source-checks.json"))
		if outputs["artifact"] != "source-checks-attempt-2" || outputs["digest"] != "sha256:"+sha256Hex(data) {
			t.Errorf("%s: outputs %v do not name the written summary", tc.name, outputs)
		}
		var summary struct {
			Subject map[string]string `json:"subject"`
		}
		if err := json.Unmarshal(data, &summary); err != nil ||
			summary.Subject["commit"] != checkResultsCommit || summary.Subject["ref"] != checkResultsReference ||
			summary.Subject["repository"] != "NVIDIA/aicr" {

			t.Errorf("%s: summary subject %v, want this repository, commit and ref (%v)", tc.name, summary.Subject, err)
		}
	}
}

// Every operator platform digest has a Test Result that check-operator.yaml
// signed for this tag and commit, and that passed all five checks, before
// release-check lets promote-images or operator-publish run.
func TestOperatorCheckResultsVerifiedBeforePromotion(t *testing.T) {
	t.Parallel()
	jobs := mapValue(t, loadYAML(t, ".github/workflows/on-tag.yaml"), "jobs")
	job := mapValue(t, jobs, "operator-check-results")
	for _, dependency := range []string{"operator-candidate", "operator-checks"} {
		if !slices.Contains(stringSlice(job["needs"]), dependency) {
			t.Errorf("operator-check-results must need %s", dependency)
		}
	}
	permissions := mapValue(t, job, "permissions")
	if len(permissions) != 2 || fmt.Sprint(permissions["attestations"]) != "read" || fmt.Sprint(permissions["contents"]) != "read" {
		t.Errorf("operator-check-results permissions = %v, want attestations and contents read only", permissions)
	}
	for _, promotion := range []string{"promote-images", "operator-publish", "publish"} {
		if !jobTransitivelyDependsOn(jobs, promotion, "operator-check-results") {
			t.Errorf("%s must wait for the operator check results to verify", promotion)
		}
	}
	steps := sliceValue(t, job, "steps")
	verify := stepIndex(steps, "Verify the operator check results")
	if verify < 0 {
		t.Fatal("operator-check-results has no verify step")
	}
	step := steps[verify].(map[string]any)
	script := stringValue(t, step, "run")
	env := mapValue(t, step, "env")
	if fmt.Sprint(env["SIGNER"]) != "NVIDIA/aicr/.github/workflows/check-operator.yaml" ||
		fmt.Sprint(env["PREDICATE_TYPE"]) != testResultPredicate {

		t.Errorf("operator check results must be signed by check-operator.yaml as Test Results: %v", env)
	}
	var required []string
	if err := json.Unmarshal(fmt.Append(nil, env["REQUIRED_CHECKS"]), &required); err != nil || !slices.Equal(required, allChecks) {
		t.Errorf("REQUIRED_CHECKS = %v, want %v (%v)", env["REQUIRED_CHECKS"], allChecks, err)
	}

	passing := `[{"verificationResult":{"statement":{"predicate":{"result":"PASSED","passedTests":` +
		`["source-license-check","source-codeql","image-vulnerability-scan","image-malware-scan","image-secret-scan"],"failedTests":[]}}}}]`
	predicate := func(result string, passed, failed []string) string {
		data, err := json.Marshal([]map[string]any{{"verificationResult": map[string]any{"statement": map[string]any{
			"predicate": map[string]any{"result": result, "passedTests": passed, "failedTests": append([]string{}, failed...)}}}}})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	failed := predicate("FAILED", allChecks[:1], allChecks[3:4])
	for _, tc := range []struct {
		name      string
		response  string
		failMatch string
		platforms map[string]bool
		dropBlob  bool
		wantErr   bool
	}{
		{name: "all verified", response: passing},
		{name: "a platform has no attestation", response: passing, failMatch: "registry-image", wantErr: true},
		{name: "a failed result", response: failed, wantErr: true},
		{name: "failed with every check passed", response: predicate("FAILED", allChecks, nil), wantErr: true},
		{name: "passed with a check missing", response: predicate("PASSED", allChecks[1:], nil), wantErr: true},
		{name: "passed with a failed check", response: predicate("PASSED", allChecks, allChecks[:1]), wantErr: true},
		{name: "no attestations", response: `[]`, wantErr: true},
		{name: "a manifest missing from the layout", response: passing, dropBlob: true, wantErr: true},
		{name: "a third platform", response: passing, platforms: map[string]bool{"linux/s390x": true}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			candidate := filepath.Join(dir, "dist", "candidate")
			fields := map[string]any{}
			blobs := make([]string, 0, 2*(2+len(tc.platforms)))
			for field, layout := range map[string]string{"operator": "image", "registry": "registry-image"} {
				platforms := map[string]string{}
				names := []string{"linux/amd64", "linux/arm64/v8"}
				for extra := range tc.platforms {
					names = append(names, extra)
				}
				for _, platform := range names {
					content := []byte(field + " " + platform + " manifest")
					digest := sha256Hex(content)
					platforms[platform] = "sha256:" + digest
					blob := filepath.Join(candidate, layout, "blobs", "sha256", digest)
					if err := os.MkdirAll(filepath.Dir(blob), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(blob, content, 0o600); err != nil {
						t.Fatal(err)
					}
					blobs = append(blobs, blob)
				}
				fields[field] = map[string]any{"digest": "sha256:" + strings.Repeat("0", 64), "platforms": platforms}
			}
			if tc.dropBlob {
				if err := os.Remove(blobs[len(blobs)-1]); err != nil {
					t.Fatal(err)
				}
			}
			data, err := json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(candidate, "candidate.json"), data, 0o600); err != nil {
				t.Fatal(err)
			}
			log := filepath.Join(dir, "gh.log")
			path := fakeBin(t, "gh", fmt.Sprintf(`printf '%%s\n' "$*" >> %q
if [[ -n %q && "$*" == *%q* ]]; then exit 1; fi
printf '%%s\n' %q
`, log, tc.failMatch, tc.failMatch, tc.response))
			envs := []string{"PATH=" + path, "GH_TOKEN=x", "TAG=v9.9.9", "GITHUB_SHA=" + checkResultsCommit, "CANDIDATE=dist/candidate"}
			for key, value := range env {
				if key != "GH_TOKEN" && key != "TAG" && key != "CANDIDATE" {
					envs = append(envs, key+"="+fmt.Sprint(value))
				}
			}
			_, output, err := runStep(t, script, dir, envs...)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v\n%s", err, tc.wantErr, output)
			}
			if tc.wantErr {
				return
			}
			calls := strings.Split(strings.TrimSpace(string(readFileAt(t, log))), "\n")
			if len(calls) != 4 {
				t.Fatalf("verified %d platform digests, want 4:\n%s", len(calls), strings.Join(calls, "\n"))
			}
			verified := make([]string, 0, len(calls))
			for _, call := range calls {
				verified = append(verified, filepath.Join(dir, strings.Fields(call)[2]))
			}
			slices.Sort(verified)
			slices.Sort(blobs)
			if !slices.Equal(verified, blobs) {
				t.Errorf("verified manifests %v, want each of %v exactly once", verified, blobs)
			}
			for _, call := range calls {
				for _, want := range []string{
					"attestation verify dist/candidate/",
					"--repo NVIDIA/aicr",
					"--signer-workflow NVIDIA/aicr/.github/workflows/check-operator.yaml",
					"--source-ref refs/tags/v9.9.9",
					"--source-digest " + checkResultsCommit,
					"--predicate-type " + testResultPredicate,
					"--deny-self-hosted-runners",
				} {
					if !strings.Contains(call, want) {
						t.Errorf("operator check results verification missing %q: %s", want, call)
					}
				}
			}
		})
	}
}
