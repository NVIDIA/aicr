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

	"aicr.run/pkg/errors"
)

// crdKind is the kind of the objects CRDNames reads.
const crdKind = "CustomResourceDefinition"

// noValue is what text/template renders for a key a map lacks.
const noValue = "<no value>"

// StaticCRDNames returns the CRD names in the files order lists that render
// to themselves whatever the values, in order: each one files holds that
// Helm deploys (not a partial or notes) and that has no template action. A
// file that holds no such CRD names, or whose CRDs cannot be read, adds
// none. It answers what a release installs for certain when the release as a
// whole cannot be rendered.
func StaticCRDNames(order []string, files map[string][]byte) []string {
	var names []string
	for _, name := range order {
		data, held := files[name]
		if !held || IsHelmPartial(name) || IsHelmNotes(name) || bytes.Contains(data, []byte("{{")) {
			continue
		}
		found, err := CRDNames(data)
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
