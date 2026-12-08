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
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"

	"aicr.run/pkg/errors"
	"gopkg.in/yaml.v3"
)

// Manifest files are Go templates rendered by pkg/manifest, so they are matched
// line by line rather than decoded whole: only a document whose top-level kind
// is CustomResourceDefinition is read, decoded as YAML when it has no template
// action and from its metadata lines when it has one.
var (
	crdKindLine           = regexp.MustCompile(`(?m)^["']?kind["']?:[ \t]*["']?CustomResourceDefinition["']?[ \t]*(?:#.*)?\r?$`)
	yamlDocumentSeparator = regexp.MustCompile(`(?m)^---[ \t]*(?:#.*)?\r?$`)
	metadataLine          = regexp.MustCompile(`^metadata:[ \t]*(?:#.*)?$`)
	nameLine              = regexp.MustCompile(`^name:[ \t]*(.*?)[ \t]*(?:#.*)?$`)
	staticCRDName         = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)
	templateBlockOpen     = regexp.MustCompile(`\{\{-?\s*(?:if|with|range|define|block)\b`)
	templateBlockEnd      = regexp.MustCompile(`\{\{-?\s*end\b`)
	templateComment       = regexp.MustCompile(`(?s)\{\{-?\s*/\*.*?\*/\s*-?\}\}`)
)

// ValidateCRDOwnership rejects the result when two of its enabled components
// install the same CustomResourceDefinition from their manifest files, reading
// them through the result's DataProvider. The Builder runs it on every resolved
// recipe; a caller that changes ComponentRefs afterwards, as inheriting a prior
// artifact's manifest lists does, runs it again.
func (r *RecipeResult) ValidateCRDOwnership(ctx context.Context) error {
	if r == nil {
		return nil
	}
	return validateCRDOwnership(ctx, r.DataProvider(), r.ComponentRefs)
}

// validateCRDOwnership rejects a recipe in which two enabled components
// install the same CustomResourceDefinition from their manifest files. The
// second Helm release would fail its ownership check on a CRD the first one
// installed, so the conflict is reported at resolution with the CRD and both
// owners named.
//
// The check is keyed on CRD names, not on component names: two components
// that are both present are fine as long as only one of them installs a given
// CRD. It reads ManifestFiles and PreManifestFiles only. CRDs that an upstream
// chart installs from its own crds/ directory are not known without rendering
// the chart and are out of scope.
func validateCRDOwnership(ctx context.Context, provider DataProvider, refs []ComponentRef) error {
	if provider == nil {
		provider = defaultEmbeddedProvider
	}
	type owner struct{ component, file string }
	owners := make(map[string]owner)
	for i := range refs {
		ref := &refs[i]
		if !ref.IsEnabled() {
			continue
		}
		files := make([]string, 0, len(ref.PreManifestFiles)+len(ref.ManifestFiles))
		files = append(files, ref.PreManifestFiles...)
		files = append(files, ref.ManifestFiles...)
		for _, file := range files {
			if err := ctx.Err(); err != nil {
				return errors.WrapCtxErr(err, errors.ErrCodeTimeout, "CRD ownership check canceled")
			}
			names, err := manifestCRDNames(ctx, provider, file)
			if err != nil {
				return err
			}
			for _, name := range names {
				first, seen := owners[name]
				if !seen {
					owners[name] = owner{ref.Name, file}
					continue
				}
				if first.component == ref.Name {
					continue
				}
				pair := []owner{first, {ref.Name, file}}
				sort.Slice(pair, func(i, j int) bool { return pair[i].component < pair[j].component })
				return errors.NewWithContext(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("CustomResourceDefinition %s is installed by both %s and %s; "+
						"enable only one of them, or drop the file that carries it from one component's "+
						"manifestFiles or preManifestFiles",
						name, pair[0].component, pair[1].component),
					map[string]any{
						"reason":     "crd-ownership-conflict",
						"crd":        name,
						"components": []string{pair[0].component, pair[1].component},
						"files":      []string{pair[0].file, pair[1].file},
					})
			}
		}
	}
	return nil
}

// manifestCRDNames returns the metadata.name of every CustomResourceDefinition
// document in file, and nothing for a file that does not exist.
func manifestCRDNames(ctx context.Context, provider DataProvider, file string) ([]string, error) {
	data, err := provider.ReadFile(ctx, file)
	if err != nil {
		if isNotFoundReadError(err) {
			// Bundling reports a missing manifest against the data directory
			// it was expected in; resolution has never required the file.
			return nil, nil
		}
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to read manifest file "+file)
	}

	var names []string
	depth := 0
	// A template comment renders to nothing, so nothing inside it is installed.
	text := templateComment.ReplaceAllString(string(data), "")
	for _, doc := range yamlDocumentSeparator.Split(text, -1) {
		kind := crdKindLine.FindStringIndex(doc)
		if kind == nil {
			depth = templateDepth(depth, doc)
			continue
		}
		atKind := templateDepth(depth, doc[:kind[0]])
		depth = templateDepth(depth, doc)
		if atKind > 0 {
			// The CRD sits inside a template block that may span document
			// separators; whether it renders depends on values.
			slog.Debug("skipping CRD inside a template block", "file", file)
			continue
		}
		if strings.Contains(doc, "{{") {
			// Template actions can make a document unparseable or, quoted,
			// parse while still deciding the name, so it is read line by line.
			name, ok := templatedCRDName(doc)
			if !ok {
				slog.Debug("skipping templated CRD whose name is not static", "file", file)
				continue
			}
			names = append(names, name)
			continue
		}
		var crd struct {
			Metadata struct {
				Name string `yaml:"name"`
			} `yaml:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(doc), &crd); err != nil {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest,
				"CustomResourceDefinition in manifest file "+file+" is not valid YAML", err)
		}
		if crd.Metadata.Name == "" {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				"CustomResourceDefinition in manifest file "+file+" has no metadata.name")
		}
		names = append(names, crd.Metadata.Name)
	}
	return names, nil
}

// templatedCRDName reads metadata.name from the lines of a CRD document that
// contains template actions. It reports false when the name is not a plain
// static CRD name on its own `name:` line under an unquoted `metadata:` key:
// a template action, a block scalar, a flow mapping, an anchor or tag, or a
// name that a template block still open at its line selects.
func templatedCRDName(doc string) (string, bool) {
	lines := strings.Split(doc, "\n")
	depth := 0
	for i, line := range lines {
		if !metadataLine.MatchString(strings.TrimRight(line, "\r")) {
			depth = templateDepth(depth, line)
			continue
		}
		childIndent := -1
		for _, child := range lines[i+1:] {
			child = strings.TrimRight(child, "\r")
			trimmed := strings.TrimLeft(child, " \t")
			if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "{{") {
				depth = templateDepth(depth, trimmed)
				continue
			}
			indent := len(child) - len(trimmed)
			if indent == 0 {
				return "", false
			}
			if childIndent < 0 {
				childIndent = indent
			}
			if indent == childIndent {
				if match := nameLine.FindStringSubmatch(trimmed); match != nil {
					name := strings.Trim(match[1], `"'`)
					if depth > 0 || !staticCRDName.MatchString(name) {
						return "", false
					}
					return name, true
				}
			}
			depth = templateDepth(depth, trimmed)
		}
		return "", false
	}
	return "", false
}

// templateDepth returns how many template blocks are open after text, given
// depth open before it. An unbalanced end does not go below zero.
func templateDepth(depth int, text string) int {
	depth += len(templateBlockOpen.FindAllStringIndex(text, -1)) -
		len(templateBlockEnd.FindAllStringIndex(text, -1))
	return max(depth, 0)
}
