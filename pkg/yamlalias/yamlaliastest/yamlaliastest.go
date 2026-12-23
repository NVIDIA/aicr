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

// Package yamlaliastest builds YAML documents for tests of a walk that
// follows aliases. It imports only the standard library, so that a test of
// any package of this module can import it without a cycle.
package yamlaliastest

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
)

// FanOut is a YAML mapping of Levels+1 keys, one to a line, whose aliases fan
// out. Key a0 anchors Leaf as &a0. Each later key ai anchors a flow sequence
// of Width aliases *a(i-1).
//
// A walk that steps into every node and follows every alias, as
// yamlalias.Guard.Check does, steps into N(i) nodes behind one alias to the
// anchor of key ai. N(0) is the number of nodes in Leaf, and N(i) is
// 1 + Width*(1 + N(i-1)). The whole document reaches
// Width*(N(0) + ... + N(Levels-1)) nodes through aliases.
type FanOut struct {
	// Width is the number of aliases in each sequence after the first, and
	// of copies of Scalar in the default Leaf.
	Width int
	// Levels is the number of keys after a0.
	Levels int
	// Name, when set, takes the place of a in every key and anchor.
	Name string
	// Leaf is the YAML of the value of a0. When empty, it is a flow
	// sequence of Width copies of Scalar.
	Leaf string
	// Scalar is the scalar of the default Leaf, x when empty.
	Scalar string
}

// String returns the document.
func (f FanOut) String() string {
	name := cmp.Or(f.Name, "a")
	var b strings.Builder
	fmt.Fprintf(&b, "%s0: &%[1]s0 %s\n", name, cmp.Or(f.Leaf, f.sequence(cmp.Or(f.Scalar, "x"))))
	for i := 1; i <= f.Levels; i++ {
		fmt.Fprintf(&b, "%s%d: &%[1]s%[2]d %s\n", name, i, f.sequence(fmt.Sprintf("*%s%d", name, i-1)))
	}
	return b.String()
}

// sequence returns a flow sequence of Width copies of item.
func (f FanOut) sequence(item string) string {
	return "[" + strings.Join(slices.Repeat([]string{item}, f.Width), ", ") + "]"
}
