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
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"log/slog"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/inventory"
	"aicr.run/pkg/recipe/providertest"
)

func crdDoc(name string) string {
	return "apiVersion: apiextensions.k8s.io/v1\n" +
		"kind: CustomResourceDefinition\n" +
		"metadata:\n" +
		"  name: " + name + "\n" +
		"spec:\n" +
		"  group: example.io\n"
}

func TestValidateCRDOwnership(t *testing.T) {
	files := map[string][]byte{
		"components/a/gateway.yaml": []byte(crdDoc("gateways.gateway.networking.k8s.io") + "---\n" +
			crdDoc("httproutes.gateway.networking.k8s.io")),
		"components/b/gateway.yaml":   []byte(crdDoc("httproutes.gateway.networking.k8s.io")),
		"components/b/inference.yaml": []byte(crdDoc("inferencepools.inference.networking.k8s.io")),
		"components/b/namespace.yaml": []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: shared\n"),
		"components/a/namespace.yaml": []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: shared\n"),
		"components/a/templated.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}\n"),
		"components/a/broken-crd.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\nmetadata: [\n"),
		"components/a/nameless-crd.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\nmetadata:\n  labels:\n    app: x\n"),
		"components/a/commented.yaml": []byte("# first\n" + strings.Replace(crdDoc("tlsroutes.gateway.networking.k8s.io"),
			"kind: CustomResourceDefinition", "kind: CustomResourceDefinition # shared", 1) +
			"--- # second\n" + crdDoc("grpcroutes.gateway.networking.k8s.io")),
		"components/b/commented.yaml": []byte(crdDoc("grpcroutes.gateway.networking.k8s.io")),
		"components/a/templated-crd.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  labels:\n" +
			"    app.kubernetes.io/name: {{ .Release.Name }}\n" +
			"  name: backends.example.io # static\n" +
			"spec:\n" +
			"  versions:\n" +
			"{{ toYaml .Values.versions | indent 4 }}\n"),
		"components/b/backends.yaml": []byte(crdDoc("backends.example.io")),
		"components/a/_crds.yaml":    []byte(crdDoc("backends.example.io")),
		"components/a/NOTES.txt":     []byte(crdDoc("backends.example.io")),
		"components/b/widgets.yaml":  []byte(crdDoc("widgets.example.io")),
		"components/a/block-after-name.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  name: backends.example.io\n" +
			"  {{- with .Values.labels }}\n" +
			"  labels:\n" +
			"    {{- toYaml . | nindent 4 }}\n" +
			"  {{- end }}\n"),
		"components/a/right-trimmed-block-after-name.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  name: backends.example.io\n" +
			"  {{- if .Values.internal -}}\n" +
			"  .internal\n" +
			"  {{- end }}\n"),
		"components/a/trimming-comment-on-name.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  name: backends.example.io{{- /* suffix */ -}}\n" +
			"  {{ .Values.suffix }}\n"),
		"components/a/trimming-comments-around-name.yaml": []byte("{{/* header */ -}}\n" +
			"apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  name: backends.example.io\n" +
			"  {{- /* labels follow */}}\n" +
			"  labels:\n" +
			"    app: {{ .Chart.Name }}\n"),
		"components/a/spaced-kind-crd.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind : CustomResourceDefinition\n" +
			"metadata:\n" +
			"  name: backends.example.io\n" +
			"  labels:\n" +
			"    app: {{ .Chart.Name }}\n"),
		"components/a/conditional.yaml": []byte("{{- if .Values.installCRDs }}\n" +
			crdDoc("backends.example.io") + "{{- end }}\n"),
		"components/a/quoted-template-name.yaml": []byte(strings.Replace(crdDoc("x"),
			"name: x", `name: "{{ .Chart.Name }}s.example.io"`, 1)),
		"components/b/quoted-template-name.yaml": []byte(strings.Replace(crdDoc("x"),
			"name: x", `name: "{{ .Chart.Name }}s.example.io"`, 1)),
		"components/a/conditional-across-docs.yaml": []byte("{{- if .Values.installCRDs }}\n---\n" +
			crdDoc("backends.example.io") + "---\n{{- end }}\n"),
		"components/a/conditional-field.yaml": []byte(crdDoc("backends.example.io") +
			"  {{- if .Values.preserveUnknownFields }}\n  preserveUnknownFields: true\n  {{- end }}\n"),
		"components/a/conditional-name.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  {{- if .Values.legacy }}\n" +
			"  name: backends.example.io\n" +
			"  {{- else }}\n" +
			"  name: backends.v2.example.io\n" +
			"  {{- end }}\n"),
		"components/a/trimmed-suffix.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  name: backends.example.io\n" +
			"\n" +
			"  {{- if .Values.internal }}.internal{{ end }}\n" +
			"spec: {}\n"),
		"components/a/conditional-label.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  {{- if .Values.team }}\n" +
			"  labels:\n" +
			"    team: {{ .Values.team }}\n" +
			"  {{- end }}\n" +
			"  name: backends.example.io\n"),
		"components/a/template-comment.yaml": []byte("{{/*\n" + crdDoc("backends.example.io") + "*/}}\n" +
			"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: settings\n"),
		"components/a/quoted-kind.yaml": []byte(strings.Replace(crdDoc("backends.example.io"),
			"kind: CustomResourceDefinition", `"kind": "CustomResourceDefinition"`, 1)),
		"components/a/deep-inline-conditional.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  annotations:\n" +
			"    note: x {{- if .Values.legacy }}\n" +
			"  name: backends.example.io\n" +
			"  {{- end }}\n"),
		"components/a/quoted-block-markers.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  note: \"{{- if .Values.legacy }}\"\n" +
			"  name: backends.example.io\n" +
			"  extra: \"{{- end }}\"\n"),
		"components/a/block-scalar-name.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  labels:\n" +
			"    app: {{ .Chart.Name }}\n" +
			"  name: >-\n" +
			"    widgets.example.io\n"),
		"components/b/block-scalar-name.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  labels:\n" +
			"    app: {{ .Chart.Name }}\n" +
			"  name: >-\n" +
			"    gadgets.example.io\n"),
		"components/a/static-block-scalar.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  name: >-\n" +
			"    backends.example.io\n"),
		"components/a/flow-before-name.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  annotations: {a: b,\n" +
			"  name: backends.example.io\n" +
			"  }\n" +
			"  name: widgets.example.io\n"),
		"components/a/quoted-before-name.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  note: \"first line\n" +
			"  name: backends.example.io\n" +
			"  last line\"\n" +
			"  name: widgets.example.io\n"),
		"components/a/tagged-separator.yaml": []byte("apiVersion: v1\nkind: Namespace\nmetadata:\n  name: backends.example.io\n" +
			"--- !!map\n" + crdDoc("widgets.example.io")),
		"components/a/bom.yaml": []byte("\ufeffkind: CustomResourceDefinition\n" +
			"apiVersion: apiextensions.k8s.io/v1\nmetadata:\n  name: backends.example.io\n"),
		"components/a/hash-in-name.yaml": []byte(strings.Replace(crdDoc("backends.example.io"), "backends.example.io", "backends.example.io#x", 1)),
		"components/a/null-name.yaml":    []byte(strings.Replace(crdDoc("backends.example.io"), "backends.example.io", "null", 1)),
		"components/a/quoted-static-templated.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  name: \"backends.example.io\"\n" +
			"  labels:\n" +
			"    app: {{ .Chart.Name }}\n"),
		"components/a/block-left-open-by-crd.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  name: widgets.example.io\n" +
			"{{- if .Values.legacy }}\n" +
			"---\n" + crdDoc("backends.example.io") +
			"{{- end }}\n"),
		"components/a/stray-end.yaml": []byte("{{- end }}\n" +
			"---\n" +
			"{{- if .Values.legacy }}\n" +
			"---\n" + crdDoc("backends.example.io") +
			"{{- end }}\n"),
		"components/a/tab-before-flow.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  a:\t[\n" +
			"  name: backends.example.io\n" +
			"  ]\n" +
			"  name: widgets.example.io\n"),
		"components/a/flow-on-own-line.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  a:\n" +
			"    {x: y,\n" +
			"  name: backends.example.io\n" +
			"  }\n" +
			"  name: widgets.example.io\n"),
		"components/a/anchored-flow.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  a: &x [\n" +
			"  name: backends.example.io\n" +
			"  ]\n" +
			"  name: widgets.example.io\n"),
		"components/a/escaped-closer.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  a: \"foo\\\"\n" +
			"  name: backends.example.io\n" +
			"  bar\"\n" +
			"  name: widgets.example.io\n"),
		"components/a/unclosed-name-quote.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  name: \"backends.example.io\n" +
			"    more\"\n"),
		"components/a/quoted-annotation-templated.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  annotations:\n" +
			"    helm.sh/resource-policy: \"keep\" # stays\n" +
			"    owner: '{{ .Release.Name }}'\n" +
			"  name: backends.example.io\n"),
		"components/a/flow-document.yaml": []byte("{apiVersion: apiextensions.k8s.io/v1, kind: CustomResourceDefinition, metadata: {name: backends.example.io}}\n"),
		"components/a/mentions-crd.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: backends.example.io\n" +
			"data:\n  note: installs a CustomResourceDefinition\n"),
		"components/a/templated-key-opens-value.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  {{ .Values.key }}: \"\n" +
			"  name: backends.example.io\n" +
			"  \"\n" +
			"  name: widgets.example.io\n"),
		"components/a/hash-glued-to-quote.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  a: \"x\"#\"\n" +
			"  name: backends.example.io\n" +
			"  \"\n" +
			"  name: widgets.example.io\n"),
		"components/a/open-value-before-metadata.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"x: \"\n" +
			"metadata:\n" +
			"  name: backends.example.io\n" +
			"\"\n" +
			"metadata:\n" +
			"  name: widgets.example.io\n"),
		"components/a/bracket-in-comment.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  labels: # [optional labels]\n" +
			"    app: {{ .Release.Name }}\n" +
			"  name: backends.example.io\n"),
		"components/a/empty-flow-before-name.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  annotations: {}\n" +
			"  finalizers: [] # none\n" +
			"  labels:\n" +
			"    app: {{ .Release.Name }}\n" +
			"  name: backends.example.io\n"),
		"components/a/quote-in-comment.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  labels: # the owner's labels\n" +
			"    app: {{ .Release.Name }}\n" +
			"  name: backends.example.io # don't rename\n"),
		"components/a/flow-configmap.yaml": []byte(
			"{apiVersion: v1, kind: ConfigMap, metadata: {name: backends.example.io}, data: {\n" +
				"kind: CustomResourceDefinition\n" +
				"}}\n"),
		"components/a/spaced-kind-configmap.yaml": []byte("apiVersion: v1\n" +
			"kind : ConfigMap\n" +
			"metadata:\n" +
			"  name: backends.example.io\n" +
			"data: {\n" +
			"kind: CustomResourceDefinition\n" +
			"}\n"),
		"components/a/comment-in-flow-mapping.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  labels: {a: b,#}\n" +
			"  name: other.example.io\n" +
			"  }\n" +
			"  name: backends.example.io\n"),
		"components/a/comment-in-flow-sequence.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  finalizers: [#]\n" +
			"  name: other.example.io\n" +
			"  ]\n" +
			"  name: backends.example.io\n"),
		"components/a/closed-flow-before-name.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  labels: {app: gateway, tier: edge}\n" +
			"  finalizers: [a, b] # two\n" +
			"  name: backends.example.io\n" +
			"spec:\n" +
			"  group: {{ .Values.group }}\n"),
		"components/a/block-configmap.yaml": []byte("apiVersion: v1\n" +
			"kind: ConfigMap\n" +
			"metadata:\n" +
			"  name: backends.example.io\n" +
			"data: {\n" +
			"kind: CustomResourceDefinition\n" +
			"}\n"),
		"components/a/templated-block-configmap.yaml": []byte("apiVersion: v1\n" +
			"kind: ConfigMap\n" +
			"metadata:\n" +
			"  name: backends.example.io\n" +
			"  namespace: {{ .Release.Namespace }}\n" +
			"data:\n" +
			"  x: \"\n" +
			"kind: CustomResourceDefinition\n" +
			"  \"\n"),
		"components/a/templated-name.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\n" +
			"metadata:\n" +
			"  name: {{ .Values.crdName }}\n" +
			"spec:\n" +
			"{{ toYaml .Values.spec | indent 2 }}\n"),
	}
	disabled := map[string]any{"enabled": false}

	tests := []struct {
		name    string
		refs    []ComponentRef
		wantErr string
		code    errors.ErrorCode
	}{
		{
			name: "CRD in a partial or notes, which Helm does not deploy",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/_crds.yaml"}, PreManifestFiles: []string{"components/a/NOTES.txt"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "same CRD from two components is rejected and names both owners",
			refs: []ComponentRef{
				{Name: "agentgateway-crds", ManifestFiles: []string{"components/a/gateway.yaml"}},
				{Name: "gateway-api-crds", ManifestFiles: []string{"components/b/gateway.yaml"}},
			},
			wantErr: "httproutes.gateway.networking.k8s.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "same file listed by two components is rejected",
			refs: []ComponentRef{
				{Name: "agentgateway-crds", ManifestFiles: []string{"components/b/inference.yaml"}},
				{Name: "gateway-api-crds", ManifestFiles: []string{"components/b/inference.yaml"}},
			},
			wantErr: "inferencepools.inference.networking.k8s.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "pre-manifest CRDs count toward ownership",
			refs: []ComponentRef{
				{Name: "agentgateway-crds", PreManifestFiles: []string{"components/a/gateway.yaml"}},
				{Name: "gateway-api-crds", ManifestFiles: []string{"components/b/gateway.yaml"}},
			},
			wantErr: "httproutes.gateway.networking.k8s.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "both components present but only one installs the CRDs",
			refs: []ComponentRef{
				{Name: "agentgateway-crds", Chart: "agentgateway-crds", Source: "oci://example"},
				{Name: "gateway-api-crds", ManifestFiles: []string{"components/a/gateway.yaml", "components/b/inference.yaml"}},
			},
		},
		{
			name: "one component listing a CRD twice is not a conflict",
			refs: []ComponentRef{
				{Name: "gateway-api-crds", ManifestFiles: []string{"components/a/gateway.yaml", "components/b/gateway.yaml"}},
			},
		},
		{
			name: "a disabled component owns nothing",
			refs: []ComponentRef{
				{Name: "agentgateway-crds", ManifestFiles: []string{"components/a/gateway.yaml"}, Overrides: disabled},
				{Name: "gateway-api-crds", ManifestFiles: []string{"components/b/gateway.yaml"}},
			},
		},
		{
			name: "shared non-CRD objects are out of scope",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/namespace.yaml", "components/a/templated.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/namespace.yaml"}},
			},
		},
		{
			name: "commented kind and separator lines still split and match",
			refs: []ComponentRef{
				{Name: "agentgateway-crds", ManifestFiles: []string{"components/a/commented.yaml"}},
				{Name: "gateway-api-crds", ManifestFiles: []string{"components/b/commented.yaml"}},
			},
			wantErr: "grpcroutes.gateway.networking.k8s.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a templated CRD with a static name is still checked",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/templated-crd.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a CRD whose name is a template action is skipped, not rejected",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/templated-name.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a CRD inside a conditional template block is skipped",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/conditional.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a quoted templated name is skipped, not compared as text",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/quoted-template-name.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/quoted-template-name.yaml"}},
			},
		},
		{
			name: "a conditional that spans document separators is skipped",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/conditional-across-docs.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a conditional field inside an unconditional CRD does not hide it",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/conditional-field.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a name chosen by a template branch is skipped",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/conditional-name.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a name a left-trimming action can extend is skipped",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/trimmed-suffix.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a static name after a closed template block is still checked",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/conditional-label.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a CRD inside a template comment is not installed",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/template-comment.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a quoted kind key is still recognized",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/quoted-kind.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a block opened inline on a nested line still guards the name",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/deep-inline-conditional.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a name inside a block whose markers parse as strings is skipped",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/quoted-block-markers.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a block scalar name is not read as its header",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/block-scalar-name.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/block-scalar-name.yaml"}},
			},
		},
		{
			name: "a static name the line reader cannot read is decoded",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/static-block-scalar.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a name line inside a multi-line flow mapping is not the name",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/flow-before-name.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a name line inside a multi-line quoted scalar is not the name",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/quoted-before-name.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a separator followed by a tag still ends the document",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/tagged-separator.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "the document after a tagged separator is read",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/tagged-separator.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/widgets.yaml"}},
			},
			wantErr: "widgets.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a left-trimmed block that adds a sibling field does not hide the name",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/block-after-name.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a block that trims on both sides can extend the name",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/right-trimmed-block-after-name.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a trimming comment on the name line can join it to the next action",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/trimming-comment-on-name.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a trimming comment on its own line does not hide the name",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/trimming-comments-around-name.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a templated CRD with a spaced kind key is still recognized",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/spaced-kind-crd.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a byte order mark does not hide a CRD",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/bom.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a hash without a leading space is part of the name",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/hash-in-name.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a null name is no name",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/null-name.yaml"}},
			},
			wantErr: "has no metadata.name",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a quoted static name in a templated document is still checked",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/quoted-static-templated.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a block a CRD document leaves open guards the next document",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/block-left-open-by-crd.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a stray end does not cancel a later block",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/stray-end.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a name line inside an open value is not the name (tab before flow)",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/tab-before-flow.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a name line inside an open value is not the name (flow on own line)",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/flow-on-own-line.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a name line inside an open value is not the name (anchored flow)",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/anchored-flow.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a name line inside an open value is not the name (escaped closer)",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/escaped-closer.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a name line inside an open value is not the name (unclosed name quote)",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/unclosed-name-quote.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a quoted value closed on its line does not hide a templated document's name",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/quoted-annotation-templated.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a flow-style CRD document is still checked",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/flow-document.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "an object that only mentions the CRD kind is not a CRD",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/mentions-crd.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a templated key that opens a value hides the name lines after it",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/templated-key-opens-value.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a hash glued to a closing quote is not a comment",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/hash-glued-to-quote.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "is not valid YAML",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a metadata line inside a value opened before it is not the metadata",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/open-value-before-metadata.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a bracket in a comment does not hide a templated document's name",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/bracket-in-comment.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "an empty flow collection does not hide a templated document's name",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/empty-flow-before-name.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a quote in a comment does not hide a templated document's name",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/quote-in-comment.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a flow-style object of another kind is not a CRD owner",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/flow-configmap.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a kind line inside a value of an object with a spaced kind key is not a CRD",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/spaced-kind-configmap.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a flow mapping a comment leaves open does not supply the name",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/comment-in-flow-mapping.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a flow sequence a comment leaves open does not supply the name",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/comment-in-flow-sequence.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a flow collection closed on its line does not hide a templated document's name",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/closed-flow-before-name.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a second kind line inside a value does not make another object a CRD owner",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/block-configmap.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a templated document with two kind lines is skipped",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/templated-block-configmap.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
		},
		{
			name: "a missing manifest does not stop the check",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/absent.yaml", "components/b/backends.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/backends.yaml"}},
			},
			wantErr: "backends.example.io",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a CRD document that does not parse fails closed",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/broken-crd.yaml"}},
			},
			wantErr: "components/a/broken-crd.yaml",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a CRD document with no name fails closed",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/nameless-crd.yaml"}},
			},
			wantErr: "has no metadata.name",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "a missing manifest file is left for bundling to report",
			refs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"components/a/missing.yaml"}},
				{Name: "b", ManifestFiles: []string{"components/b/gateway.yaml"}},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateCRDOwnership(context.Background(), providertest.NewMap(files), tt.refs)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected an error containing %q, got nil", tt.wantErr)
			}
			errorstest.WantReportedCode(t, err, tt.code)
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error %q does not contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestValidateCRDOwnershipNamesBothOwners(t *testing.T) {
	files := map[string][]byte{
		"a.yaml": []byte(crdDoc("gateways.gateway.networking.k8s.io")),
		"b.yaml": []byte(crdDoc("gateways.gateway.networking.k8s.io")),
	}
	refs := []ComponentRef{
		{Name: "gateway-api-crds", ManifestFiles: []string{"b.yaml"}},
		{Name: "agentgateway-crds", ManifestFiles: []string{"a.yaml"}},
	}
	err := validateCRDOwnership(context.Background(), providertest.NewMap(files), refs)
	if err == nil {
		t.Fatal("expected an ownership error, got nil")
	}
	want := "CustomResourceDefinition gateways.gateway.networking.k8s.io is installed by both " +
		"agentgateway-crds and gateway-api-crds"
	if !strings.Contains(err.Error(), want) {
		t.Errorf("error %q does not contain %q", err, want)
	}

	var structured *errors.StructuredError
	if !stderrors.As(err, &structured) {
		t.Fatalf("error %T is not a StructuredError", err)
	}
	wantContext := map[string]any{
		"reason":     "crd-duplicate-owner",
		"crd":        "gateways.gateway.networking.k8s.io",
		"components": []string{"agentgateway-crds", "gateway-api-crds"},
		"files":      []string{"a.yaml", "b.yaml"},
	}
	if !reflect.DeepEqual(structured.Context, wantContext) {
		t.Errorf("context = %v, want %v", structured.Context, wantContext)
	}
}

func TestValidateCRDOwnershipHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	refs := []ComponentRef{{Name: "a", ManifestFiles: []string{"a.yaml"}}}
	err := validateCRDOwnership(ctx, providertest.NewMap(map[string][]byte{"a.yaml": []byte(crdDoc("x.example.io"))}), refs)
	if err == nil {
		t.Fatal("expected a context error, got nil")
	}
	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
	if want := "CRD ownership check canceled"; !strings.Contains(err.Error(), want) {
		t.Errorf("error %q does not contain %q, so the loop did not stop the check itself", err, want)
	}
}

// conflictingInferenceOverlay returns the eks-inference overlay with a
// gateway-api-crds ref that lists the manifest agentgateway-crds already
// carries, plus extra lines appended to that ref.
func conflictingInferenceOverlay(t *testing.T, embedded *EmbeddedDataProvider, extra string) *LayeredDataProvider {
	t.Helper()
	ctx := context.Background()
	overlay, err := embedded.ReadFile(ctx, overlaysDir+"eks-inference.yaml")
	if err != nil {
		t.Fatalf("read eks-inference overlay: %v", err)
	}
	conflicting := strings.Replace(string(overlay), "  componentRefs: []",
		"  componentRefs:\n"+
			"    - name: gateway-api-crds\n"+
			"      type: Helm\n"+
			"      manifestFiles:\n"+
			"        - components/agentgateway-crds/manifests/gateway-api-crds.yaml\n"+extra, 1)
	if conflicting == string(overlay) {
		t.Fatal("eks-inference overlay no longer has an empty componentRefs list to extend")
	}
	registry, err := embedded.ReadFile(ctx, RegistryFileName)
	if err != nil {
		t.Fatalf("read registry: %v", err)
	}
	provider, err := NewLayeredDataProvider(embedded, LayeredProviderConfig{
		ExternalDir: providertest.WriteDir(t, map[string][]byte{
			RegistryFileName:                   registry,
			overlaysDir + "eks-inference.yaml": []byte(conflicting),
		}),
	})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	t.Cleanup(func() { EvictCachedRegistry(provider) })
	return provider
}

// The way out of a conflict is to disable one owner in the overlay; a
// bundle-time --set cannot help, because bundling starts from a recipe that
// resolution already produced.
func TestBuilderAllowsOverlayDisabledCRDOwner(t *testing.T) {
	provider := conflictingInferenceOverlay(t, NewEmbeddedDataProvider(GetEmbeddedFS(), ""),
		"      overrides:\n        enabled: false\n")
	ctx := context.Background()
	result, err := NewBuilder(WithDataProvider(provider)).BuildFromCriteria(ctx,
		&Criteria{Service: CriteriaServiceEKS, Intent: CriteriaIntentInference})
	if err != nil {
		t.Fatalf("BuildFromCriteria() error = %v", err)
	}
	if err := result.ValidateCRDOwnership(ctx); err != nil {
		t.Errorf("ValidateCRDOwnership() error = %v, want the disabled owner ignored", err)
	}
}

// Guards a sentence in docs/integrator/data-extension.md, not a rule of the
// ownership check: on a recipe that takes agentgateway-crds from the
// platform-inference mixin, an overlay cannot disable that component, so only
// gateway-api-crds can be disabled there. Update the page if the mixin merge
// rule is relaxed and this starts to pass.
func TestBuilderRejectsDisablingMixinCRDOwner(t *testing.T) {
	provider := conflictingInferenceOverlay(t, NewEmbeddedDataProvider(GetEmbeddedFS(), ""),
		"    - name: agentgateway-crds\n      overrides:\n        enabled: false\n")
	_, err := NewBuilder(WithDataProvider(provider)).BuildFromCriteria(context.Background(),
		&Criteria{Service: CriteriaServiceEKS, Intent: CriteriaIntentInference})
	if err == nil {
		t.Fatal("BuildFromCriteria() succeeded, want the overlay's agentgateway-crds ref refused")
	}
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	if want := `mixin "platform-inference" component "agentgateway-crds" sets identity/sourcing field`; !strings.Contains(err.Error(), want) {
		t.Errorf("error %q does not contain %q", err, want)
	}
}

// captureCRDOwnershipWarnings returns what CheckCRDOwnership logs and the
// deprecation notices it issues for the rest of the test.
func captureCRDOwnershipWarnings(t *testing.T) (*bytes.Buffer, *[]deprecation.Notice) {
	t.Helper()
	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })
	var notices []deprecation.Notice
	previousWarn := warnDeprecated
	warnDeprecated = func(n deprecation.Notice) { notices = append(notices, n) }
	t.Cleanup(func() { warnDeprecated = previousWarn })
	return &logs, &notices
}

// An external overlay that adds gateway-api-crds beside the agentgateway-crds
// ref the platform-inference mixin carries, both listing the same vendored
// manifests, resolved before the check existed. Through v1.x it still
// resolves, with a warning that names both owners and a deprecation notice.
func TestBuilderWarnsOnDuplicateCRDOwners(t *testing.T) {
	ctx := context.Background()
	logs, notices := captureCRDOwnershipWarnings(t)
	provider := conflictingInferenceOverlay(t, NewEmbeddedDataProvider(GetEmbeddedFS(), ""), "")

	result, err := NewBuilder(WithDataProvider(provider)).BuildFromCriteria(ctx,
		&Criteria{Service: CriteriaServiceEKS, Intent: CriteriaIntentInference})
	if err != nil {
		t.Fatalf("BuildFromCriteria() error = %v, want the recipe accepted with a warning", err)
	}
	if want := "installed by both agentgateway-crds and gateway-api-crds"; !strings.Contains(logs.String(), want) {
		t.Errorf("warning %q does not contain %q", logs, want)
	}
	if len(*notices) != 1 || (*notices)[0] != crdOwnershipNotice {
		t.Errorf("deprecation notices = %+v, want one crdOwnershipNotice", *notices)
	}
	errorstest.WantReportedCode(t, result.ValidateCRDOwnership(ctx), errors.ErrCodeInvalidRequest)
}

func TestCheckCRDOwnership(t *testing.T) {
	files := map[string][]byte{
		"a.yaml": []byte(crdDoc("backends.example.io")),
		"b.yaml": []byte(crdDoc("backends.example.io")),
		"c.yaml": []byte(crdDoc("widgets.example.io")),
		"d.yaml": []byte("kind: CustomResourceDefinition\nmetadata:\n  name: [unclosed\n"),
	}
	duplicate := []ComponentRef{
		{Name: "a", ManifestFiles: []string{"a.yaml"}},
		{Name: "b", ManifestFiles: []string{"b.yaml"}},
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name        string
		ctx         context.Context
		result      *RecipeResult
		wantWarning string
		wantNotices int
		wantCode    errors.ErrorCode
	}{
		{name: "nil result", ctx: context.Background()},
		{
			name: "one owner per CRD",
			ctx:  context.Background(),
			result: &RecipeResult{provider: providertest.NewMap(files), ComponentRefs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"a.yaml"}},
				{Name: "c", ManifestFiles: []string{"c.yaml"}},
			}},
		},
		{
			name:        "duplicate owners are accepted with a warning",
			ctx:         context.Background(),
			result:      &RecipeResult{provider: providertest.NewMap(files), ComponentRefs: duplicate},
			wantWarning: "backends.example.io is installed by both a and b",
			wantNotices: 1,
		},
		{
			name: "a CRD document that cannot be read is warned about without the duplicate-owner notice",
			ctx:  context.Background(),
			result: &RecipeResult{provider: providertest.NewMap(files), ComponentRefs: []ComponentRef{
				{Name: "d", ManifestFiles: []string{"d.yaml"}},
			}},
			wantWarning: "is not valid YAML",
		},
		{
			name: "a manifest that cannot be read is warned about as an incomplete check",
			ctx:  context.Background(),
			result: &RecipeResult{provider: &pathErrorProvider{delegate: providertest.NewMap(files), failPath: "a.yaml", failErr: stderrors.New("disk fault")}, ComponentRefs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"a.yaml"}},
			}},
			wantWarning: "could not be completed",
		},
		{
			name: "a provider error that reports an invalid request is still an incomplete check",
			ctx:  context.Background(),
			result: &RecipeResult{provider: &pathErrorProvider{delegate: providertest.NewMap(files), failPath: "a.yaml", failErr: errors.New(errors.ErrCodeInvalidRequest, "external catalog read failed")}, ComponentRefs: []ComponentRef{
				{Name: "a", ManifestFiles: []string{"a.yaml"}},
			}},
			wantWarning: "could not be completed",
		},
		{
			name:     "a canceled context is still an error",
			ctx:      canceled,
			result:   &RecipeResult{provider: providertest.NewMap(files), ComponentRefs: duplicate},
			wantCode: errors.ErrCodeCanceled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs, notices := captureCRDOwnershipWarnings(t)
			err := tt.result.CheckCRDOwnership(tt.ctx)
			if tt.wantCode == "" && err != nil {
				t.Fatalf("CheckCRDOwnership() error = %v, want nil", err)
			}
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
			}
			if !strings.Contains(logs.String(), tt.wantWarning) || (tt.wantWarning == "" && logs.Len() > 0) {
				t.Errorf("warnings = %q, want %q", logs, tt.wantWarning)
			}
			if len(*notices) != tt.wantNotices {
				t.Errorf("deprecation notices = %+v, want %d", *notices, tt.wantNotices)
			}
		})
	}
}

// Through v1.x the check only warns, so nothing else stops a shipped recipe
// from giving one CRD two owners. Every embedded leaf must pass the check
// resolution enforces from v2.0.0.
func TestEmbeddedRecipesPassCRDOwnershipCheck(t *testing.T) {
	ctx := context.Background()
	store, err := buildMetadataStore(ctx, defaultEmbeddedProvider)
	if err != nil {
		t.Fatalf("buildMetadataStore: %v", err)
	}
	resolved := 0
	for name, overlay := range store.Overlays {
		if overlay.Spec.Criteria == nil {
			continue
		}
		resolved++
		t.Run(name, func(t *testing.T) {
			result, err := store.BuildRecipeResult(ctx, overlay.Spec.Criteria)
			if err != nil {
				t.Fatalf("resolving %s: %v", name, err)
			}
			if err := result.ValidateCRDOwnership(ctx); err != nil {
				t.Errorf("%s fails the CRD ownership check: %v", name, err)
			}
		})
	}
	if resolved == 0 {
		t.Fatal("no overlay with criteria was found -- the overlay walker is broken")
	}
}

func TestRecipeResultValidateCRDOwnershipNilReceiver(t *testing.T) {
	var r *RecipeResult
	if err := r.ValidateCRDOwnership(context.Background()); err != nil {
		t.Fatalf("nil RecipeResult: %v", err)
	}
}

// The check must read manifests through the provider the builder resolved
// with. An external-only catalog's files do not exist in the embedded one, so
// reading them there would treat both as missing and miss the conflict.
func TestBuilderChecksCRDOwnershipThroughExternalOnlyCatalog(t *testing.T) {
	ctx := context.Background()
	registry := "apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents:\n" +
		"  - name: first-crds\n    displayName: First\n    class: ops\n    helm:\n      defaultRepository: \"\"\n" +
		"  - name: second-crds\n    displayName: Second\n    class: ops\n    helm:\n      defaultRepository: \"\"\n"
	base := "apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: base\nspec:\n  componentRefs:\n" +
		"    - name: first-crds\n      type: Helm\n      manifestFiles:\n        - components/first-crds/manifests/crds.yaml\n" +
		"    - name: second-crds\n      type: Helm\n      manifestFiles:\n        - components/second-crds/manifests/crds.yaml\n"
	leaf := "apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: external-eks\n" +
		"spec:\n  base: base\n  criteria:\n    service: eks\n"
	provider, err := NewLayeredDataProvider(NewEmbeddedDataProvider(GetEmbeddedFS(), ""), LayeredProviderConfig{
		ExternalOnly: true,
		ExternalDir: providertest.WriteDir(t, map[string][]byte{
			RegistryFileName:                             []byte(registry),
			overlaysDir + "base.yaml":                    []byte(base),
			overlaysDir + "eks.yaml":                     []byte(leaf),
			"components/first-crds/manifests/crds.yaml":  []byte(crdDoc("widgets.external.example.io")),
			"components/second-crds/manifests/crds.yaml": []byte(crdDoc("widgets.external.example.io")),
		}),
	})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	t.Cleanup(func() { EvictCachedRegistry(provider) })

	logs, _ := captureCRDOwnershipWarnings(t)
	if _, err = NewBuilder(WithDataProvider(provider)).BuildFromCriteria(ctx, &Criteria{Service: CriteriaServiceEKS}); err != nil {
		t.Fatalf("BuildFromCriteria() error = %v, want the recipe accepted with a warning", err)
	}
	if want := "widgets.external.example.io is installed by both first-crds and second-crds"; !strings.Contains(logs.String(), want) {
		t.Errorf("warning %q does not name the CRD and both owners (%q)", logs, want)
	}
}

// notFoundProvider reports every file as absent with a structured error, as a
// DataProvider that is not backed by a filesystem may.
type notFoundProvider struct{ *providertest.Provider }

func (notFoundProvider) ReadFile(context.Context, string) ([]byte, error) {
	return nil, errors.New(errors.ErrCodeNotFound, "no such manifest")
}

func TestValidateCRDOwnershipSkipsStructuredNotFound(t *testing.T) {
	refs := []ComponentRef{{Name: "a", ManifestFiles: []string{"components/a/missing.yaml"}}}
	provider := notFoundProvider{providertest.NewMap(nil)}
	if err := validateCRDOwnership(context.Background(), provider, refs); err != nil {
		t.Errorf("a manifest the provider reports as not found failed the check: %v", err)
	}
}

func TestYAMLDocuments(t *testing.T) {
	tests := []struct {
		name string
		text string
		want []string
	}{
		{"no separator", "a: 1\n", []string{"a: 1\n"}},
		{"empty", "", []string{""}},
		{"two documents", "a: 1\n---\nb: 2\n", []string{"a: 1\n", "\nb: 2\n"}},
		{"leading separator", "---\na: 1\n", []string{"", "\na: 1\n"}},
		{"separator with a comment", "a: 1\n--- # next\nb: 2\n", []string{"a: 1\n", " # next\nb: 2\n"}},
		{"separator with a tag", "a: 1\n--- !!map\nb: 2\n", []string{"a: 1\n", " !!map\nb: 2\n"}},
		{"separator before a tab", "a: 1\n---\tb: 2\n", []string{"a: 1\n", "\tb: 2\n"}},
		{"CRLF line endings", "a: 1\r\n---\r\nb: 2\r\n", []string{"a: 1\r\n", "\r\nb: 2\r\n"}},
		{"separator as the last line", "a: 1\n---", []string{"a: 1\n", ""}},
		{"four dashes is content", "a: 1\n----\nb: 2\n", []string{"a: 1\n----\nb: 2\n"}},
		{"indented dashes are content", "a:\n  ---\n", []string{"a:\n  ---\n"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := yamlDocuments(tt.text); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("yamlDocuments(%q) = %q, want %q", tt.text, got, tt.want)
			}
		})
	}
}

// The check runs on every resolution, so its cost on the vendored Gateway API
// manifests, the largest CRD files a shipped recipe lists, is worth watching.
func BenchmarkValidateCRDOwnershipVendoredGatewayAPI(b *testing.B) {
	ctx := context.Background()
	refs := []ComponentRef{{Name: "agentgateway-crds", ManifestFiles: []string{
		"components/agentgateway-crds/manifests/gateway-api-crds.yaml",
		"components/agentgateway-crds/manifests/inference-extension-crds.yaml",
	}}}
	b.ReportAllocs()
	for b.Loop() {
		if err := validateCRDOwnership(ctx, nil, refs); err != nil {
			b.Fatal(err)
		}
	}
}

// On a recipe that takes agentgateway-crds from the platform-inference mixin,
// an overlay cannot swap the CRD owner, but a --data directory can replace the
// mixin file. The replacement declares gateway-api-crds and another gateway,
// whose inference gateway declaration comes from its registry entry or, through
// v1.x, from the deprecated override on the mixin's ref, which warns.
func TestBuilderResolvesReplacedInferenceMixin(t *testing.T) {
	const (
		registry = `apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: example-gateway
    displayName: example-gateway
    class: ops
    helm:
      defaultRepository: https://charts.example.com
      defaultChart: example-gateway
      defaultVersion: v1.0.0
      defaultNamespace: example-gateway-system
`
		registryDeclaration = `    inferenceGateway:
      gatewayClass: example-gateway-class
`
		mixin = `kind: RecipeMixin
apiVersion: aicr.run/v1beta1
metadata:
  name: platform-inference
spec:
  componentRefs:
    - name: gateway-api-crds
      type: Helm
      manifestFiles:
        - components/agentgateway-crds/manifests/gateway-api-crds.yaml
        - components/agentgateway-crds/manifests/inference-extension-crds.yaml

    - name: example-gateway
      type: Helm
%s      dependencyRefs:
        - gateway-api-crds
        - cert-manager
`
		overrideDeclaration = `      overrides:
        inferenceGateway:
          gatewayClass: example-gateway-class
`
		// A mixin may declare the gateway on a component it introduces; it
		// may not make an already chained component the gateway.
		typedDeclaration = `      inferenceGateway:
        gatewayClass: example-gateway-class
`
	)
	tests := []struct {
		name         string
		registry     string
		mixin        string
		wantTyped    bool
		wantOverride bool
	}{
		{"declared in the registry", registry + registryDeclaration, fmt.Sprintf(mixin, ""), true, false},
		{"deprecated override on the mixin ref", registry, fmt.Sprintf(mixin, overrideDeclaration), false, true},
		{"declared on the ref the mixin introduces", registry, fmt.Sprintf(mixin, typedDeclaration), true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider, err := NewLayeredDataProvider(NewEmbeddedDataProvider(GetEmbeddedFS(), ""), LayeredProviderConfig{
				ExternalDir: providertest.WriteDir(t, map[string][]byte{
					RegistryFileName:                 []byte(tt.registry),
					"mixins/platform-inference.yaml": []byte(tt.mixin),
				}),
			})
			if err != nil {
				t.Fatalf("NewLayeredDataProvider: %v", err)
			}
			t.Cleanup(func() { EvictCachedRegistry(provider) })

			logs, notices := captureCRDOwnershipWarnings(t)
			ctx := context.Background()
			result, err := NewBuilder(WithDataProvider(provider)).BuildFromCriteria(ctx,
				&Criteria{Service: CriteriaServiceEKS, Intent: CriteriaIntentInference})
			if err != nil {
				t.Fatalf("BuildFromCriteria() error = %v", err)
			}
			if err := result.ValidateCRDOwnership(ctx); err != nil {
				t.Errorf("ValidateCRDOwnership() error = %v", err)
			}
			if logs.Len() != 0 {
				t.Errorf("warnings = %q, want none", logs)
			}
			wantNotices := 0
			if tt.wantOverride {
				wantNotices = 1
			}
			if len(*notices) != wantNotices || (wantNotices == 1 && (*notices)[0].Anchor != inferenceGatewayOverrideAnchor) {
				t.Errorf("notices = %v, want %d inference gateway override notice(s)", *notices, wantNotices)
			}

			owner := result.GetComponentRef("gateway-api-crds")
			if owner == nil || !owner.IsEnabled() || len(owner.ManifestFiles) != 2 {
				t.Fatalf("gateway-api-crds ref = %+v, want it enabled with both CRD manifests", owner)
			}
			if ref := result.GetComponentRef("agentgateway-crds"); ref != nil {
				t.Errorf("agentgateway-crds ref = %+v, want the replaced mixin to leave it out", ref)
			}
			gateway := result.GetComponentRef("example-gateway")
			if gateway == nil || !slices.Contains(gateway.DependencyRefs, "gateway-api-crds") {
				t.Fatalf("example-gateway ref = %+v, want it to depend on gateway-api-crds", gateway)
			}
			if typed := gateway.InferenceGateway != nil && gateway.InferenceGateway.GatewayClass == "example-gateway-class"; typed != tt.wantTyped {
				t.Errorf("example-gateway inferenceGateway = %+v, want the registry declaration: %v", gateway.InferenceGateway, tt.wantTyped)
			}
			if _, declared := gateway.Overrides[InferenceGatewayOverrideKey]; declared != tt.wantOverride {
				t.Errorf("example-gateway overrides = %v, want the deprecated declaration: %v", gateway.Overrides, tt.wantOverride)
			}
		})
	}
}

// A build with the check deferred says nothing; the caller's own call does.
func TestBuilderDefersCRDOwnershipCheck(t *testing.T) {
	provider := conflictingInferenceOverlay(t, NewEmbeddedDataProvider(GetEmbeddedFS(), ""), "")
	logs, _ := captureCRDOwnershipWarnings(t)
	ctx := context.Background()
	result, err := NewBuilder(WithDataProvider(provider)).BuildFromCriteria(ctx,
		&Criteria{Service: CriteriaServiceEKS, Intent: CriteriaIntentInference}, WithDeferredCRDOwnershipCheck())
	if err != nil {
		t.Fatalf("BuildFromCriteria() error = %v", err)
	}
	if logs.Len() != 0 {
		t.Errorf("warnings during the build = %q, want none", logs)
	}
	if err := result.CheckCRDOwnership(ctx); err != nil {
		t.Fatalf("CheckCRDOwnership() error = %v", err)
	}
	if !strings.Contains(logs.String(), "is installed by both") {
		t.Errorf("warnings = %q, want one naming the duplicate CRD owners", logs)
	}
}

func TestRecipeResultManifestCRDs(t *testing.T) {
	files := map[string][]byte{
		"pre.yaml":    []byte(crdDoc("early.example.io")),
		"a.yaml":      []byte(crdDoc("gateways.example.io") + "---\n" + crdDoc("routes.example.io")),
		"b.yaml":      []byte(crdDoc("backends.example.io")),
		"c.yaml":      []byte(crdDoc("kustomized.example.io")),
		"d.yaml":      []byte(crdDoc("disabled.example.io")),
		"e.yaml":      []byte(crdDoc("chartonly.example.io")),
		"plain.yaml":  []byte("kind: ConfigMap\nmetadata:\n  name: plain\n"),
		"broken.yaml": []byte("kind: CustomResourceDefinition\nmetadata: {name: [unclosed\n"),
		"templated-crd.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n" +
			"metadata:\n  name: {{ (index .Values \"templated\").crdName }}\n"),
		"gated-crd.yaml": []byte("{{- if (index .Values \"gated\").withCRDs }}\n" + crdDoc("gated.example.io") + "{{- end }}\n"),
		"listed-crd.yaml": []byte("apiVersion: v1\nkind: List\nitems:\n" +
			"- apiVersion: apiextensions.k8s.io/v1\n  kind: CustomResourceDefinition\n  metadata:\n    name: listed.example.io\n"),
		"failing.yaml":     []byte("{{ fail \"not configured\" }}\n"),
		"failing-too.yaml": []byte("{{ fail \"not configured either\" }}\n"),
		"nameless-crd.yaml": []byte("{{- /* rendered */ -}}\napiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\nmetadata:\n  labels: {}\n"),
		"templated-plain.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Namespace }}\n"),
		"unset-key-crd.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n" +
			"metadata:\n  name: {{ .Values.prefix }}widgets.example.io\n"),
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name     string
		ctx      context.Context
		refs     []ComponentRef
		want     []inventory.ManifestCRDs
		wantCode errors.ErrorCode
		wantText string
		// wantUnknown is text each unknown reason in want holds; want gives
		// the reasons as "?".
		wantUnknown string
		// unbound leaves the result without a data provider, as one built
		// outside recipe resolution is.
		unbound bool
	}{
		{
			name: "each enabled component that installs a CRD",
			ctx:  context.Background(),
			refs: []ComponentRef{
				{Name: "crds-only", Type: ComponentTypeHelm, Namespace: "crds-system",
					PreManifestFiles: []string{"pre.yaml"}, ManifestFiles: []string{"a.yaml", "plain.yaml"}},
				{Name: "with-chart", Type: ComponentTypeHelm, Source: "oci://example", Namespace: "chart-system",
					ManifestFiles: []string{"b.yaml"}},
				{Name: "kustomized", Type: ComponentTypeKustomize, Source: "https://example.com/repo",
					Tag: "v1.0.0", Namespace: "kustomized-system", PreManifestFiles: []string{"c.yaml"}},
				{Name: "disabled", Type: ComponentTypeHelm, Namespace: "disabled-system",
					ManifestFiles: []string{"d.yaml"}, Overrides: map[string]any{"enabled": false}},
				{Name: "chart-only", Type: ComponentTypeHelm, Chart: "example", Namespace: "only-system",
					ManifestFiles: []string{"e.yaml"}},
				{Name: "no-crds", Type: ComponentTypeHelm, Source: "oci://example", Namespace: "plain-system",
					ManifestFiles: []string{"plain.yaml"}},
			},
			want: []inventory.ManifestCRDs{
				{Component: "crds-only", Namespace: "crds-system",
					Pre: []string{"early.example.io"}, Post: []string{"gateways.example.io", "routes.example.io"}},
				{Component: "with-chart", Namespace: "chart-system", WithChart: true,
					Post: []string{"backends.example.io"}},
				// A Kustomize component's source is a git repository, not a chart.
				{Component: "kustomized", Namespace: "kustomized-system", Pre: []string{"kustomized.example.io"}},
				{Component: "chart-only", Namespace: "only-system", ChartOnly: true,
					Post: []string{"chartonly.example.io"}},
			},
		},
		{
			// Resolution tolerates the gap; a listing that left the file's
			// CRDs out would let a caller report them as checked. The other
			// phase is still read, and so are the files beside it, each of
			// which renders on its own, templated or not.
			name: "a manifest file the data does not hold",
			ctx:  context.Background(),
			refs: []ComponentRef{{Name: "gone", Namespace: "gone-system",
				PreManifestFiles: []string{"pre.yaml"},
				ManifestFiles:    []string{"a.yaml", "missing.yaml", "unset-key-crd.yaml"}}},
			want: []inventory.ManifestCRDs{{Component: "gone", Namespace: "gone-system",
				Pre:  []string{"early.example.io"},
				Post: []string{"gateways.example.io", "routes.example.io", "widgets.example.io"}, PostUnknown: "?"}},
			wantUnknown: "missing.yaml",
		},
		{
			name: "a pre-manifest file the data does not hold",
			ctx:  context.Background(),
			refs: []ComponentRef{{Name: "gone", Namespace: "gone-system", PreManifestFiles: []string{"missing.yaml"}}},
			want: []inventory.ManifestCRDs{{Component: "gone", Namespace: "gone-system",
				PreUnknown: "?"}},
			wantUnknown: "component gone",
		},
		{
			// Rendering without the component's values would read a gated
			// or templated CRD wrong, so a values file that cannot be read
			// is an error even beside a static CRD.
			name: "a values file the data does not hold",
			ctx:  context.Background(),
			refs: []ComponentRef{{Name: "valueless", Namespace: "valueless-system",
				ManifestFiles: []string{"b.yaml"}, ValuesFile: "missing-values.yaml"}},
			wantCode: errors.ErrCodeInternal,
			wantText: "missing-values.yaml",
		},
		{
			// Values are resolved only for a component with manifest files.
			name: "a missing values file on a component without manifest files",
			ctx:  context.Background(),
			refs: []ComponentRef{
				{Name: "chart-only-values", Type: ComponentTypeHelm, Source: "oci://example",
					Namespace: "values-system", ValuesFile: "missing-values.yaml"},
				{Name: "with-chart", Type: ComponentTypeHelm, Source: "oci://example", Namespace: "chart-system",
					ManifestFiles: []string{"b.yaml"}},
			},
			want: []inventory.ManifestCRDs{{Component: "with-chart", Namespace: "chart-system", WithChart: true,
				Post: []string{"backends.example.io"}}},
		},
		{
			// Helm installs widgets.example.io: it strips the "<no value>"
			// text/template renders for the unset key.
			name: "a CRD name built from an unset key reads as Helm installs it",
			ctx:  context.Background(),
			refs: []ComponentRef{{Name: "unset", Namespace: "unset-system",
				ManifestFiles: []string{"unset-key-crd.yaml"}}},
			want: []inventory.ManifestCRDs{{Component: "unset", Namespace: "unset-system",
				Post: []string{"widgets.example.io"}}},
		},
		{
			name: "a templated CRD name renders from the component's values",
			ctx:  context.Background(),
			refs: []ComponentRef{{Name: "templated", Namespace: "templated-system",
				ManifestFiles: []string{"templated-crd.yaml"},
				Overrides:     map[string]any{"crdName": "rendered.example.io"}}},
			want: []inventory.ManifestCRDs{{Component: "templated", Namespace: "templated-system",
				Post: []string{"rendered.example.io"}}},
		},
		{
			name: "a CRD behind a template block the values turn off",
			ctx:  context.Background(),
			refs: []ComponentRef{{Name: "gated", Namespace: "gated-system",
				ManifestFiles: []string{"gated-crd.yaml", "b.yaml"},
				Overrides:     map[string]any{"withCRDs": false}}},
			want: []inventory.ManifestCRDs{{Component: "gated", Namespace: "gated-system",
				Post: []string{"backends.example.io"}}},
		},
		{
			name: "a CRD behind a template block the values turn on",
			ctx:  context.Background(),
			refs: []ComponentRef{{Name: "gated", Namespace: "gated-system",
				ManifestFiles: []string{"gated-crd.yaml"},
				Overrides:     map[string]any{"withCRDs": true}}},
			want: []inventory.ManifestCRDs{{Component: "gated", Namespace: "gated-system",
				Post: []string{"gated.example.io"}}},
		},
		{
			name: "a CRD inside a List",
			ctx:  context.Background(),
			refs: []ComponentRef{{Name: "listed", Namespace: "listed-system",
				ManifestFiles: []string{"listed-crd.yaml"}}},
			want: []inventory.ManifestCRDs{{Component: "listed", Namespace: "listed-system",
				Post: []string{"listed.example.io"}}},
		},
		{
			// A guess at what a failing template would install could pass for
			// a complete listing.
			name: "a template that calls fail",
			ctx:  context.Background(),
			refs: []ComponentRef{
				// Each file renders on its own: the templated one beside the
				// failures is still read, and the reason names the first
				// failure in listed order.
				{Name: "failing", ManifestFiles: []string{"failing-too.yaml", "unset-key-crd.yaml", "failing.yaml",
					"b.yaml"}},
				{Name: "with-chart", Type: ComponentTypeHelm, Source: "oci://example", Namespace: "chart-system",
					ManifestFiles: []string{"b.yaml"}},
			},
			want: []inventory.ManifestCRDs{
				{Component: "failing", Post: []string{"widgets.example.io", "backends.example.io"}, PostUnknown: "?"},
				{Component: "with-chart", Namespace: "chart-system", WithChart: true,
					Post: []string{"backends.example.io"}},
			},
			wantUnknown: "failing-too.yaml",
		},
		{
			name: "a CRD that renders without a name",
			ctx:  context.Background(),
			refs: []ComponentRef{{Name: "nameless", ManifestFiles: []string{"nameless-crd.yaml", "b.yaml"}}},
			want: []inventory.ManifestCRDs{{Component: "nameless", Post: []string{"backends.example.io"},
				PostUnknown: "?"}},
			wantUnknown: "nameless-crd.yaml",
		},
		{
			name: "a templated file that names no CRD",
			ctx:  context.Background(),
			refs: []ComponentRef{{Name: "plain", Namespace: "plain-system",
				ManifestFiles: []string{"templated-plain.yaml", "b.yaml"}}},
			want: []inventory.ManifestCRDs{{Component: "plain", Namespace: "plain-system",
				Post: []string{"backends.example.io"}}},
		},
		{
			name:        "a CRD whose name cannot be read",
			ctx:         context.Background(),
			refs:        []ComponentRef{{Name: "broken", ManifestFiles: []string{"broken.yaml"}}},
			want:        []inventory.ManifestCRDs{{Component: "broken", PostUnknown: "?"}},
			wantUnknown: "broken.yaml",
		},
		{
			// No bound provider reads the embedded catalog, where a recipe's
			// manifest paths resolve.
			name:    "a result with no data provider bound",
			ctx:     context.Background(),
			unbound: true,
			refs: []ComponentRef{{Name: "kubeflow-training-operator", Namespace: "kubeflow",
				ManifestFiles: []string{"components/kubeflow-training-operator/manifests/kubeflow.org_jaxjobs.yaml"}}},
			want: []inventory.ManifestCRDs{{Component: "kubeflow-training-operator", Namespace: "kubeflow",
				Post: []string{"jaxjobs.kubeflow.org"}}},
		},
		{
			name:     "a canceled context",
			ctx:      canceled,
			refs:     []ComponentRef{{Name: "a", ManifestFiles: []string{"a.yaml"}}},
			wantCode: errors.ErrCodeCanceled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := &RecipeResult{ComponentRefs: tt.refs}
			if !tt.unbound {
				result.BindDataProvider(providertest.NewMap(files))
			}

			got, err := result.ManifestCRDs(tt.ctx, nil)
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantText)
				return
			}
			if err != nil {
				t.Fatalf("ManifestCRDs() error = %v", err)
			}
			for i := range got {
				for _, reason := range []*string{&got[i].PreUnknown, &got[i].PostUnknown} {
					if *reason == "" {
						continue
					}
					if !strings.Contains(*reason, tt.wantUnknown) || errorCode.MatchString(*reason) {
						t.Errorf("%s unknown reason = %q, want it to name %q without an error code",
							got[i].Component, *reason, tt.wantUnknown)
					}
					*reason = "?"
				}
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ManifestCRDs() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestManifestCRDsWithAReleaseRenderer covers a render that renders a
// release's files together, as the flux renderer does: without one of its
// files it is not run, and only the files with no template action are read,
// while after it renders each file's CRDs are read on their own.
func TestManifestCRDsWithAReleaseRenderer(t *testing.T) {
	files := map[string][]byte{
		"a.yaml": []byte(crdDoc("gateways.example.io") + "---\n" + crdDoc("routes.example.io")),
		"b.yaml": []byte(crdDoc("backends.example.io")),
		"templated-crd.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n" +
			"metadata:\n  name: {{ .Values.prefix }}widgets.example.io\n"),
		"nameless-crd.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n" +
			"metadata:\n  labels: {}\n"),
	}
	var calls int
	var together ManifestRender = func(_ *ComponentRef, _ bool, _ map[string]any, in map[string][]byte) (map[string][]byte, error) {
		calls++
		return in, nil
	}
	tests := []struct {
		name        string
		files       []string
		wantPost    []string
		wantUnknown string
		wantCalls   int
	}{
		{"a file the data does not hold", []string{"a.yaml", "missing.yaml", "templated-crd.yaml"},
			[]string{"gateways.example.io", "routes.example.io"}, "missing.yaml", 0},
		{"a rendered CRD without a name", []string{"nameless-crd.yaml", "b.yaml"},
			[]string{"backends.example.io"}, "nameless-crd.yaml", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls = 0
			result := &RecipeResult{ComponentRefs: []ComponentRef{{Name: "a", Namespace: "a-system",
				ManifestFiles: tt.files}}}
			result.BindDataProvider(providertest.NewMap(files))

			got, err := result.ManifestCRDs(context.Background(), together)
			if err != nil || len(got) != 1 {
				t.Fatalf("ManifestCRDs() = %+v, %v, want one entry", got, err)
			}
			if !reflect.DeepEqual(got[0].Post, tt.wantPost) || calls != tt.wantCalls {
				t.Errorf("Post = %v after %d renders, want %v after %d", got[0].Post, calls, tt.wantPost, tt.wantCalls)
			}
			if reason := got[0].PostUnknown; !strings.Contains(reason, tt.wantUnknown) || errorCode.MatchString(reason) {
				t.Errorf("PostUnknown = %q, want it to name %s without an error code", reason, tt.wantUnknown)
			}
		})
	}
}

// TestManifestCRDsFailsOnARenderError keeps a render error other than an
// unknown answer, here a read the renderer could not make, from passing for
// one: it fails the listing.
func TestManifestCRDsFailsOnARenderError(t *testing.T) {
	result := &RecipeResult{ComponentRefs: []ComponentRef{{Name: "a", Namespace: "a-system",
		ManifestFiles: []string{"a.yaml"}}}}
	result.BindDataProvider(providertest.NewMap(map[string][]byte{"a.yaml": []byte(crdDoc("gateways.example.io"))}))
	render := func(*ComponentRef, bool, map[string]any, map[string][]byte) (map[string][]byte, error) {
		return nil, errors.New(errors.ErrCodeInternal, "renderer broke")
	}

	_, err := result.ManifestCRDs(context.Background(), render)
	errorstest.WantError(t, err, errors.ErrCodeInternal, "renderer broke")

	// An unknown answer given once the caller has given up is that, not an
	// unknown release.
	ctx, cancel := context.WithCancel(context.Background())
	unknown := func(*ComponentRef, bool, map[string]any, map[string][]byte) (map[string][]byte, error) {
		cancel()
		return nil, errors.New(errors.ErrCodeInvalidRequest, "does not render")
	}
	comps, err := result.ManifestCRDs(ctx, unknown)
	if err == nil {
		t.Errorf("ManifestCRDs() after cancel = %+v, want an error, not a release left unknown", comps)
	}

	// Nor is a render that succeeds once the caller has given up and leaves a
	// CRD without a name.
	ctx, cancel = context.WithCancel(context.Background())
	nameless := func(*ComponentRef, bool, map[string]any, map[string][]byte) (map[string][]byte, error) {
		cancel()
		return map[string][]byte{"a.yaml": []byte("apiVersion: apiextensions.k8s.io/v1\n" +
			"kind: CustomResourceDefinition\nmetadata:\n  labels: {}\n")}, nil
	}
	comps, err = result.ManifestCRDs(ctx, nameless)
	if errorstest.ReportedCode(err) != errors.ErrCodeCanceled {
		t.Errorf("ManifestCRDs() after cancel = %+v, %v, want the abort reported as canceled", comps, err)
	}
}

// TestEveryLeafManifestCRDsRender renders the manifest files of every embedded
// overlay with criteria, intermediates included, with its values, as
// upgrade-check does for a recipe target under every deployer but flux, whose
// renderer TestEveryLeafManifestCRDsRenderUnderFlux in pkg/client/v1 sweeps. A
// file that fails to render there lists its release as unchecked and leaves
// the CRD owners section partly checked for that recipe.
func TestEveryLeafManifestCRDsRender(t *testing.T) {
	ctx := context.Background()
	store, err := loadMetadataStore(ctx)
	if err != nil {
		t.Fatalf("loadMetadataStore: %v", err)
	}
	for name, overlay := range store.Overlays {
		if overlay.Spec.Criteria == nil {
			continue
		}
		t.Run(name, func(t *testing.T) {
			result, err := store.BuildRecipeResult(ctx, overlay.Spec.Criteria)
			if err != nil {
				t.Fatalf("BuildRecipeResult(%s): %v", name, err)
			}
			comps, err := result.ManifestCRDs(ctx, nil)
			if err != nil {
				t.Fatalf("ManifestCRDs(%s): %v", name, err)
			}
			for _, c := range comps {
				if c.PreUnknown != "" || c.PostUnknown != "" {
					t.Errorf("ManifestCRDs(%s) %s: %q %q", name, c.Component, c.PreUnknown, c.PostUnknown)
				}
			}
		})
	}
}

// errorCode matches the "[CODE]" a structured error's text carries, which a
// reason a person reads leaves out.
var errorCode = regexp.MustCompile(`\[[A-Z_]+\]`)
