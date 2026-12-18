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
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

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
