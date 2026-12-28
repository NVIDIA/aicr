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

package fileformat

import (
	"errors"
	"io"
)

// Documents is what DecodeOne found in a stream.
type Documents int

// The stream held no document, a first document that does not decode, one
// document, a second document that decodes, or a second document that does
// not decode.
const (
	NoDocument Documents = iota
	BadDocument
	OneDocument
	ExtraDocument
	BadExtraDocument
)

// DecodeOne decodes the first document of dec into v and a second document,
// if dec holds one, into extra. The type of extra decides whether a second
// document decodes. dec is a *yaml.Decoder, a *json.Decoder, or any decoder
// whose Decode returns io.EOF at the end of its stream.
//
// The error is io.EOF for NoDocument, the error of the document that did not
// decode for BadDocument and BadExtraDocument, and nil otherwise.
func DecodeOne(dec interface{ Decode(v any) error }, v, extra any) (Documents, error) {
	if err := dec.Decode(v); err != nil {
		if errors.Is(err, io.EOF) {
			return NoDocument, err
		}
		return BadDocument, err
	}
	// A second Decode, not json.Decoder.More, because More reports false for
	// some malformed trailing tokens such as a stray "]".
	switch err := dec.Decode(extra); {
	case errors.Is(err, io.EOF):
		return OneDocument, nil
	case err == nil:
		return ExtraDocument, nil
	default:
		return BadExtraDocument, err
	}
}
