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

package recipes

import (
	stderrors "errors"
	"io"
	"io/fs"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/manifest"
)

// groveOwnerFinalizers are the finalizers subresources of the kinds Grove
// v0.1.0-alpha.17 passes as the owner to SetControllerReference.
var groveOwnerFinalizers = []string{
	"grove.io/podcliquesets/finalizers",
	"grove.io/podcliques/finalizers",
	"grove.io/podcliquescalinggroups/finalizers",
	"grove.io/clustertopologybindings/finalizers",
	"scheduler.grove.io/podgangs/finalizers",
}

type groveRBACObject struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Rules []struct {
		APIGroups []string `yaml:"apiGroups"`
		Resources []string `yaml:"resources"`
		Verbs     []string `yaml:"verbs"`
	} `yaml:"rules"`
	RoleRef struct {
		Kind string `yaml:"kind"`
		Name string `yaml:"name"`
	} `yaml:"roleRef"`
	Subjects []struct {
		Kind      string `yaml:"kind"`
		Name      string `yaml:"name"`
		Namespace string `yaml:"namespace"`
	} `yaml:"subjects"`
}

// TestGroveOperatorFinalizersRBAC checks that the grove-post ClusterRole grants
// only update on each owner kind's finalizers subresource, which
// OwnerReferencesPermissionEnforcement requires for blockOwnerDeletion, and
// that its binding follows the chart's serviceAccount.name into the release
// namespace.
func TestGroveOperatorFinalizersRBAC(t *testing.T) {
	t.Parallel()

	const path = "components/grove/manifests/operator-finalizers-rbac.yaml"
	content, err := fs.ReadFile(FS, path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	tests := []struct {
		name   string
		values map[string]any
		wantSA string
	}{
		{"chart default", map[string]any{}, "grove-operator"},
		{"name overridden", map[string]any{"serviceAccount": map[string]any{"name": "custom-grove"}}, "custom-grove"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			rendered, err := manifest.Render(content, manifest.RenderInput{
				ComponentName: "grove",
				Namespace:     "dynamo-system",
				ChartName:     "grove-charts",
				ChartVersion:  "0.0.0",
				Values:        tt.values,
			})
			if err != nil {
				t.Fatalf("render %s: %v", path, err)
			}
			objects := map[string]groveRBACObject{}
			dec := yaml.NewDecoder(strings.NewReader(string(rendered)))
			for {
				var obj groveRBACObject
				err := dec.Decode(&obj)
				if stderrors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatalf("decode %s: %v", path, err)
				}
				if _, dup := objects[obj.Kind]; dup {
					t.Fatalf("rendered two %s objects", obj.Kind)
				}
				objects[obj.Kind] = obj
			}

			role, binding := objects["ClusterRole"], objects["ClusterRoleBinding"]
			var granted []string
			for _, rule := range role.Rules {
				if !slices.Equal(rule.Verbs, []string{"update"}) {
					t.Errorf("rule for %v grants %v, want only update", rule.Resources, rule.Verbs)
				}
				for _, group := range rule.APIGroups {
					for _, resource := range rule.Resources {
						granted = append(granted, group+"/"+resource)
					}
				}
			}
			slices.Sort(granted)
			want := slices.Sorted(slices.Values(groveOwnerFinalizers))
			if !slices.Equal(granted, want) {
				t.Errorf("ClusterRole grants %v, want %v", granted, want)
			}

			if binding.RoleRef.Kind != "ClusterRole" || binding.RoleRef.Name != role.Metadata.Name {
				t.Errorf("binding refers to %s %q, want ClusterRole %q", binding.RoleRef.Kind, binding.RoleRef.Name, role.Metadata.Name)
			}
			if len(binding.Subjects) != 1 {
				t.Fatalf("binding has %d subjects, want 1", len(binding.Subjects))
			}
			s := binding.Subjects[0]
			if s.Kind != "ServiceAccount" || s.Name != tt.wantSA || s.Namespace != "dynamo-system" {
				t.Errorf("binding subject is %s %s/%s, want ServiceAccount dynamo-system/%s", s.Kind, s.Namespace, s.Name, tt.wantSA)
			}
		})
	}
}
