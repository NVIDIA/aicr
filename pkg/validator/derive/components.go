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

// Package derive computes, from a recipe catalog, what the validator checks
// expect of a cluster: which objects a component's values render, which
// resources a fabric advertises. The caller runs it against the catalog the
// user selected and sends the results in the validation input, so a check
// never reads the catalog built into its own image.
package derive

import (
	"bytes"
	"context"
	stderrors "errors"
	"io"
	"maps"
	"strings"

	"gopkg.in/yaml.v3"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"

	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/helm"
	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
	v1 "aicr.run/pkg/validator/v1"
)

// Names of the components the expected-resources check derives from.
const (
	nodewrightCustomizationsComponent = "nodewright-customizations"
	gcpDriverInstallerComponent       = "gcp-driver-installer"
	draNodeLabelerComponent           = "dra-node-labeler"
	networkOperatorComponent          = "network-operator"
)

// Components derives the v1.ComponentInputs of every enabled ref the
// expected-resources check derives from, reading values and manifests
// through dp (nil reads the embedded catalog). A disabled ref gets no entry:
// the check does not evaluate it.
//
// Errors:
//   - ErrCodeCanceled or ErrCodeTimeout when ctx ends.
//   - ErrCodeInternal when a values file or manifest a derivation reads
//     cannot be read or rendered, or a declared RDMA fabric advertises no
//     resource. A result that cannot be derived is never reported as
//     nothing to check. RendersNoObjects stops at the first manifest that
//     renders an object, so it does not read the ones after it.
func Components(ctx context.Context, dp recipe.DataProvider, refs []recipe.ComponentRef) (map[string]v1.ComponentInputs, error) {
	enabled := make([]recipe.ComponentRef, 0, len(refs))
	for _, ref := range refs {
		if ref.IsEnabled() {
			enabled = append(enabled, ref)
		}
	}
	out := map[string]v1.ComponentInputs{}
	for _, ref := range enabled {
		if err := ctx.Err(); err != nil {
			return nil, errors.WrapCtxErr(err, errors.ErrCodeTimeout, "deriving check inputs from the recipe catalog")
		}
		inputs, derives, err := Component(ctx, dp, ref, enabled)
		if err != nil {
			return nil, err
		}
		if derives {
			out[ref.Name] = inputs
		}
	}
	return out, nil
}

// Component derives the v1.ComponentInputs of one ref, whether or not it is
// enabled. refs are the refs whose manifests may carry the fabric's
// SriovNetworkNodePolicy documents. The second result is false for a ref the
// expected-resources check derives nothing from.
func Component(ctx context.Context, dp recipe.DataProvider, ref recipe.ComponentRef, refs []recipe.ComponentRef) (v1.ComponentInputs, bool, error) {
	switch ref.Name {
	case nodewrightCustomizationsComponent:
		names, err := NodewrightCRNames(ctx, dp, ref)
		return v1.ComponentInputs{NodewrightCRNames: names}, true, err
	case gcpDriverInstallerComponent, draNodeLabelerComponent:
		empty, err := RendersNoObjects(ctx, dp, ref)
		return v1.ComponentInputs{RendersNoObjects: empty}, true, err
	case networkOperatorComponent:
		if !v1.DeclaresRDMAFabric(ref) {
			return v1.ComponentInputs{}, false, nil
		}
		resources, err := RDMAFabricResources(ctx, dp, ref, refs)
		return v1.ComponentInputs{RDMAFabricResources: resources}, true, err
	default:
		return v1.ComponentInputs{}, false, nil
	}
}

// catalogReadError wraps a failure to read values or a manifest from the
// catalog. A read that failed because ctx ended is reported as the
// interruption it is, so an operator's Ctrl-C is not read as a broken
// catalog.
func catalogReadError(ctx context.Context, err error, message string) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout, message)
	}
	return errors.Wrap(errors.ErrCodeInternal, message, err)
}

// componentRenderInput is the context the bundler renders ref's manifests in
// (renderInputFor in pkg/bundler/deployer/localformat): the chart the ref
// resolves to, and its version as deployed, with the default the bundler
// uses when the ref pins none. A manifest that names an object after
// .Chart.Version then derives the name the deployed object carries.
func componentRenderInput(ref recipe.ComponentRef, values map[string]any) manifest.RenderInput {
	return manifest.RenderInput{
		ComponentName: ref.Name,
		Namespace:     ref.Namespace,
		ChartName:     ref.EffectiveChart(),
		ChartVersion:  deployer.NormalizeVersionWithDefault(helm.ChartVersion(ref.Source, ref.Version)),
		Values:        values,
	}
}

// renderedDecodeBufferSize is how far utilyaml looks ahead to tell JSON from
// YAML; the value kubectl uses.
const renderedDecodeBufferSize = 4096

// listKindSuffix ends the kind of a typed list such as NodeWrightList. An
// item that names neither kind nor apiVersion takes the list's kind without it.
const listKindSuffix = "List"

// helmNotesSuffix ends a chart's notes file, which Helm prints after an
// install and never deploys.
const helmNotesSuffix = "NOTES.txt"

// deploysObjects reports whether Helm deploys objects from the manifest at
// manifestPath. A bundle places each manifest in a chart's templates/, and
// Helm renders every template but deploys neither its notes (a file ending in
// NOTES.txt) nor its partials (a base name starting with "_").
func deploysObjects(manifestPath string) bool {
	base := manifestPath[strings.LastIndex(manifestPath, "/")+1:]
	return !strings.HasPrefix(base, "_") && !strings.HasSuffix(base, helmNotesSuffix)
}

// renderedObjects decodes rendered manifest content as a YAML stream and
// returns its objects, with the items of a list, at any depth, in place of
// the list. It reads each document as the local bundle formats deliver it:
// they re-emit every rendered document through a YAML node round-trip, which
// drops a leading %YAML directive. The Flux format instead writes the
// template bytes as authored, and Helm renders them in the cluster. Either
// way the cluster decodes the result as Kubernetes clients do (utilyaml), so
// a scalar means what it means to the cluster: an unquoted 2026-12-08 is the
// string a name carries, not a timestamp. A document that does not decode, or a List item that is not
// an object, is an error, so an object the deployment would carry is never
// silently left out.
func renderedObjects(rendered []byte) ([]map[string]any, error) {
	var out []map[string]any
	stream := yaml.NewDecoder(bytes.NewReader(rendered))
	for {
		var node yaml.Node
		err := stream.Decode(&node)
		if stderrors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal, "failed to parse a rendered manifest document", err)
		}
		if node.Kind != yaml.DocumentNode || len(node.Content) == 0 ||
			(node.Content[0].Kind == yaml.ScalarNode && node.Content[0].Tag == "!!null") {

			continue
		}
		emitted, err := yaml.Marshal(&node)
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal, "failed to re-emit a rendered manifest document", err)
		}
		var doc map[string]any
		decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(emitted), renderedDecodeBufferSize)
		if err = decoder.Decode(&doc); err != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal, "failed to parse a rendered manifest document", err)
		}
		objects, err := flattenList(doc)
		if err != nil {
			return nil, err
		}
		out = append(out, objects...)
	}
}

// flattenList returns doc, or the objects a list wraps. As in the Kubernetes
// decoder, a document is a list when it has an items field, whatever its kind:
// a null items field lists nothing, one that is not a sequence is an error,
// and a resource whose kind ends in List without items is an object. A
// document with no content returns nothing.
func flattenList(doc map[string]any) ([]map[string]any, error) {
	if len(doc) == 0 {
		return nil, nil
	}
	field, isList := doc["items"]
	if !isList {
		return []map[string]any{doc}, nil
	}
	if field == nil {
		return nil, nil
	}
	items, ok := field.([]any)
	if !ok {
		return nil, errors.New(errors.ErrCodeInternal, "a rendered list document has an items field that is not a sequence")
	}
	kind, _ := doc["kind"].(string)
	var out []map[string]any
	for _, item := range items {
		object, ok := item.(map[string]any)
		if !ok {
			return nil, errors.New(errors.ErrCodeInternal, "a rendered List document has an item that is not an object")
		}
		// As the Kubernetes decoder does, an item of a typed list whose kind
		// and apiVersion are both empty (absent, "", or not a string) takes
		// the list's apiVersion and its kind without the suffix. A generic
		// List's item gets an empty kind, as before.
		itemKind, _ := object["kind"].(string)
		itemAPIVersion, _ := object["apiVersion"].(string)
		if itemKind == "" && itemAPIVersion == "" {
			object = maps.Clone(object)
			object["kind"] = strings.TrimSuffix(kind, listKindSuffix)
			object["apiVersion"] = doc["apiVersion"]
		}
		objects, err := flattenList(object)
		if err != nil {
			return nil, err
		}
		out = append(out, objects...)
	}
	return out, nil
}
