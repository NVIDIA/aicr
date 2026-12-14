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
	"fmt"
	"strings"

	"aicr.run/validators"
)

// resolveComponentNamespace returns the namespace a check probes for an
// AICR-installed component, plus a human-readable source for the evidence
// artifact. When the resolved recipe carries an ENABLED componentRef named
// component with a non-empty Namespace, that namespace wins: recipe resolution
// hydrates ComponentRef.Namespace from the registry, overlays and mixins, and a
// recipe can move a component out of its default namespace (for example
// recipes/mixins/os-talos.yaml moves nvidia-dra-driver-gpu). The default
// applies when the ref is missing, disabled or has no namespace, and when no
// componentRefs are available at all (standalone runs; GetComponentRefs is
// nil-safe). This matches how pkg/validator/v1 BuildOrchestratorAffinity
// resolves component namespaces from componentRefs.
func resolveComponentNamespace(ctx *validators.Context, component, defaultNamespace string) (namespace, source string) {
	for _, ref := range ctx.ValidationInput.GetComponentRefs() {
		if ref.Name != component || !ref.IsEnabled() {
			continue
		}
		if ns := strings.TrimSpace(ref.Namespace); ns != "" {
			return ns, fmt.Sprintf("resolved recipe componentRef %s", component)
		}
	}
	return defaultNamespace, fmt.Sprintf(
		"default (no resolved namespace on an enabled %s componentRef)", component)
}

// recordComponentNamespace records the namespace a check probes for component
// and where it came from, as the first artifact of the check, so a failure that
// names a missing object also says where it was looked for.
func recordComponentNamespace(ctx *validators.Context, label, namespace, source string) {
	recordRawTextArtifact(ctx, label, "",
		fmt.Sprintf("Namespace: %s\nSource:    %s", namespace, source))
}
