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
	"slices"

	"aicr.run/pkg/bom"
	"aicr.run/pkg/errors"
)

// stopsLaunchingRemedy ends the error for a component in
// declaredRequiredComponents that declares no launched images.
const stopsLaunchingRemedy = "or, if its operator no longer launches images its chart or manifests do not render, " +
	"remove the component from launchingComponents in pkg/bom/declared.go or, if it is not there, from " +
	"declaredRequiredComponents in tools/bom/declared.go"

// checkLaunchedListed returns an ErrCodeInvalidRequest error naming the first
// charts entry of d, the images.yaml of the named component, that lists no
// launched image, flat or under an operator. It returns nil when name is not
// in declaredRequiredComponents.
func checkLaunchedListed(name string, d *bom.DeclaredImages) error {
	if !declaredRequiredComponents.Has(name) {
		return nil
	}
	launches := func(o bom.DeclaredOperator) bool { return len(o.Launched) > 0 }
	for _, c := range d.Charts {
		if len(c.Launched) > 0 || slices.ContainsFunc(c.Operators, launches) {
			continue
		}
		return errors.NewWithContext(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"component %q lists no launched images in the recipes/components/%s/%s entry for chart %s %s@%s, which "+
				"declaredRequiredComponents requires. Restore them, %s", name, name, bom.DeclaredImagesFile,
			c.Repository, c.Chart, c.SourceVersion, stopsLaunchingRemedy), map[string]any{componentContextKey: name})
	}
	return nil
}
