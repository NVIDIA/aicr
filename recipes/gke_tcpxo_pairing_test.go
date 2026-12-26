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

package recipes

import (
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/manifest"
)

// Google ships the GPUDirect-TCPXO NCCL plugin installer and the workload-side
// tcpxo-daemon as a coupled release pair; running a mismatched pair is
// unsupported. This table is the in-repo record of that pairing, per Google's
// release notes:
//
//	https://github.com/GoogleCloudPlatform/container-engine-accelerators/blob/master/gpudirect-tcpxo/README.md
//
// A bump of either side must move both and update this table in the same
// change — that is the coupling this test exists to hold.
var gkeTCXOPluginToDaemonPair = map[string]string{
	"v1.0.15": "v1.0.21",
}

// gkeTCPXOPluginRepo is the only repository the installer may run the plugin
// from; tools/nvcre-closure rejects any other.
const gkeTCPXOPluginRepo = "us-docker.pkg.dev/gce-ai-infra/gpudirect-tcpxo/nccl-plugin-gpudirecttcpx-dev"

var gkeTCPXOInstallerImageRe = regexp.MustCompile(`^` + regexp.QuoteMeta(gkeTCPXOPluginRepo) +
	`:(v[0-9]+\.[0-9]+\.[0-9]+)(?:@sha256:[0-9a-f]{64})?$`)

// The tag capture is boundary-delimited so a pre-release suffix cannot match
// as its stable prefix (v1.0.21-rc1 must not read as v1.0.21): an
// unrecognized tag shape produces no match, which the callers report.
var gkeTCXODaemonImageRe = regexp.MustCompile(`tcpgpudmarxd-dev:(v[0-9]+\.[0-9]+\.[0-9]+)(?:[@\s"']|$)`)

func pluginTagFromInstaller(t *testing.T) string {
	t.Helper()
	data, err := fs.ReadFile(FS, "components/gke-nccl-tcpxo/manifests/nccl-tcpxo-installer.yaml")
	if err != nil {
		t.Fatalf("read installer manifest: %v", err)
	}
	// The containers are read from a render with empty values, while the
	// bundler renders with real ones, so the installer must hold no template
	// action, even inside a YAML comment, for the two renders to agree.
	shape, err := manifest.TemplateShape("installer manifest", data)
	if err != nil {
		t.Fatalf("parse installer manifest template: %v", err)
	}
	if len(shape.Nodes) > 0 {
		t.Fatalf("installer manifest has template actions %q; this guard renders it with no values, so the plugin it reads might not be the one the bundle deploys", shape.Nodes)
	}
	// Read the containers the bundler renders, where template comments and
	// their trim markers apply.
	data, err = manifest.Render(data, manifest.RenderInput{
		ComponentName: "gke-nccl-tcpxo", Namespace: "kube-system", ChartName: "gke-nccl-tcpxo", ChartVersion: "0.0.0",
		Values: map[string]any{},
	})
	if err != nil {
		t.Fatalf("render installer manifest: %v", err)
	}
	// Only an image a container runs is deployed; a reference in a comment or
	// an annotation must not stand in for it.
	var tags []string
	for _, img := range containerImages(t, "installer manifest", data) {
		if !strings.Contains(img, "nccl-plugin-gpudirecttcpx-dev") {
			continue
		}
		// The generator accepts only Google's repository and a release tag,
		// optionally digest-pinned, as the whole value, so this check does too.
		m := gkeTCPXOInstallerImageRe.FindStringSubmatch(img)
		if m == nil {
			t.Fatalf("installer container runs %q, want %s:vMAJOR.MINOR.PATCH, optionally @sha256:<64 hex>",
				img, gkeTCPXOPluginRepo)
		}
		tags = append(tags, m[1])
	}
	if len(tags) == 0 {
		t.Fatal("no installer container runs an nccl-plugin-gpudirecttcpx-dev image with a release tag")
	}
	for _, tag := range tags[1:] {
		if tag != tags[0] {
			t.Fatalf("installer containers run plugin %s and %s; it must ship one release", tags[0], tag)
		}
	}
	return tags[0]
}

// containerImages returns the image of every container, init container and
// ephemeral container in the YAML documents of data (manifest.ContainerImages).
func containerImages(t *testing.T, label string, data []byte) []string {
	t.Helper()
	images, err := manifest.ContainerImages(data)
	if err != nil {
		t.Fatalf("parse %s: %v", label, err)
	}
	return images
}

func daemonTagFrom(t *testing.T, label string, data []byte) string {
	t.Helper()
	match := gkeTCXODaemonImageRe.FindSubmatch(data)
	if match == nil {
		t.Fatalf("%s carries no tcpgpudmarxd-dev image tag", label)
	}
	return string(match[1])
}

// TestGKETCPXODaemonPluginPairing asserts every workload-side tcpxo-daemon pin
// in the repo matches the documented pair of the plugin the installer ships.
// Without it the coupling is a comment and drifts — the validator pinned
// v1.0.20 against a plugin that pairs with v1.0.21 until #2379 corrected it.
func TestGKETCPXODaemonPluginPairing(t *testing.T) {
	pluginTag := pluginTagFromInstaller(t)
	wantDaemon, known := gkeTCXOPluginToDaemonPair[pluginTag]
	if !known {
		t.Fatalf("installer ships plugin %s, which has no entry in the pairing table; "+
			"add the documented pair from Google's release notes", pluginTag)
	}

	// The shipped runtime's daemon pin.
	runtimeData, err := fs.ReadFile(FS,
		"components/kubeflow-trainer/manifests/torch-distributed-tcpxo-cluster-training-runtime.yaml")
	if err != nil {
		t.Fatalf("read torch-distributed-tcpxo manifest: %v", err)
	}
	if got := daemonTagFrom(t, "torch-distributed-tcpxo manifest", runtimeData); got != wantDaemon {
		t.Errorf("torch-distributed-tcpxo daemon pin = %s, want %s (pairs with plugin %s)",
			got, wantDaemon, pluginTag)
	}

	// The validator's testdata runtime and the demo workload — outside the
	// recipes embed, so read from the module tree. Go tests run with the
	// package directory as CWD.
	for _, site := range []struct {
		label string
		path  string
	}{
		{"validator testdata runtime", "../validators/performance/testdata/h100/gke/runtime.yaml"},
		{"demo workload", "../demos/workloads/training/gke-nccl-test-tcpxo.yaml"},
	} {
		data, err := os.ReadFile(site.path)
		if err != nil {
			t.Fatalf("read %s: %v", site.label, err)
		}
		if site.label == "demo workload" {
			// Every container running the plugin, each checked on its own, so an
			// untagged or pre-release reference cannot hide behind a matching
			// tag on another.
			var plugins int
			for _, img := range containerImages(t, site.label, data) {
				if !strings.Contains(img, "nccl-plugin-gpudirecttcpx-dev") {
					continue
				}
				plugins++
				ref, _, _ := strings.Cut(img, "@")
				if want := "nccl-plugin-gpudirecttcpx-dev:" + pluginTag; !strings.HasSuffix(ref, "/"+want) {
					t.Errorf("%s plugin container runs %s, want %s from the installer", site.label, img, want)
				}
			}
			if plugins == 0 {
				t.Errorf("%s has no container running nccl-plugin-gpudirecttcpx-dev", site.label)
			}
		}
		// Every container running the daemon, each checked on its own, so an
		// untagged or pre-release reference cannot hide behind another.
		var daemons int
		for _, img := range containerImages(t, site.label, data) {
			if !strings.Contains(img, "tcpgpudmarxd-dev") {
				continue
			}
			daemons++
			ref, _, _ := strings.Cut(img, "@")
			if want := "tcpgpudmarxd-dev:" + wantDaemon; !strings.HasSuffix(ref, "/"+want) {
				t.Errorf("%s daemon container runs %s, want %s (pairs with plugin %s)",
					site.label, img, want, pluginTag)
			}
		}
		if daemons == 0 {
			// A TCPXO workload without the daemon is a defect, not an absence of
			// evidence; report it rather than skipping the site silently.
			t.Errorf("%s has no container running tcpgpudmarxd-dev", site.label)
		}
	}
}

// tcpxoRuntimeShape is the template shape of the torch-distributed-tcpxo
// runtime manifest that was checked to leave every container image fixed. Keep
// it in step with gatedPinFiles in tools/nvcre-closure.
var tcpxoRuntimeShape = []string{
	`{{$kft := index .Values "kubeflow-trainer"}}`,
	"range $kft.tcpxoInterfaces", "{{.interfaceName}}", "{{.network}}", manifest.ShapeEnd,
	"with $kft.acceleratedNodeSelector", "{{toYaml . | nindent 20}}", manifest.ShapeEnd,
	"with $kft.acceleratedTolerations", "{{toYaml . | nindent 20}}", manifest.ShapeEnd,
}

// templateImageProblems reports each way the manifest template data could
// choose an image that a render with empty values does not show: text inside a
// control node or an action that mentions an image, or a shape other than want,
// which also catches an action spliced into a key or a value.
func templateImageProblems(data []byte, want []string) []string {
	shape, err := manifest.TemplateShape("torch-distributed-tcpxo runtime manifest", data)
	if err != nil {
		return []string{err.Error()}
	}
	var problems []string
	for _, text := range shape.ControlText {
		if strings.Contains(strings.ToLower(text), "image") {
			problems = append(problems, fmt.Sprintf("sets an image inside a template branch: %q", text))
		}
	}
	for _, node := range shape.Nodes {
		if strings.Contains(strings.ToLower(node), "image") {
			problems = append(problems, "has a template action that mentions an image: "+node)
		}
	}
	if !slices.Equal(shape.Nodes, want) {
		problems = append(problems, fmt.Sprintf("template shape changed to %q; check the change cannot alter "+
			"which image a container runs, then update tcpxoRuntimeShape and gatedPinFiles", shape.Nodes))
	}
	return problems
}

func TestTemplateImageProblems(t *testing.T) {
	tests := []struct {
		name  string
		body  string
		shape []string
		want  string
	}{
		{"plain image after a closed branch", "{{- with .Values.x }}\nenv: []\n{{- end }}\nimage: a:v1", []string{"with .Values.x", "end"}, ""},
		{"image in a with branch", "{{- with .Values.x }}\nimage: {{ . }}\n{{- else }}\nimage: a:v1\n{{- end }}", []string{"with .Values.x", "{{.}}", "else", "end"}, "inside a template branch"},
		{"image chosen by the chart version", "{{- if eq .Chart.Version \"2.2.0\" }}\nimage: b:v1\n{{- end }}", []string{`if eq .Chart.Version "2.2.0"`, "end"}, "inside a template branch"},
		{"action mentioning an image", "image: {{ .Values.image }}", []string{"{{.Values.image}}"}, "mentions an image"},
		{"action spliced into the key", `ima{{ "ge" }}: b:v1`, nil, "template shape changed"},
		{"unbalanced end", "{{- end }}\nimage: b:v1", nil, "parse manifest template"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := templateImageProblems([]byte(tt.body), tt.shape)
			if tt.want == "" {
				if len(got) > 0 {
					t.Errorf("templateImageProblems = %q, want none", got)
				}
				return
			}
			if !slices.ContainsFunc(got, func(p string) bool { return strings.Contains(p, tt.want) }) {
				t.Errorf("templateImageProblems = %q, want a problem containing %q", got, tt.want)
			}
		})
	}
}

// TestGKETCPXOClosureMatchesInstaller holds the committed gcp NVCRE closure to
// the TCPXO plugin the installer ships. nvcre-closure-check runs in no CI job,
// so without this a plugin or daemon bump that skipped `make nvcre-closure`
// would leave the closure describing the previous pair.
func TestGKETCPXOClosureMatchesInstaller(t *testing.T) {
	pluginTag := pluginTagFromInstaller(t)
	wantDaemon, known := gkeTCXOPluginToDaemonPair[pluginTag]
	if !known {
		t.Fatalf("installer ships plugin %s, which has no entry in the pairing table", pluginTag)
	}

	data, err := fs.ReadFile(FS, "components/nvcre/workload-images-gcp.yaml")
	if err != nil {
		t.Fatalf("read gcp closure: %v", err)
	}
	var closure struct {
		TCPXOPluginVersion string `yaml:"tcpxoPluginVersion"`
		Images             []struct {
			Image  string `yaml:"image"`
			Digest string `yaml:"digest"`
		} `yaml:"images"`
	}
	if err = yaml.Unmarshal(data, &closure); err != nil {
		t.Fatalf("parse gcp closure: %v", err)
	}
	if closure.TCPXOPluginVersion != pluginTag {
		t.Errorf("gcp closure tcpxoPluginVersion = %q, want the installer's %s; run make nvcre-closure",
			closure.TCPXOPluginVersion, pluginTag)
	}

	runtimeData, err := fs.ReadFile(FS,
		"components/kubeflow-trainer/manifests/torch-distributed-tcpxo-cluster-training-runtime.yaml")
	if err != nil {
		t.Fatalf("read torch-distributed-tcpxo manifest: %v", err)
	}
	for _, problem := range templateImageProblems(runtimeData, tcpxoRuntimeShape) {
		t.Errorf("torch-distributed-tcpxo manifest %s", problem)
	}
	// Only an image a container of the rendered runtime runs counts, so a
	// stale pin in a comment or an annotation cannot satisfy the check.
	rendered, err := manifest.Render(runtimeData, manifest.RenderInput{
		ComponentName: "kubeflow-trainer", Namespace: "kubeflow", ChartName: "kubeflow-trainer", ChartVersion: "2.2.0",
		Values: map[string]any{},
	})
	if err != nil {
		t.Fatalf("render torch-distributed-tcpxo manifest: %v", err)
	}
	runs := containerImages(t, "rendered torch-distributed-tcpxo manifest", rendered)

	var daemons int
	var gated []string
	for _, img := range closure.Images {
		if !strings.Contains(img.Image, "/gce-ai-infra/") {
			continue
		}
		gated = append(gated, img.Image+"@"+img.Digest)
		if !slices.Contains(runs, img.Image+"@"+img.Digest) {
			t.Errorf("gcp closure records %s@%s, which no torch-distributed-tcpxo container runs",
				img.Image, img.Digest)
		}
		if !strings.Contains(img.Image, "tcpgpudmarxd-dev:") {
			continue
		}
		daemons++
		if got := daemonTagFrom(t, "gcp closure", []byte(img.Image)); got != wantDaemon {
			t.Errorf("gcp closure daemon = %s, want %s (pairs with plugin %s)", got, wantDaemon, pluginTag)
		}
	}
	if daemons != 1 {
		t.Errorf("gcp closure holds %d tcpgpudmarxd-dev images, want 1", daemons)
	}
	// Every gated container runs a pin the closure records, as the generator
	// requires, so a second pin added to the runtime fails here too.
	for _, img := range runs {
		if strings.Contains(img, "/gce-ai-infra/") && !slices.Contains(gated, img) {
			t.Errorf("a torch-distributed-tcpxo container runs %s, which the gcp closure does not record", img)
		}
	}
}

// gkeTCPXOProfileWorkloadImage is the NCCL and training images NVCRE's TCPXO
// profile renders for each plugin release AICR has shipped, per upstream
// pkg/catalog/tcpxo.go.
var gkeTCPXOProfileWorkloadImage = map[string]struct{ nccl, training string }{
	"v1.0.15": {nccl: "nvcr.io/nvidia/pytorch:25.06-py3", training: "nvcr.io/nvidia/pytorch:25.06-py3"},
}

var (
	closureCommitRe = regexp.MustCompile(`^[0-9a-f]{40}$`)
	closureDigestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// TestGKETCPXOClosureHoldsProfileImages checks the content of the committed gcp
// NVCRE closure, not only its format: it must hold the images the profile of
// the installer's plugin release renders, for the scope AICR certifies.
func TestGKETCPXOClosureHoldsProfileImages(t *testing.T) {
	pluginTag := pluginTagFromInstaller(t)
	wantWorkload, ok := gkeTCPXOProfileWorkloadImage[pluginTag]
	if !ok {
		t.Fatalf("installer ships plugin %s, which has no entry in gkeTCPXOProfileWorkloadImage", pluginTag)
	}
	wantDaemon := "us-docker.pkg.dev/gce-ai-infra/gpudirect-tcpxo/tcpgpudmarxd-dev:" + gkeTCXOPluginToDaemonPair[pluginTag]

	data, err := fs.ReadFile(FS, "components/nvcre/workload-images-gcp.yaml")
	if err != nil {
		t.Fatalf("read gcp closure: %v", err)
	}
	var closure struct {
		Platform      string   `yaml:"platform"`
		Architecture  string   `yaml:"gpuArchitecture"`
		Entries       []string `yaml:"entries"`
		SourceVersion string   `yaml:"sourceVersion"`
		SourceCommit  string   `yaml:"sourceCommit"`
		Images        []struct {
			Image  string `yaml:"image"`
			Digest string `yaml:"digest"`
		} `yaml:"images"`
		RuntimeFetches []struct {
			URL string `yaml:"url"`
			Ref string `yaml:"ref"`
		} `yaml:"runtimeFetches"`
	}
	if err = yaml.Unmarshal(data, &closure); err != nil {
		t.Fatalf("parse gcp closure: %v", err)
	}

	regData, err := fs.ReadFile(FS, "registry.yaml")
	if err != nil {
		t.Fatalf("read registry: %v", err)
	}
	var reg struct {
		Components []struct {
			Name string `yaml:"name"`
			Helm struct {
				DefaultVersion string `yaml:"defaultVersion"`
			} `yaml:"helm"`
		} `yaml:"components"`
	}
	if err = yaml.Unmarshal(regData, &reg); err != nil {
		t.Fatalf("parse registry: %v", err)
	}
	var nvcrePin string
	for _, c := range reg.Components {
		if c.Name == "nvcre" {
			nvcrePin = c.Helm.DefaultVersion
		}
	}

	if closure.Platform != "gcp" || closure.Architecture != "h100" {
		t.Errorf("target = %s x %s, want gcp x h100", closure.Platform, closure.Architecture)
	}
	if want := []string{"communication/nccl-all-reduce", "training/nemotron5-8b"}; !slices.Equal(closure.Entries, want) {
		t.Errorf("entries = %v, want %v", closure.Entries, want)
	}
	if closure.SourceVersion == "" || closure.SourceVersion != nvcrePin {
		t.Errorf("sourceVersion = %q, want the registry's nvcre pin %q", closure.SourceVersion, nvcrePin)
	}
	if !closureCommitRe.MatchString(closure.SourceCommit) {
		t.Errorf("sourceCommit %q is not a full commit id", closure.SourceCommit)
	}
	if len(closure.RuntimeFetches) != 1 || closure.RuntimeFetches[0].URL != "https://github.com/NVIDIA/Megatron-LM.git" {
		t.Errorf("runtimeFetches = %+v, want the training entry's Megatron-LM clone", closure.RuntimeFetches)
	}

	images := make([]string, 0, len(closure.Images))
	for _, img := range closure.Images {
		images = append(images, img.Image)
		if !closureDigestRe.MatchString(img.Digest) {
			t.Errorf("%s digest %q is not a sha256 digest", img.Image, img.Digest)
		}
		if strings.Contains(img.Image, "nccl-plugin-gpudirecttcpx-dev") {
			t.Errorf("gcp closure lists the plugin installer %s, which mirror discovery and the BOM already cover", img.Image)
		}
	}
	base, ok := nvcreBaseWorkloadImages[nvcrePin]
	if !ok {
		t.Fatalf("nvcreBaseWorkloadImages has no entry for the registry's nvcre pin %s; add the images its "+
			"nccl-all-reduce and nemotron5-8b base blocks name", nvcrePin)
	}
	want := append([]string{wantWorkload.nccl, wantWorkload.training, wantDaemon}, base...)
	slices.Sort(want)
	want = slices.Compact(want)
	slices.Sort(images)
	if !slices.Equal(images, want) {
		t.Errorf("gcp closure images = %v, want exactly %v (profile images, daemon and base images)", images, want)
	}
}

// nvcreBaseWorkloadImages is the images the base blocks of the certified
// entries (communication/nccl-all-reduce, training/nemotron5-8b) name at each
// NVCRE release, before the gcp override replaces them; every closure is a
// union, so the gcp one lists them too.
var nvcreBaseWorkloadImages = map[string][]string{
	"v0.16.0": {"nvcr.io/nvidia/pytorch:25.08-py3", "nvcr.io/nvidia/pytorch:26.01-py3"},
}

// TestTCPXORuntimeRendersRecordedMapping proves the recipe-recorded interface
// mapping is what lands in the rendered annotation — in order, behind the
// fixed eth0 → default entry — and that the fabric wiring the runtime
// promises is actually present in the output.
func TestTCPXORuntimeRendersRecordedMapping(t *testing.T) {
	content, err := fs.ReadFile(FS,
		"components/kubeflow-trainer/manifests/torch-distributed-tcpxo-cluster-training-runtime.yaml")
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}

	interfaces := make([]any, 0, 8)
	networks := []string{"gpu-nic-0", "gpu-nic-1", "gpu-nic-2", "gpu-nic-3",
		"gpu-nic-4", "gpu-nic-5", "gpu-nic-6", "gpu-nic-7"}
	for i, network := range networks {
		interfaces = append(interfaces, map[string]any{
			"interfaceName": fmt.Sprintf("eth%d", i+1),
			"network":       network,
		})
	}

	rendered, err := manifest.Render(content, manifest.RenderInput{
		ComponentName: "kubeflow-trainer",
		Namespace:     "kubeflow",
		ChartName:     "kubeflow-trainer",
		ChartVersion:  "2.2.0",
		Values: map[string]any{
			"tcpxoInterfaces": interfaces,
		},
	})
	if err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	out := string(rendered)

	wantAnnotation := `networking.gke.io/interfaces: '[{"interfaceName":"eth0","network":"default"}`
	for i, network := range networks {
		iface := fmt.Sprintf("eth%d", i+1)
		wantAnnotation += `,{"interfaceName":"` + iface + `","network":"` + network + `"}`
	}
	wantAnnotation += `]'`
	if !strings.Contains(out, wantAnnotation) {
		t.Errorf("rendered manifest missing ordered interfaces annotation\nwant: %s", wantAnnotation)
	}

	for _, want := range []string{
		"name: torch-distributed-tcpxo",
		"trainer.kubeflow.org/framework: torch",
		"numNodes: 2",
		"devices.gke.io/container.tcpxo-daemon:",
		"networking.gke.io/default-interface: eth0",
		"name: tcpxo-daemon",
		"tcpgpudmarxd-dev:v1.0.21",
		"restartPolicy: Always",
		"NET_ADMIN", "NET_BIND_SERVICE", "IPC_LOCK",
		"NCCL_FASTRAK_IFNAME",
		"/dev/aperture_devices",
		"nvidia.com/gpu",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered manifest missing %q", want)
		}
	}
	if strings.Contains(out, "{{") {
		t.Error("rendered manifest contains unresolved template actions")
	}
}

// TestTCPXORuntimeFailsVisibleWithoutMapping pins the deliberate no-guard
// contract: with the mapping absent the annotation renders visibly
// incomplete (eth0 only) rather than silently omitting the interfaces block —
// the Go gates (recipe generation fail-closed, bundle ownership) are the
// enforcement, and a template that hides the omission would mask their
// bypass. See issue #2296.
func TestTCPXORuntimeFailsVisibleWithoutMapping(t *testing.T) {
	content, err := fs.ReadFile(FS,
		"components/kubeflow-trainer/manifests/torch-distributed-tcpxo-cluster-training-runtime.yaml")
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	rendered, err := manifest.Render(content, manifest.RenderInput{
		ComponentName: "kubeflow-trainer",
		Namespace:     "kubeflow",
		ChartName:     "kubeflow-trainer",
		ChartVersion:  "2.2.0",
		Values:        map[string]any{},
	})
	if err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	out := string(rendered)
	if !strings.Contains(out, `networking.gke.io/interfaces: '[{"interfaceName":"eth0","network":"default"}]'`) {
		t.Error("without the mapping the annotation should render eth0-only (visibly broken), not be omitted")
	}
}

// TestTCPIXOTagRegexBoundary pins the boundary-delimited tag capture: a
// pre-release suffix must not read as the stable release it starts with.
func TestTCPXOTagRegexBoundary(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		content string
		wantTag string
		wantAny bool
	}{
		{name: "plain tag", content: "image: x/tcpgpudmarxd-dev:v1.0.21", wantTag: "v1.0.21", wantAny: true},
		{name: "digest pinned", content: `image: "x/tcpgpudmarxd-dev:v1.0.21@sha256:abc"`, wantTag: "v1.0.21", wantAny: true},
		{name: "newline terminated", content: "image: x/tcpgpudmarxd-dev:v1.0.21\n", wantTag: "v1.0.21", wantAny: true},
		{name: "pre-release suffix does not match", content: "image: x/tcpgpudmarxd-dev:v1.0.21-rc1", wantAny: false},
		{name: "longer patch train does not prefix-match", content: "image: x/tcpgpudmarxd-dev:v1.0.219", wantTag: "v1.0.219", wantAny: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			match := gkeTCXODaemonImageRe.FindStringSubmatch(tt.content)
			if !tt.wantAny {
				if match != nil {
					t.Errorf("matched %v for %q, want no match", match, tt.content)
				}
				return
			}
			if match == nil || match[1] != tt.wantTag {
				t.Errorf("match = %v, want tag %q", match, tt.wantTag)
			}
		})
	}
}
