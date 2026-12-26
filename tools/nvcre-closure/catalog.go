// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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

package main

import (
	"regexp"
	"sort"
	"strconv"
	"strings"

	"aicr.run/pkg/errors"
)

// Catalog entry files are Go templates, not YAML: `{{ lib "..." }}` directives
// sit at the start of a line where a mapping key is expected, so a YAML parser
// rejects them before any image reference can be read. The scan below is
// therefore line-based over whole blocks rather than a document walk.
var (
	templateActionPattern = regexp.MustCompile(`(?s)\{\{.*?\}\}`)
	// A whole string literal is its own alternative, so a directive name
	// inside a string argument is consumed with the literal and never matches.
	directivePattern = regexp.MustCompile(`(?:^|[\s(|])(lib|includeTemplate|includeFile)\b(?:\s+(` +
		stringLiteralRegex + `))?|(?:` + stringLiteralRegex + `)`)
	// Runtime fetches defeat digest pinning: the bytes arrive at pod start from
	// outside the image, so a mirrored registry is not sufficient to run the
	// path disconnected.
	// Matched in steps rather than as one pattern: requiring the branch flag
	// ahead of the URL dropped `git clone <url> <dir>` and
	// `git clone <url> -b <ref>` silently, and an unrecorded fetch makes the
	// closure claim a path runs disconnected when it does not.
	gitClonePattern = regexp.MustCompile(`git\s+clone\b[^|&;\n]*`)
	// Two URL patterns, tried in this order. The .git form is matched first and
	// non-greedily because the remote is often immediately followed by template
	// syntax with no separator (`…Megatron-LM.git{{ end }}"`), which a
	// token-greedy match would swallow. git also accepts an https remote with
	// no .git suffix, so the fallback takes the whole token, stopping at the
	// quote and brace characters that delimit it in catalog sources.
	cloneGitURLPattern = regexp.MustCompile(`https://\S+?\.git\b`)
	cloneAnyURLPattern = regexp.MustCompile(`https://[^\s"'{}]+`)
	cloneRefPattern    = regexp.MustCompile(`(?:-b|--branch)\s+(\S+)`)
	cloneVarPattern    = regexp.MustCompile(`\$\{?(\w+)\}?`)
	shellAssignment    = regexp.MustCompile(`(?m)^\s*(\w+)=(.*)$`)
	fetchPattern       = regexp.MustCompile(`\b(?:curl|wget)\s+[^|&;]*?(https://\S+)`)
)

// Image scanning matches the image key before classifying its value, so a value
// the scan cannot read fails the run instead of dropping out of the closure:
//   - imageKeyPattern is the key the scan reads: image, optionally quoted and
//     after one sequence dash. imageLiteralPattern is a literal reference it
//     accepts, and imageFieldPattern a value that is exactly one template
//     field, which NVCRE fills from Go code at render time.
//   - looseImageKeyPattern and escapedKeyPattern find other key spellings (a
//     space before the colon, a nested item, a flow collection, a
//     backslash-escaped quoted key), and explicitKeyPattern and aliasKeyPattern
//     the explicit `? key` and alias `*key :` forms, whose key cannot be read
//     from one line. Each fails the run.
var (
	imageKeyPattern      = regexp.MustCompile(`^\s*(?:-\s+)?(?:image|"image"|'image'):\s*(.*?)\s*$`)
	imageLiteralPattern  = regexp.MustCompile(`^[^"'\s*&!|>][^"'\s]*$`)
	imageFieldPattern    = regexp.MustCompile(`^\{\{-?\s*\.(\w+)\s*-?\}\}$`)
	looseImageKeyPattern = regexp.MustCompile(`(?:^|[\s{}\[,\-"'])image["']?\s*:`)
	escapedKeyPattern    = regexp.MustCompile(`["'][^"']*\\[^"']*["']\s*:`)
	explicitKeyPattern   = regexp.MustCompile(`^\s*(?:-\s+)*\?(?:\s|$)|[{\[,]\s*\?(?:\s|$)`)
	stringLiteralPattern = regexp.MustCompile(stringLiteralRegex)
	flowSeparatorPattern = regexp.MustCompile(`[{\[,]`)
	aliasKeyPattern      = regexp.MustCompile(`(?:^\s*(?:-\s+)*|[{\[,]\s*)\*[^\s,\]}]+\s*:`)
)

// Constraint fields a `when:` clause can scope a block by.
const (
	fieldPlatform = "platform"
	fieldArch     = "arch"
)

// Template functions that splice another file into a catalog entry:
//   - lib renders a file from the shared _lib tree.
//   - includeTemplate renders a file from the entry's own directory.
//   - includeFile inserts a file from the entry's own directory verbatim.
//
// A rendered file may splice in further files.
const (
	directiveLib             = "lib"
	directiveIncludeTemplate = "includeTemplate"
	directiveIncludeFile     = "includeFile"
)

// stringLiteralRegex matches an interpreted or raw Go string literal.
const stringLiteralRegex = `"(?:\\.|[^"\\])*"|` + "`[^`]*`"

// directive is one file-splicing template call and the file it names.
type directive struct {
	fn  string
	ref string
}

// scanDirectives returns the file-splicing calls in body's template actions,
// skipping template comments. It returns an error for a call whose argument is
// not a string literal.
func scanDirectives(body string) ([]directive, error) {
	var out []directive
	for _, action := range templateActionPattern.FindAllString(body, -1) {
		inner := strings.TrimSuffix(strings.TrimPrefix(action, "{{"), "}}")
		inner = strings.TrimSuffix(strings.TrimPrefix(inner, "-"), "-")
		if strings.HasPrefix(strings.TrimSpace(inner), "/*") {
			continue
		}
		for _, m := range directivePattern.FindAllStringSubmatch(inner, -1) {
			if m[1] == "" {
				continue
			}
			// A non-literal target is known only at render time, so skipping
			// it would leave its content out of the closure.
			if m[2] == "" {
				return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
					"template directive target is not a string literal, so the scan cannot follow it "+
						"and the closure would omit whatever it splices in", nil,
					map[string]interface{}{"action": action})
			}
			ref, err := strconv.Unquote(m[2])
			if err != nil {
				return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
					"template directive target is not a valid string literal", err,
					map[string]interface{}{"action": action})
			}
			out = append(out, directive{fn: m[1], ref: ref})
		}
	}
	return out, nil
}

// selector is the subset of a catalog `when:` clause that decides whether a
// block applies. A nil field matches anything, which is how the base
// `dependencies:` section and unconstrained overrides behave.
type selector struct {
	platformEquals string
	archEquals     string
	archIn         []string
	archNotIn      []string
}

// matches reports whether the block applies to platform and arch. An absent
// constraint matches, so a block that names only a platform applies to every
// accelerator on it.
func (s selector) matches(platform, arch string) bool {
	if s.platformEquals != "" && s.platformEquals != platform {
		return false
	}
	if s.archEquals != "" && s.archEquals != arch {
		return false
	}
	if len(s.archIn) > 0 && !slicesContains(s.archIn, arch) {
		return false
	}
	if len(s.archNotIn) > 0 && slicesContains(s.archNotIn, arch) {
		return false
	}
	return true
}

func slicesContains(haystack []string, needle string) bool {
	for _, h := range haystack {
		if h == needle {
			return true
		}
	}
	return false
}

// block is one selectable unit of a catalog entry: either the base
// `dependencies:` section or a single `- when:` override.
type block struct {
	sel  selector
	body string
}

// runtimeFetch is a network fetch performed at pod start rather than baked into
// an image.
type runtimeFetch struct {
	URL string `yaml:"url"`
	Ref string `yaml:"ref,omitempty"`
}

// splitBlocks divides a catalog entry into its base section and the override
// list. Overrides begin at a `- when:` sequence item in column zero; everything
// before the `overrides:` key is the base, which always applies.
func splitBlocks(entry string) []block {
	lines := strings.Split(entry, "\n")

	overridesAt := -1
	for i, l := range lines {
		if strings.TrimRight(l, " \t") == "overrides:" {
			overridesAt = i
			break
		}
	}

	var blocks []block
	if overridesAt == -1 {
		return []block{{body: strings.Join(lines, "\n")}}
	}

	blocks = append(blocks, block{body: strings.Join(lines[:overridesAt], "\n")})

	addOverride := func(item []string) {
		body := strings.Join(item, "\n")
		blocks = append(blocks, block{sel: parseSelector(body), body: body})
	}
	start := -1
	for i := overridesAt + 1; i < len(lines); i++ {
		if !strings.HasPrefix(lines[i], "- ") {
			continue
		}
		if start != -1 {
			addOverride(lines[start:i])
		}
		start = i
	}
	if start != -1 {
		addOverride(lines[start:])
	}
	return blocks
}

// parseSelector reads the `when:` clause of an override block. It is a hand
// parser rather than a YAML unmarshal because the surrounding block contains
// template directives that would fail to parse as a document.
func parseSelector(body string) selector {
	var s selector
	var field string
	for _, raw := range strings.Split(body, "\n") {
		line := strings.TrimSpace(strings.TrimPrefix(raw, "- "))
		switch line {
		case "platform:":
			field = fieldPlatform
			continue
		case "gpuArchitecture:":
			field = fieldArch
			continue
		case "when:", "":
			continue
		}
		// Any key at the same depth as the constraints ends the `when:` clause.
		if !isConstraintKey(line) {
			if strings.HasSuffix(line, ":") {
				field = ""
			}
			continue
		}
		key, value, _ := strings.Cut(line, ":")
		value = strings.TrimSpace(value)
		switch {
		case field == fieldPlatform && key == "equals":
			s.platformEquals = value
		case field == fieldArch && key == "equals":
			s.archEquals = value
		case field == fieldArch && key == "in":
			s.archIn = parseList(value)
		case field == fieldArch && key == "notIn":
			s.archNotIn = parseList(value)
		}
	}
	return s
}

// isConstraintKey reports whether line opens one of the comparison keys a
// `when:` clause uses, as opposed to a sibling key that ends the clause.
func isConstraintKey(line string) bool {
	return strings.HasPrefix(line, "equals:") ||
		strings.HasPrefix(line, "in:") ||
		strings.HasPrefix(line, "notIn:")
}

func parseList(v string) []string {
	v = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(v, "["), "]"))
	if v == "" {
		return nil
	}
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// scanImages returns the literal image references in body and the template
// fields that stand in for an image. A field is accepted only when render is
// true, since a verbatim includeFile splices its text in unrendered. It returns
// an error for any other image value, because skipping it would leave the
// image out of the closure.
func scanImages(body string, render bool) (images, fields []string, err error) {
	// In rendered content an action spanning lines is joined onto one, so its
	// key position is seen. Verbatim content is not a template, and `{{` there
	// (an editor fold marker, say) is plain text.
	if render {
		body = templateActionPattern.ReplaceAllStringFunc(body, func(action string) string {
			return strings.ReplaceAll(action, "\n", " ")
		})
	}
	for _, line := range strings.Split(body, "\n") {
		bare := strings.TrimPrefix(line, "\uFEFF")
		untemplated := templateActionPattern.ReplaceAllString(bare, "")
		if explicitKeyPattern.MatchString(bare) || explicitKeyPattern.MatchString(untemplated) ||
			aliasKeyPattern.MatchString(untemplated) {

			return nil, nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
				"explicit or alias YAML key, which the scan does not read, so the closure could omit an image: "+
					strconv.Quote(strings.TrimSpace(line)), nil,
				map[string]interface{}{lineContextKey: strings.TrimSpace(line)})
		}
		m := imageKeyPattern.FindStringSubmatch(line)
		if m == nil {
			// A template action can split a key from its colon
			// (`image{{/* c */}}: x`), so the line without its actions counts too.
			if !looksLikeImageKey(line) && !looksLikeImageKey(untemplated) &&
				!imageKeyPattern.MatchString(untemplated) && !templatedKeyCouldBeImage(bare) {

				continue
			}
			return nil, nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
				"possible image key in a form the scan does not read, so the closure could omit an image: "+
					strconv.Quote(strings.TrimSpace(line)), nil,
				map[string]interface{}{lineContextKey: strings.TrimSpace(line)})
		}
		value, ok := unquoteImageValue(m[1])
		switch {
		case !ok:
		case strings.Contains(value, "{{"):
			if f := imageFieldPattern.FindStringSubmatch(value); f != nil && render {
				fields = append(fields, f[1])
				continue
			}
		case imageLiteralPattern.MatchString(value):
			images = append(images, value)
			continue
		}
		return nil, nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"image value is not a lone literal reference or a single template field in rendered content "+
				"(a trailing comment is not accepted), so the closure could omit an image: "+strconv.Quote(strings.TrimSpace(line)), nil,
			map[string]interface{}{lineContextKey: strings.TrimSpace(line)})
	}
	return images, fields, nil
}

// templatedKeyCouldBeImage reports whether a template action in line's key
// position could render the key "image": literal letters beside the action
// that could still be part of it (`ima{{ "g" }}e:`), or a string literal inside
// the action whose letters could be (`{{ "image" }}:`, `{{ print "ima" "ge" }}:`),
// but not `{{ or .X "nvidia.com/mlnxnics" }}:`. A key that is only a
// variable or field (`{{ $k }}:`, as in a range over a map) is not known
// statically and is allowed; such a key cannot be checked.
func templatedKeyCouldBeImage(line string) bool {
	// NUL marks an action below, so a line already holding one cannot be read.
	if strings.ContainsRune(line, 0) {
		return true
	}
	actions := templateActionPattern.FindAllString(line, -1)
	marked := templateActionPattern.ReplaceAllString(line, "\x00")
	// Each flow-collection member has its own key position.
	seen := 0
	for _, segment := range flowSeparatorPattern.Split(marked, -1) {
		colon := strings.Index(segment, ":")
		inSegment := strings.Count(segment, "\x00")
		if colon >= 0 {
			key := segment[:colon]
			inKey := strings.Count(key, "\x00")
			if inKey > 0 {
				for _, action := range actions[seen : seen+inKey] {
					for _, lit := range stringLiteralPattern.FindAllString(action, -1) {
						// An escape (`"im\u0061ge"`) can spell letters the raw
						// text does not show; a literal that will not decode
						// cannot be checked.
						text, err := strconv.Unquote(lit)
						if err != nil || partOfImage(text) {
							return true
						}
					}
				}
				if partOfImage(strings.Trim(strings.NewReplacer("\x00", "", "-", "", "\"", "", "'", "").Replace(key), " \t")) {
					return true
				}
			}
		}
		seen += inSegment
	}
	return false
}

// partOfImage reports whether s is a non-empty run of letters that could be
// part of "image", in order.
func partOfImage(s string) bool {
	if s == "" {
		return false
	}
	want := "image"
	for _, r := range s {
		i := strings.IndexRune(want, r)
		if i < 0 {
			return false
		}
		want = want[i+1:]
	}
	return true
}

// looksLikeImageKey reports whether line, unless it is a whole-line comment,
// holds an image mapping key in a spelling looseImageKeyPattern or
// escapedKeyPattern matches. A trailing comment is not stripped, because a ` #`
// inside a quoted value would hide a real key after it; text that only
// mentions `image:` fails the scan instead, which is the safe direction.
func looksLikeImageKey(line string) bool {
	line = strings.TrimPrefix(line, "\uFEFF")
	if strings.HasPrefix(strings.TrimSpace(line), "#") {
		return false
	}
	return looseImageKeyPattern.MatchString(line) || escapedKeyPattern.MatchString(line)
}

// unquoteImageValue strips one matching pair of quotes from v. It reports false
// for an empty value and when v opens or closes with a quote the other end does
// not match.
func unquoteImageValue(v string) (string, bool) {
	isQuote := func(b byte) bool { return b == '"' || b == '\'' }
	if v == "" {
		return "", false
	}
	first, last := v[0], v[len(v)-1]
	if !isQuote(first) && !isQuote(last) {
		return v, true
	}
	if len(v) < 2 || first != last || !isQuote(first) {
		return "", false
	}
	return v[1 : len(v)-1], true
}

// scanRuntimeFetches returns the network fetches body performs at pod start.
func scanRuntimeFetches(body string) ([]runtimeFetch, error) {
	clones := gitClonePattern.FindAllStringIndex(body, -1)
	downloads := fetchPattern.FindAllStringSubmatch(body, -1)

	out := make([]runtimeFetch, 0, len(clones)+len(downloads))
	for _, loc := range clones {
		c := body[loc[0]:loc[1]]
		// Only what precedes this clone can have assigned its variables. Given
		// the whole body, two clones in a block that reassigns the remote
		// between them both resolve to the last assignment, so the earlier
		// repository drops out of the closure — and silently, because
		// dedupeFetches then collapses the pair.
		url, err := cloneRemote(c, body[:loc[0]])
		if err != nil {
			return nil, err
		}
		fetch := runtimeFetch{URL: url}
		if m := cloneRefPattern.FindStringSubmatch(c); m != nil {
			fetch.Ref = m[1]
		}
		out = append(out, fetch)
	}
	for _, m := range downloads {
		out = append(out, runtimeFetch{URL: strings.TrimRight(m[1], `"'`)})
	}
	return out, nil
}

// cloneRemote resolves the remote a clone command fetches from. A literal URL
// in the command is read directly; NVCRE v0.6.0 moved it behind a shell
// variable assigned earlier in the same block, so a variable reference is
// followed to its assignment and the URL read from there — including out of
// the `{{ if .SourceRepo }}…{{ else }}<default>{{ end }}` template that makes
// the remote overridable, since the default is what a run fetches unless the
// caller overrides it.
//
// Only that default is ever recorded. The scan reads catalog templates, never
// a rendered object, so an operator's sourceRepo override cannot reach the
// committed closure — which matters because upstream documents that the
// override may carry credentials in the URL.
//
// An unresolvable remote is an error rather than an omission. Dropping the
// clone would leave the closure stating that the path needs no network at pod
// start, which is the single question it exists to answer, and a wrong answer
// there reads as an air-gap clearance the path has not earned.
func cloneRemote(clone, preceding string) (string, error) {
	if url := httpsRemote(clone); url != "" {
		return url, nil
	}

	// Last assignment wins, matching the shell: the map is built in source
	// order over the text before this clone.
	assigned := map[string]string{}
	for _, m := range shellAssignment.FindAllStringSubmatch(preceding, -1) {
		assigned[m[1]] = m[2]
	}
	for _, ref := range cloneVarPattern.FindAllStringSubmatch(clone, -1) {
		if url := httpsRemote(assigned[ref[1]]); url != "" {
			return url, nil
		}
	}

	return "", errors.WrapWithContext(errors.ErrCodeInvalidRequest,
		"cannot resolve the remote of a git clone performed at pod start; "+
			"the closure would otherwise omit it and imply the path runs disconnected", nil,
		map[string]interface{}{"clone": strings.TrimSpace(clone)})
}

// httpsRemote returns the https remote in s, preferring a .git-suffixed match.
func httpsRemote(s string) string {
	if url := cloneGitURLPattern.FindString(s); url != "" {
		return url
	}
	return cloneAnyURLPattern.FindString(s)
}

func sortedUnique(in []string) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(in))
	for _, v := range in {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}
