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
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/bundler/gatemanifest"
	"aicr.run/pkg/errors"
	helmutil "aicr.run/pkg/helm"
	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/yaml"
)

const certManagerOLMComponent = "cert-manager-ocp-olm"

type olmReadinessSubscription struct {
	Metadata struct {
		Name      string `json:"name" yaml:"name"`
		Namespace string `json:"namespace" yaml:"namespace"`
	} `json:"metadata" yaml:"metadata"`
	Spec struct {
		StartingCSV         string `json:"startingCSV" yaml:"startingCSV"`
		InstallPlanApproval string `json:"installPlanApproval" yaml:"installPlanApproval"`
	} `json:"spec" yaml:"spec"`
}

// pinOLMReadiness binds built-in Manual-pinned gates to their rendered
// Subscription. A custom gate retains its assertions and receives only a
// named read of the component's Subscription.
func pinOLMReadiness(ctx context.Context, ref recipe.ComponentRef, gatePath string, gate []byte, values map[string]any, manifests map[string][]byte) ([]byte, *gatemanifest.SubscriptionRead, error) {
	switch ref.Name {
	case certManagerOLMComponent, "gpu-operator-ocp-olm", "network-operator-ocp-olm", "nfd-ocp-olm":
	default:
		return gate, nil, nil
	}
	sub, err := findOLMReadinessSubscription(ctx, ref, values, manifests)
	if err != nil {
		return nil, nil, err
	}
	stockGate, err := recipe.GetEmbeddedFS().ReadFile(gatePath)
	customGate := err != nil || !bytes.Equal(stockGate, gate)
	if sub == nil {
		if !customGate && ref.Name == certManagerOLMComponent {
			return nil, nil, errors.New(errors.ErrCodeInvalidRequest, "cert-manager-ocp-olm readiness requires a Subscription")
		}
		return gate, nil, nil
	}

	if sub.Metadata.Namespace == "" {
		sub.Metadata.Namespace = ref.Namespace
	}
	if len(validation.IsDNS1123Subdomain(sub.Metadata.Name)) > 0 ||
		len(validation.IsDNS1123Label(sub.Metadata.Namespace)) > 0 {

		return nil, nil, errors.New(errors.ErrCodeInvalidRequest, "invalid Subscription name or namespace for "+ref.Name+" readiness")
	}
	target := &gatemanifest.SubscriptionRead{Name: sub.Metadata.Name, Namespace: sub.Metadata.Namespace}
	if customGate {
		return gate, target, nil
	}
	// Under Automatic approval, OLM can advance past startingCSV without a
	// new bundle. The built-in fallback cannot require that initial CSV.
	if sub.Spec.InstallPlanApproval != "Manual" || sub.Spec.StartingCSV == "" {
		if ref.Name != certManagerOLMComponent {
			return gate, nil, nil
		}
		rendered, renderErr := manifest.Render(gate, manifest.RenderInput{
			ComponentName: ref.Name,
			Values: map[string]any{
				"subscriptionName":      target.Name,
				"subscriptionNamespace": target.Namespace,
			},
		})
		if renderErr != nil {
			return nil, nil, errors.PropagateOrWrap(renderErr, errors.ErrCodeInvalidRequest, "render cert-manager fallback gate")
		}
		return rendered, target, nil
	}
	if len(validation.IsDNS1123Subdomain(sub.Spec.StartingCSV)) > 0 {
		return nil, nil, errors.New(errors.ErrCodeInvalidRequest, "invalid Subscription startingCSV for "+ref.Name+" readiness")
	}
	return fmt.Appendf(nil, pinnedOLMReadinessTest, ref.Name, target.Name, target.Namespace, sub.Spec.StartingCSV), target, nil
}

// findOLMReadinessSubscription looks at each document of the same post
// manifests that the local chart writer renders.
func findOLMReadinessSubscription(ctx context.Context, ref recipe.ComponentRef, values map[string]any, manifests map[string][]byte) (*olmReadinessSubscription, error) {
	input := manifest.RenderInput{
		ComponentName: ref.Name,
		Namespace:     ref.Namespace,
		ChartName:     ref.EffectiveChart(),
		ChartVersion:  deployer.NormalizeVersionWithDefault(helmutil.ChartVersion(ref.Source, ref.Version)),
		Values:        values,
	}
	var subscription *olmReadinessSubscription
	for _, path := range slices.Sorted(maps.Keys(manifests)) {
		if ctx.Err() != nil {
			return nil, wrapCtxErr(ctx, "finding Subscription for "+ref.Name+" readiness")
		}
		rendered, err := manifest.Render(manifests[path], input)
		if err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest, "render Subscription manifest "+path+" for "+ref.Name+" readiness")
		}
		decoder := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(rendered), 4096)
		for {
			var doc json.RawMessage
			if err = decoder.Decode(&doc); stderrors.Is(err, io.EOF) {
				break
			}
			var kind metav1.TypeMeta
			if err == nil && len(doc) > 0 {
				err = json.Unmarshal(doc, &kind)
			}
			if err != nil {
				return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "decode Subscription manifest "+path+" for "+ref.Name+" readiness", err)
			}
			if kind.Kind != "Subscription" || kind.APIVersion != "operators.coreos.com/v1alpha1" {
				continue
			}
			if subscription != nil {
				return nil, errors.New(errors.ErrCodeInvalidRequest, "multiple Subscriptions for "+ref.Name+" readiness")
			}
			subscription = &olmReadinessSubscription{}
			if err = json.Unmarshal(doc, subscription); err != nil {
				return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "decode Subscription manifest "+path+" for "+ref.Name+" readiness", err)
			}
		}
	}
	return subscription, nil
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
