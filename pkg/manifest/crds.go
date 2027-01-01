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
	"regexp"

	"aicr.run/pkg/errors"
)

// crdKind is the kind of the objects CRDNames reads.
const crdKind = "CustomResourceDefinition"

// noValue is what text/template renders for a key a map lacks.
const noValue = "<no value>"

// StaticFiles returns the files of one chart that Helm deploys (not a partial
// or notes) and that render to themselves whatever the values: each has no
// template action, and no other file defines a template of its name, which
// would replace it. complete reports that every file Helm deploys is one, so
// the result is what the chart renders to.
func StaticFiles(files map[string][]byte) (static map[string][]byte, complete bool) {
	static, complete = map[string][]byte{}, true
	for name, data := range files {
		switch {
		case IsHelmPartial(name) || IsHelmNotes(name):
		case bytes.Contains(data, []byte("{{")) || redefined(name, files):
			complete = false
		default:
			static[name] = data
		}
	}
	return static, complete
}

// redefined reports whether a template in files defines one called name, with
// or without the chart's prefix.
func redefined(name string, files map[string][]byte) bool {
	define := regexp.MustCompile("\\{\\{-?\\s*(?:define|block)\\s+[\"`][^\"`]*" + regexp.QuoteMeta(name) + "[\"`]")
	for _, data := range files {
		if define.Match(data) {
			return true
		}
	}
	return false
}

// StaticCRDNames returns the CRD names in the files order lists that are
// static (StaticFiles), in order. A file that holds no such CRD names, or
// whose CRDs cannot be read, adds none. It answers what a release installs
// for certain when the release as a whole cannot be rendered.
func StaticCRDNames(order []string, files map[string][]byte) []string {
	static, _ := StaticFiles(files)
	var names []string
	for _, name := range order {
		found, err := CRDNames(static[name])
		if err != nil {
			continue
		}
		names = append(names, found...)
	}
	return names
}

// CRDNames returns the metadata.name of every CustomResourceDefinition in
// rendered manifest content, in order. It first removes every "<no value>",
// the text text/template renders for an unset key, because Helm strips it
// from everything it installs and a name built from one installs without it;
// it then reads the content as ReadObjects does with WithYAMLRoundTrip, the
// round trip the local bundle formats deliver each rendered document through.
// Content the reader rejects is an ErrCodeInternal error. A CRD without a
// string name is an ErrCodeInvalidRequest error, since the CRDs a deployment
// installs would otherwise be listed short.
func CRDNames(rendered []byte) ([]string, error) {
	rendered = bytes.ReplaceAll(rendered, []byte(noValue), nil)
	objects, err := ReadObjects(rendered, WithYAMLRoundTrip())
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to read rendered manifests", err)
	}
	var names []string
	for _, object := range objects {
		if kind, _ := object["kind"].(string); kind != crdKind {
			continue
		}
		metadata, _ := object["metadata"].(map[string]any)
		name, _ := metadata["name"].(string)
		if name == "" {
			return nil, errors.New(errors.ErrCodeInvalidRequest, "a rendered CustomResourceDefinition has no metadata.name")
		}
		names = append(names, name)
	}
	return names, nil
}
