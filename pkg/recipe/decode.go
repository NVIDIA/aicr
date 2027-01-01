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
	"bytes"
	"encoding/json"
	"fmt"

	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/fileformat"
	"aicr.run/pkg/header"
	"aicr.run/pkg/serializer"
	"gopkg.in/yaml.v3"
)

// decodeOne decodes the one YAML document data holds into v, and strict rejects
// a field v does not have. A second document is an ErrCodeInvalidRequest error
// that names source. Empty data leaves v unchanged. The error of a first
// document that does not decode is returned as is, for the caller to classify.
func decodeOne(data []byte, strict bool, v any, source string) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(strict)
	switch found, err := fileformat.DecodeOne(dec, v, new(any)); found {
	case fileformat.BadDocument:
		return err
	case fileformat.ExtraDocument:
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("%s contains more than one YAML document, and only one is supported", source))
	case fileformat.BadExtraDocument:
		return errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("%s contains more than one YAML document, and one after the first does not parse", source), err)
	case fileformat.NoDocument, fileformat.OneDocument:
	}
	return nil
}

// UnreadableCatalogDocument reports whether path is a catalog file that
// LoadMetadataStoreFor reads as an overlay or a mixin and data does not decode
// as one such document. Any other file is never reported, registry.yaml
// included.
func UnreadableCatalogDocument(path string, data []byte) bool {
	switch catalogDocKind(path) {
	case nodeKindMixin:
		return decodeOne(data, true, new(RecipeMixin), path) != nil
	case nodeKindBase, nodeKindOverlay:
		var hdr RecipeMetadataHeader
		if err := yaml.Unmarshal(data, &hdr); err != nil {
			return true
		}
		strict := header.IsSupportedProfileAPIVersion(hdr.APIVersion)
		return hdr.Kind == RecipeMetadataKind && decodeOne(data, strict, new(RecipeMetadata), path) != nil
	default:
		return false
	}
}

const extraDocumentRemovedIn = "v2.0.0"

// extraDocumentNotice announces that a recipe with more than one document is
// refused from v2.0.0. source names the recipe in the Subject.
func extraDocumentNotice(source string) deprecation.Notice {
	return deprecation.Notice{
		Subject:     "reading only the first document of " + source,
		Replacement: "one document per recipe",
		RemovedIn:   extraDocumentRemovedIn,
		Anchor:      "recipes-with-more-than-one-document",
	}
}

// WarnExtraDocument warns when data, the content of the recipe that source
// names, holds a second document. If warned is true, notice is what it warned
// with. An empty document after a trailing YAML marker counts as a second
// document, and so does content that does not parse. Call it after data has
// decoded as a recipe, since it does not report a first document that is
// invalid.
func WarnExtraDocument(data []byte, format serializer.Format, source string) (notice deprecation.Notice, warned bool) {
	var decoder interface{ Decode(v any) error } = yaml.NewDecoder(bytes.NewReader(data))
	if format == serializer.FormatJSON {
		decoder = json.NewDecoder(bytes.NewReader(data))
	}
	found, _ := fileformat.DecodeOne(decoder, &struct{}{}, &struct{}{})
	if found != fileformat.ExtraDocument && found != fileformat.BadExtraDocument {
		return deprecation.Notice{}, false
	}
	notice = extraDocumentNotice(source)
	warnDeprecated(notice)
	return notice, true
}

// DecodeRecipeResult decodes one in-memory RecipeResult artifact. Profile
// artifacts are decoded strictly and as exactly one document. Legacy
// artifacts retain their historical additive/non-strict compatibility. A
// second document in a legacy artifact is dropped without a warning, which
// the caller gives with WarnExtraDocument. The typed version/profile gate
// runs in both cases so projections cannot discard profile identity.
func DecodeRecipeResult(data []byte, format serializer.Format) (*RecipeResult, error) {
	var artifactHeader struct {
		Kind       string `json:"kind" yaml:"kind"`
		APIVersion string `json:"apiVersion" yaml:"apiVersion"`
	}
	headerReader, err := serializer.NewReader(format, bytes.NewReader(data))
	if err != nil {
		return nil, errors.PropagateOrWrap(
			err, errors.ErrCodeInvalidRequest, "failed to create recipe artifact header reader")
	}
	if headerErr := headerReader.Deserialize(&artifactHeader); headerErr != nil {
		return nil, errors.PropagateOrWrap(headerErr, errors.ErrCodeInvalidRequest,
			"failed to decode recipe artifact header")
	}
	if header.IsSupportedProfileAPIVersion(artifactHeader.APIVersion) && artifactHeader.Kind == "" {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("recipe artifact apiVersion %q requires kind %q",
				artifactHeader.APIVersion, RecipeResultKind))
	}
	if artifactHeader.Kind != "" && artifactHeader.Kind != RecipeResultKind {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("recipe artifact has kind %q, expected %q",
				artifactHeader.Kind, RecipeResultKind))
	}
	if header.IsSupportedProfileAPIVersion(artifactHeader.APIVersion) {
		if profileErr := validateProfileExcludedOverlays(data, format); profileErr != nil {
			return nil, profileErr
		}
	}

	if scaleErr := rejectScaleExtraFields(data, format, false, "recipe artifact"); scaleErr != nil {
		return nil, scaleErr
	}

	var opts []serializer.ReaderOption
	if header.IsSupportedProfileAPIVersion(artifactHeader.APIVersion) {
		opts = append(opts, serializer.WithStrict())
	}
	reader, err := serializer.NewReader(format, bytes.NewReader(data), opts...)
	if err != nil {
		return nil, errors.PropagateOrWrap(
			err, errors.ErrCodeInvalidRequest, "failed to create recipe artifact reader")
	}
	var result RecipeResult
	if err := reader.Deserialize(&result); err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest,
			"failed to decode recipe artifact")
	}
	if err := result.ValidateProfileContract(); err != nil {
		return nil, err
	}
	return &result, nil
}

func validateProfileExcludedOverlays(data []byte, format serializer.Format) error {
	switch format {
	case serializer.FormatJSON:
		var artifact struct {
			Metadata struct {
				ExcludedOverlays []json.RawMessage `json:"excludedOverlays"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(data, &artifact); err != nil {
			return errors.Wrap(errors.ErrCodeInvalidRequest,
				"failed to inspect profile excluded overlays", err)
		}
		for index, item := range artifact.Metadata.ExcludedOverlays {
			type rawExcludedOverlay ExcludedOverlay
			var overlay *rawExcludedOverlay
			decoder := json.NewDecoder(bytes.NewReader(item))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&overlay); err != nil {
				return errors.Wrap(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("failed to decode excluded overlay at index %d", index), err)
			}
			if overlay == nil {
				return errors.New(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("excluded overlay at index %d must be an object", index))
			}
		}
		return nil

	case serializer.FormatYAML:
		var artifact struct {
			Metadata struct {
				ExcludedOverlays []yaml.Node `yaml:"excludedOverlays"`
			} `yaml:"metadata"`
		}
		if err := yaml.Unmarshal(data, &artifact); err != nil {
			return errors.Wrap(errors.ErrCodeInvalidRequest,
				"failed to inspect profile excluded overlays", err)
		}
		for index := range artifact.Metadata.ExcludedOverlays {
			if err := validateProfileExcludedOverlayYAML(
				&artifact.Metadata.ExcludedOverlays[index], index,
			); err != nil {
				return err
			}
		}
		return nil

	case serializer.FormatTable:
		return errors.New(errors.ErrCodeInvalidRequest,
			"table format does not support recipe artifacts")

	default:
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("unsupported recipe artifact format %q", format))
	}
}

func validateProfileExcludedOverlayYAML(node *yaml.Node, index int) error {
	if node.Kind != yaml.MappingNode {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("excluded overlay at index %d must be an object", index))
	}
	for contentIndex := 0; contentIndex+1 < len(node.Content); contentIndex += 2 {
		key := node.Content[contentIndex]
		value := node.Content[contentIndex+1]
		if key.Kind != yaml.ScalarNode || key.ShortTag() != excludedOverlayYAMLStringTag {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("excluded overlay at index %d contains a non-string field name", index))
		}
		switch key.Value {
		case "name", "reason":
		default:
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("excluded overlay at index %d contains unknown field %q", index, key.Value))
		}
		if value.Kind != yaml.ScalarNode || value.ShortTag() != excludedOverlayYAMLStringTag {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("excluded overlay field %q at index %d must be a string", key.Value, index))
		}
	}
	return nil
}
