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

// Package strictdoc decodes a single JSON or YAML document strictly, so that a
// document cannot set a value other than the one a reader sees. Its errors are
// uncoded; callers wrap them. The one aicr.run package it imports is fileformat.
package strictdoc

import (
	"bytes"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/fileformat"
)

// ErrNotOneDocument refuses input that carries more than one document. A caller
// that names the kind of document it reads substitutes its own wording.
var ErrNotOneDocument = stderrors.New("input must be one document")

// fieldError says which key of a JSON document is refused, and why.
type fieldError struct {
	field, reason string
}

func (e *fieldError) Error() string { return e.field + ": " + e.reason }

func refuse(field, format string, args ...any) error {
	return &fieldError{field: field, reason: fmt.Sprintf(format, args...)}
}

// Decode decodes data, a JSON or YAML document, into v. data must hold exactly
// one document. It refuses a field v does not define, and a key that repeats a
// sibling or is spelled in another case.
func Decode(data []byte, v any) error {
	return decode(data, true, v)
}

// DecodeLenient is Decode without the field and key refusals, to read a header
// such as kind and apiVersion before the rest of a document is judged.
func DecodeLenient(data []byte, v any) error {
	return decode(data, false, v)
}

func decode(data []byte, strict bool, v any) error {
	var found fileformat.Documents
	var err error
	isJSON := isJSONDocument(data)
	if isJSON {
		dec := json.NewDecoder(bytes.NewReader(data))
		if strict {
			dec.DisallowUnknownFields()
		}
		found, err = fileformat.DecodeOne(dec, v, &json.RawMessage{})
	} else {
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(strict)
		found, err = fileformat.DecodeOne(dec, v, &yaml.Node{})
	}
	switch found {
	case fileformat.NoDocument, fileformat.BadDocument:
		return err
	case fileformat.ExtraDocument, fileformat.BadExtraDocument:
		return ErrNotOneDocument
	case fileformat.OneDocument:
	}
	if isJSON && strict {
		return checkJSONKeys(data, reflect.TypeOf(v))
	}
	return nil
}

// isJSONDocument reports whether data opens with a JSON object. A YAML flow
// mapping also starts with "{", and is read as YAML.
func isJSONDocument(data []byte) bool {
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return false
	}
	return json.NewDecoder(bytes.NewReader(data)).Decode(&json.RawMessage{}) == nil
}

// checkJSONKeys refuses a key of the JSON object in data that repeats a
// sibling, equals one under case folding, or names a field of t in another
// case. encoding/json accepts all three, letting the last repeat win and
// matching fields in any case, so a document could set a value other than the
// one a reader sees; yaml.v3 refuses them, but it also refuses valid JSON such
// as a "\/" escape. data has already decoded, so it is valid JSON within the
// decoder's nesting limit.
func checkJSONKeys(data []byte, t reflect.Type) error {
	return walkJSONKeys(json.NewDecoder(bytes.NewReader(data)), t, "")
}

// walkJSONKeys checks the next value of dec, which decodes into t, at path. A
// nil t is a value with no fields to match, whose objects are checked only for
// keys that collide.
func walkJSONKeys(dec *json.Decoder, t reflect.Type, path string) error {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch tok {
	case json.Delim('{'):
		fields := jsonFields(t)
		seen := make(map[string]string)
		for dec.More() {
			if tok, err = dec.Token(); err != nil {
				return err
			}
			key, _ := tok.(string)
			field := key
			if path != "" {
				field = path + "." + key
			}
			folded := foldKey(key)
			if prev, ok := seen[folded]; ok {
				if prev == key {
					return refuse(field, "is repeated")
				}
				return refuse(field, "differs from %q only in case", prev)
			}
			seen[folded] = key
			var next reflect.Type
			if fields != nil {
				ft, ok := fields[key]
				if !ok {
					for _, name := range slices.Sorted(maps.Keys(fields)) {
						if strings.EqualFold(name, key) {
							return refuse(field, "is not a field; use %q", name)
						}
					}
					return refuse(field, "is not a field")
				}
				next = ft
			}
			if err = walkJSONKeys(dec, next, field); err != nil {
				return err
			}
		}
		_, err = dec.Token()
		return err
	case json.Delim('['):
		var elem reflect.Type
		if t != nil && (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) {
			elem = t.Elem()
		}
		for i := 0; dec.More(); i++ {
			if err = walkJSONKeys(dec, elem, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
		_, err = dec.Token()
		return err
	}
	return nil
}

// jsonFields maps the JSON name of each field of struct t, promoted fields of
// an embedded struct included, to its type. It is nil when t is not a struct.
func jsonFields(t reflect.Type) map[string]reflect.Type {
	if t == nil || t.Kind() != reflect.Struct {
		return nil
	}
	fields := make(map[string]reflect.Type)
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		name, _, _ := strings.Cut(tag, ",")
		switch {
		case tag == "-" || !f.IsExported() && !f.Anonymous:
			continue
		case f.Anonymous && name == "" && f.Type.Kind() == reflect.Struct:
			maps.Copy(fields, jsonFields(f.Type))
			continue
		case name == "":
			name = f.Name
		}
		fields[name] = f.Type
	}
	return fields
}

// foldKey maps s to a form that is identical for exactly the strings equal
// under strings.EqualFold: each rune becomes the smallest of its case-folding
// orbit.
func foldKey(s string) string {
	return strings.Map(func(r rune) rune {
		lowest := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			lowest = min(lowest, next)
		}
		return lowest
	}, s)
}
