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

package bundler

import (
	"bytes"
	"fmt"

	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/errors"
	helmutil "aicr.run/pkg/helm"
	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

type olmReadinessSubscription struct {
	Metadata struct {
		Name      string
		Namespace string
	}
	Spec struct {
		StartingCSV         string
		InstallPlanApproval string
	}
}

// pinOLMReadiness derives the gate target from the same Subscription
// template and resolved values the bundle uses. An external data override
// of the test owns its readiness contract.
func pinOLMReadiness(ref recipe.ComponentRef, gatePath string, gate []byte, values map[string]any, manifests map[string][]byte) ([]byte, error) {
	switch ref.Name {
	case "cert-manager-ocp-olm", "gpu-operator-ocp-olm", "network-operator-ocp-olm", "nfd-ocp-olm":
	default:
		return gate, nil
	}
	subPath := fmt.Sprintf("components/%s/manifests/subscription.yaml", ref.Name)
	template := manifests[subPath]
	if len(template) == 0 {
		return gate, nil
	}
	stockGate, err := recipe.GetEmbeddedFS().ReadFile(gatePath)
	if err != nil || !bytes.Equal(stockGate, gate) {
		return gate, nil
	}

	rendered, err := manifest.Render(template, manifest.RenderInput{
		ComponentName: ref.Name,
		Namespace:     ref.Namespace,
		ChartName:     ref.EffectiveChart(),
		ChartVersion:  deployer.NormalizeVersionWithDefault(helmutil.ChartVersion(ref.Source, ref.Version)),
		Values:        values,
	})
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest, "render Subscription for "+ref.Name+" readiness")
	}

	var sub olmReadinessSubscription
	if err = yaml.Unmarshal(rendered, &sub); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "decode Subscription for "+ref.Name+" readiness", err)
	}
	// For Automatic approval, startingCSV is an initial version and OLM
	// can advance past it without changing the bundle.
	if sub.Spec.InstallPlanApproval != "Manual" || sub.Spec.StartingCSV == "" {
		return gate, nil
	}
	if len(validation.IsDNS1123Subdomain(sub.Metadata.Name)) > 0 ||
		len(validation.IsDNS1123Label(sub.Metadata.Namespace)) > 0 ||
		len(validation.IsDNS1123Subdomain(sub.Spec.StartingCSV)) > 0 {

		return nil, errors.New(errors.ErrCodeInvalidRequest, "invalid Subscription name, namespace or startingCSV for "+ref.Name+" readiness")
	}
	return fmt.Appendf(nil, pinnedOLMReadinessTest, ref.Name, sub.Metadata.Name, sub.Metadata.Namespace, sub.Spec.StartingCSV), nil
}

const pinnedOLMReadinessTest = `apiVersion: chainsaw.kyverno.io/v1alpha1
kind: Test
metadata:
  name: %[1]s-readiness
spec:
  timeouts:
    assert: 30s
  steps:
    - name: assert-subscription-installed-csv
      try:
        - assert:
            resource:
              apiVersion: operators.coreos.com/v1alpha1
              kind: Subscription
              metadata:
                name: %[2]q
                namespace: %[3]q
              spec:
                startingCSV: %[4]q
              status:
                installedCSV: %[4]q
    - name: assert-csv-succeeded
      try:
        - assert:
            resource:
              apiVersion: operators.coreos.com/v1alpha1
              kind: ClusterServiceVersion
              metadata:
                name: %[4]q
                namespace: %[3]q
              status:
                phase: Succeeded
                (reason != 'Copied'): true
`
