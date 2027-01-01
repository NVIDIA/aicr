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
	stderrors "errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"

	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/inventory"
	"aicr.run/pkg/manifest"
	"gopkg.in/yaml.v3"
)

// Manifest files are Go templates rendered by pkg/manifest, so they are matched
// line by line rather than decoded whole: only a document whose top-level kind
// is CustomResourceDefinition is read, and its name comes from its metadata
// lines. A document with no template action whose name is not on a plain line
// is decoded as YAML instead.
const (
	crdKind                 = "CustomResourceDefinition"
	crdDuplicateOwnerReason = "crd-duplicate-owner"
	crdUnreadableReason     = "crd-unreadable"
)

var (
	crdKindLine       = regexp.MustCompile(`(?m)^["']?kind["']?[ \t]*:[ \t]*["']?CustomResourceDefinition["']?[ \t]*(?:#.*)?\r?$`)
	metadataLine      = regexp.MustCompile(`^metadata:[ \t]*(?:#.*)?$`)
	nameLine          = regexp.MustCompile(`^name:[ \t]*(.*?)[ \t]*(?:[ \t]#.*)?$`)
	staticCRDName     = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)+$`)
	templateBlockOpen = regexp.MustCompile(`\{\{-?\s*(?:if|with|range|define|block)\b`)
	templateBlockEnd  = regexp.MustCompile(`\{\{-?\s*end\b`)
	closedValue       = regexp.MustCompile(`^[^"'\[{]*:[ \t]+(?:"[^"\\]*"|'[^']*'|\{[^{}\[\]"'#]*\}|\[[^{}\[\]"'#]*\])(?:[ \t]+#.*)?[ \t]*$`)
	templateAction    = regexp.MustCompile(`\{\{.*?\}\}`)
	templateComment   = regexp.MustCompile(`(?s)\{\{-?\s*/\*.*?\*/\s*-?\}\}`)
	silentLeftTrim    = regexp.MustCompile(`^\{\{-[ \t]*(?:(?:if|with|range|else|end)\b(?:[^{}]*[^-{}])?|/\*\*/)\}\}$`)
)

// crdOwnershipNotice announces that resolution stops accepting a recipe that
// fails ValidateCRDOwnership.
var crdOwnershipNotice = deprecation.Notice{
	Subject:     "a recipe in which two components install the same CustomResourceDefinition",
	Replacement: "a recipe that enables one of the two components, or lists the CRD's manifest file under one of them",
	RemovedIn:   "v2.0.0",
	Anchor:      "recipes-in-which-two-components-install-the-same-customresourcedefinition",
}

// CheckCRDOwnership runs ValidateCRDOwnership the way resolution does through
// v1.x: a result that fails it is accepted with a warning, and with a
// deprecation notice when two components do own one CRD, because such
// recipes resolved before the check existed. From v2.0.0 resolution returns
// the error instead. A manifest that cannot be read is warned about as an
// incomplete check. The Builder runs the check on every resolved recipe
// unless WithDeferredCRDOwnershipCheck leaves it to the caller. A failure of
// the check on a context that is done is still returned.
func (r *RecipeResult) CheckCRDOwnership(ctx context.Context) error {
	err := r.ValidateCRDOwnership(ctx)
	if err == nil || ctx.Err() != nil {
		return err
	}
	var reason any
	var structured *errors.StructuredError
	if stderrors.As(err, &structured) {
		reason = structured.Context[errorReasonKey]
	}
	// A provider can report an invalid request too, so only the reasons the
	// check sets tell its findings from a read that failed.
	if reason != crdDuplicateOwnerReason && reason != crdUnreadableReason {
		slog.Warn("the CRD ownership check could not be completed", "error", err)
		return nil
	}
	slog.Warn("recipe fails the CRD ownership check; resolution rejects it from "+crdOwnershipNotice.RemovedIn,
		"error", err)
	if reason == crdDuplicateOwnerReason {
		warnDeprecated(crdOwnershipNotice)
	}
	return nil
}

// WithDeferredCRDOwnershipCheck leaves CheckCRDOwnership to the caller, for a
// build whose manifest lists the caller changes before the result is used, as
// inheriting a prior artifact's lists does. The warning then describes the
// recipe that is emitted, and is issued once.
func WithDeferredCRDOwnershipCheck() BuildOption {
	return func(cfg *buildConfig) {
		cfg.deferCRDOwnership = true
	}
}

// ValidateCRDOwnership rejects the result when two of its enabled components
// install the same CustomResourceDefinition from their manifest files, reading
// them through the result's DataProvider.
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
// CRD. It reads ManifestFiles and PreManifestFiles only, without the partials
// and notes Helm does not deploy. CRDs that an upstream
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
			if manifest.IsHelmPartial(file) || manifest.IsHelmNotes(file) {
				continue
			}
			data, found, err := readManifest(ctx, provider, file)
			if err != nil {
				return err
			}
			if !found {
				continue
			}
			names, err := scanCRDNames(data, file)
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
						errorReasonKey: crdDuplicateOwnerReason,
						"crd":          name,
						"components":   []string{pair[0].component, pair[1].component},
						"files":        []string{pair[0].file, pair[1].file},
					})
			}
		}
	}
	return nil
}

// ManifestRender renders the manifest files a component installs in one
// release, its pre-manifest files when pre is set. files maps each file the
// recipe lists to its content, and the result maps each file that deploys to
// its rendered output; a file the result leaves out installs nothing. An
// error coded ErrCodeInvalidRequest says what the files install cannot be
// known, and any other error is a failure.
type ManifestRender func(ref *ComponentRef, pre bool, values map[string]any,
	files map[string][]byte) (map[string][]byte, error)

// ManifestCRDs returns the CustomResourceDefinitions each enabled component
// installs from its manifest files, in component order, leaving out the
// components that install none. It reads the files ValidateCRDOwnership reads
// and renders them with the component's effective values through render, so
// it predicts what a bundle built without --set installs: a template block the
// values turn off installs nothing, and a templated name is the one the values
// give. A nil render renders each file on its own as the local deployers do
// (ManifestRenderInput).
//
// A manifest file the data does not hold, files that do not render, and a
// rendered CRD without a name leave the CRDs of that release not all known,
// which the entry's PreUnknown or PostUnknown says, naming the first such
// file in listed order, where ValidateCRDOwnership skips the file: a listing
// without that file's CRDs would pass for a complete one. Pre or Post then
// lists the CRDs known all the same: with a nil render those of every other
// file, each rendered on its own; with render, which renders the release's
// files together, those of the other files when it renders, else those of
// the files with no template action (manifest.StaticCRDNames). Values that
// cannot be resolved and a failed read are errors.
func (r *RecipeResult) ManifestCRDs(ctx context.Context, render ManifestRender) ([]inventory.ManifestCRDs, error) {
	if r == nil {
		return nil, nil
	}
	provider := r.DataProvider()
	if provider == nil {
		provider = defaultEmbeddedProvider
	}
	var out []inventory.ManifestCRDs
	for i := range r.ComponentRefs {
		ref := &r.ComponentRefs[i]
		if !ref.IsEnabled() {
			continue
		}
		if len(ref.PreManifestFiles)+len(ref.ManifestFiles) == 0 {
			continue
		}
		values, err := GetComponentValuesWithContext(ctx, provider, ref)
		if err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
				"failed to resolve the values of component "+ref.Name)
		}
		pre, preUnknown, err := renderedCRDNames(ctx, provider, ref, true, values, render)
		if err != nil {
			return nil, err
		}
		post, postUnknown, err := renderedCRDNames(ctx, provider, ref, false, values, render)
		if err != nil {
			return nil, err
		}
		// A read or render the caller abandoned answers nothing, whatever it
		// returned.
		if err := ctx.Err(); err != nil {
			return nil, errors.WrapCtxErr(err, errors.ErrCodeTimeout, "CRD ownership check canceled")
		}
		if len(pre)+len(post) == 0 && preUnknown == "" && postUnknown == "" {
			continue
		}
		out = append(out, inventory.ManifestCRDs{
			Component: ref.Name,
			Namespace: ref.Namespace,
			// The rule the bundle writer splits a component's folders on.
			WithChart:   ref.Source != "" && ref.Tag == "" && ref.Path == "",
			ChartOnly:   ref.Chart != "" && ref.Source == "",
			Pre:         pre,
			Post:        post,
			PreUnknown:  preUnknown,
			PostUnknown: postUnknown,
		})
	}
	return out, nil
}

// renderedCRDNames returns the CRD names the pre- or post-manifest files of
// ref install once rendered, by render or, when it is nil, each file on its
// own, in the order the recipe lists them. A reason they cannot all be known
// comes second, with the names known all the same.
func renderedCRDNames(ctx context.Context, provider DataProvider, ref *ComponentRef, pre bool,
	values map[string]any, render ManifestRender) ([]string, string, error) {

	listed := ref.ManifestFiles
	if pre {
		listed = ref.PreManifestFiles
	}
	if len(listed) == 0 {
		return nil, "", nil
	}
	files := make(map[string][]byte, len(listed))
	for _, file := range listed {
		if err := ctx.Err(); err != nil {
			return nil, "", errors.WrapCtxErr(err, errors.ErrCodeTimeout, "CRD ownership check canceled")
		}
		data, found, err := readManifest(ctx, provider, file)
		if err != nil {
			return nil, "", err
		}
		if found {
			files[file] = data
		}
	}
	if render == nil {
		return eachManifestCRDNames(ref, listed, files, values)
	}
	for _, file := range listed {
		if _, held := files[file]; !held {
			// Rendering the release without the file could render the others
			// differently.
			return manifest.StaticCRDNames(listed, files), missingManifest(file, ref.Name), nil
		}
	}
	rendered, err := render(ref, pre, values, files)
	if err != nil {
		var structured *errors.StructuredError
		if ctx.Err() == nil && stderrors.As(err, &structured) && structured.Code == errors.ErrCodeInvalidRequest {
			return manifest.StaticCRDNames(listed, files), errors.Text(structured), nil
		}
		return nil, "", errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to render the manifest files of component "+ref.Name)
	}
	var names []string
	var unknown string
	for _, file := range listed {
		data, deployed := rendered[file]
		if !deployed {
			continue
		}
		found, err := manifest.CRDNames(data)
		if err != nil {
			if unknown == "" {
				unknown = unreadableCRDs(file, ref.Name, err)
			}
			continue
		}
		names = append(names, found...)
	}
	return names, unknown, nil
}

// eachManifestCRDNames renders each of files on its own, as the local
// deployers do, so a file that fails leaves the others as they are. Helm
// deploys no partial or notes, so those are passed over. The reason names the
// first file in listed order whose CRDs cannot be known.
func eachManifestCRDNames(ref *ComponentRef, listed []string, files map[string][]byte,
	values map[string]any) ([]string, string, error) {

	input := ref.ManifestRenderInput(values)
	var names []string
	var unknown string
	for _, file := range listed {
		if manifest.IsHelmPartial(file) || manifest.IsHelmNotes(file) {
			continue
		}
		data, held := files[file]
		if !held {
			if unknown == "" {
				unknown = missingManifest(file, ref.Name)
			}
			continue
		}
		rendered, err := manifest.Render(data, input)
		if err != nil {
			if unknown == "" {
				unknown = fmt.Sprintf("manifest file %s of component %s does not render with its values, "+
					"so the CRDs it installs are unknown: %s", file, ref.Name, errors.Text(err))
			}
			continue
		}
		found, err := manifest.CRDNames(rendered)
		if err != nil {
			if unknown == "" {
				unknown = unreadableCRDs(file, ref.Name, err)
			}
			continue
		}
		names = append(names, found...)
	}
	return names, unknown, nil
}

// missingManifest is the reason a manifest file the data does not hold gives.
func missingManifest(file, component string) string {
	return fmt.Sprintf("manifest file %s of component %s is not in the data this recipe is read against, "+
		"so the CRDs it installs are unknown", file, component)
}

// unreadableCRDs is the reason a rendered file whose CRDs cannot be read
// gives.
func unreadableCRDs(file, component string, err error) string {
	return fmt.Sprintf("the CRDs manifest file %s of component %s installs cannot be read: %s",
		file, component, errors.Text(err))
}

// readManifest reads a manifest file. found is false, with no data, for a
// file that does not exist.
func readManifest(ctx context.Context, provider DataProvider, file string) (data []byte, found bool, err error) {
	data, err = provider.ReadFile(ctx, file)
	if err != nil {
		if isNotFoundReadError(err) {
			// Bundling reports a missing manifest against the data directory
			// it was expected in; resolution has never required the file.
			return nil, false, nil
		}
		return nil, false, errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to read manifest file "+file)
	}
	return data, true, nil
}

// scanCRDNames returns the metadata.name of every CustomResourceDefinition
// document in the manifest data, which file names in an error. A CRD inside a
// template block, or one whose name is templated, is left out.
func scanCRDNames(data []byte, file string) (names []string, err error) {
	text := strings.TrimPrefix(string(data), "\ufeff")
	templated := strings.Contains(text, "{{")
	if templated {
		// A template comment renders to nothing, so nothing inside it is
		// installed, but its trim markers still join the text around it.
		text = templateComment.ReplaceAllStringFunc(text, func(comment string) string {
			left, right := strings.HasPrefix(comment, "{{-"), strings.HasSuffix(comment, "-}}")
			switch {
			case left && right:
				return "{{-/**/-}}"
			case left:
				return "{{-/**/}}"
			case right:
				return "{{/**/-}}"
			default:
				return ""
			}
		})
	}
	depth := 0
	for _, doc := range yamlDocuments(text) {
		kind := crdKindLine.FindStringIndex(doc)
		if templated {
			atKind := depth
			if kind != nil {
				atKind = templateDepth(depth, doc[:kind[0]])
			}
			depth = templateDepth(depth, doc)
			if kind != nil && atKind > 0 {
				// The CRD sits inside a template block that may span document
				// separators; whether it renders depends on values.
				slog.Debug("skipping CRD inside a template block", "file", file)
				continue
			}
		}
		if kind == nil && !isFlowStyleCRD(doc) {
			continue
		}
		// A value still open at the kind line may hold it, and then the
		// line is not the object's kind.
		name, ok := "", false
		if kind == nil || !opensValueIn(doc[:kind[0]]) {
			name, ok = crdName(doc)
		}
		switch {
		case ok:
		case strings.Contains(doc, "{{"):
			slog.Debug("skipping templated CRD whose name is not static", "file", file)
			continue
		default:
			if name, err = decodedCRDName(doc, file); err != nil {
				return nil, err
			}
			if name == "" {
				continue
			}
		}
		names = append(names, name)
	}
	return names, nil
}

// opensValueIn reports whether a line of text has a quote or a flow
// collection that opensValue says may stay open.
func opensValueIn(text string) bool {
	if !strings.ContainsAny(text, "\"'[{") {
		return false
	}
	for line := range strings.SplitSeq(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if opensValue(strings.TrimSpace(templateAction.ReplaceAllString(trimmed, ""))) {
			return true
		}
	}
	return false
}

// opensValue reports whether line, a line without its template actions, has
// a quote or a flow collection that may stay open across the lines after it.
// A `key: "value"` and an unnested, unquoted `key: {...}` or `key: [...]`
// closed on the line do not.
func opensValue(line string) bool {
	// With no quote before it, a hash after a space starts a comment.
	if code, _, found := strings.Cut(strings.ReplaceAll(line, "\t", " "), " #"); found &&
		!strings.ContainsAny(code, "\"'") {

		line = code
	}
	return strings.ContainsAny(line, "\"'[{") && !closedValue.MatchString(line)
}

// yamlDocuments splits text at its document markers: three dashes that start
// a line and end it or are followed by a space or tab. What follows a marker
// on its line, such as a tag or a comment, begins the next document. A regexp
// is not used because the manifests run to several hundred kilobytes and the
// check runs on every resolution.
func yamlDocuments(text string) []string {
	var docs []string
	start := 0
	for pos := 0; pos < len(text); {
		end := len(text)
		if i := strings.IndexByte(text[pos:], '\n'); i >= 0 {
			end = pos + i
		}
		line := text[pos:end]
		if strings.HasPrefix(line, "---") && (len(line) == 3 || strings.ContainsRune(" \t\r", rune(line[3]))) {
			docs = append(docs, text[start:pos])
			start = pos + 3
		}
		pos = end + 1
	}
	return append(docs, text[start:])
}

// crdName reads metadata.name from the lines of a CRD document without
// decoding it, which a template action can prevent and which costs far more
// than the name is worth on a large CRD. It reports false when the name is not
// a plain static CRD name on its own `name:` line under an unquoted
// `metadata:` key: a template action, a block scalar, a flow-style metadata,
// an anchor or tag, a name that a template block still open at its line
// selects, a name whose next line opens with a left-trimming action that may
// emit text on that line, or a name that follows a line opensValue reports,
// since such a value can stay open across lines that then look like keys.
func crdName(doc string) (string, bool) {
	depth := 0
	inMetadata := false
	childIndent := -1
	name := ""
	for line := range strings.SplitSeq(doc, "\n") {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimLeft(line, " \t")
		if name != "" {
			if trimmed == "" {
				continue
			}
			// A left-trimming action joins what it emits on its line to the
			// name. A block boundary without a right trim, alone on the line,
			// emits nothing there, and neither does the stand-in for a comment.
			joins := strings.HasPrefix(trimmed, "{{-") && !silentLeftTrim.MatchString(strings.TrimSpace(trimmed))
			return name, !joins
		}
		rest := strings.TrimSpace(templateAction.ReplaceAllString(trimmed, ""))
		if rest == "" || strings.HasPrefix(trimmed, "#") {
			depth = templateDepth(depth, trimmed)
			continue
		}
		if !inMetadata && metadataLine.MatchString(line) {
			inMetadata = true
			continue
		}
		if opensValue(rest) {
			return "", false
		}
		if !inMetadata {
			depth = templateDepth(depth, trimmed)
			continue
		}
		indent := len(line) - len(trimmed)
		if indent == 0 {
			return "", false
		}
		if childIndent < 0 {
			childIndent = indent
		}
		if indent == childIndent {
			if match := nameLine.FindStringSubmatch(trimmed); match != nil {
				value := match[1]
				if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
					value = value[1 : len(value)-1]
				}
				if depth > 0 || !staticCRDName.MatchString(value) {
					return "", false
				}
				name = value
				continue
			}
		}
		depth = templateDepth(depth, trimmed)
	}
	return name, name != ""
}

// isFlowStyleCRD reports whether doc is a CRD whose kind is on no line of its
// own, as in a flow mapping. Only a document without template actions that
// mentions the kind is decoded to find out.
func isFlowStyleCRD(doc string) bool {
	if !strings.Contains(doc, crdKind) || strings.Contains(doc, "{{") {
		return false
	}
	var object struct {
		Kind string `yaml:"kind"`
	}
	return yaml.Unmarshal([]byte(doc), &object) == nil && object.Kind == crdKind
}

// decodedCRDName decodes a CRD document that has no template action and
// returns its metadata.name, failing when it does not parse or has none. It
// returns no name for a document whose top-level kind is another one, which
// a kind line inside a multi-line flow mapping can make look like a CRD.
func decodedCRDName(doc, file string) (string, error) {
	var crd struct {
		Kind     string `yaml:"kind"`
		Metadata struct {
			Name string `yaml:"name"`
		} `yaml:"metadata"`
	}
	if err := yaml.Unmarshal([]byte(doc), &crd); err != nil {
		return "", errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"CustomResourceDefinition in manifest file "+file+" is not valid YAML", err,
			map[string]any{errorReasonKey: crdUnreadableReason})
	}
	if crd.Kind != crdKind {
		return "", nil
	}
	if crd.Metadata.Name == "" {
		return "", errors.NewWithContext(errors.ErrCodeInvalidRequest,
			"CustomResourceDefinition in manifest file "+file+" has no metadata.name",
			map[string]any{errorReasonKey: crdUnreadableReason})
	}
	return crd.Metadata.Name, nil
}

// templateDepth returns how many template blocks are open after text, given
// depth open before it. An unbalanced end does not go below zero.
func templateDepth(depth int, text string) int {
	if !strings.Contains(text, "{{") {
		return depth
	}
	depth += len(templateBlockOpen.FindAllStringIndex(text, -1)) -
		len(templateBlockEnd.FindAllStringIndex(text, -1))
	return max(depth, 0)
}
