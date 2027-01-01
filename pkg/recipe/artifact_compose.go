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
	"context"
	"encoding/json"
	stderrors "errors"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"aicr.run/pkg/artifact"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/fileformat"
	"gopkg.in/yaml.v3"
)

const (
	artifactSourceKey  = "source"
	artifactChartKey   = "chart"
	artifactVersionKey = "version"
)

// ComposeArtifacts activates only for an explicit or external default inventory.
// Without one, it returns the exact original provider without reading bindings.
func ComposeArtifacts(ctx context.Context, provider DataProvider, options artifact.Options) (DataProvider, error) {
	ctx, cancel := context.WithTimeout(ctx, defaults.ArtifactCompositionTimeout)
	defer cancel()
	active, activeErr := artifactInventoryActive(ctx, provider, options)
	if activeErr != nil {
		return nil, activeErr
	}
	if !active {
		return provider, nil
	}
	embedded, external, err := captureArtifactLayers(ctx, provider)
	if err != nil {
		return nil, err
	}
	inventoryBytes := external[artifactInventoryPath]
	if options.Inventory != "" {
		inventoryBytes, err = readArtifactOverride(ctx, options.Inventory)
		if err != nil {
			return nil, err
		}
	}
	return composeCapturedArtifacts(ctx, embedded, external, inventoryBytes, options, artifactInventoryRelativePath(provider, options.Inventory))
}

func artifactInventoryActive(ctx context.Context, provider DataProvider, options artifact.Options) (bool, error) {
	active := options.Inventory != ""
	if p, ok := provider.(*LayeredDataProvider); ok && !active {
		if p.captured != nil {
			return p.externalFiles[artifactInventoryPath], nil
		}
		return externalInventoryPresent(ctx, p.externalDir)
	}
	return active, nil
}

func externalInventoryPresent(ctx context.Context, dir string) (bool, error) {
	_, err := StatExternal(ctx, filepath.Join(dir, artifactInventoryPath), os.Lstat)
	if err != nil && !stderrors.Is(err, fs.ErrNotExist) {
		return false, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest, "locate artifact inventory")
	}
	return err == nil, nil
}

func mergedArtifactBindings(embedded, external map[string][]byte) (*artifact.Bindings, error) {
	var layers []*artifact.Bindings
	for layer, files := range []map[string][]byte{embedded, external} {
		if data, ok := files[artifactBindingsPath]; ok {
			binding, err := artifact.ParseBindings(data)
			if err != nil {
				return nil, err
			}
			if err := validateArtifactCRDLayer(binding, layer == 1, external); err != nil {
				return nil, err
			}
			layers = append(layers, binding)
		}
	}
	return artifact.Merge(layers...)
}

func composeCapturedArtifacts(ctx context.Context, embedded, external map[string][]byte, inventoryBytes []byte, options artifact.Options, inventoryPaths ...string) (*ArtifactProvider, error) {
	inventory, composeErr := artifact.ParseInventory(inventoryBytes)
	if composeErr != nil {
		return nil, composeErr
	}
	bindings, composeErr := mergedArtifactBindings(embedded, external)
	if composeErr != nil {
		return nil, composeErr
	}
	if err := artifact.Account(inventory, bindings); err != nil {
		return nil, err
	}
	origins := map[string]string{}
	files, composeErr := mergeCapturedCatalog(embedded, external, origins)
	if composeErr != nil {
		return nil, composeErr
	}
	p := &ArtifactProvider{origins: origins, files: files, embedded: embedded, external: external, inventoryBytes: bytes.Clone(inventoryBytes), inventory: inventory, bindings: bindings}
	p.bindingsBytes, composeErr = yaml.Marshal(bindings)
	if composeErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "encode retained merged bindings", composeErr)
	}
	var registry ComponentRegistry
	if err := decodeOne(files[registryFileName], false, &registry, registryFileName); err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest, "decode artifact base registry")
	}
	if err := validateComponentRegistryHeader(&registry, "artifact base registry"); err != nil {
		return nil, err
	}
	byName := artifactComponentsByName(&registry)
	if err := p.initializeProvenance(options, byName, inventoryPaths...); err != nil {
		return nil, err
	}
	oldCharts := map[string]HelmConfig{}
	changed, unretained := []string{}, false
	writes := map[string][]string{}
	for _, item := range inventory.Artifacts {
		if err := ctx.Err(); err != nil {
			return nil, errors.WrapCtxErr(err, errors.ErrCodeTimeout, "compose artifact catalog")
		}
		if ignored, ok := bindings.IgnoredArtifacts[item.Name]; ok {
			p.provenance.Ignored = append(p.provenance.Ignored, artifact.IgnoredIdentity{Artifact: item, Reason: ignored.Reason})
			continue
		}
		if binding, ok := bindings.Charts[item.Name]; ok {
			component := byName[binding.Component]
			if component == nil || component.GetType() != ComponentTypeHelm {
				return nil, artifact.Invalid("artifact-target-invalid", "chart target is not a Helm component: "+binding.Component)
			}
			old := component.Helm
			oldCharts[component.Name] = old
			repository, chart := path.Split(item.Reference)
			repository = strings.TrimSuffix(repository, "/")
			if old.DefaultRepository != repository || path.Base(old.DefaultChart) != chart || old.DefaultVersion != item.Version || old.DefaultDigest != item.ArchiveDigest || old.DefaultDigest == "" {
				changed = append(changed, component.Name)
				unretained = unretained || binding.CRDOwnership != artifact.CRDOwnershipRetain
			}
			component.Helm.DefaultRepository = repository
			component.Helm.DefaultChart = chart
			component.Helm.DefaultVersion = item.Version
			component.Helm.DefaultDigest = item.ArchiveDigest
			p.provenance.Applied = append(p.provenance.Applied, artifact.Applied{Artifact: item, Chart: &binding})
		}
		if binding, ok := bindings.Images[item.Name]; ok {
			for _, target := range binding.Targets {
				component := byName[target.Component]
				if component == nil || component.GetType() != ComponentTypeHelm {
					return nil, artifact.Invalid("artifact-target-invalid", "image target is not a Helm component: "+target.Component)
				}
				if target.Component == "gpu-operator" || target.Component == "network-operator" {
					return nil, artifact.Invalid("artifact-target-invalid", "operator image layout is unsupported: "+target.Component)
				}
				if target.Platform != nil && !target.Platform.Equal(item.Platform) {
					return nil, artifact.Invalid("artifact-target-invalid", "platform assertion differs for "+item.Name)
				}
				if err := p.applyImageTarget(item, target, writes); err != nil {
					return nil, err
				}
			}
			p.provenance.Applied = append(p.provenance.Applied, artifact.Applied{Artifact: item, Image: &binding})
		}
	}
	p.provenance.CRDOwnership = composeArtifactCRDOwnership(&registry, changed, unretained)
	p.files[registryFileName], composeErr = yaml.Marshal(&registry)
	if composeErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "encode artifact registry", composeErr)
	}
	if err := p.rebindCatalogDefaults(ctx, oldCharts, byName); err != nil {
		return nil, err
	}
	slices.SortFunc(p.provenance.Applied, func(a, b artifact.Applied) int { return strings.Compare(a.Artifact.Name, b.Artifact.Name) })
	slices.SortFunc(p.provenance.Ignored, func(a, b artifact.IgnoredIdentity) int { return strings.Compare(a.Artifact.Name, b.Artifact.Name) })
	return p, nil
}

func artifactComponentsByName(registry *ComponentRegistry) map[string]*ComponentConfig {
	byName := map[string]*ComponentConfig{}
	for i := range registry.Components {
		byName[registry.Components[i].Name] = &registry.Components[i]
	}
	return byName
}

func validateArtifactCRDLayer(bindings *artifact.Bindings, externalLayer bool, external map[string][]byte) error {
	retained := []string{}
	for _, binding := range bindings.Charts {
		if binding.CRDOwnership != "" {
			retained = append(retained, binding.Component)
		}
	}
	if len(retained) == 0 {
		return nil
	}
	slices.Sort(retained)
	var registry ComponentRegistry
	if data := external[registryFileName]; len(data) > 0 {
		if err := yaml.Unmarshal(data, &registry); err != nil {
			return errors.Wrap(errors.ErrCodeInvalidRequest, "decode external artifact registry", err)
		}
	}
	entries := artifactComponentsByName(&registry)
	for _, component := range retained {
		if !externalLayer || entries[component] == nil {
			return artifact.Invalid("artifact-target-invalid", "crdOwnership requires an external binding and external registry entry: "+component)
		}
	}
	return nil
}

func composeArtifactCRDOwnership(registry *ComponentRegistry, changed []string, unretained bool) *artifact.CRDOwnership {
	policy := &artifact.CRDOwnership{Policy: artifact.CRDPolicyUnchanged, Changed: changed, Owners: []string{}}
	slices.Sort(policy.Changed)
	for i := range registry.Components {
		component := &registry.Components[i]
		if component.OwnsCRDs {
			policy.Owners = append(policy.Owners, component.Name)
		}
		if unretained {
			component.OwnsCRDs = false
			component.OwnsCRDsExcludeSubcharts = nil
		}
	}
	slices.Sort(policy.Owners)
	if unretained {
		policy.Policy = artifact.CRDPolicyDisabled
		slog.Warn("artifact chart identities changed; disabling catalog CRD ownership", "changed", changed, "disabledOwners", policy.Owners)
	} else if len(changed) > 0 {
		policy.Policy = artifact.CRDPolicyRetained
	}
	return policy
}

func (p *ArtifactProvider) initializeProvenance(options artifact.Options, byName map[string]*ComponentConfig, inventoryPaths ...string) error {
	var err error
	exceptions := append([]string{}, options.AllowCatalogPins...)
	slices.Sort(exceptions)
	for i, name := range exceptions {
		if byName[name] == nil || (i > 0 && exceptions[i-1] == name) {
			return artifact.Invalid("artifact-invalid", "unknown or duplicate allowCatalogPins component "+name)
		}
	}
	p.provenance = artifact.Provenance{InventoryDigest: digestArtifactBytes(p.inventoryBytes), AllowCatalogPins: exceptions, Verification: "metadata-only", Applied: []artifact.Applied{}, Ignored: []artifact.IgnoredIdentity{}}
	p.provenance.BindingsDigest, err = canonicalArtifactDigest(p.bindings)
	if err != nil {
		return err
	}
	excluded := p.excludedInputs(inventoryPaths...)
	p.bindingsAsData = !excluded[artifactBindingsPath]
	p.inventoryCapturePath = artifactInventoryPath
	if !excluded[artifactInventoryPath] && !bytes.Equal(p.external[artifactInventoryPath], p.inventoryBytes) {
		p.inventoryCapturePath = "artifacts/selected-inventory-" + strings.TrimPrefix(p.provenance.InventoryDigest, "sha256:") + ".yaml"
		if existing, exists := p.files[p.inventoryCapturePath]; exists && !bytes.Equal(existing, p.inventoryBytes) {
			return artifact.Invalid("artifact-invalid", "selected inventory capture path already exists: "+p.inventoryCapturePath)
		}
	}
	excluded = p.excludedInputs(append(append([]string{}, inventoryPaths...), p.inventoryCapturePath)...)
	for _, name := range inventoryPaths {
		if name != "" && name != artifactInventoryPath && excluded[name] {
			p.relocatedInventories = append(p.relocatedInventories, name)
		}
	}
	p.provenance.BaseCatalogDigest, err = catalogDigest(p.embedded, p.external, excluded)
	return err
}

func (p *ArtifactProvider) excludedInputs(inventoryPaths ...string) map[string]bool {
	excluded := artifactExcludedFiles(p.files, inventoryPaths...)
	for _, item := range p.inventory.Artifacts {
		if binding, ok := p.bindings.Images[item.Name]; ok {
			for _, target := range binding.Targets {
				delete(excluded, target.ValuesFile)
			}
		}
	}
	return excluded
}

func artifactExcludedFiles(files map[string][]byte, inventoryPaths ...string) map[string]bool {
	excluded := map[string]bool{artifactBindingsPath: true, artifactInventoryPath: true}
	for _, name := range inventoryPaths {
		if name != "" {
			excluded[name] = true
		}
	}
	for name, data := range files {
		if name == artifactBindingsPath || name == artifactInventoryPath {
			continue
		}
		removeArtifactReferences(excluded, data)
	}
	return excluded
}

// removeArtifactReferences deletes from excluded every path that data, parsed
// as YAML, uses as a string value: a document used as catalog data must also
// participate in the base digest.
func removeArtifactReferences(excluded map[string]bool, data []byte) {
	var inspect func(any)
	inspect = func(value any) {
		switch v := value.(type) {
		case string:
			delete(excluded, v)
		case []any:
			for _, item := range v {
				inspect(item)
			}
		case map[string]any:
			for _, item := range v {
				inspect(item)
			}
		}
	}
	var value any
	if yaml.Unmarshal(data, &value) == nil {
		inspect(value)
	}
}

func (p *ArtifactProvider) applyImageTarget(item artifact.Identity, target artifact.Target, writes map[string][]string) error {
	data, ok := p.files[target.ValuesFile]
	if !ok {
		return artifact.Invalid("artifact-target-invalid", "missing values file "+target.ValuesFile)
	}
	values, parseErr := ParseValuesFile(target.ValuesFile, data)
	if parseErr != nil {
		// parseErr itself reports ErrCodeInternal, and an invalid target is the caller's error.
		return errors.WrapWithContext(errors.ErrCodeInvalidRequest, "artifact-target-invalid: failed to parse values file "+target.ValuesFile,
			stderrors.Unwrap(parseErr), map[string]any{errorReasonKey: "artifact-target-invalid"})
	}
	updates := []struct{ pointer, value string }{
		{target.Write.Reference, strings.TrimPrefix(item.Reference, "oci://") + "@" + item.ManifestDigest},
		{target.Write.Repository, strings.TrimPrefix(item.Reference, "oci://")},
		{target.Write.Digest, item.ManifestDigest},
		{target.Write.ClearTag, ""},
	}
	for _, update := range updates {
		if update.pointer == "" {
			continue
		}
		parts, err := artifact.Pointer(update.pointer)
		if err != nil {
			return err
		}
		for _, scope := range []string{target.ValuesFile, "component:" + target.Component} {
			for _, previous := range writes[scope] {
				if previous == update.pointer || strings.HasPrefix(previous, update.pointer+"/") || strings.HasPrefix(update.pointer, previous+"/") {
					return artifact.Invalid("artifact-target-invalid", "overlapping image writes in "+scope)
				}
			}
		}
		writes[target.ValuesFile] = append(writes[target.ValuesFile], update.pointer)
		writes["component:"+target.Component] = append(writes["component:"+target.Component], update.pointer)
		parent := values
		for _, part := range parts[:len(parts)-1] {
			child, ok := parent[part].(map[string]any)
			if !ok {
				return artifact.Invalid("artifact-target-invalid", "image pointer parent must be an existing object: "+update.pointer)
			}
			parent = child
		}
		leaf := parts[len(parts)-1]
		if _, ok := parent[leaf].(string); !ok {
			return artifact.Invalid("artifact-target-invalid", "image pointer must name an existing string: "+update.pointer)
		}
		parent[leaf] = update.value
	}
	encoded, err := encodeComposedArtifactFile(target.ValuesFile, values)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "encode bound image values", err)
	}
	p.files[target.ValuesFile] = encoded
	return nil
}

// rebindCatalogDefaults rewrites the chart defaults of rebound components in
// overlay, base and mixin documents: files catalogDocKind classifies as one of
// those that hold the kind the class requires. It decodes no other file.
func (p *ArtifactProvider) rebindCatalogDefaults(ctx context.Context, old map[string]HelmConfig, components map[string]*ComponentConfig) error {
	if len(old) == 0 {
		return nil
	}
	for name, data := range p.files {
		if err := ctx.Err(); err != nil {
			return errors.WrapCtxErr(err, errors.ErrCodeTimeout, "rebind catalog defaults")
		}
		wantKind := RecipeMetadataKind
		switch catalogDocKind(name) {
		case "":
			continue
		case nodeKindMixin:
			wantKind = RecipeMixinKind
		}
		var document map[string]any
		if err := yaml.Unmarshal(data, &document); err != nil {
			continue // The catalog loader reports malformed catalog documents.
		}
		if kind, _ := document["kind"].(string); kind != wantKind {
			continue
		}
		spec, _ := document["spec"].(map[string]any)
		refs, _ := spec["componentRefs"].([]any)
		changed := false
		for _, value := range refs {
			ref, _ := value.(map[string]any)
			componentName, _ := ref["name"].(string)
			before, ok := old[componentName]
			if !ok {
				continue
			}
			after := components[componentName].Helm
			for _, field := range []struct{ key, old, new string }{{artifactSourceKey, before.DefaultRepository, after.DefaultRepository}, {artifactChartKey, before.DefaultChart, after.DefaultChart}, {artifactVersionKey, before.DefaultVersion, after.DefaultVersion}} {
				actual, ok := ref[field.key].(string)
				if !ok || actual == "" {
					continue
				}
				equal := actual == field.old
				if field.key == artifactChartKey {
					equal = path.Base(actual) == path.Base(field.old)
				}
				if equal {
					ref[field.key] = field.new
					changed = true
				}
			}
		}
		if changed {
			if documentErr := requireSingleArtifactCatalogDocument(data); documentErr != nil {
				return documentErr
			}
			encoded, err := encodeComposedArtifactFile(name, document)
			if err != nil {
				return errors.Wrap(errors.ErrCodeInternal, "encode rebound catalog defaults", err)
			}
			p.files[name] = encoded
		}
	}
	return nil
}

func validateStaticArtifacts(ctx context.Context, provider DataProvider, options artifact.Options) error {
	_, err := staticArtifactProvider(ctx, provider, options)
	return err
}

func staticArtifactProvider(ctx context.Context, provider DataProvider, options artifact.Options) (DataProvider, error) {
	composed, composeErr := ComposeArtifacts(ctx, provider, options)
	if composeErr != nil {
		return nil, composeErr
	}
	if _, active := composed.(*ArtifactProvider); active {
		return composed, nil
	}
	if bindingErr := validateInactiveArtifactBindings(ctx, provider, nil); bindingErr != nil {
		return nil, bindingErr
	}
	return provider, nil
}

func validateInactiveArtifactBindings(ctx context.Context, provider DataProvider, candidate []byte) error {
	layers := []DataProvider{provider}
	var externalLayer DataProvider
	external := map[string][]byte{}
	if layered, ok := provider.(*LayeredDataProvider); ok {
		layers = nil
		if !layered.externalOnly {
			layers = append(layers, layered.embedded)
		}
		externalLayer = &LayeredDataProvider{externalOnly: true, externalDir: layered.externalDir, maxFileSize: layered.maxFileSize}
		if candidate == nil {
			layers = append(layers, externalLayer)
		}
		data, readErr := externalLayer.ReadFile(ctx, registryFileName)
		if readErr != nil && !stderrors.Is(readErr, fs.ErrNotExist) {
			return errors.PropagateOrWrap(readErr, errors.ErrCodeInvalidRequest, "read external registry")
		}
		external[registryFileName] = data
	}
	var bindings []*artifact.Bindings
	for _, layer := range layers {
		data, readErr := layer.ReadFile(ctx, artifactBindingsPath)
		if stderrors.Is(readErr, fs.ErrNotExist) {
			continue
		}
		if readErr != nil {
			return errors.PropagateOrWrap(readErr, errors.ErrCodeInvalidRequest, "read artifact bindings")
		}
		parsed, parseErr := artifact.ParseBindings(data)
		if parseErr != nil {
			return parseErr
		}
		if layerErr := validateArtifactCRDLayer(parsed, layer == externalLayer, external); layerErr != nil {
			return layerErr
		}
		bindings = append(bindings, parsed)
	}
	if candidate != nil {
		parsed, parseErr := artifact.ParseBindings(candidate)
		if parseErr != nil {
			return parseErr
		}
		// A candidate stands in for the external bindings file.
		if layerErr := validateArtifactCRDLayer(parsed, true, external); layerErr != nil {
			return layerErr
		}
		bindings = append(bindings, parsed)
	}
	_, mergeErr := artifact.Merge(bindings...)
	return mergeErr
}

func artifactInventoryRelativePath(provider DataProvider, override string) string {
	layered, ok := provider.(*LayeredDataProvider)
	if !ok || override == "" {
		return ""
	}
	base, err := filepath.Abs(layered.externalDir)
	if err != nil {
		return ""
	}
	absolute, err := filepath.Abs(override)
	if err != nil {
		return ""
	}
	relative, err := filepath.Rel(base, absolute)
	if err != nil || !filepath.IsLocal(relative) {
		return ""
	}
	return filepath.ToSlash(relative)
}

func validateStaticArtifactInput(ctx context.Context, provider DataProvider, options artifact.Options, kind string, data []byte) error {
	active, activeErr := artifactInventoryActive(ctx, provider, options)
	if activeErr != nil {
		return activeErr
	}
	if !active && kind == artifact.BindingsKind {
		return validateInactiveArtifactBindings(ctx, provider, data)
	}
	embedded, external, captureErr := captureArtifactLayers(ctx, provider)
	if captureErr != nil {
		return captureErr
	}
	inventoryBytes := external[artifactInventoryPath]
	if options.Inventory != "" {
		inventoryBytes, captureErr = readArtifactOverride(ctx, options.Inventory)
		if captureErr != nil {
			return captureErr
		}
		active = true
	}
	if kind == artifact.InventoryKind {
		inventoryBytes = data
		active = true
	} else {
		external[artifactBindingsPath] = data
	}
	if _, err := mergedArtifactBindings(embedded, external); err != nil {
		return err
	}
	if !active {
		return nil
	}
	_, captureErr = composeCapturedArtifacts(ctx, embedded, external, inventoryBytes, options, artifactInventoryRelativePath(provider, options.Inventory))
	return captureErr
}

func encodeComposedArtifactFile(name string, value any) ([]byte, error) {
	if fileformat.IsJSON(name) {
		return json.Marshal(value)
	}
	return yaml.Marshal(value)
}

func requireSingleArtifactCatalogDocument(data []byte) error {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var document any
	switch found, err := fileformat.DecodeOne(decoder, &document, &document); found {
	case fileformat.NoDocument, fileformat.BadDocument:
		return errors.Wrap(errors.ErrCodeInvalidRequest, "decode artifact catalog document", err)
	case fileformat.ExtraDocument, fileformat.BadExtraDocument:
		return artifact.Invalid("artifact-invalid", "catalog rebinding requires one YAML document")
	case fileformat.OneDocument:
	}
	return nil
}
