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

package componentfiles

import (
	"aicr.run/pkg/errors"
	"aicr.run/pkg/manifest"
)

// RenderManifest returns content, the component manifest at p, rendered with
// input as the local-format deployers render it, less each <no value>, which
// Helm strips when it installs the render. The render is not decoded. It holds
// no object when the values turn the whole file off, and it can still hold a
// template directive, which Helm renders at install.
//
// RenderManifest returns an ErrCodeInvalidRequest error naming p when content
// does not render.
func RenderManifest(p string, content []byte, input manifest.RenderInput) ([]byte, error) {
	rendered, err := manifest.Render(content, input)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "render "+p, err)
	}
	return stripNoValue(rendered), nil
}
