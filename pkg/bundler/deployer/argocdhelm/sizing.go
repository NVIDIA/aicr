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

package argocdhelm

import (
	"bytes"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
)

// validateSizing rejects install-time sizing the chart could not render: a
// negative default count, rows for a component that does not read its
// values from static/, and rows out of order.
func (g *Generator) validateSizing() error {
	if g.SizingNodeCount < 0 {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("sizing node count must be zero or positive, got %d", g.SizingNodeCount))
	}
	for name, rows := range g.SizingRows {
		var ref *recipe.ComponentRef
		for i := range g.RecipeResult.ComponentRefs {
			if g.RecipeResult.ComponentRefs[i].Name == name {
				ref = &g.RecipeResult.ComponentRefs[i]
			}
		}
		if ref == nil || !ref.HasExternalChart() || g.VendorCharts {
			return errors.New(errors.ErrCodeInternal, fmt.Sprintf(
				"component %q has install-time sizing rows but does not install an upstream chart from static values", name))
		}
		for i := range rows {
			if rows[i].MaxNodes <= 0 || (i > 0 && rows[i].MaxNodes <= rows[i-1].MaxNodes) {
				return errors.New(errors.ErrCodeInternal, fmt.Sprintf(
					"component %q sizing rows must have positive, strictly ascending maxNodes", name))
			}
		}
	}
	return nil
}

// sizingRowsDocument is the content of sizing/<name>.yaml.
func sizingRowsDocument(rows []SizingRow) map[string]any {
	tiers := make([]any, 0, len(rows))
	for _, r := range rows {
		values := r.Values
		if values == nil {
			values = map[string]any{}
		}
		tiers = append(tiers, map[string]any{"maxNodes": r.MaxNodes, "values": values})
	}
	return map[string]any{"tiers": tiers}
}

// sizingCountGuard returns the template block prepended to every child
// Application template, sized or not: the chart always carries
// deployer.sizing.nodeCount, and the schema that constrains it can be
// skipped. It fails on a count that is not a whole number, zero or positive,
// and sets $aicrSizingNodeCount. The kind is checked before int64 converts
// the count, because int64 turns true into 1 and a numeric string into its
// number. The comparisons convert both operands to one type: --set
// delivers the count as int64 and a values file as float64, and Helm's
// comparison functions fail on that mix. A fractional count fails because
// int64 would truncate it into a lower row. An absent count is 0.
func sizingCountGuard() string {
	return fmt.Sprintf(`{{- $aicrSizingRawCount := ((.Values.%[1]s | default dict).%[2]s | default dict).nodeCount -}}
{{- if kindIs "invalid" $aicrSizingRawCount }}{{ $aicrSizingRawCount = 0 }}{{ end -}}
{{- if not (or (kindIs "int64" $aicrSizingRawCount) (kindIs "float64" $aicrSizingRawCount) (kindIs "int" $aicrSizingRawCount)) }}{{ fail (printf "%[1]s.%[2]s.nodeCount must be a whole number, zero or positive, got %%v (%%s)" $aicrSizingRawCount (kindOf $aicrSizingRawCount)) }}{{ end -}}
{{- $aicrSizingNodeCount := int64 $aicrSizingRawCount -}}
{{- if or (lt $aicrSizingNodeCount 0) (ne (float64 $aicrSizingRawCount) (float64 $aicrSizingNodeCount)) }}{{ fail (printf "%[1]s.%[2]s.nodeCount must be a whole number, zero or positive, got %%v" $aicrSizingRawCount) }}{{ end -}}
`, rootValuesDeployerKey, deployerSizingKey)
}

// sizingSelector returns the template block that picks componentName's row
// from the $aicrSizingNodeCount that sizingCountGuard sets, prepended to its
// child Application template after that guard. It sets $aicrSizingRow and
// $aicrSizingTier (0 when the selected row changes nothing). A count of 0,
// or above every row, selects nothing.
func sizingSelector(componentName string) string {
	return fmt.Sprintf(`{{- $aicrSizingRow := dict -}}
{{- $aicrSizingTier := 0 -}}
{{- $aicrSizingFound := false -}}
{{- if gt $aicrSizingNodeCount 0 -}}
{{- range $row := ((.Files.Get "%[1]s/%[2]s.yaml") | fromYaml | default dict).tiers -}}
{{- if and (not $aicrSizingFound) (le $aicrSizingNodeCount (int64 $row.maxNodes)) -}}
{{- $aicrSizingFound = true -}}
{{- if $row.values }}{{ $aicrSizingRow = $row.values }}{{ $aicrSizingTier = int64 $row.maxNodes }}{{ end -}}
{{- end -}}
{{- end -}}
{{- end -}}
`, sizingDir, componentName)
}

// addSizingAnnotations stamps the selected count on a sized child
// Application, and a placeholder for the tier annotation that
// renderSizingTierAnnotation turns into a conditional.
func addSizingAnnotations(app map[string]any) error {
	metadata, ok := app["metadata"].(map[string]any)
	if !ok {
		return errors.New(errors.ErrCodeInternal, "application manifest missing 'metadata'")
	}
	annotations, _ := metadata["annotations"].(map[string]any)
	if annotations == nil {
		annotations = map[string]any{}
		metadata["annotations"] = annotations
	}
	annotations[annotationSizingNodeCount] = "{{ $aicrSizingNodeCount }}"
	annotations[annotationSizingTier] = tierSentinel
	return nil
}

// renderSizingTierAnnotation replaces the tier annotation placeholder line
// with one rendered only when the selected row changes a value; a YAML map
// cannot hold a conditional entry.
func renderSizingTierAnnotation(out []byte) ([]byte, error) {
	marker := []byte(annotationSizingTier + ": " + tierSentinel + "\n")
	if bytes.Count(out, marker) != 1 {
		return nil, errors.New(errors.ErrCodeInternal, "sizing tier annotation placeholder not found exactly once")
	}
	at := bytes.Index(out, marker)
	lineStart := bytes.LastIndexByte(out[:at], '\n') + 1
	indent := string(out[lineStart:at])
	replacement := fmt.Sprintf("{{- if $aicrSizingTier }}\n%s%s: {{ $aicrSizingTier | quote }}\n{{- end }}\n",
		indent, annotationSizingTier)
	var b bytes.Buffer
	b.Write(out[:lineStart])
	b.WriteString(replacement)
	b.Write(out[at+len(marker):])
	return b.Bytes(), nil
}

// writeSizingReadme documents deployer.sizing.nodeCount in the bundle README when any
// component is sized at install.
func (g *Generator) writeSizingReadme(buf *strings.Builder) {
	if len(g.SizingRows) == 0 {
		return
	}
	sized := make([]string, 0, len(g.SizingRows))
	for name := range g.SizingRows {
		sized = append(sized, "`"+name+"`")
	}
	sort.Strings(sized)
	buf.WriteString("\n## Memory Sizing\n\n")
	fmt.Fprintf(buf, "`--set deployer.sizing.nodeCount=<GPU nodes>` lowers the controller memory\nof %s ", strings.Join(sized, ", "))
	buf.WriteString("to the measured tier for that count (ADR-030). It defaults to 0, or to\n" +
		"the bundle's `--nodes` when the bundle was built with `--size-memory`\n" +
		"(here " + strconv.Itoa(g.SizingNodeCount) + "); 0, or a count above every tier, keeps the bundle's\n" +
		"values. Count the GPU nodes the cluster will reach before the next\n" +
		"upgrade: a count too low risks OOM kills. To install one bundle on\n" +
		"clusters of different sizes, build it without `--size-memory` and set\n" +
		"the count at each install. Each sized child Application carries\n" +
		"`" + annotationSizingNodeCount + "`, and `" + annotationSizingTier + "`\n" +
		"naming the selected tier when that tier lowers a value.\n\n" +
		"A component's own root-chart values still win, over the tier the\n" +
		"annotation names as well. The chart never compares\n" +
		"quantities, so a memory request set at install above the selected limit\n" +
		"is rejected by the API server when Argo CD syncs, not by `helm install`.\n")
}
