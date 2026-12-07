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

package corroborate

import (
	"strings"
	"testing"
)

func TestRendererProfileRecipeNameEmphasis(t *testing.T) {
	html := string(rendererHTML)
	wants := []string{
		`if (recipe.profile) parts.push({ axis:"profile", value:recipe.profile });`,
		"const displayTail = recipe.profile ? `${ip}-${recipe.profile}` : ip;",
		`<span class="rn-tail">${esc(displayTail)}</span>`,
	}

	for _, want := range wants {
		if !strings.Contains(html, want) {
			t.Errorf("renderer does not preserve profile-aware recipe-name emphasis contract %q", want)
		}
	}
}

func TestRendererCommitLinkRequiresSHA(t *testing.T) {
	html := string(rendererHTML)
	wants := []string{
		`function isCommit(c){ return typeof c === "string" && /^[0-9a-f]{7,40}$/.test(c); }`,
		`if (!isCommit(c)) return "";`,
		`const commit = isCommit(bm.aicrCommit) ? bm.aicrCommit : "";`,
	}
	for _, want := range wants {
		if !strings.Contains(html, want) {
			t.Errorf("renderer does not gate the commit link on a hex SHA: missing %q", want)
		}
	}
}

// A dashboard link written before an accelerator rename names the earlier
// value in its second segment. The renderer rewrites that segment before it
// looks the route up, so the link still opens its recipe.
func TestRendererRoutesEarlierAcceleratorLinks(t *testing.T) {
	html := string(rendererHTML)
	wants := []string{
		`const EARLIER_ACCELERATORS = { "vr200": "vera-rubin-nvl72" };`,
		`if (s === earlier || s.startsWith(earlier + "-")) return current + s.slice(earlier.length);`,
		`const current = currentDashboardSeg(seg[1]);`,
		`if (current !== seg[1]){`,
		`seg[1] = current;`,
		`history.replaceState(null, "", hashSegs(...seg));`,
	}
	for _, want := range wants {
		if !strings.Contains(html, want) {
			t.Errorf("renderer does not route earlier-accelerator links: missing %q", want)
		}
	}
}
