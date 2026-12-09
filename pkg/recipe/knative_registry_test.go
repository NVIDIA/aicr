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
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/version"
	"aicr.run/recipes"
	"gopkg.in/yaml.v3"
)

const (
	knativeOperatorComponent = "knative-operator"
	knativeServingComponent  = "knative-serving"

	knativeServingValuesFile   = "components/knative-serving/values.yaml"
	knativeServingManifestFile = "components/knative-serving/manifests/knative-serving.yaml"

	// knativeServingNamespace is where Run:ai looks for the Serving controller
	// and config-features; the operator installs Serving into the
	// KnativeServing resource's namespace, which is the release namespace.
	knativeServingNamespace = "knative-serving"
)

// knativeBundledServing records, for each knative-operator chart pin, the
// Serving releases of that pin's minor line the operator image bundles. The
// operator installs only what it bundles, so a version outside this list
// leaves the KnativeServing resource unreconciled. Source: the directories
// under cmd/operator/kodata/knative-serving at tag knative-<pin> in
// github.com/knative/operator. Add an entry with every operator bump.
var knativeBundledServing = map[string][]string{
	"v1.23.1": {"1.23.0"},
}

// knativeServingJobs lists the generateName of each Job Serving 1.23.0 ships
// (4-serving-post-install-jobs.yaml under cmd/operator/kodata/knative-serving
// in github.com/knative/operator). The operator matches a spec.workloads entry
// to a Job by generateName, so the values file lists them with the trailing
// hyphen. Without them the Jobs get no system placement.
var knativeServingJobs = []string{
	"cleanup-serving-",
	"storage-version-migration-serving-",
}

// TestKnativeRegisteredAdoptedOnlyByRunaiInferenceOverlays keeps both Knative
// components installable from the registry and confines their componentRefs
// to runaiInferenceOverlays, with no mixin carrying them. Every other recipe
// stays opt-in: Serving refuses to start on a Kubernetes older than the
// inference bases admit, so an adopting overlay also raises that floor.
func TestKnativeRegisteredAdoptedOnlyByRunaiInferenceOverlays(t *testing.T) {
	t.Parallel()

	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry: %v", err)
	}

	operator := registry.Get(knativeOperatorComponent)
	if operator == nil {
		t.Fatal("knative-operator is missing from recipes/registry.yaml")
	}
	if operator.Helm.DefaultRepository == "" || operator.Helm.DefaultVersion == "" {
		t.Errorf("knative-operator must be a pinned Helm chart, got repository %q version %q",
			operator.Helm.DefaultRepository, operator.Helm.DefaultVersion)
	}
	if operator.OwnsCRDs {
		t.Error("knative-operator ownsCRDs must stay false: its CRDs use webhook conversion, which the ownsCRDs audit excludes")
	}

	serving := registry.Get(knativeServingComponent)
	if serving == nil {
		t.Fatal("knative-serving is missing from recipes/registry.yaml")
	}
	if serving.Helm.DefaultRepository != "" {
		t.Errorf("knative-serving defaultRepository = %q, want empty (manifest-only)", serving.Helm.DefaultRepository)
	}
	if serving.Helm.DefaultNamespace != knativeServingNamespace {
		t.Errorf("knative-serving defaultNamespace = %q, want %q (Run:ai looks for Serving there)",
			serving.Helm.DefaultNamespace, knativeServingNamespace)
	}
	if !slices.Contains(serving.ManifestFiles, knativeServingManifestFile) {
		t.Errorf("knative-serving manifestFiles = %v, want it to include %s", serving.ManifestFiles, knativeServingManifestFile)
	}

	for _, comp := range []*ComponentConfig{operator, serving} {
		want := "checks/" + comp.Name + "/health-check.yaml"
		if comp.HealthCheck.AssertFile != want {
			t.Errorf("%s assertFile = %q, want %q", comp.Name, comp.HealthCheck.AssertFile, want)
		}
		adopting := stockFilesReferencing(t, comp.Name)
		for _, path := range adopting {
			if strings.HasPrefix(path, "overlays/") && slices.Contains(runaiInferenceOverlays, path) {
				continue
			}
			t.Errorf("%s declares componentRef %s; only %v may", path, comp.Name, runaiInferenceOverlays)
		}
		for _, path := range runaiInferenceOverlays {
			if !slices.Contains(adopting, path) {
				t.Errorf("%s no longer declares componentRef %s; remove it from runaiInferenceOverlays", path, comp.Name)
			}
		}
	}
}

// TestKnativeServingVersionMatchesOperator keeps the Serving release the
// KnativeServing resource requests in step with the operator pin. The
// operator can install only the Serving releases its image bundles, so an
// operator bump that leaves this version behind eventually requests one the
// operator no longer carries, and a patch the operator never bundled, such
// as 1.23.99 against v1.23.1, is one it cannot install at all.
func TestKnativeServingVersionMatchesOperator(t *testing.T) {
	t.Parallel()

	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry: %v", err)
	}
	operator := registry.Get(knativeOperatorComponent)
	if operator == nil {
		t.Fatal("knative-operator is missing from recipes/registry.yaml")
	}

	values := readKnativeServingValues(t)
	version, ok := values["version"].(string)
	if !ok || version == "" {
		t.Fatalf("%s must set version as a string, got %v", knativeServingValuesFile, values["version"])
	}

	got := majorMinor(t, knativeServingValuesFile+" version", version)
	want := majorMinor(t, "knative-operator defaultVersion", operator.Helm.DefaultVersion)
	if got != want {
		t.Errorf("%s version %s is Serving %s, but knative-operator is pinned at %s (%s); bump them together",
			knativeServingValuesFile, version, got, operator.Helm.DefaultVersion, want)
	}

	bundled, ok := knativeBundledServing[operator.Helm.DefaultVersion]
	if !ok {
		t.Fatalf("knativeBundledServing has no entry for knative-operator %s; record the Serving releases that operator bundles",
			operator.Helm.DefaultVersion)
	}
	if !slices.Contains(bundled, version) {
		t.Errorf("%s version %s is not a Serving release knative-operator %s bundles (%s)",
			knativeServingValuesFile, version, operator.Helm.DefaultVersion, strings.Join(bundled, ", "))
	}
}

// TestKnativeDeclaredImagesMatchServingVersion keeps the Serving images that
// knative-serving's images.yaml declares for the release its values request
// read from that release. A source naming another release means the entry's
// key and its digests disagree.
func TestKnativeDeclaredImagesMatchServingVersion(t *testing.T) {
	t.Parallel()

	values := readKnativeServingValues(t)
	version, ok := values["version"].(string)
	if !ok || version == "" {
		t.Fatalf("%s must set version as a string", knativeServingValuesFile)
	}
	const declaredFile = "components/" + knativeServingComponent + "/" + bom.DeclaredImagesFile
	raw, err := recipes.FS.ReadFile(declaredFile)
	if err != nil {
		t.Fatalf("read %s: %v", declaredFile, err)
	}
	d, err := bom.ParseDeclaredImages(knativeServingComponent, raw)
	if err != nil {
		t.Fatalf("parse %s: %v", declaredFile, err)
	}
	entries, err := d.ValuesFor(func(p string) (any, bool) {
		v, ok := values[p]
		return v, ok
	})
	if err != nil {
		t.Fatalf("%s: %v", declaredFile, err)
	}
	prefixes := map[string]string{
		"Serving ": "Serving " + version + " manifest",
		"Kourier ": "Kourier " + majorMinor(t, knativeServingValuesFile+" version", version) + " manifest",
	}
	found := map[string]int{}
	for _, e := range entries {
		for _, i := range e.Launched {
			for prefix, want := range prefixes {
				if !strings.HasPrefix(i.Source, prefix) {
					continue
				}
				found[prefix]++
				if !strings.HasPrefix(i.Source, want) {
					t.Errorf("%s declares %s from %q for Serving %s. Re-read the images at that release",
						declaredFile, i.Image, i.Source, version)
				}
			}
		}
	}
	for prefix := range prefixes {
		if found[prefix] == 0 {
			t.Errorf("%s declares no %simages", declaredFile, prefix)
		}
	}
}

// TestKnativeServingHealthCheckMatchesValues keeps the health check's
// Deployment list equal to the Deployments the values file places, so a
// Deployment added to one is not forgotten in the other. The values file also
// places Serving's Jobs, which the health check does not assert; those
// entries are checked against knativeServingJobs.
func TestKnativeServingHealthCheckMatchesValues(t *testing.T) {
	t.Parallel()

	values := readKnativeServingValues(t)
	raw, ok := values["workloads"].([]any)
	if !ok || len(raw) == 0 {
		t.Fatalf("%s must list workloads", knativeServingValuesFile)
	}
	workloads := make([]string, 0, len(raw))
	for _, w := range raw {
		name, ok := w.(string)
		if !ok {
			t.Fatalf("%s workloads entry %v is not a string", knativeServingValuesFile, w)
		}
		workloads = append(workloads, name)
	}

	// A Job entry is a generateName, which ends in a hyphen. Every other
	// entry is a Deployment name.
	var deployments, jobs []string
	for _, name := range workloads {
		if strings.HasSuffix(name, "-") {
			jobs = append(jobs, name)
			continue
		}
		deployments = append(deployments, name)
	}

	asserted := healthCheckDeployments(t, "checks/knative-serving/health-check.yaml", knativeServingNamespace)
	slices.Sort(deployments)
	slices.Sort(asserted)
	if !slices.Equal(deployments, asserted) {
		t.Errorf("values workloads Deployments %v differ from the Deployments the health check asserts in %s %v",
			deployments, knativeServingNamespace, asserted)
	}

	slices.Sort(jobs)
	if !slices.Equal(jobs, knativeServingJobs) {
		t.Errorf("values workloads Jobs %v differ from the Jobs Serving ships %v; without an entry a Job gets no system placement",
			jobs, knativeServingJobs)
	}
}

func readKnativeServingValues(t *testing.T) map[string]any {
	t.Helper()

	raw, err := recipes.FS.ReadFile(knativeServingValuesFile)
	if err != nil {
		t.Fatalf("read %s: %v", knativeServingValuesFile, err)
	}
	var values map[string]any
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatalf("parse %s: %v", knativeServingValuesFile, err)
	}
	return values
}

// majorMinor returns "1.23" for "v1.23.1" or "1.23.0". It fails the test,
// naming source, when s does not parse.
func majorMinor(t *testing.T, source, s string) string {
	t.Helper()

	v, err := version.ParseVersion(s)
	if err != nil {
		t.Fatalf("%s %q is not a parseable version: %v", source, s, err)
	}
	v.Precision = 2
	return v.String()
}

// healthCheckDeployments returns the names of every Deployment the health
// check asserts in namespace.
func healthCheckDeployments(t *testing.T, assertFile, namespace string) []string {
	t.Helper()

	raw, err := recipes.FS.ReadFile(assertFile)
	if err != nil {
		t.Fatalf("read %s: %v", assertFile, err)
	}
	var test struct {
		Spec struct {
			Steps []struct {
				Try []struct {
					Assert struct {
						Resource struct {
							Kind     string `yaml:"kind"`
							Metadata struct {
								Name      string `yaml:"name"`
								Namespace string `yaml:"namespace"`
							} `yaml:"metadata"`
						} `yaml:"resource"`
					} `yaml:"assert"`
				} `yaml:"try"`
			} `yaml:"steps"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(raw, &test); err != nil {
		t.Fatalf("parse %s: %v", assertFile, err)
	}

	var names []string
	for _, step := range test.Spec.Steps {
		for _, try := range step.Try {
			res := try.Assert.Resource
			if res.Kind == "Deployment" && res.Metadata.Namespace == namespace {
				names = append(names, res.Metadata.Name)
			}
		}
	}
	return names
}
