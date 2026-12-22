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

package manifest

import (
	"maps"
	"slices"
)

// ContainerImages reads rendered with ReadObjects and returns the image of
// every container, init container and ephemeral container in its objects,
// wherever in an object they sit: objects in document order, each object's
// keys in sorted order, and a container list in its own order. A container
// with no string image contributes nothing. It returns ReadObjects' error
// unchanged.
func ContainerImages(rendered []byte) ([]string, error) {
	objects, err := ReadObjects(rendered)
	if err != nil {
		return nil, err
	}
	var images []string
	var walk func(v any)
	walk = func(v any) {
		switch typed := v.(type) {
		case map[string]any:
			for _, key := range slices.Sorted(maps.Keys(typed)) {
				child := typed[key]
				if list, ok := child.([]any); ok && (key == "containers" || key == "initContainers" || key == "ephemeralContainers") {
					for _, item := range list {
						if c, ok := item.(map[string]any); ok {
							if img, ok := c["image"].(string); ok {
								images = append(images, img)
							}
						}
					}
				}
				walk(child)
			}
		case []any:
			for _, child := range typed {
				walk(child)
			}
		}
	}
	for _, obj := range objects {
		walk(obj)
	}
	return images, nil
}
