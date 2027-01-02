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
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestLoadDeclaredImagesNeedsLaunchedImages(t *testing.T) {
	const (
		component = "kube-prometheus-stack"
		chart     = "  - {repository: https://charts.example.com, chart: op, sourceVersion: "
		rendered  = `rendered: [{image: "example.com/op:1", pins: [{tag: image.tag}]}]`
		idle      = `{container: idle, image: "example.com/idle:1", launched: []}`
		launches  = `{container: op, image: "example.com/op:1", launched: [{image: "example.com/a:1", source: env}]}`
	)
	tests := []struct {
		name    string
		entries string
		wantErr string // substring, empty when valid
	}{
		{"entry with only rendered images after one that launches",
			chart + `1.0.0, launched: [{image: "example.com/a:1", source: env}]}` + "\n" + chart + "2.0.0, " + rendered + "}\n",
			"entry for chart https://charts.example.com op@2.0.0, which declaredRequiredComponents requires. " +
				"Restore them, " + stopsLaunchingRemedy},
		{"operators that all launch nothing", chart + "1.0.0, operators: [" + idle + "]}\n",
			`component "kube-prometheus-stack" lists no launched images`},
		{"operators of which one launches an image", chart + "1.0.0, operators: [" + idle + ", " + launches + "]}\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := writeRecipeTree(t, map[string]string{
				"components/" + component + "/images.yaml": "component: " + component + "\ncharts:\n" + tt.entries})
			_, _, err := loadDeclaredImages(root, component)
			if tt.wantErr != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
				return
			}
			if err != nil {
				t.Fatalf("loadDeclaredImages() error = %v", err)
			}
		})
	}
}
