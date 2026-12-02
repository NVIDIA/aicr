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

package resolver

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"

	v1alpha1 "aicr.run/api/operator/v1alpha1"
	"aicr.run/pkg/operator/aicrjob"
	"aicr.run/pkg/operator/engine/argocd"
	operrors "aicr.run/pkg/operator/errors"
	"aicr.run/pkg/operator/plan"
	"aicr.run/pkg/operator/registry"
	"aicr.run/pkg/operator/registry/registrytest"
)

const uid = "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"

func spec() *v1alpha1.ClusterRuntimeSpec {
	return &v1alpha1.ClusterRuntimeSpec{
		Intent: "training", Platform: "kubeflow",
		Criteria: &v1alpha1.DeclaredCriteria{Service: "eks", Accelerator: "h100", OS: "ubuntu"},
		Placement: v1alpha1.Placement{
			System: v1alpha1.NodeGroupPlacement{NodeSelector: map[string]v1alpha1.LabelValue{"pool": "system", "a": "b"}},
			Accelerated: v1alpha1.NodeGroupPlacement{
				NodeSelector: map[string]v1alpha1.LabelValue{"pool": "gpu"},
				Tolerations: []corev1.Toleration{
					{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
					{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoExecute},
					{Operator: corev1.TolerationOpExists},
				},
			},
		},
		Overrides: []v1alpha1.Override{
			{Component: "gpu-operator", Path: "dcgmExporter.enabled", Value: apiextensionsv1.JSON{Raw: []byte(` false `)}},
			{Component: "nvsentinel", Path: "enabled", Value: apiextensionsv1.JSON{Raw: []byte(`false`)}},
			{Component: "gpu-operator", Path: "driver.env", Value: apiextensionsv1.JSON{Raw: []byte(`[ {"name": "A"} ]`)}},
		},
	}
}

func TestRecipeArgs(t *testing.T) {
	t.Parallel()
	s := spec()
	s.Profile = "gpu=dense"
	got := RecipeArgs(s, map[string]string{"service": "kind", "os": "amazonlinux"}, "cm://aicr-jobs/aicr-recipe-r1-snapshot", "cm://aicr-jobs/out")
	want := []string{"--snapshot", "cm://aicr-jobs/aicr-recipe-r1-snapshot", "--intent", "training", "--platform", "kubeflow",
		"--profile", "gpu=dense", "--service", "eks", "--accelerator", "h100", "--os", "ubuntu", "--format", "json",
		"--output", "cm://aicr-jobs/out"}
	if !slices.Equal(got, want) {
		t.Fatalf("RecipeArgs() = %v\nwant %v", got, want)
	}
	if got := RecipeArgs(&v1alpha1.ClusterRuntimeSpec{Intent: "inference"}, nil, "", "cm://x/y"); len(got) != 6 {
		t.Fatalf("minimal RecipeArgs() = %v", got)
	}
	// Without declared criteria, the snapshot's dimensions are stated.
	derived := RecipeArgs(&v1alpha1.ClusterRuntimeSpec{Intent: "training", Criteria: &v1alpha1.DeclaredCriteria{Accelerator: "h100"}},
		map[string]string{"service": "eks", "accelerator": "", "os": "amazonlinux"}, "cm://s", "cm://x/y")
	if want := "--snapshot cm://s --intent training --service eks --accelerator h100 --os amazonlinux"; !strings.HasPrefix(strings.Join(derived, " "), want) {
		t.Fatalf("derived RecipeArgs() = %v", derived)
	}
	// The TCPXO mapping reaches AICR in the administrator's pair order.
	gke := &v1alpha1.ClusterRuntimeSpec{Intent: "training", Configuration: &v1alpha1.RecipeConfiguration{
		GKE: &v1alpha1.GKEConfiguration{TCPXOInterfaces: []v1alpha1.NetworkInterfaceMapping{
			{InterfaceName: "eth2", Network: "c-gpu-nic-1"}, {InterfaceName: "eth1", Network: "c-gpu-nic-0"},
		}},
	}}
	if got, want := strings.Join(RecipeArgs(gke, nil, "", "cm://x/y"), " "),
		"--intent training --gke-tcpxo-interfaces eth2=c-gpu-nic-1,eth1=c-gpu-nic-0 --format json --output cm://x/y"; got != want {
		t.Fatalf("GKE RecipeArgs() = %s\nwant %s", got, want)
	}
	if got := RecipeArgs(&v1alpha1.ClusterRuntimeSpec{Intent: "training", Configuration: &v1alpha1.RecipeConfiguration{}}, nil, "", "cm://x/y"); slices.Contains(got, "--gke-tcpxo-interfaces") {
		t.Fatalf("empty configuration RecipeArgs() = %v", got)
	}
}

func TestRenderArgs(t *testing.T) {
	t.Parallel()
	got, err := RenderArgs(spec(), "cm://aicr-jobs/r", "oci://reg/bundles/cluster:run-x", true)
	if err != nil {
		t.Fatalf("RenderArgs() = %v", err)
	}
	want := []string{"--recipe", "cm://aicr-jobs/r", "--deployer", "helm", "--readiness-hooks",
		"--system-node-selector", "a=b", "--system-node-selector", "pool=system",
		"--accelerated-node-selector", "pool=gpu",
		"--accelerated-node-toleration", "nvidia.com/gpu:NoSchedule",
		"--accelerated-node-toleration", "dedicated=gpu:NoExecute",
		"--accelerated-node-toleration", "*",
		"--set-json", "gpu-operator:dcgmExporter.enabled=false",
		"--set", "nvsentinel:enabled=false",
		"--set-json", `gpu-operator:driver.env=[{"name":"A"}]`,
		"--output", "oci://reg/bundles/cluster:run-x", "--plain-http"}
	if !slices.Equal(got, want) {
		t.Fatalf("RenderArgs() = %v\nwant %v", got, want)
	}
	// The plan records the flags between the recipe and the output.
	flags, err := RenderFlags(spec())
	if err != nil || !slices.Equal(flags, want[2:len(want)-3]) {
		t.Fatalf("RenderFlags() = %v, %v\nwant %v", flags, err, want[2:len(want)-3])
	}
}

func TestSnapshotArgs(t *testing.T) {
	t.Parallel()
	args, err := SnapshotArgs(&spec().Placement, "aicr-discovery", "aicr-snapshot-agent", "ghcr.io/nvidia/aicr@sha256:x", "cpu=250m",
		"cm://aicr-discovery/aicr-snapshot-r1")
	if err != nil {
		t.Fatal(err)
	}
	want := "--namespace aicr-discovery --service-account-name aicr-snapshot-agent --image ghcr.io/nvidia/aicr@sha256:x " +
		"--node-selector pool=gpu --toleration nvidia.com/gpu:NoSchedule --toleration dedicated=gpu:NoExecute --toleration * " +
		"--requests cpu=250m --timeout 10m0s --format json --output cm://aicr-discovery/aicr-snapshot-r1"
	if got := strings.Join(args, " "); got != want {
		t.Fatalf("SnapshotArgs() =\n%s\nwant\n%s", got, want)
	}
	bad := spec()
	bad.Placement.Accelerated.Tolerations = []corev1.Toleration{{Key: "k", Effect: corev1.TaintEffectNoExecute, TolerationSeconds: ptr.To(int64(5))}}
	if _, err = SnapshotArgs(&bad.Placement, "ns", "sa", "img", "", "cm://ns/x"); operrors.ReasonOf(err) != ReasonInvalidPlacement {
		t.Fatalf("SnapshotArgs(tolerationSeconds) = %v", err)
	}
}

func TestRenderArgsRejects(t *testing.T) {
	t.Parallel()
	tolerations := map[string]corev1.Toleration{
		"seconds":           {Key: "k", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: ptr.To[int64](5)},
		"no effect":         {Key: "k", Operator: corev1.TolerationOpExists},
		"exists with value": {Key: "k", Value: "v", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
		"equal no value":    {Key: "k", Operator: corev1.TolerationOpEqual, Effect: corev1.TaintEffectNoSchedule},
	}
	for name, tol := range tolerations {
		s := spec()
		s.Placement.System.Tolerations = []corev1.Toleration{tol}
		_, err := RenderArgs(s, "r", "o", false)
		if operrors.CodeOf(err) != operrors.ErrCodeInvalidRequest || !strings.Contains(err.Error(), "placement.system") {
			t.Errorf("%s: RenderArgs() = %v", name, err)
		}
	}
	overrides := map[string]v1alpha1.Override{
		"not JSON":       {Component: "c", Path: "p", Value: apiextensionsv1.JSON{Raw: []byte(`{`)}},
		"empty":          {Component: "c", Path: "p"},
		"too large":      {Component: "c", Path: "p", Value: apiextensionsv1.JSON{Raw: []byte(`"` + strings.Repeat("x", MaxOverrideValueBytes) + `"`)}},
		"toggle string":  {Component: "c", Path: "enabled", Value: apiextensionsv1.JSON{Raw: []byte(`"no"`)}},
		"toggle missing": {Component: "c", Path: "enabled", Value: apiextensionsv1.JSON{Raw: []byte(`null`)}},
	}
	for name, o := range overrides {
		s := spec()
		s.Overrides = []v1alpha1.Override{o}
		if _, err := RenderArgs(s, "r", "o", false); operrors.CodeOf(err) != operrors.ErrCodeInvalidRequest {
			t.Errorf("%s: RenderArgs() = %v, want INVALID_REQUEST", name, err)
		}
	}
}

func TestInputsDigest(t *testing.T) {
	t.Parallel()
	rt := &v1alpha1.ClusterRuntime{Spec: *spec()}
	rt.UID = uid
	in := NewInputs(rt, "img@sha256:1", "v1.0.0", "dev", plan.EngineArgoCD, "argocd.v1", "oci://reg/x")
	d1, err := in.Digest()
	if err != nil || len(ShortDigest(d1)) != 16 {
		t.Fatalf("Digest() = %s, %v", d1, err)
	}
	rt.Spec.Overrides[0].Value = apiextensionsv1.JSON{Raw: []byte(`true`)}
	d2, _ := NewInputs(rt, "img@sha256:1", "v1.0.0", "dev", plan.EngineArgoCD, "argocd.v1", "oci://reg/x").Digest()
	if d1 == d2 {
		t.Fatal("an override change kept the inputDigest")
	}
	d3, _ := NewInputs(rt, "img@sha256:2", "v1.0.0", "dev", plan.EngineArgoCD, "argocd.v1", "oci://reg/x").Digest()
	if d3 == d2 {
		t.Fatal("an AICR image change kept the inputDigest")
	}
	// An unset configuration is absent from the inputs, so runtimes from
	// before the field keep their inputDigest; setting one resolves again.
	if data, _ := json.Marshal(NewInputs(rt, "img@sha256:2", "v1.0.0", "dev", plan.EngineArgoCD, "argocd.v1", "oci://reg/x")); strings.Contains(string(data), "configuration") {
		t.Fatalf("unset configuration encoded: %s", data)
	}
	rt.Spec.Configuration = &v1alpha1.RecipeConfiguration{GKE: &v1alpha1.GKEConfiguration{
		TCPXOInterfaces: []v1alpha1.NetworkInterfaceMapping{{InterfaceName: "eth1", Network: "c-gpu-nic-0"}},
	}}
	if d4, _ := NewInputs(rt, "img@sha256:2", "v1.0.0", "dev", plan.EngineArgoCD, "argocd.v1", "oci://reg/x").Digest(); d4 == d3 {
		t.Fatal("a configuration change kept the inputDigest")
	}
}

func TestReleaseValuesMergeLikeHelm(t *testing.T) {
	t.Parallel()
	got, err := releaseValues(map[string][]byte{
		"values.yaml":         []byte("# Generated by AICR\n---\na:\n  b: 1\n  c: [1, 2]\nkeep: x\ndrop: y\n"),
		"cluster-values.yaml": []byte("---\na:\n  b: 2\n  c: [3]\ndrop: null\nnew: {n: true}\n"),
	})
	if err != nil {
		t.Fatalf("releaseValues() = %v", err)
	}
	want := `{"a":{"b":2,"c":[3]},"drop":null,"keep":"x","new":{"n":true}}`
	if string(got) != want {
		t.Fatalf("releaseValues() = %s\nwant %s", got, want)
	}
	empty, err := releaseValues(map[string][]byte{"cluster-values.yaml": []byte("# Generated by AICR\n---\n")})
	if err != nil || string(empty) != "{}" {
		t.Fatalf("empty values = %s, %v", empty, err)
	}
	for _, bad := range []string{"a: [1", "a: 1\n---\nb: 2\n", "- list"} {
		if _, err := releaseValues(map[string][]byte{"values.yaml": []byte(bad)}); operrors.CodeOf(err) != operrors.ErrCodeInvalidRequest {
			t.Errorf("releaseValues(%q) = %v, want INVALID_REQUEST", bad, err)
		}
	}
}

func TestParseUpstreamEnv(t *testing.T) {
	t.Parallel()
	up, err := parseUpstreamEnv([]byte("CHART='cert-manager'\nREPO='https://charts.jetstack.io'\nVERSION='v1.20.2'\n\n# Generated by AICR\n"))
	if err != nil || up.Chart != "cert-manager" || up.Repository != "https://charts.jetstack.io" || up.Version != "v1.20.2" {
		t.Fatalf("parseUpstreamEnv() = %+v, %v", up, err)
	}
	oci, err := parseUpstreamEnv([]byte("CHART=oci://ghcr.io/x/chart\nREPO=''\nVERSION='1.0'\n"))
	if err != nil || oci.Repository != "" || oci.Chart != "oci://ghcr.io/x/chart" {
		t.Fatalf("OCI upstream = %+v, %v", oci, err)
	}
	for _, bad := range []string{"CHART=$(id)\nVERSION=1", "CHART='a'\"'\"'b'\nVERSION=1", "VERSION='1'", "garbage", "CHART=a b\nVERSION=1"} {
		if _, err := parseUpstreamEnv([]byte(bad)); err == nil {
			t.Errorf("parseUpstreamEnv(%q) accepted", bad)
		}
	}
}

// nestedCharts packages a chart with no CRDs inside depth levels of
// packaged subcharts.
func nestedCharts(t *testing.T, depth int) map[string]string {
	t.Helper()
	files := map[string]string{"c/Chart.yaml": "name: c"}
	for i := range depth {
		name := fmt.Sprintf("s%d", i)
		files = map[string]string{name + "/Chart.yaml": "name: " + name, name + "/charts/inner-1.0.0.tgz": string(registrytest.TarGz(t, files))}
	}
	return files
}

func TestChartOwnsCRDs(t *testing.T) {
	t.Parallel()
	const crd = "kind: CustomResourceDefinition\n"
	tests := map[string]struct {
		files map[string]string
		want  bool
	}{
		"crds dir":     {map[string]string{"c/Chart.yaml": "name: c", "c/crds/x.yaml": "x"}, true},
		"template crd": {map[string]string{"c/templates/crds.yaml": "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n"}, true},
		"subchart crd": {map[string]string{"c/charts/s/crds/x.yaml": "x"}, true},
		"no crds":      {map[string]string{"c/templates/cm.yaml": "kind: ConfigMap", "c/values.yaml": "kind: CustomResourceDefinition"}, false},
		// Fail closed: a CRD declared anywhere a chart can render it from.
		"quoted kind":       {map[string]string{"c/templates/crd.yaml": "kind: \"CustomResourceDefinition\"\n"}, true},
		"json template":     {map[string]string{"c/templates/crd.json": `{"apiVersion":"apiextensions.k8s.io/v1","kind":"CustomResourceDefinition"}`}, true},
		"crd in files/":     {map[string]string{"c/files/x-crd.yaml": "kind: CustomResourceDefinition\n", "c/templates/crd.yaml": "{{ .Files.Get \"files/x-crd.yaml\" }}"}, true},
		"packaged chart":    {map[string]string{"c/charts/s-1.0.0.tgz": string(registrytest.TarGz(t, map[string]string{"s/crds/x.yaml": "x"}))}, true},
		"too large to scan": {map[string]string{"c/templates/big.yaml": strings.Repeat("#", maxTemplateBytes+1)}, true},
		// Only a chart's own values file is never rendered.
		"subchart values":            {map[string]string{"c/charts/s/values.yaml": crd}, false},
		"values.yaml in templates/":  {map[string]string{"c/templates/values.yaml": crd}, true},
		"values.yaml in files/":      {map[string]string{"c/files/values.yaml": crd, "c/templates/x.yaml": "{{ .Files.Get \"files/values.yaml\" }}"}, true},
		"subchart template values":   {map[string]string{"c/charts/s/templates/values.yml": crd}, true},
		"unreadable packaged chart":  {map[string]string{"c/charts/s-1.0.0.tgz": "not an archive"}, true},
		"nested within the bound":    {nestedCharts(t, maxNestedCharts), false},
		"nested deeper than scanned": {nestedCharts(t, maxNestedCharts+1), true},
	}
	for name, tt := range tests {
		got, err := chartOwnsCRDs(registrytest.TarGz(t, tt.files), newChartBudget())
		if err != nil || got != tt.want {
			t.Errorf("%s: chartOwnsCRDs() = %v, %v; want %v", name, got, err, tt.want)
		}
	}
	if _, err := chartOwnsCRDs([]byte("plain"), newChartBudget()); operrors.CodeOf(err) != operrors.ErrCodeInvalidRequest {
		t.Errorf("chartOwnsCRDs(plain) = %v", err)
	}
}

// The budget covers exactly its bounds: the last entry and byte it allows
// leave it unspent, and one more of either spends it.
func TestChartBudgetBounds(t *testing.T) {
	t.Parallel()
	b := &chartBudget{bytes: 10, entries: 1}
	if !b.admit(&tar.Header{Size: 10}) {
		t.Fatal("an entry that declares the bytes left is refused")
	}
	if n, err := io.Copy(io.Discard, &meteredReader{r: strings.NewReader("0123456789"), b: b}); err != nil || n != 10 || b.spent() {
		t.Fatalf("reading the last 10 bytes = %d, %v; spent %v", n, err, b.spent())
	}
	if b.admit(&tar.Header{}) || !b.spent() {
		t.Error("an entry past the last allowed is admitted")
	}
	b = &chartBudget{bytes: 10, entries: 5}
	if b.admit(&tar.Header{Size: 11}) {
		t.Error("an entry that declares more bytes than remain is admitted")
	}
	b = &chartBudget{bytes: 10, entries: 5}
	if n, err := io.Copy(io.Discard, &meteredReader{r: strings.NewReader("0123456789x"), b: b}); err == nil || n != 11 || !b.spent() {
		t.Errorf("reading one byte past the budget = %d, %v; spent %v", n, err, b.spent())
	}
}

// The two zero blocks that end a tar archive are read like any other bytes:
// a chart whose budget runs out on the last of them was not read within it.
func TestChartScansCountTheArchiveEnd(t *testing.T) {
	t.Parallel()
	archive := registrytest.TarGz(t, templateChart(t, 1))
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	size, err := io.Copy(io.Discard, gz)
	if err != nil {
		t.Fatal(err)
	}
	// Room for the content and the first zero block, but not the second.
	short := func() *chartBudget { return &chartBudget{bytes: size - 2*512 + 600, entries: maxChartScanEntries} }
	if owns, err := chartOwnsCRDs(archive, short()); !owns || err != nil {
		t.Errorf("chartOwnsCRDs() = %v, %v; want true, failing closed", owns, err)
	}
	if _, err := chartDefaults(archive, short()); operrors.CodeOf(err) != operrors.ErrCodeInvalidRequest {
		t.Errorf("chartDefaults() = %v, want the budget spent", err)
	}
	if owns, err := chartOwnsCRDs(archive, &chartBudget{bytes: size, entries: maxChartScanEntries}); owns || err != nil {
		t.Errorf("chartOwnsCRDs() within the budget = %v, %v", owns, err)
	}
}

// A metered reader fails once its budget is spent, so a chain of headers no
// entry declares stops decompressing there.
func TestMeteredReaderStopsAtItsBudget(t *testing.T) {
	t.Parallel()
	b := &chartBudget{bytes: 1000, entries: 1}
	n, err := io.Copy(io.Discard, &meteredReader{r: strings.NewReader(strings.Repeat("x", 1<<20)), b: b})
	if operrors.CodeOf(err) != operrors.ErrCodeInvalidRequest || n > 1000+32<<10 || !b.spent() {
		t.Errorf("read %d bytes with a 1000-byte budget, err = %v", n, err)
	}
}

// templateChart is a chart of n small templates and no CRDs.
func templateChart(t *testing.T, n int) map[string]string {
	t.Helper()
	files := map[string]string{"c/Chart.yaml": "name: c"}
	for i := range n {
		files[fmt.Sprintf("c/templates/t%d.yaml", i)] = "kind: ConfigMap"
	}
	return files
}

// One budget bounds both scans of a chart archive and every packaged
// subchart they follow: the entries, and the bytes each entry declares,
// whether a scan reads or skips it. A chart each scan reads within the
// budget alone can exceed it when both read it.
func TestChartScansShareOneBudget(t *testing.T) {
	t.Parallel()
	half := registrytest.TarGz(t, templateChart(t, maxChartScanEntries/2))
	if owns, err := chartOwnsCRDs(half, newChartBudget()); owns || err != nil {
		t.Fatalf("CRD scan alone = %v, %v", owns, err)
	}
	if _, err := chartDefaults(half, newChartBudget()); err != nil {
		t.Fatalf("chart defaults alone = %v", err)
	}
	shared := newChartBudget()
	if owns, err := chartOwnsCRDs(half, shared); owns || err != nil {
		t.Fatalf("CRD scan first = %v, %v", owns, err)
	}
	if _, err := chartDefaults(half, shared); operrors.CodeOf(err) != operrors.ErrCodeInvalidRequest {
		t.Errorf("chart defaults after the CRD scan = %v, want the budget spent", err)
	}

	// A spent budget stays spent, however large the sizes entries declare.
	huge := rawTar(t, func(tw *tar.Writer) {
		header(t, tw, &tar.Header{Name: "c/d/", Typeflag: tar.TypeDir, Size: math.MaxInt64, Format: tar.FormatGNU})
		header(t, tw, &tar.Header{Name: "c/values.yaml", Typeflag: tar.TypeReg, Size: 5})
		if _, err := tw.Write([]byte("a: 1\n")); err != nil {
			t.Fatal(err)
		}
	})
	shared = newChartBudget()
	if owns, err := chartOwnsCRDs(huge, shared); !owns || err != nil {
		t.Fatalf("CRD scan of a huge declared size = %v, %v; want true, failing closed", owns, err)
	}
	if _, err := chartDefaults(huge, shared); operrors.CodeOf(err) != operrors.ErrCodeInvalidRequest {
		t.Errorf("chart defaults after a huge declared size = %v, want the budget spent", err)
	}

	// Files both scans skip, so their bytes are decompressed but never read.
	large := strings.Repeat("#", maxTemplateBytes)
	declared := map[string]string{"c/Chart.yaml": "name: c"}
	for i := range maxChartScanBytes/maxTemplateBytes + 1 {
		declared[fmt.Sprintf("c/charts/s%d/values.schema.json", i)] = large
	}
	for name, archive := range map[string][]byte{
		"declared bytes": registrytest.TarGz(t, declared),
		"entries of a packaged subchart": registrytest.TarGz(t, map[string]string{
			"c/Chart.yaml": "name: c", "c/charts/s-1.0.0.tgz": string(registrytest.TarGz(t, templateChart(t, maxChartScanEntries))),
		}),
		"directory entries": directories(t, maxChartScanEntries+1),
		"a chart and its packaged subchart together": registrytest.TarGz(t, func() map[string]string {
			files := templateChart(t, maxChartScanEntries/2)
			files["c/charts/s-1.0.0.tgz"] = string(registrytest.TarGz(t, templateChart(t, maxChartScanEntries/2)))
			return files
		}()),
		// Headers decompress like data, though no entry declares their size.
		"extended headers": rawTar(t, func(tw *tar.Writer) {
			for i := range maxChartScanBytes/(1000*1000) + 2 {
				header(t, tw, &tar.Header{Name: fmt.Sprintf("c/templates/t%d.yaml", i), Typeflag: tar.TypeReg,
					PAXRecords: map[string]string{"comment": strings.Repeat("x", 1000*1000)}})
			}
		}),
	} {
		if owns, err := chartOwnsCRDs(archive, newChartBudget()); !owns || err != nil {
			t.Errorf("%s: chartOwnsCRDs() = %v, %v; want true, failing closed", name, owns, err)
		}
		if _, err := chartDefaults(archive, newChartBudget()); operrors.CodeOf(err) != operrors.ErrCodeInvalidRequest {
			t.Errorf("%s: chartDefaults() = %v", name, err)
		}
	}
}

// directories is a chart archive of n directory entries and nothing else.
func directories(t *testing.T, n int) []byte {
	t.Helper()
	return rawTar(t, func(tw *tar.Writer) {
		for i := range n {
			header(t, tw, &tar.Header{Name: fmt.Sprintf("c/d%d/", i), Mode: 0o755, Typeflag: tar.TypeDir})
		}
	})
}

// rawTar is a gzipped tar archive of the entries write writes.
func rawTar(t *testing.T, write func(*tar.Writer)) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	write(tw)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func header(t *testing.T, tw *tar.Writer, h *tar.Header) {
	t.Helper()
	if err := tw.WriteHeader(h); err != nil {
		t.Fatal(err)
	}
}

// A build reads each chart within one budget for both of its scans, and an
// error reading a chart names its release.
func TestBuildReadsAChartWithinOneBudget(t *testing.T) {
	t.Parallel()
	files := templateChart(t, maxChartScanEntries/2)
	files["cert-manager/Chart.yaml"] = "name: cert-manager"
	_, err := Build(context.Background(), &fakeDelivery{archive: registrytest.TarGz(t, files)}, buildInput(t))
	if operrors.CodeOf(err) != operrors.ErrCodeInvalidRequest || !strings.Contains(err.Error(), "entries") ||
		!strings.Contains(err.Error(), "release cert-manager") {

		t.Errorf("Build() = %v, want the read budget of release cert-manager's chart spent", err)
	}
	_, err = Build(context.Background(), &fakeDelivery{archive: []byte("plain")}, buildInput(t))
	if operrors.CodeOf(err) != operrors.ErrCodeInvalidRequest || !strings.Contains(err.Error(), "release cert-manager") {
		t.Errorf("Build() of an unreadable chart = %v, want it to name release cert-manager", err)
	}
}

// fakeDelivery records mirrored charts and returns a fixed archive; wrappers
// are packaged for real, so their digests are the deterministic ones.
type fakeDelivery struct {
	archive []byte
	err     error
	got     []registry.UpstreamChart
	oci     []registry.UpstreamChart
	wrapped []string
	// reused records each reuse, and reuseErr fails it.
	reused   []string
	reuseErr error
}

func (f *fakeDelivery) ReuseChart(_ context.Context, r registry.Repository, version, digest string) (*registry.MirroredChart, error) {
	f.reused = append(f.reused, r.URI()+":"+version)
	if f.reuseErr != nil {
		return nil, f.reuseErr
	}
	return &registry.MirroredChart{Repository: r, Digest: digest, ArchiveDigest: plan.DigestOf(f.archive), Archive: f.archive}, nil
}

func (f *fakeDelivery) MirrorHTTPChart(_ context.Context, up registry.UpstreamChart, target registry.Repository) (*registry.MirroredChart, error) {
	f.got = append(f.got, up)
	if f.err != nil {
		return nil, f.err
	}
	return &registry.MirroredChart{
		Repository: target.Child(up.Chart), Digest: plan.DigestOf([]byte(up.Chart)),
		ArchiveDigest: plan.DigestOf(f.archive), Archive: f.archive,
	}, nil
}

func (f *fakeDelivery) MirrorOCIChart(_ context.Context, up registry.UpstreamChart, target registry.Repository) (*registry.MirroredChart, error) {
	f.oci = append(f.oci, up)
	if f.err != nil {
		return nil, f.err
	}
	name := up.Chart[strings.LastIndex(up.Chart, "/")+1:]
	return &registry.MirroredChart{
		Repository: target.Child(name), Digest: plan.DigestOf([]byte(up.Chart)),
		ArchiveDigest: plan.DigestOf(f.archive), Archive: f.archive,
	}, nil
}

func (f *fakeDelivery) PushWrapper(_ context.Context, target registry.Repository, files map[string][]byte) (*registry.MirroredChart, error) {
	f.wrapped = append(f.wrapped, target.Path)
	archive, _, err := registry.PackageWrapper(files)
	if err != nil {
		return nil, err
	}
	return &registry.MirroredChart{Repository: target, Digest: plan.DigestOf(archive), ArchiveDigest: plan.DigestOf(archive), Archive: archive}, nil
}

func readBundle(t *testing.T, dir string) *registry.Bundle {
	t.Helper()
	b := &registry.Bundle{Digest: plan.DigestOf([]byte(dir)), Files: map[string][]byte{}}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		b.Files[filepath.ToSlash(rel)] = data
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func buildInput(t *testing.T) *BuildInput {
	t.Helper()
	charts, _ := registry.ParseRepository("oci://registry.local:5000/aicr/cluster/charts")
	wrappers, _ := registry.ParseRepository("oci://registry.local:5000/aicr/cluster/wrappers")
	recipe := plan.RecipeContent([]byte(`{}`))
	return &BuildInput{
		Bundle: readBundle(t, filepath.Join("testdata", "bundle-cert-manager")), BundleURI: "oci://registry.local:5000/aicr/cluster/bundles/cluster@sha256:x",
		DeclaredVersion: "v1.0.0", RuntimeUID: uid, Engine: plan.EngineArgoCD, EnginePolicy: "argocd.v1",
		Charts: charts, Wrappers: wrappers, InputDigest: plan.DigestOf([]byte("in")),
		Provenance: plan.Provenance{AICRVersion: "v1.0.0", OperatorVersion: "dev"},
		Recipe:     &plan.Recipe{Name: "h100-eks-ubuntu-training-kubeflow", ConfigMapRef: recipe.Ref()},
	}
}

// One mirrored chart becomes one pinned release whose values are AICR's
// merged files, and the same bundle always yields the same plan digest.
func TestBuildSingleRelease(t *testing.T) {
	t.Parallel()
	delivery := &fakeDelivery{archive: registrytest.TarGz(t, map[string]string{"cert-manager/templates/crds.yaml": "kind: CustomResourceDefinition"})}
	built, err := Build(context.Background(), delivery, buildInput(t))
	if err != nil {
		t.Fatalf("Build() = %v", err)
	}
	p := built.Plan
	if len(p.Releases) != 1 || len(built.Values) != 1 {
		t.Fatalf("releases = %d, values = %d", len(p.Releases), len(built.Values))
	}
	r := p.Releases[0]
	if r.ID != "cert-manager" || r.Phase != plan.PhasePrimary || r.TargetNamespace != "cert-manager" || !r.OwnsCRDs ||
		r.Chart.Source != plan.ChartMirrored || r.Chart.Repository != "oci://registry.local:5000/aicr/cluster/charts/cert-manager" ||
		r.Chart.Upstream.Repository != "https://charts.jetstack.io" || r.Chart.Version != "v1.20.2" {

		t.Fatalf("release = %+v", r)
	}
	if delivery.got[0] != (registry.UpstreamChart{Repository: "https://charts.jetstack.io", Chart: "cert-manager", Version: "v1.20.2"}) {
		t.Fatalf("mirrored = %+v", delivery.got)
	}
	var values map[string]any
	if err = json.Unmarshal(built.Values[0].Data, &values); err != nil || values["fullnameOverride"] != "cert-manager" {
		t.Fatalf("values = %s, %v", built.Values[0].Data, err)
	}
	if r.Values != built.Values[0].Ref() || p.Provenance.Source != plan.SourceResolved || p.Provenance.Bundle == "" {
		t.Fatalf("plan = %+v", p)
	}
	again, err := Build(context.Background(), &fakeDelivery{archive: delivery.archive}, buildInput(t))
	if err != nil || again.Plan.DesiredStateDigest != p.DesiredStateDigest {
		t.Fatalf("rebuild digest = %v, %v; want %s", again.Plan.DesiredStateDigest, err, p.DesiredStateDigest)
	}
}

// A chart an earlier plan mirrored to the same repository, from the same
// upstream chart and version, is reused from the runtime registry with no
// upstream request. Without a matching record, or when the registry no
// longer holds it, the chart is mirrored from upstream. Any other reuse
// failure is returned.
func TestBuildReusesMirroredCharts(t *testing.T) {
	t.Parallel()
	archive := registrytest.TarGz(t, map[string]string{"cert-manager/Chart.yaml": "name: cert-manager"})
	earlier := plan.Chart{
		Source: plan.ChartMirrored, Repository: "oci://registry.local:5000/aicr/cluster/charts/cert-manager", Version: "v1.20.2",
		Digest: plan.DigestOf([]byte("earlier")), Upstream: &plan.UpstreamChart{Repository: "https://charts.jetstack.io", ArchiveDigest: plan.DigestOf(archive)},
	}
	with := func(edit func(*plan.Chart)) []plan.Chart {
		c := earlier
		edit(&c)
		return []plan.Chart{c}
	}
	tests := []struct {
		name       string
		earlier    []plan.Chart
		reuseErr   error
		wantReused int
		wantMirror int
		wantCode   operrors.ErrorCode
	}{
		{name: "no earlier plan", wantMirror: 1},
		{name: "mirrored by an earlier plan", earlier: []plan.Chart{earlier}, wantReused: 1},
		{name: "gone from the registry", earlier: []plan.Chart{earlier}, reuseErr: operrors.New(operrors.ErrCodeNotFound, "gone"),
			wantReused: 1, wantMirror: 1},
		{name: "registry unavailable", earlier: []plan.Chart{earlier}, reuseErr: operrors.New(operrors.ErrCodeUnavailable, "down"),
			wantReused: 1, wantCode: operrors.ErrCodeUnavailable},
		{name: "another version", earlier: with(func(c *plan.Chart) { c.Version = "v1.19.0" }), wantMirror: 1},
		{name: "another upstream", earlier: with(func(c *plan.Chart) { c.Upstream = &plan.UpstreamChart{Repository: "https://mirror.example.com"} }),
			wantMirror: 1},
		{name: "another registry", earlier: with(func(c *plan.Chart) { c.Repository = "oci://elsewhere/charts/cert-manager" }), wantMirror: 1},
		{name: "no verified upstream", earlier: with(func(c *plan.Chart) { c.Upstream = nil }), wantMirror: 1},
		{name: "a wrapper chart", earlier: with(func(c *plan.Chart) { c.Source = plan.ChartWrapper }), wantMirror: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			delivery := &fakeDelivery{archive: archive, reuseErr: tt.reuseErr}
			in := buildInput(t)
			in.EarlierCharts = tt.earlier
			built, err := Build(context.Background(), delivery, in)
			if len(delivery.reused) != tt.wantReused || len(delivery.got) != tt.wantMirror {
				t.Fatalf("reused %v, mirrored %v; want %d reuses, %d mirrors", delivery.reused, delivery.got, tt.wantReused, tt.wantMirror)
			}
			if tt.wantCode != "" {
				if operrors.CodeOf(err) != tt.wantCode {
					t.Fatalf("Build() = %v, want %s", err, tt.wantCode)
				}
				return
			}
			if err != nil {
				t.Fatalf("Build() = %v", err)
			}
			if c := built.Plan.Releases[0].Chart; tt.wantReused == 1 && tt.wantMirror == 0 && !reflect.DeepEqual(c, earlier) {
				t.Errorf("reused chart = %+v, want the earlier plan's %+v", c, earlier)
			}
		})
	}
}

// An AICR patch release that renders the same releases, charts and values
// yields the same desiredStateDigest: versions, image, bundle digest and
// input digest are provenance, not identity.
func TestBuildDigestIgnoresAICRPatchRelease(t *testing.T) {
	t.Parallel()
	delivery := &fakeDelivery{archive: registrytest.TarGz(t, map[string]string{"cert-manager/Chart.yaml": "name: cert-manager"})}
	built, err := Build(context.Background(), delivery, buildInput(t))
	if err != nil {
		t.Fatal(err)
	}

	patch := buildInput(t)
	recipe := bytes.Replace(patch.Bundle.Files["recipe.yaml"], []byte("\n  version: 1.0.0\n"), []byte("\n  version: 1.0.1\n"), 1)
	sum := sha256.Sum256(recipe)
	info := strings.ReplaceAll(string(patch.Bundle.Files[aicrjob.BundleInfoFile]), "version: 1.0.0", "version: 1.0.1")
	info = strings.Replace(info, "sha256:9f3f0ba334e85d5ae3afa2b9b3c19c920428b5ffb7b82aeffd02d8823e30d345", "sha256:"+hex.EncodeToString(sum[:]), 1)
	patch.Bundle.Files["recipe.yaml"], patch.Bundle.Files[aicrjob.BundleInfoFile] = recipe, []byte(info)
	patch.DeclaredVersion = "v1.0.1"
	patch.BundleURI = "oci://registry.local:5000/aicr/cluster/bundles/cluster@sha256:y"
	patch.InputDigest = plan.DigestOf([]byte("patch"))
	patch.Provenance.AICRVersion, patch.Provenance.AICRImage = "v1.0.1", "ghcr.io/nvidia/aicr@sha256:patch"

	again, err := Build(context.Background(), &fakeDelivery{archive: delivery.archive}, patch)
	if err != nil {
		t.Fatalf("Build(v1.0.1) = %v", err)
	}
	if again.Plan.DesiredStateDigest != built.Plan.DesiredStateDigest || again.Plan.Provenance.AICRVersion != "v1.0.1" {
		t.Fatalf("patch release digest = %s (provenance %s), want %s", again.Plan.DesiredStateDigest,
			again.Plan.Provenance.AICRVersion, built.Plan.DesiredStateDigest)
	}
}

func TestBuildFailsClosed(t *testing.T) {
	t.Parallel()
	archive := registrytest.TarGz(t, map[string]string{"cert-manager/Chart.yaml": "name: cert-manager"})
	tests := map[string]struct {
		edit func(*BuildInput)
		err  error
		code operrors.ErrorCode
	}{
		"version mismatch": {edit: func(in *BuildInput) { in.DeclaredVersion = "v1.1.0" }, code: operrors.ErrCodeInvalidRequest},
		"no bundle info":   {edit: func(in *BuildInput) { delete(in.Bundle.Files, aicrjob.BundleInfoFile) }, code: operrors.ErrCodeInvalidRequest},
		"no chart at all": {edit: func(in *BuildInput) {
			delete(in.Bundle.Files, "001-cert-manager/upstream.env")
		}, code: operrors.ErrCodeInvalidRequest},
		"OCI upstream for another chart": {edit: func(in *BuildInput) {
			in.Bundle.Files["001-cert-manager/upstream.env"] = []byte("CHART='oci://ghcr.io/x'\nREPO=''\nVERSION='v1.20.2'\n")
		}, code: operrors.ErrCodeInvalidRequest},
		"version disagrees with recipe": {edit: func(in *BuildInput) {
			in.Bundle.Files["001-cert-manager/upstream.env"] = []byte("CHART='cert-manager'\nREPO='https://charts.jetstack.io'\nVERSION='v9'\n")
		}, code: operrors.ErrCodeInvalidRequest},
		"upstream disagrees with recipe": {edit: func(in *BuildInput) {
			in.Bundle.Files["001-cert-manager/upstream.env"] = []byte("CHART='cert-manager'\nREPO='https://evil.example.com'\nVERSION='v1.20.2'\n")
		}, code: operrors.ErrCodeInvalidRequest},
		"mirror conflict": {err: operrors.New(operrors.ErrCodeConflict, "tampered"), code: operrors.ErrCodeConflict},
		"bad values": {edit: func(in *BuildInput) {
			in.Bundle.Files["001-cert-manager/values.yaml"] = []byte("a: [")
		}, code: operrors.ErrCodeInvalidRequest},
	}
	for name, tt := range tests {
		in := buildInput(t)
		if tt.edit != nil {
			tt.edit(in)
		}
		_, err := Build(context.Background(), &fakeDelivery{archive: archive, err: tt.err}, in)
		if operrors.CodeOf(err) != tt.code {
			t.Errorf("%s: Build() = %v, want %s", name, err, tt.code)
		}
	}
}

// Edges follow the bundle recipe: dependents wait for every non-pre release
// of a dependency, injected releases depend on their primary.
func TestDependencies(t *testing.T) {
	t.Parallel()
	dir := filepath.Join("..", "aicrjob", "testdata", "v1.0.0", "bundle-h100-eks-ubuntu-training-kubeflow")
	raw, err := os.ReadFile(filepath.Join(dir, aicrjob.BundleInfoFile))
	if err != nil {
		t.Fatal(err)
	}
	info, err := aicrjob.ParseBundleInfo(raw, "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	recipeRaw, _ := os.ReadFile(filepath.Join(dir, "recipe.yaml"))
	recipe, err := info.ParseBundleRecipe(recipeRaw, "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	refs := map[string]*aicrjob.ComponentRef{}
	for i := range recipe.ComponentRefs {
		refs[recipe.ComponentRefs[i].Name] = &recipe.ComponentRefs[i]
	}
	byComponent := map[string][]*aicrjob.BundleRelease{}
	releases := map[string]*aicrjob.BundleRelease{}
	for i := range info.Layout.Releases {
		r := &info.Layout.Releases[i]
		byComponent[r.Component] = append(byComponent[r.Component], r)
		releases[r.Name] = r
	}
	deps := func(name string) []string {
		r := releases[name]
		return dependencies(r, refs[r.Component], byComponent)
	}
	if got := deps("gpu-operator-readiness"); !slices.Equal(got, []string{"gpu-operator"}) {
		t.Errorf("readiness deps = %v", got)
	}
	if got := deps("kubeflow-trainer-post"); !slices.Equal(got, []string{"kubeflow-trainer"}) {
		t.Errorf("post deps = %v", got)
	}
	// Whatever depends on gpu-operator also waits for its readiness gate.
	for name, r := range releases {
		if r.Phase != plan.PhasePrimary || !slices.Contains(refs[r.Component].DependencyRefs, "gpu-operator") {
			continue
		}
		if got := deps(name); !slices.Contains(got, "gpu-operator") || !slices.Contains(got, "gpu-operator-readiness") {
			t.Errorf("%s deps = %v, want gpu-operator and its readiness gate", name, got)
		}
	}
}

// The whole H100 EKS lane: every release is served from the runtime
// registry. HTTPS and OCI upstreams are mirrored, and AICR's local charts
// (readiness, post and manifest-only releases) are packaged as wrappers.
func TestBuildLaneBundle(t *testing.T) {
	t.Parallel()
	in := buildInput(t)
	in.Bundle = readBundle(t, filepath.Join("..", "aicrjob", "testdata", "v1.0.0", "bundle-h100-eks-ubuntu-training-kubeflow"))
	delivery := &fakeDelivery{archive: registrytest.TarGz(t, map[string]string{"c/Chart.yaml": "name: c"})}
	built, err := Build(context.Background(), delivery, in)
	if err != nil {
		t.Fatalf("Build() = %v", err)
	}
	if len(built.Plan.Releases) != 17 || len(delivery.got) != 9 || len(delivery.oci) != 5 || len(delivery.wrapped) != 3 {
		t.Fatalf("releases=%d http=%d oci=%d wrappers=%d", len(built.Plan.Releases), len(delivery.got), len(delivery.oci), len(delivery.wrapped))
	}
	byID := map[string]plan.Release{}
	for _, r := range built.Plan.Releases {
		byID[r.ID] = r
	}
	kai := byID["kai-scheduler"]
	if kai.Chart.Source != plan.ChartMirrored || kai.Chart.Upstream.Repository != "oci://ghcr.io/kai-scheduler/kai-scheduler/kai-scheduler" ||
		kai.Chart.Repository != "oci://registry.local:5000/aicr/cluster/charts/kai-scheduler" {

		t.Errorf("kai-scheduler chart = %+v", kai.Chart)
	}
	readiness := byID["gpu-operator-readiness"]
	if readiness.Chart.Source != plan.ChartWrapper || readiness.Chart.Upstream != nil || readiness.ReadinessFor != "gpu-operator" ||
		readiness.Chart.Repository != "oci://registry.local:5000/aicr/cluster/wrappers/gpu-operator-readiness" || readiness.Chart.Version != "1.0.0" {

		t.Errorf("readiness chart = %+v", readiness)
	}
	if byID["nodewright-customizations"].Chart.Source != plan.ChartWrapper || byID["kubeflow-trainer-post"].Phase != plan.PhasePost {
		t.Errorf("wrappers = %+v %+v", byID["nodewright-customizations"].Chart, byID["kubeflow-trainer-post"])
	}
	again, err := Build(context.Background(), &fakeDelivery{archive: delivery.archive}, in)
	if err != nil || again.Plan.DesiredStateDigest != built.Plan.DesiredStateDigest {
		t.Fatalf("rebuilding the lane plan changed its digest: %v", err)
	}
	rebuildFromApplications(t, built)
}

// Deployment validation runs against the recipe the bundle was rendered
// from, which AICR filters by the render flags, not the recipe Job's
// output: the lane bundles leave out dra-node-labeler, which the recipe
// still names, so validation must not require it. The render recipe stays
// the plan's recipe for upgrade-check and reproduce.
func TestBuildRecordsTheBundleRecipeForValidation(t *testing.T) {
	t.Parallel()
	// v1.3.0 adds nktp to the lane bundle.
	for version, components := range map[string]int{"v1.0.0": 15, "v1.1.2": 15, "v1.2.0": 15, "v1.3.0": 16, "v1.4.0": 16} {
		t.Run(version, func(t *testing.T) {
			t.Parallel()
			in := buildInput(t)
			in.DeclaredVersion = version
			in.Bundle = readBundle(t, filepath.Join("..", "aicrjob", "testdata", version, "bundle-h100-eks-ubuntu-training-kubeflow"))
			render := in.Recipe.ConfigMapRef
			built, err := Build(context.Background(), &fakeDelivery{archive: registrytest.TarGz(t, map[string]string{"c/Chart.yaml": "name: c"})}, in)
			if err != nil {
				t.Fatalf("Build() = %v", err)
			}
			got := built.Plan.Recipe
			if built.ValidationRecipe == nil || got == nil || got.ConfigMapRef != render || in.Recipe.ValidationConfigMapRef != nil ||
				got.ValidationConfigMapRef == nil || *got.ValidationConfigMapRef != built.ValidationRecipe.Ref() {

				t.Fatalf("plan recipe = %+v, validation content = %+v", got, built.ValidationRecipe)
			}
			if got.Validation() != built.ValidationRecipe.Ref() {
				t.Fatalf("Validation() = %+v, want the bundle recipe", got.Validation())
			}
			var recipe struct {
				ComponentRefs []struct {
					Name string `json:"name"`
				} `json:"componentRefs"`
			}
			if err = json.Unmarshal(built.ValidationRecipe.Data, &recipe); err != nil {
				t.Fatal(err)
			}
			names := make([]string, 0, len(recipe.ComponentRefs))
			for _, c := range recipe.ComponentRefs {
				names = append(names, c.Name)
			}
			if len(names) != components || slices.Contains(names, "dra-node-labeler") || !slices.Contains(names, "gpu-operator") {
				t.Fatalf("validation recipe components = %v", names)
			}
		})
	}
}

// A plan written before it recorded a validation recipe validates against
// its render recipe.
func TestRecipeValidationFallsBackToTheRenderRecipe(t *testing.T) {
	t.Parallel()
	r := &plan.Recipe{ConfigMapRef: plan.DigestedRef{ConfigMap: "aicr-recipe-a", Digest: "sha256:a"}}
	if r.Validation() != r.ConfigMapRef {
		t.Fatalf("Validation() = %+v", r.Validation())
	}
}

// rebuildFromApplications renders every release's Application as the
// adapter writes it, round-trips it through JSON as the API server returns
// it, suspends automated sync on some, and rebuilds the plan from them: the
// digest and every values digest match.
func rebuildFromApplications(t *testing.T, built *Built) {
	t.Helper()
	target := argocd.Target{Namespace: "argocd", Project: "aicr", RuntimeName: "cluster"}
	values := map[string][]byte{}
	for _, c := range built.Values {
		values[c.Digest] = c.Data
	}
	apps := make([]unstructured.Unstructured, 0, len(built.Plan.Releases))
	for i := range built.Plan.Releases {
		r := &built.Plan.Releases[i]
		app, err := argocd.Application(target, built.Plan, r, values[r.Values.Digest])
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(app.Object)
		if err != nil {
			t.Fatal(err)
		}
		live := unstructured.Unstructured{}
		if err = json.Unmarshal(data, &live.Object); err != nil {
			t.Fatal(err)
		}
		if i%2 == 0 {
			if err = unstructured.SetNestedField(live.Object, false, "spec", "syncPolicy", "automated", "enabled"); err != nil {
				t.Fatal(err)
			}
		}
		apps = append(apps, live)
	}
	slices.Reverse(apps)
	doc, contents, err := argocd.Rebuild(target, built.Plan.RuntimeUID, apps)
	if err != nil {
		t.Fatalf("Rebuild() = %v", err)
	}
	if doc.DesiredStateDigest != built.Plan.DesiredStateDigest || len(contents) != len(built.Values) || doc.Provenance.Source != plan.SourceRebuilt {
		t.Fatalf("rebuilt digest %s, want %s", doc.DesiredStateDigest, built.Plan.DesiredStateDigest)
	}
	for _, c := range contents {
		if _, ok := values[c.Digest]; !ok {
			t.Errorf("rebuilt values %s match no original", c.Name)
		}
	}

	// An edited Application cannot be rebuilt from, and says which.
	edited := apps[0].DeepCopy()
	if err = unstructured.SetNestedField(edited.Object, "other", "spec", "destination", "server"); err != nil {
		t.Fatal(err)
	}
	if _, _, err = argocd.Rebuild(target, built.Plan.RuntimeUID, []unstructured.Unstructured{*edited}); operrors.ReasonOf(err) != argocd.ReasonApplicationEdited ||
		!strings.Contains(err.Error(), edited.GetName()) {

		t.Errorf("Rebuild(edited) = %v", err)
	}
}
