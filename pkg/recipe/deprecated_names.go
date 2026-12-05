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

package recipe

import (
	"fmt"
	"strings"

	"aicr.run/pkg/deprecation"
)

// Overlay and recipe names lead with the accelerator value, so the rename of
// that value renamed every name built from it. The two functions below are
// the only translation between the spellings: CurrentRecipeName for names
// read from input written against an earlier release, EarlierRecipeName for
// records keyed before the rename that are not rewritten (signed evidence).

// CurrentRecipeName returns the current spelling of an overlay or recipe name
// and reports whether name used the earlier one.
func CurrentRecipeName(name string) (string, bool) {
	return swapNamePrefix(name, string(CriteriaAcceleratorVR200), string(CriteriaAcceleratorVeraRubinNVL72))
}

// EarlierRecipeName returns the spelling an overlay or recipe name had before
// the accelerator rename and reports whether name has one.
func EarlierRecipeName(name string) (string, bool) {
	return swapNamePrefix(name, string(CriteriaAcceleratorVeraRubinNVL72), string(CriteriaAcceleratorVR200))
}

// swapNamePrefix replaces a leading accelerator segment. The segment must be
// the whole name or end at a "-" so a longer value sharing the prefix is not
// rewritten.
func swapNamePrefix(name, from, to string) (string, bool) {
	rest, ok := strings.CutPrefix(name, from)
	if !ok || (rest != "" && !strings.HasPrefix(rest, "-")) {
		return name, false
	}
	return to + rest, true
}

// normalizeDeprecatedOverlay rewrites an overlay decoded from source to the
// current accelerator value and overlay names, warning once per rewritten
// field. It runs before the overlay joins a store, so matching, inheritance,
// and the criteria registry only ever see the current spellings.
func normalizeDeprecatedOverlay(md *RecipeMetadata, source string) {
	if md == nil {
		return
	}
	if notice, deprecated := md.Spec.Criteria.NormalizeDeprecated(); deprecated {
		notice.Subject += " in " + source
		deprecation.Warn(notice)
	}
	if current, renamed := CurrentRecipeName(md.Metadata.Name); renamed {
		deprecation.Warn(overlayNameNotice("metadata.name", md.Metadata.Name, current, source))
		md.Metadata.Name = current
	}
	if current, renamed := CurrentRecipeName(md.Spec.Base); renamed {
		deprecation.Warn(overlayNameNotice("spec.base", md.Spec.Base, current, source))
		md.Spec.Base = current
	}
}

func overlayNameNotice(field, earlier, current, source string) deprecation.Notice {
	return deprecation.Notice{
		Subject:     fmt.Sprintf("%s %q in %s", field, earlier, source),
		Replacement: fmt.Sprintf("%q", current),
		RemovedIn:   "v2.0.0",
		Anchor:      legacyAcceleratorAnchor,
	}
}
