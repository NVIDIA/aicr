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

package manifest

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"iter"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf16"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	"aicr.run/pkg/errors"
)

// decodeBufferSize is how far utilyaml looks ahead to tell JSON from YAML,
// the value kubectl uses.
const decodeBufferSize = 4096

// ReadOption configures ReadObjects.
type ReadOption func(*readOptions)

type readOptions struct {
	yamlRoundTrip bool
}

// WithYAMLRoundTrip makes ReadObjects split the stream into documents with
// gopkg.in/yaml.v3 and decode each one as yaml.v3 re-encodes it. A %YAML
// directive and a document that starts on the line of its "---" marker then
// read, where they otherwise fail to parse, and a document that is a scalar
// tagged null yields nothing, whatever its text. A stream of JSON documents
// with no "---" between them then fails to parse. So does a top-level key
// whose bytes start with "---" at the start of the stream or after an LF,
// where Helm starts a document in a raw rendering, unless Helm reads it and
// the rest of its document as a comment there, which drops the key. So does a
// scalar tagged null that holds such a "---" directly followed by text.
func WithYAMLRoundTrip() ReadOption {
	return func(o *readOptions) { o.yamlRoundTrip = true }
}

// ReadObjects returns the objects in rendered, a stream of YAML or JSON
// documents, as Kubernetes clients read a manifest. Each document is decoded
// with the YAML-or-JSON decoder and the unstructured scheme kubectl and Helm
// apply a manifest with, so a merge key, a repeated key or a scalar means
// what it means to the cluster. An unquoted 2026-12-08 is a string, not a
// timestamp, and an integer is an int64. An empty, null or comment-only
// document yields nothing. A document whose items field is set is a list,
// whatever its kind, and yields its items in its place. A null items field
// lists nothing. A list's items take its kind, less a List suffix, and its
// apiVersion when they name neither, and a null item reads as an empty
// object.
//
// It returns an ErrCodeInvalidRequest error, and no objects, when:
//   - a document does not parse or does not decode,
//   - the first text of the stream other than whitespace is "---" directly
//     followed by text, and the whitespace before it does not end with an LF,
//   - without WithYAMLRoundTrip, the comment on a "---" line holds a line
//     break other than LF before text that is not a comment,
//   - a document names no string kind or an apiVersion that does not parse,
//   - a list's items field is neither null nor a sequence,
//   - a list item is not an object, has a sequence for its items field or
//     still names no string kind.
//
// It can fail on input Helm reads, such as a line that starts with "---"
// directly followed by text, but no object the deployment would carry is
// left out of a successful read.
func ReadObjects(rendered []byte, opts ...ReadOption) ([]map[string]any, error) {
	var o readOptions
	for _, opt := range opts {
		opt(&o)
	}
	lines := streamLines(string(rendered))
	if line := gluedLeadMarker(lines); line != 0 {
		return nil, gluedMarkerError(line)
	}
	documents := decodedDocuments
	if o.yamlRoundTrip {
		documents = roundTrippedDocuments
	} else if line := textInMarkerComment(lines); line != 0 {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"failed to parse a rendered manifest document, line %d follows the comment on a \"---\" line after a line break other than LF", line))
	}
	var out []map[string]any
	for doc, err := range documents(rendered) {
		if err != nil {
			return nil, err
		}
		objects, err := documentObjects(doc)
		if err != nil {
			return nil, err
		}
		out = append(out, objects...)
	}
	return out, nil
}

// decodedDocuments yields each document of rendered that is neither empty
// nor null, as JSON.
func decodedDocuments(rendered []byte) iter.Seq2[json.RawMessage, error] {
	return func(yield func(json.RawMessage, error) bool) {
		decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(rendered), decodeBufferSize)
		for {
			var doc json.RawMessage
			err := decoder.Decode(&doc)
			if stderrors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				yield(nil, errors.Wrap(errors.ErrCodeInvalidRequest, "failed to parse a rendered manifest document", err))
				return
			}
			if len(doc) == 0 || bytes.Equal(doc, []byte("null")) {
				continue
			}
			if !yield(doc, nil) {
				return
			}
		}
	}
}

// yamlLineBreak matches each line break that yaml.v3 counts in a node's Line.
var yamlLineBreak = regexp.MustCompile(`\r\n|[\r\n\x{85}\x{2028}\x{2029}]`)

// streamLine is a line of a stream as yaml.v3 counts lines.
type streamLine struct {
	text string
	// splits reports whether a "---" that begins the line starts a document
	// for Helm and kubectl alike, which both find one in the bytes "---" at
	// the start of the stream or after an LF.
	splits bool
}

// streamLines returns the lines of s, in order.
func streamLines(s string) []streamLine {
	breaks := yamlLineBreak.FindAllStringIndex(s, -1)
	lines := make([]streamLine, 0, len(breaks)+1)
	start, splits := 0, true
	for _, b := range breaks {
		lines = append(lines, streamLine{text: s[start:b[0]], splits: splits})
		start, splits = b[1], s[b[1]-1] == '\n'
	}
	return append(lines, streamLine{text: s[start:], splits: splits})
}

// yamlLines returns the lines of rendered as yaml.v3 reads it, which is
// UTF-16 after a UTF-16 byte order mark. A trailing odd byte is left out.
// No line of UTF-16, and no first line after a byte order mark, splits.
func yamlLines(rendered []byte) []streamLine {
	var order binary.ByteOrder
	switch {
	case bytes.HasPrefix(rendered, []byte{0xff, 0xfe}):
		order = binary.LittleEndian
	case bytes.HasPrefix(rendered, []byte{0xfe, 0xff}):
		order = binary.BigEndian
	default:
		lines := streamLines(string(rendered))
		lines[0].splits = !bytes.HasPrefix(rendered, []byte("\ufeff"))
		return lines
	}
	units := make([]uint16, 0, len(rendered)/2)
	for i := 2; i+1 < len(rendered); i += 2 {
		units = append(units, order.Uint16(rendered[i:]))
	}
	lines := streamLines(string(utf16.Decode(units)))
	for i := range lines {
		lines[i].splits = false
	}
	return lines
}

// gluedMarkerError reports a "---" directly followed by text on line, a
// 1-based line number.
func gluedMarkerError(line int) error {
	return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
		"failed to parse a rendered manifest document, line %d has text directly after its \"---\"", line))
}

// gluedLeadMarker returns the 1-based number of the first line of lines that
// is not blank, or 0. It returns 0 unless the first text of that line is
// "---" directly followed by text and the whitespace before it does not end
// with an LF. Helm trims that whitespace and starts a document at the "---",
// where kubectl and yaml.v3 read the line as text.
func gluedLeadMarker(lines []streamLine) int {
	for i, l := range lines {
		text := strings.TrimLeftFunc(l.text, unicode.IsSpace)
		if text == "" {
			continue
		}
		if l.splits && len(text) == len(l.text) {
			return 0
		}
		if gluedMarker(text) {
			return i + 1
		}
		return 0
	}
	return 0
}

// gluedMarker reports whether text starts with "---" directly followed by
// text other than a space or a tab.
func gluedMarker(text string) bool {
	rest, ok := strings.CutPrefix(text, "---")
	return ok && rest != "" && rest[0] != ' ' && rest[0] != '\t'
}

// textInMarkerComment returns the 1-based number of the first line that
// follows the comment on a "---" line after a line break other than LF and
// holds text that is not a comment, or 0. Helm reads such a line as YAML.
// Kubectl reads it as part of the comment, unless no line comes between that
// "---" line and the start of the stream or the "---" line that ends the
// document before it. It then reads it as YAML too, and the line counts
// although no object is lost.
func textInMarkerComment(lines []streamLine) int {
	marker, commented := false, false
	for i, l := range lines {
		text := l.text
		if l.splits {
			text, marker = strings.CutPrefix(text, "---")
			commented = false
		}
		// Kubectl finds the first text after "---" past any Unicode space.
		// YAML starts a comment only after spaces and tabs.
		t := strings.TrimSpace(text)
		if commented {
			t = strings.Trim(text, " \t")
		}
		switch {
		case !marker || t == "":
		case !commented:
			// Kubectl rejects a "---" line whose first text is not a comment.
			commented = strings.HasPrefix(t, "#")
			marker = commented
		case !strings.HasPrefix(t, "#"):
			return i + 1
		}
	}
	return 0
}

// roundTrippedDocuments yields each document of rendered as yaml.v3 splits
// and re-encodes it, as decodedDocuments yields it. It fails on a key that
// resolveGluedMarker cannot drop and on a scalar tagged null followed by a
// line that gluedMarkerAfter finds. It skips any other scalar tagged null and
// a document that resolveGluedMarker drops every key of.
func roundTrippedDocuments(rendered []byte) iter.Seq2[json.RawMessage, error] {
	return func(yield func(json.RawMessage, error) bool) {
		lines := yamlLines(rendered)
		stream := yaml.NewDecoder(bytes.NewReader(rendered))
		for {
			var node yaml.Node
			err := stream.Decode(&node)
			if stderrors.Is(err, io.EOF) {
				return
			}
			if err != nil {
				yield(nil, errors.Wrap(errors.ErrCodeInvalidRequest, "failed to parse a rendered manifest document", err))
				return
			}
			if root := node.Content; len(root) > 0 && root[0].Kind == yaml.ScalarNode && root[0].Tag == "!!null" {
				if line := gluedMarkerAfter(lines, root[0].Line); line != 0 {
					yield(nil, gluedMarkerError(line))
					return
				}
				continue
			}
			key, empty := resolveGluedMarker(&node, lines)
			if key != nil {
				yield(nil, gluedMarkerError(key.Line))
				return
			}
			if empty {
				continue
			}
			emitted, err := yaml.Marshal(&node)
			if err != nil {
				yield(nil, errors.Wrap(errors.ErrCodeInvalidRequest, "failed to re-emit a rendered manifest document", err))
				return
			}
			for doc, derr := range decodedDocuments(emitted) {
				if !yield(doc, derr) || derr != nil {
					return
				}
			}
		}
	}
}

// resolveGluedMarker checks each key of the top-level block mapping of
// document that starts with "---" at a line where Helm starts a document.
// Helm reads that "---" as a document marker, where yaml.v3 reads the line
// as a key. It drops such a key when Helm reads it and the rest of its
// document as a comment. It returns the first such key it cannot drop, or
// nil, and reports whether it dropped every key of the mapping. lines are
// the lines of the stream that holds document.
func resolveGluedMarker(document *yaml.Node, lines []streamLine) (*yaml.Node, bool) {
	if len(document.Content) == 0 {
		return nil, false
	}
	root := document.Content[0]
	if root.Kind != yaml.MappingNode || root.Style&yaml.FlowStyle != 0 {
		return nil, false
	}
	var anchors map[string]bool
	kept := root.Content[:0]
	for i := 0; i < len(root.Content); i += 2 {
		key, value := root.Content[i], root.Content[i+1]
		// A plain scalar key with no anchor at column 1 is the first text on its line.
		if key.Kind != yaml.ScalarNode || key.Column != 1 || key.Style != 0 || key.Anchor != "" ||
			!strings.HasPrefix(key.Value, "---") || !lines[key.Line-1].splits {

			kept = append(kept, key, value)
			continue
		}
		if !strings.HasPrefix(key.Value, "---#") {
			return key, false
		}
		if anchors == nil {
			anchors = anchorNames(document, map[string]bool{})
		}
		if !lineParses(lines, key.Line, anchors) || !onlyCommentsFollow(lines, key.Line) {
			return key, false
		}
	}
	root.Content = kept
	return nil, len(kept) == 0
}

// gluedMarkerAfter returns the 1-based number of the first line of lines
// after line, up to the next line where yaml.v3 starts a document, that
// splits and starts with "---" directly followed by text, or 0.
func gluedMarkerAfter(lines []streamLine, line int) int {
	for i := line; i < len(lines); i++ {
		switch text := lines[i].text; {
		case gluedMarker(text):
			if lines[i].splits {
				return i + 1
			}
		case strings.HasPrefix(text, "---"):
			return 0
		}
	}
	return 0
}

// anchorNames adds to names the name of each anchor that node and its
// descendants define, and returns names.
func anchorNames(node *yaml.Node, names map[string]bool) map[string]bool {
	if node.Anchor != "" {
		names[node.Anchor] = true
	}
	for _, child := range node.Content {
		anchorNames(child, names)
	}
	return names
}

// aliasName matches an alias. yaml.v3 reads its name as the run of letters,
// digits, "_" and "-" after its "*".
var aliasName = regexp.MustCompile(`\*([0-9A-Za-z_-]+)`)

// lineParses reports whether line, a 1-based line number in lines, parses as
// YAML with each anchor in anchors that it names as an alias defined before
// it. It does not when a value that starts on line continues past it in a
// quoted scalar or a flow collection.
func lineParses(lines []streamLine, line int, anchors map[string]bool) bool {
	if line > len(lines) {
		return false
	}
	var text strings.Builder
	text.WriteString("\"\":\n")
	for _, alias := range aliasName.FindAllStringSubmatch(lines[line-1].text, -1) {
		if anchors[alias[1]] {
			text.WriteString("- &" + alias[1] + " 0\n")
		}
	}
	text.WriteString(lines[line-1].text)
	var node yaml.Node
	return yaml.Unmarshal([]byte(text.String()), &node) == nil
}

// onlyCommentsFollow reports whether every line after line, a 1-based line
// number in lines, is blank or a comment up to the next line where Helm
// starts a document with "---", or the end of lines.
func onlyCommentsFollow(lines []streamLine, line int) bool {
	for _, l := range lines[line:] {
		if l.splits && strings.HasPrefix(l.text, "---") {
			return true
		}
		if t := strings.Trim(l.text, " \t"); t != "" && !strings.HasPrefix(t, "#") {
			return false
		}
	}
	return true
}

// documentObjects returns the object in doc, a single JSON document, or the
// items of the list in doc. Errors are as for ReadObjects.
func documentObjects(doc []byte) ([]map[string]any, error) {
	obj, _, err := unstructured.UnstructuredJSONScheme.Decode(doc, nil, nil)
	if runtime.IsMissingKind(err) {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"a rendered manifest document names no kind, or an apiVersion that does not parse")
	}
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "failed to decode a rendered manifest document", err)
	}
	switch o := obj.(type) {
	case *unstructured.Unstructured:
		return []map[string]any{o.Object}, nil
	case *unstructured.UnstructuredList:
		out := make([]map[string]any, 0, len(o.Items))
		for i := range o.Items {
			item := &o.Items[i]
			// Helm fails on a list nested in a list, so it deploys none of it.
			if item.IsList() {
				return nil, errors.New(errors.ErrCodeInvalidRequest,
					"a rendered list document has an item that is itself a list")
			}
			// Helm fails on an item that still names no kind. Returned, it
			// would read as absent to a consumer that skips objects by kind.
			if item.GetKind() == "" {
				return nil, errors.New(errors.ErrCodeInvalidRequest,
					"a rendered list document has an item that names no kind")
			}
			out = append(out, item.Object)
		}
		return out, nil
	default:
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("a rendered manifest document decodes to an unexpected %T", obj))
	}
}
