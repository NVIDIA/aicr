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

package main

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	"aicr.run/pkg/bundler/bundleinfo"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/inventory"
	"aicr.run/pkg/recipe"
)

type helmRelease struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Status    string `json:"status"`
}

// helmStatusUninstalled is the status helm reports for a release removed with
// helm uninstall --keep-history.
const helmStatusUninstalled = "uninstalled"

// legacyComponents maps component names no longer in the registry, whose
// releases older installs still carry, to the reason. Each left before bundles
// stamped releases, so only its name identifies it.
var legacyComponents = map[string]string{
	"skyhook-operator":       "nodewright-operator's former name",
	"skyhook-customizations": "nodewright-customizations' former name",
	"dynamo-crds":            "Dynamo's CRD chart, installed into dynamo-system until dynamo-platform took over its CRDs",
}

// ownedReleaseNames returns every Helm release name a bundle can install for
// a registry or legacyComponents component.
func ownedReleaseNames(registry *recipe.ComponentRegistry) map[string]bool {
	components := slices.Collect(maps.Keys(legacyComponents))
	for _, c := range registry.Components {
		components = append(components, c.Name)
	}
	names := map[string]bool{}
	for _, component := range components {
		for _, name := range bundleinfo.ComponentReleaseNames(component) {
			names[name] = true
		}
	}
	return names
}

// inventoryComponents returns the registry's components and the
// legacyComponents names, the latter with no namespace.
func inventoryComponents(registry *recipe.ComponentRegistry) []inventory.Component {
	comps := recipe.InventoryComponents(registry)
	for _, name := range slices.Sorted(maps.Keys(legacyComponents)) {
		comps = append(comps, inventory.Component{Name: name})
	}
	return comps
}

// helmClient is the subset of the helm CLI cleanup uses.
type helmClient interface {
	list(ctx context.Context) ([]helmRelease, error)
	uninstall(ctx context.Context, rel helmRelease) error
	values(ctx context.Context, rel helmRelease) (map[string]any, error)
	manifest(ctx context.Context, rel helmRelease) ([]byte, error)
}

// runFunc has the signature of helm.Run.
type runFunc func(ctx context.Context, timeout time.Duration, outputLimit int64, args ...string) ([]byte, error)

// helmCLI implements helmClient with run, which is helm.Run outside tests.
type helmCLI struct {
	run      runFunc
	kubeArgs []string // appended to every command
}

func (h helmCLI) exec(ctx context.Context, timeout time.Duration, args ...string) ([]byte, error) {
	return h.run(ctx, timeout, defaults.ClusterCleanupHelmOutputLimit, slices.Concat(args, h.kubeArgs)...)
}

func (h helmCLI) list(ctx context.Context) ([]helmRelease, error) {
	out, err := h.exec(ctx, defaults.K8sCleanupTimeout,
		"list", "--all-namespaces", "--output", "json",
		// Helm 3 lists only deployed and failed releases by default, and
		// Helm 4 rejects Helm 3's --all.
		"--deployed", "--failed", "--pending", "--superseded", "--uninstalling", "--uninstalled",
		// helm list returns at most 256 releases by default and 0 lifts the
		// cap. Paging with --offset is unsafe, since helm sorts by name only
		// and releases sharing a name can swap between calls.
		"--max", "0")
	if err != nil {
		return nil, err
	}
	var releases []helmRelease
	if err := json.Unmarshal(out, &releases); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "decode helm list output", err)
	}
	return releases, nil
}

func (h helmCLI) uninstall(ctx context.Context, rel helmRelease) error {
	_, err := h.exec(ctx, defaults.ClusterCleanupHelmUninstallTimeout+defaults.K8sCleanupTimeout,
		"uninstall", rel.Name, "--namespace", rel.Namespace,
		"--wait", "--timeout", defaults.ClusterCleanupHelmUninstallTimeout.String(),
		// Without --debug, helm prints only the outcome of a failed uninstall,
		// not its cause.
		"--debug")
	return err
}

func (h helmCLI) values(ctx context.Context, rel helmRelease) (map[string]any, error) {
	out, err := h.exec(ctx, defaults.K8sCleanupTimeout,
		"get", "values", rel.Name, "--namespace", rel.Namespace, "--all", "--output", "json")
	if err != nil {
		return nil, err
	}
	var values map[string]any
	if err := json.Unmarshal(out, &values); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "decode helm values output", err)
	}
	return values, nil
}

// manifest returns the stored manifest of rel's newest revision, the one helm
// uninstall deletes from. It can hold Secrets, so never log it.
func (h helmCLI) manifest(ctx context.Context, rel helmRelease) ([]byte, error) {
	return h.exec(ctx, defaults.K8sCleanupTimeout, "get", "manifest", rel.Name, "--namespace", rel.Namespace)
}

var (
	serviceKind                  = schema.GroupKind{Kind: "Service"}
	customResourceDefinitionKind = schema.GroupKind{Group: "apiextensions.k8s.io", Kind: "CustomResourceDefinition"}
)

// manifestObject identifies a Service or CRD in a release's stored manifest.
// A CRD has no namespace.
type manifestObject struct {
	schema.GroupKind
	namespace, name string
}

// helmDocumentSeparator splits a stored manifest into documents as Helm does.
var helmDocumentSeparator = regexp.MustCompile(`(?m)^---[ \t]*`)

// uninstallDeletes returns the Services and CRDs that helm uninstall deletes
// for a release in releaseNamespace with this stored manifest: those in a
// document whose own metadata has no helmResourcePolicyAnnotation. Helm does
// not look at the annotation on a List's items or on the live object.
func uninstallDeletes(manifest []byte, releaseNamespace string) (map[manifestObject]bool, error) {
	deletes := map[manifestObject]bool{}
	for _, doc := range helmDocumentSeparator.Split(string(manifest), -1) {
		// Like Helm, decode into string values: unstructured drops every
		// annotation when one of them is an unquoted number or bool.
		var head struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(doc), &head); err != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal, "decode helm manifest", err)
		}
		if _, policy := head.Metadata.Annotations[helmResourcePolicyAnnotation]; policy {
			continue
		}
		data, err := yaml.YAMLToJSON([]byte(doc))
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal, "decode helm manifest", err)
		}
		if string(data) == "null" { // blank, or only comments
			continue
		}
		if err := addManifestObjects(deletes, data, releaseNamespace); err != nil {
			return nil, err
		}
	}
	return deletes, nil
}

// addManifestObjects adds the Service or CRD in data, a JSON object, to
// objects, or each one in it when it is a list, nested lists included.
func addManifestObjects(objects map[manifestObject]bool, data []byte, releaseNamespace string) error {
	decoded, _, err := unstructured.UnstructuredJSONScheme.Decode(data, nil, nil)
	if err != nil {
		// The cause can quote the whole object, which may be a Secret.
		return errors.New(errors.ErrCodeInternal, "helm manifest holds something that is not a Kubernetes object")
	}
	if list, ok := decoded.(*unstructured.UnstructuredList); ok {
		for i := range list.Items {
			item, err := json.Marshal(list.Items[i].Object)
			if err != nil {
				return errors.Wrap(errors.ErrCodeInternal, "encode an item of a list in the helm manifest", err)
			}
			if err := addManifestObjects(objects, item, releaseNamespace); err != nil {
				return err
			}
		}
		return nil
	}
	obj, ok := decoded.(*unstructured.Unstructured)
	if !ok {
		return nil
	}
	key := manifestObject{GroupKind: obj.GroupVersionKind().GroupKind(), name: obj.GetName()}
	switch key.GroupKind {
	case customResourceDefinitionKind:
	case serviceKind:
		key.namespace = cmp.Or(obj.GetNamespace(), releaseNamespace)
	default:
		return nil
	}
	objects[key] = true
	return nil
}
