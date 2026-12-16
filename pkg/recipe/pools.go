// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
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
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"reflect"
	"slices"
	"sort"
	"strings"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/manifest"
	"aicr.run/pkg/serializer"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/util/validation"
)

// PoolCriteria overrides individual global matching dimensions. Service and
// cluster sizing deliberately remain request-level inputs.
type PoolCriteria struct {
	Accelerator string `json:"accelerator,omitempty" yaml:"accelerator,omitempty"`
	OS          string `json:"os,omitempty" yaml:"os,omitempty"`
	Intent      string `json:"intent,omitempty" yaml:"intent,omitempty"`
	Platform    string `json:"platform,omitempty" yaml:"platform,omitempty"`
}

// PoolInput identifies a pool and supplies criteria, placement and site inputs.
// Hardware defaults are resolved from the catalog, not copied into this input.
type PoolInput struct {
	Name         string            `json:"name" yaml:"name"`
	Criteria     *PoolCriteria     `json:"criteria,omitempty" yaml:"criteria,omitempty"`
	NodeSelector map[string]string `json:"nodeSelector" yaml:"nodeSelector"`
	Driver       map[string]any    `json:"driver,omitempty" yaml:"driver,omitempty"`
	RDMA         map[string]any    `json:"rdma,omitempty" yaml:"rdma,omitempty"`
}

// PoolConfiguration retains author inputs and independently resolved settings.
// Effective is producer-owned: callers supply only PoolLabelKey and Inputs.
type PoolConfiguration struct {
	PoolLabelKey string          `json:"poolLabelKey" yaml:"poolLabelKey"`
	Inputs       []PoolInput     `json:"inputs" yaml:"inputs"`
	Effective    []EffectivePool `json:"effective,omitempty" yaml:"effective,omitempty"`
}

// EffectivePool preserves the catalog selection, constraints and original
// component settings, even when constraints cannot be applied cluster-wide.
type EffectivePool struct {
	Validation    *ValidationConfig `json:"validation,omitempty" yaml:"validation,omitempty"`
	Name          string            `json:"name" yaml:"name"`
	Criteria      *Criteria         `json:"criteria" yaml:"criteria"`
	Constraints   []Constraint      `json:"constraints,omitempty" yaml:"constraints,omitempty"`
	ComponentRefs []ComponentRef    `json:"componentRefs" yaml:"componentRefs"`
}

// poolComposition is internal catalog data, not a new user-facing input file.
// Its mappings explicitly separate extracted pool fields from shared settings.
type poolComposition struct {
	Components map[string]poolComponentMapping `yaml:"components"`
}
type poolComponentMapping struct {
	SourceManifests    []string          `yaml:"sourceManifests"`
	SupportedVersions  []string          `yaml:"supportedVersions"`
	IgnoredValues      []string          `yaml:"ignoredValues"`
	DriverDefaultsFile string            `yaml:"driverDefaultsFile"`
	DriverValues       map[string]string `yaml:"driverValues"`
	RemoveValues       []string          `yaml:"removeValues"`
	AdditiveValues     []string          `yaml:"additiveValues"`
	SharedValues       map[string]any    `yaml:"sharedValues"`
	ManifestFiles      []string          `yaml:"manifestFiles"`
	ReplaceManifests   bool              `yaml:"replaceManifests"`
	PoolConfiguration  bool              `yaml:"poolConfiguration"`
	RequiresRDMA       bool              `yaml:"requiresRDMA"`
	HealthCheckSkip    bool              `yaml:"healthCheckSkip"`
}

// ValidatePoolInputs checks identity/placement before catalog work. An explicit
// empty declaration is invalid; absence is handled by the caller's legacy path.
func ValidatePoolInputs(key string, inputs []PoolInput) error {
	if len(validation.IsQualifiedName(key)) != 0 || len(inputs) == 0 {
		return errors.New(errors.ErrCodeInvalidRequest, "pool mode requires a valid poolLabelKey and a nonempty pools list")
	}
	names := map[string]bool{}
	members := map[string]bool{}
	for _, p := range inputs {
		if len(validation.IsDNS1123Label(p.Name)) != 0 || names[p.Name] {
			return poolError(p.Name, "name must be a unique DNS label")
		}
		names[p.Name] = true
		member := p.NodeSelector[key]
		if member == "" || members[member] {
			return poolError(p.Name, "selectors must use distinct nonempty membership-label values")
		}
		members[member] = true
		if _, siteErr := normalizePoolSiteInputs(p); siteErr != nil {
			return siteErr
		}
		for k, v := range p.NodeSelector {
			if len(validation.IsQualifiedName(k)) != 0 || len(validation.IsValidLabelValue(v)) != 0 {
				return poolError(p.Name, "invalid nodeSelector")
			}
		}
		if _, ok := p.Driver["default"]; ok {
			return poolError(p.Name, "driver.default is generated, not an override")
		}
		if _, ok := p.Driver["nodeSelector"]; ok {
			return poolError(p.Name, "driver.nodeSelector is generated; use nodeSelector")
		}
	}
	return nil
}

func poolError(name, message string) error {
	return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("pool %q: %s", name, message))
}

func effectivePoolCriteria(global *Criteria, input PoolInput, reg *CriteriaRegistry) (*Criteria, error) {
	c := *global
	if p := input.Criteria; p != nil {
		var err error
		if p.Accelerator != "" {
			c.Accelerator, err = reg.ParseAccelerator(p.Accelerator)
			if err != nil {
				return nil, err
			}
		}
		if p.OS != "" {
			c.OS, err = reg.ParseOS(p.OS)
			if err != nil {
				return nil, err
			}
		}
		if p.Intent != "" {
			c.Intent, err = reg.ParseIntent(p.Intent)
			if err != nil {
				return nil, err
			}
		}
		if p.Platform != "" {
			c.Platform, err = reg.ParsePlatform(p.Platform)
			if err != nil {
				return nil, err
			}
		}
	}
	return &c, nil
}

// BuildFromPoolCriteria reuses normal catalog resolution independently for each
// pool, then composes only the differences supported by catalog mappings.
func (b *Builder) BuildFromPoolCriteria(ctx context.Context, global *Criteria, request *PoolConfiguration, profile string, opts ...BuildOption) (*RecipeResult, error) {
	if ctx == nil || global == nil || request == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "pool generation requires context, global criteria and pool inputs")
	}
	ctx, cancel := context.WithTimeout(ctx, defaults.RecipeOperationTimeout)
	defer cancel()
	if err := ValidatePoolInputs(request.PoolLabelKey, request.Inputs); err != nil {
		return nil, err
	}
	if request.Effective != nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "effective pool settings are generated, not caller input")
	}
	if !fs.ValidPath(string(global.Service)) {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "pool generation requires a concrete service")
	}
	dp, mappings, err := b.loadPoolComposition(ctx, global.Service)
	if err != nil {
		return nil, err
	}
	if _, loadErr := LoadMetadataStoreFor(ctx, dp); loadErr != nil {
		return nil, loadErr
	}
	saved := clonePoolConfiguration(request)
	sort.Slice(saved.Inputs, func(i, j int) bool { return saved.Inputs[i].Name < saved.Inputs[j].Name })
	var result *RecipeResult
	refs := map[string]ComponentRef{}
	owners := map[string]string{}
	effectiveInputs := make([]any, 0, len(saved.Inputs))
	for _, input := range saved.Inputs {
		if err := ctx.Err(); err != nil {
			return nil, errors.WrapCtxErr(err, errors.ErrCodeTimeout, "resolving pool criteria")
		}
		criteria, err := effectivePoolCriteria(global, input, GetCriteriaRegistryFor(dp))
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "invalid criteria for pool "+input.Name, err)
		}
		if b.AllowLists != nil {
			if allowErr := b.AllowLists.ValidateCriteria(criteria); allowErr != nil {
				return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "criteria rejected for pool "+input.Name, allowErr)
			}
		}
		resolved, err := b.BuildFromCriteriaWithProfile(ctx, criteria, profile, opts...)
		if err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest, "resolving pool "+input.Name)
		}
		if resolved.Metadata.SelectedProfile != nil || resolved.Configuration != nil || resolved.Metadata.Artifacts != nil {
			return nil, poolError(input.Name, "composition of profiles or other typed/artifact configuration has no mapping yet")
		}
		if result == nil {
			result = b.newPoolResult(resolved, global, dp)
		}
		effective, pool, err := composeResolvedPool(ctx, dp, input, resolved, mappings, refs, owners)
		if err != nil {
			return nil, err
		}
		result.Constraints = commonPoolConstraints(result.Constraints, resolved.Constraints)
		effectiveInputs = append(effectiveInputs, pool)
		saved.Effective = append(saved.Effective, effective)
		result.Metadata.AppliedOverlays = append(result.Metadata.AppliedOverlays, resolved.Metadata.AppliedOverlays...)
	}
	configuration := map[string]any{"poolLabelKey": saved.PoolLabelKey, "pools": effectiveInputs}
	names := make([]string, 0, len(refs))
	for name := range refs {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		ref := refs[name]
		if mappings.Components[name].PoolConfiguration {
			ref.Overrides["poolConfiguration"] = serializer.DeepCopyAnyMap(configuration)
		}
		result.ComponentRefs = append(result.ComponentRefs, ref)
	}
	sort.Strings(result.Metadata.AppliedOverlays)
	result.Metadata.AppliedOverlays = slices.Compact(result.Metadata.AppliedOverlays)
	result.Configuration = &RecipeConfiguration{Pools: saved}
	result.APIVersion = ConfiguredRecipeResultAPIVersion
	if err := recomputeDeploymentOrder(result); err != nil {
		return nil, err
	}
	if err := result.ValidateCoherence(); err != nil {
		return nil, err
	}
	if err := result.CheckCRDOwnership(ctx); err != nil {
		return nil, err
	}
	return result, nil
}

func resolvePoolDriver(ctx context.Context, dp DataProvider, input PoolInput, ref ComponentRef, values map[string]any, mapping poolComponentMapping) (map[string]any, []any, error) {
	data, err := dp.ReadFile(ctx, mapping.DriverDefaultsFile)
	if err != nil {
		return nil, nil, errors.Wrap(errors.ErrCodeInvalidRequest, "reading pool driver defaults", err)
	}
	var defaults map[string]any
	if err := yaml.Unmarshal(data, &defaults); err != nil {
		return nil, nil, errors.Wrap(errors.ErrCodeInvalidRequest, "decoding pool driver defaults", err)
	}
	base, ok := defaults["poolDriverDefaults"].(map[string]any)
	if !ok {
		return nil, nil, poolError(input.Name, "catalog is missing pool driver defaults")
	}
	if enabled, _ := poolPath(values, "driver.enabled"); enabled != true {
		return nil, nil, poolError(input.Name, "pool mapping requires GPU Operator-managed drivers")
	}
	driver := serializer.DeepCopyAnyMap(base)
	for src, dst := range mapping.DriverValues {
		if value, ok := poolPath(values, src); ok {
			if existing, ok := poolPath(driver, dst); ok {
				oldMap, oldOK := existing.(map[string]any)
				newMap, newOK := value.(map[string]any)
				if oldOK && newOK {
					mergeValues(oldMap, newMap)
					continue
				}
			}
			setPoolPath(driver, dst, serializer.DeepCopyAny(value))
		}
	}
	allowed, _ := defaults["poolDriverAllowedFields"].(map[string]any)
	for key := range input.Driver {
		if allowed[key] != true {
			return nil, nil, poolError(input.Name, "unsupported driver override "+key)
		}
	}
	mergeValues(driver, input.Driver)
	if version, ok := driver[artifactVersionKey].(string); !ok || version == "" {
		return nil, nil, poolError(input.Name, "catalog/overrides must supply a driver version")
	}
	var objects []any
	if config, ok := driver["kernelModuleConfig"].(map[string]any); ok {
		oldName, _ := config[hydratedNameKey].(string)
		found := false
		for _, file := range ref.PreManifestFiles {
			raw, err := dp.ReadFile(ctx, file)
			if err != nil {
				return nil, nil, errors.Wrap(errors.ErrCodeInvalidRequest, "reading pool auxiliary manifest", err)
			}
			rendered, err := manifest.Render(raw, poolManifestInput(ref, values))
			if err != nil {
				return nil, nil, err
			}
			dec := yaml.NewDecoder(bytes.NewReader(rendered))
			for {
				var object map[string]any
				err := dec.Decode(&object)
				if stderrors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return nil, nil, errors.Wrap(errors.ErrCodeInvalidRequest, "decoding pool auxiliary object", err)
				}
				metadata, _ := object["metadata"].(map[string]any)
				if object["kind"] != "ConfigMap" || metadata[hydratedNameKey] != oldName {
					return nil, nil, poolError(input.Name, "auxiliary manifest has no supported pool-owned reference mapping")
				}
				newName := input.Name + "-" + oldName
				if len(validation.IsDNS1123Subdomain(newName)) != 0 {
					return nil, nil, poolError(input.Name, "generated auxiliary name is invalid")
				}
				metadata[hydratedNameKey] = newName
				config[hydratedNameKey] = newName
				objects = append(objects, object)
				found = true
			}
		}
		if !found {
			return nil, nil, poolError(input.Name, "kernel ConfigMap override does not resolve to the owning catalog configuration")
		}
	} else if len(ref.PreManifestFiles) > 0 {
		return nil, nil, poolError(input.Name, "auxiliary manifest has no pool mapping")
	}
	return driver, objects, nil
}

func composePoolComponent(a, b ComponentRef, mapping poolComponentMapping, first, second string) (ComponentRef, error) {
	av := serializer.DeepCopyAnyMap(a.Overrides)
	bv := serializer.DeepCopyAnyMap(b.Overrides)
	for _, field := range mapping.AdditiveValues {
		x, xok := poolPath(av, field)
		y, yok := poolPath(bv, field)
		if !xok && !yok {
			continue
		}
		combined, err := unionPoolValue(x, y)
		if err != nil {
			return ComponentRef{}, errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf("pools %q and %q request incompatible additive field %s.%s", first, second, a.Name, field), err)
		}
		setPoolPath(av, field, combined)
		setPoolPath(bv, field, combined)
	}
	a.Overrides = av
	b.Overrides = bv
	deps := append(slices.Clone(a.DependencyRefs), b.DependencyRefs...)
	sort.Strings(deps)
	deps = slices.Compact(deps)
	a.DependencyRefs = deps
	b.DependencyRefs = deps
	// Health declarations differ by selected hardware. The runtime guard rejects
	// the composed result; the originals remain in configuration.pools.effective.
	ac := cloneComponentRef(a)
	bc := cloneComponentRef(b)
	ac.HealthCheckSkip = false
	bc.HealthCheckSkip = false
	if !reflect.DeepEqual(ac, bc) {
		return ComponentRef{}, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("pools %q and %q request conflicting shared component %q at %s", first, second, a.Name, firstPoolDifference(ac, bc)))
	}
	return a, nil
}

func firstPoolDifference(a, b ComponentRef) string {
	if a.Version != b.Version {
		return artifactVersionKey
	}
	if a.Namespace != b.Namespace {
		return string(InheritNamespace)
	}
	if a.Source != b.Source {
		return artifactSourceKey
	}
	return differentPoolPath(a.Overrides, b.Overrides, "")
}
func differentPoolPath(a, b map[string]any, prefix string) string {
	keys := make([]string, 0, len(a)+len(b))
	for k := range a {
		keys = append(keys, k)
	}
	for k := range b {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range slices.Compact(keys) {
		av, ao := a[k]
		bv, bo := b[k]
		if ao == bo && reflect.DeepEqual(av, bv) {
			continue
		}
		am, aok := av.(map[string]any)
		bm, bok := bv.(map[string]any)
		if aok && bok {
			return differentPoolPath(am, bm, prefix+k+".")
		}
		return prefix + k
	}
	return "component identity, manifests or dependencies"
}
func unionPoolValue(a, b any) (any, error) {
	if a == nil {
		return serializer.DeepCopyAny(b), nil
	}
	if b == nil {
		return serializer.DeepCopyAny(a), nil
	}
	am, ao := a.(map[string]any)
	bm, bo := b.(map[string]any)
	if ao && bo {
		out := serializer.DeepCopyAnyMap(am)
		for k, v := range bm {
			if old, ok := out[k]; ok {
				merged, err := unionPoolValue(old, v)
				if err != nil {
					return nil, err
				}
				out[k] = merged
			} else {
				out[k] = serializer.DeepCopyAny(v)
			}
		}
		return out, nil
	}
	al, ao := a.([]any)
	bl, bo := b.([]any)
	if ao && bo {
		out := serializer.DeepCopyAny(al).([]any)
		for _, v := range bl {
			if !slices.ContainsFunc(out, func(x any) bool { return reflect.DeepEqual(x, v) }) {
				out = append(out, serializer.DeepCopyAny(v))
			}
		}
		return out, nil
	}
	if reflect.DeepEqual(a, b) {
		return serializer.DeepCopyAny(a), nil
	}
	return nil, errors.New(errors.ErrCodeInvalidRequest, "additive mapping cannot reconcile scalar values")
}
func poolPath(m map[string]any, p string) (any, bool) {
	var value any = m
	for _, k := range strings.Split(p, ".") {
		child, ok := value.(map[string]any)
		if !ok {
			return nil, false
		}
		value, ok = child[k]
		if !ok {
			return nil, false
		}
	}
	return value, true
}
func setPoolPath(m map[string]any, p string, value any) {
	keys := strings.Split(p, ".")
	for _, k := range keys[:len(keys)-1] {
		child, ok := m[k].(map[string]any)
		if !ok {
			child = map[string]any{}
			m[k] = child
		}
		m = child
	}
	m[keys[len(keys)-1]] = value
}
func deletePoolPath(m map[string]any, p string) {
	keys := strings.Split(p, ".")
	for _, k := range keys[:len(keys)-1] {
		child, ok := m[k].(map[string]any)
		if !ok {
			return
		}
		m = child
	}
	delete(m, keys[len(keys)-1])
}
func clonePoolConfiguration(p *PoolConfiguration) *PoolConfiguration {
	if p == nil {
		return nil
	}
	out := *p
	out.Inputs = slices.Clone(p.Inputs)
	out.Effective = slices.Clone(p.Effective)
	for i := range out.Inputs {
		input := &out.Inputs[i]
		input.NodeSelector = maps.Clone(input.NodeSelector)
		if input.Driver != nil {
			input.Driver = serializer.DeepCopyAnyMap(input.Driver)
		}
		if input.RDMA != nil {
			input.RDMA = serializer.DeepCopyAnyMap(input.RDMA)
		}
		if input.Criteria != nil {
			criteria := *input.Criteria
			input.Criteria = &criteria
		}
	}
	for i := range out.Effective {
		effective := &out.Effective[i]
		effective.Constraints = slices.Clone(effective.Constraints)
		effective.Validation = cloneValidationConfig(effective.Validation)
		effective.ComponentRefs = slices.Clone(effective.ComponentRefs)
		for j := range effective.ComponentRefs {
			effective.ComponentRefs[j] = cloneComponentRef(effective.ComponentRefs[j])
		}
		if effective.Criteria != nil {
			criteria := *effective.Criteria
			effective.Criteria = &criteria
		}
	}
	return &out
}

func composeResolvedPool(ctx context.Context, dp DataProvider, input PoolInput, resolved *RecipeResult, mappings poolComposition, refs map[string]ComponentRef, owners map[string]string) (EffectivePool, map[string]any, error) {
	effective := EffectivePool{Name: input.Name, Criteria: resolved.Criteria, Constraints: slices.Clone(resolved.Constraints), Validation: cloneValidationConfig(resolved.Validation)}
	pool := map[string]any{hydratedNameKey: input.Name, "nodeSelector": input.NodeSelector, "catalogResolved": true}
	hasDriver := false
	hasRDMA := false
	for _, original := range resolved.ComponentRefs {
		values, err := resolved.GetValuesForComponentWithContext(ctx, original.Name)
		if err != nil {
			return EffectivePool{}, nil, err
		}
		frozen := cloneComponentRef(original)
		frozen.ValuesFile = ""
		frozen.Overrides = serializer.DeepCopyAnyMap(values)
		effective.ComponentRefs = append(effective.ComponentRefs, frozen)
		ref := cloneComponentRef(frozen)
		mapping := mappings.Components[ref.Name]
		if len(mapping.SupportedVersions) > 0 && !slices.Contains(mapping.SupportedVersions, ref.Version) {
			return EffectivePool{}, nil, poolError(input.Name, "pool mapping does not support "+ref.Name+" chart version "+ref.Version)
		}
		if mappingErr := checkPoolExtraction(input.Name, values, mapping); mappingErr != nil {
			return EffectivePool{}, nil, mappingErr
		}
		if mapping.DriverDefaultsFile != "" {
			hasDriver = true
			driver, objects, driverErr := resolvePoolDriver(ctx, dp, input, original, values, mapping)
			if driverErr != nil {
				return EffectivePool{}, nil, driverErr
			}
			pool["driver"] = driver
			if len(objects) > 0 {
				pool["objects"] = objects
			}
		}
		if mapping.RequiresRDMA {
			hasRDMA = true
			if len(input.RDMA) == 0 {
				return EffectivePool{}, nil, poolError(input.Name, "catalog-selected IB stack requires rdma.rails site inputs")
			}
		}
		ref, err = prepareSharedPoolComponent(ctx, dp, ref, values, mapping)
		if err != nil {
			return EffectivePool{}, nil, err
		}
		if prior, ok := refs[ref.Name]; ok {
			combined, err := composePoolComponent(prior, ref, mapping, owners[ref.Name], input.Name)
			if err != nil {
				return EffectivePool{}, nil, err
			}
			refs[ref.Name] = combined
		} else {
			refs[ref.Name] = ref
			owners[ref.Name] = input.Name
		}
	}
	if !hasDriver {
		return EffectivePool{}, nil, poolError(input.Name, "catalog has no supported driver mapping")
	}
	if len(input.RDMA) > 0 && !hasRDMA {
		return EffectivePool{}, nil, poolError(input.Name, "rdma inputs supplied but selected catalog has no IB mapping")
	}
	if hasRDMA {
		site, siteErr := normalizePoolSiteInputs(input)
		if siteErr != nil {
			return EffectivePool{}, nil, siteErr
		}
		pool["rdma"] = site
	}
	return effective, pool, nil
}

func prepareSharedPoolComponent(ctx context.Context, dp DataProvider, ref ComponentRef, values map[string]any, mapping poolComponentMapping) (ComponentRef, error) {
	for _, field := range mapping.RemoveValues {
		deletePoolPath(values, field)
	}
	if mapping.DriverDefaultsFile != "" {
		raw, err := dp.ReadFile(ctx, mapping.DriverDefaultsFile)
		if err != nil {
			return ComponentRef{}, err
		}
		var defaults map[string]any
		if err := yaml.Unmarshal(raw, &defaults); err != nil {
			return ComponentRef{}, errors.Wrap(errors.ErrCodeInvalidRequest, "invalid driver defaults", err)
		}
		values["poolDriverDefaults"] = defaults["poolDriverDefaults"]
		values["poolDriverAllowedFields"] = defaults["poolDriverAllowedFields"]
	}
	mergeValues(values, mapping.SharedValues)
	ref.ValuesFile = ""
	ref.Overrides = values
	if mapping.ReplaceManifests {
		for _, file := range ref.ManifestFiles {
			if !slices.Contains(mapping.SourceManifests, file) {
				return ComponentRef{}, errors.New(errors.ErrCodeInvalidRequest, "no pool mapping for "+ref.Name+" manifest "+file)
			}
		}
		if mapping.DriverDefaultsFile == "" && len(ref.PreManifestFiles) > 0 {
			return ComponentRef{}, errors.New(errors.ErrCodeInvalidRequest, "no pool mapping for "+ref.Name+" pre-manifests")
		}
		ref.ManifestFiles = slices.Clone(mapping.ManifestFiles)
		ref.PreManifestFiles = nil
	}
	if mapping.HealthCheckSkip {
		ref.HealthCheckSkip = true
	}
	return ref, nil
}

// Every discarded catalog field must have a mapping or an explicit documented
// reason for omission; new catalog settings must never disappear silently.
func checkPoolExtraction(name string, values map[string]any, mapping poolComponentMapping) error {
	for _, root := range mapping.RemoveValues {
		value, ok := poolPath(values, root)
		if !ok {
			continue
		}
		if err := checkPoolMappedValue(name, root, value, mapping); err != nil {
			return err
		}
	}
	return nil
}
func checkPoolMappedValue(name, field string, value any, mapping poolComponentMapping) error {
	if _, ok := mapping.DriverValues[field]; ok {
		return nil
	}
	if slices.Contains(mapping.IgnoredValues, field) {
		return nil
	}
	if children, ok := value.(map[string]any); ok {
		for key, child := range children {
			if err := checkPoolMappedValue(name, field+"."+key, child, mapping); err != nil {
				return err
			}
		}
		return nil
	}
	return poolError(name, "catalog field has no pool mapping: "+field)
}

func (b *Builder) loadPoolComposition(ctx context.Context, service CriteriaServiceType) (DataProvider, poolComposition, error) {
	dp := b.dp
	if dp == nil {
		dp = defaultEmbeddedProvider
	}
	data, err := dp.ReadFile(ctx, path.Join("pool-mappings", string(service)+".yaml"))
	if err != nil {
		return nil, poolComposition{}, errors.Wrap(errors.ErrCodeInvalidRequest, "no pool composition mapping for service", err)
	}
	var mappings poolComposition
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&mappings); err != nil {
		return nil, poolComposition{}, errors.Wrap(errors.ErrCodeInvalidRequest, "invalid pool composition mapping", err)
	}
	return dp, mappings, nil
}

func commonPoolConstraints(a, b []Constraint) []Constraint {
	var out []Constraint
	for _, constraint := range a {
		if slices.Contains(b, constraint) {
			out = append(out, constraint)
		}
	}
	return out
}

// This is the bounded site-input vocabulary, not an unrestricted chart values map.
func normalizePoolSiteInputs(p PoolInput) (map[string]any, error) {
	if p.RDMA == nil {
		return map[string]any{}, nil
	}
	var input struct {
		NetworkNamespace string `json:"networkNamespace,omitempty"`
		Rails            []struct {
			Name             string   `json:"name"`
			RootDevices      []string `json:"rootDevices"`
			Subnet           string   `json:"subnet"`
			Gateway          string   `json:"gateway"`
			NumVfs           *int     `json:"numVfs,omitempty"`
			MTU              *int     `json:"mtu,omitempty"`
			PerNodeBlockSize *int     `json:"perNodeBlockSize,omitempty"`
		} `json:"rails"`
	}
	data, marshalErr := json.Marshal(p.RDMA)
	if marshalErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "invalid RDMA inputs for pool "+p.Name, marshalErr)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decodeErr := decoder.Decode(&input); decodeErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "invalid RDMA inputs for pool "+p.Name, decodeErr)
	}
	if len(input.Rails) == 0 {
		return nil, poolError(p.Name, "rdma requires at least one rail")
	}
	if input.NetworkNamespace != "" && len(validation.IsDNS1123Label(input.NetworkNamespace)) > 0 {
		return nil, poolError(p.Name, "invalid networkNamespace")
	}
	names := map[string]bool{}
	for _, rail := range input.Rails {
		if names[rail.Name] || len(validation.IsDNS1123Label(p.Name+"-"+rail.Name)) > 0 || rail.Name == "" {
			return nil, poolError(p.Name, "invalid or duplicate generated rail name")
		}
		names[rail.Name] = true
		if len(rail.RootDevices) == 0 || rail.Subnet == "" || rail.Gateway == "" {
			return nil, poolError(p.Name, "rail requires rootDevices, subnet and gateway")
		}
		for _, n := range []*int{rail.NumVfs, rail.MTU, rail.PerNodeBlockSize} {
			if n != nil && *n <= 0 {
				return nil, poolError(p.Name, "rail numeric settings must be positive")
			}
		}
	}
	canonical, encodeErr := json.Marshal(input)
	if encodeErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "encoding normalized pool site inputs", encodeErr)
	}
	var normalized map[string]any
	if decodeErr := json.Unmarshal(canonical, &normalized); decodeErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "decoding normalized pool site inputs", decodeErr)
	}
	return normalized, nil
}

func poolManifestInput(ref ComponentRef, values map[string]any) manifest.RenderInput {
	name := ref.EffectiveChart()
	if name == "" {
		name = ref.Name
	}
	version := strings.TrimPrefix(ref.Version, "v")
	if version == "" {
		version = "0.1.0"
	}
	return manifest.RenderInput{ComponentName: ref.Name, Namespace: ref.Namespace, ChartName: name, ChartVersion: version, Values: values}
}

func (b *Builder) newPoolResult(resolved *RecipeResult, global *Criteria, dp DataProvider) *RecipeResult {
	result := resolved.DeepCopy()
	result.provider = dp
	result.owner = b
	result.Criteria = &Criteria{}
	*result.Criteria = *global
	result.ComponentRefs = nil
	result.Constraints = slices.Clone(resolved.Constraints)
	result.Validation = nil
	result.Metadata.AppliedOverlays = nil
	return result
}
