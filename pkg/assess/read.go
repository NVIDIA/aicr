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

package assess

import (
	"bytes"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/fileformat"
	"aicr.run/pkg/header"
)

// ReadAssessment reads one ImageAssessment document, JSON or YAML, as aicr
// assess writes it. name labels it in errors, such as its file name. It reads
// at most defaults.ImageAssessmentBytes and checks the document's kind and
// apiVersion before decoding the rest (ADR-022 §8). Input that is larger, does
// not decode, is not one document, carries another kind or version, or has a
// field the kind does not define is refused with ErrCodeInvalidRequest.
func ReadAssessment(name string, r io.Reader) (*Assessment, error) {
	return readAssessment(name, r, defaults.ImageAssessmentBytes)
}

func readAssessment(name string, r io.Reader, limit int64) (*Assessment, error) {
	fields := map[string]any{"assessment": name}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest, "read assessment", err, fields)
	}
	if int64(len(data)) > limit {
		return nil, errors.NewWithContext(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("assessment exceeds %d bytes", limit), fields)
	}
	isJSON := bytes.HasPrefix(bytes.TrimSpace(data), []byte("{"))

	var head struct {
		APIVersion string `json:"apiVersion" yaml:"apiVersion"`
		Kind       string `json:"kind" yaml:"kind"`
	}
	if err = decodeDocument(data, isJSON, false, &head); err != nil {
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest, "decode assessment "+name, err, fields)
	}
	if !header.IsSupportedImageAssessment(head.Kind, head.APIVersion) {
		return nil, errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"unsupported assessment %s: kind %q (want %q), apiVersion %q (want %q)%s; pass a report this aicr release's assess wrote",
			name, head.Kind, Kind, head.APIVersion, APIVersion, header.RetirementNote(head.APIVersion)), fields)
	}

	var out Assessment
	if err = decodeDocument(data, isJSON, true, &out); err != nil {
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest, "decode assessment "+name, err, fields)
	}
	return &out, nil
}

// errNotOneDocument refuses input that carries more than the one document a
// report is.
var errNotOneDocument = stderrors.New("an assessment must be one document")

// decodeDocument decodes data, which must hold exactly one document, into v.
// strict refuses a field v does not define.
func decodeDocument(data []byte, isJSON, strict bool, v any) error {
	var found fileformat.Documents
	var err error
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
		return errNotOneDocument
	case fileformat.OneDocument:
	}
	return nil
}
