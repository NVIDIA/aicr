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

package yamlalias

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// walk steps into every node under n, following each alias, and counts the
// scalars it reaches. It returns "" when the walk completes, and otherwise
// what stopped it.
func walk(g *Guard, n *yaml.Node, scalars *int) string {
	switch g.Enter() {
	case TooDeep:
		return "too deep"
	case TooManyNodes:
		return "too many nodes"
	case Within:
	}
	defer g.Leave()
	if n.Kind == yaml.AliasNode {
		if !g.Follow(n) {
			return fmt.Sprintf("cycle at *%s, line %d", n.Value, n.Line)
		}
		defer g.Unfollow(n)
		return walk(g, n.Alias, scalars)
	}
	if n.Kind == yaml.ScalarNode {
		*scalars++
	}
	for _, c := range n.Content {
		if stop := walk(g, c, scalars); stop != "" {
			return stop
		}
	}
	return ""
}

// fanOut returns a document whose last anchor expands to width^(levels+1)
// scalars.
func fanOut(width, levels int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "a0: &a0 [%s]\n", strings.TrimSuffix(strings.Repeat("x, ", width), ", "))
	for i := 1; i <= levels; i++ {
		fmt.Fprintf(&b, "a%d: &a%d [%s]\n", i, i, strings.TrimSuffix(strings.Repeat(fmt.Sprintf("*a%d, ", i-1), width), ", "))
	}
	return b.String()
}

func TestGuard(t *testing.T) {
	tests := []struct {
		name        string
		doc         string
		opts        []Option
		wantStop    string
		wantScalars int
	}{
		{
			name:     "cycle through a sequence",
			doc:      "a: &a [*a]\n",
			wantStop: "cycle at *a, line 1",
		},
		{
			name:     "cycle through a mapping value",
			doc:      "a: &a\n  b: *a\n",
			wantStop: "cycle at *a, line 2",
		},
		{
			name:        "one anchor used in several places",
			doc:         "a: &a [x, y]\nb: [*a, *a, *a]\n",
			wantScalars: 2 + 2 + 3*2,
		},
		{
			name:        "a walk leaves an anchor and enters it again",
			doc:         "a: &a [x]\nb: &b [*a, *a]\nc: [*b, *b]\n",
			wantScalars: 3 + 1 + 2 + 2*2,
		},
		{
			name:        "nested fan-out at the node bound",
			doc:         fanOut(2, 2),
			opts:        []Option{WithMaxNodes(37)},
			wantScalars: 3 + 2 + 4 + 8,
		},
		{
			name:     "nested fan-out one node past the bound",
			doc:      fanOut(2, 2),
			opts:     []Option{WithMaxNodes(36)},
			wantStop: "too many nodes",
		},
		{
			name:     "nested fan-out that would expand to 8^10 scalars",
			doc:      fanOut(8, 9),
			opts:     []Option{WithMaxNodes(100000)},
			wantStop: "too many nodes",
		},
		{
			name:        "a document without aliases against the aliased-node bound",
			doc:         "a: [x, y, z]\nb: {c: d}\n",
			opts:        []Option{WithMaxAliasedNodes(0)},
			wantScalars: 7,
		},
		{
			name:        "aliased nodes at the bound",
			doc:         "a: &a [x, y]\nb: *a\n",
			opts:        []Option{WithMaxAliasedNodes(3)},
			wantScalars: 2 + 2 + 2,
		},
		{
			name:     "aliased nodes one past the bound",
			doc:      "a: &a [x, y]\nb: *a\n",
			opts:     []Option{WithMaxAliasedNodes(2)},
			wantStop: "too many nodes",
		},
		{
			name:        "nesting at the depth bound",
			doc:         "a: [[x]]\n",
			opts:        []Option{WithMaxDepth(3)},
			wantScalars: 2,
		},
		{
			name:     "nesting one level past the depth bound",
			doc:      "a: [[x]]\n",
			opts:     []Option{WithMaxDepth(2)},
			wantStop: "too deep",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var doc yaml.Node
			if err := yaml.Unmarshal([]byte(tt.doc), &doc); err != nil {
				t.Fatalf("parse: %v", err)
			}
			// The node bound ends the walk if Follow fails to refuse a cycle.
			opts := append([]Option{WithMaxNodes(10000)}, tt.opts...)
			g := New(opts...)
			scalars := 0
			stop := walk(g, doc.Content[0], &scalars)
			if stop != tt.wantStop {
				t.Fatalf("walk stopped with %q, want %q", stop, tt.wantStop)
			}
			if stop == "" && scalars != tt.wantScalars {
				t.Errorf("walk reached %d scalars, want %d", scalars, tt.wantScalars)
			}
		})
	}
}

// TestGuardWithoutBounds checks that New with no option bounds nothing.
func TestGuardWithoutBounds(t *testing.T) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(strings.Repeat("[", 500)+strings.Repeat("]", 500)+"\n"), &doc); err != nil {
		t.Fatalf("parse: %v", err)
	}
	scalars := 0
	if stop := walk(New(), doc.Content[0], &scalars); stop != "" {
		t.Errorf("walk of 500 nested sequences stopped with %q", stop)
	}
}

// describe names what Check found and the node it returned.
func describe(found Finding, at *yaml.Node) string {
	name := map[Finding]string{Clean: "clean", Cycle: "cycle", PastMaxDepth: "past max depth", PastMaxNodes: "past max nodes"}[found]
	if at == nil {
		return name
	}
	prefix := ""
	if at.Kind == yaml.AliasNode {
		prefix = "*"
	}
	return fmt.Sprintf("%s at %s%s, line %d", name, prefix, at.Value, at.Line)
}

// wantIdle fails t unless g has no node entered and no alias followed.
func wantIdle(t *testing.T, g *Guard) {
	t.Helper()
	if g.depth != 0 || len(g.inside) != 0 || g.outer != nil {
		t.Errorf("Check left depth %d, %d aliases followed, outer %v", g.depth, len(g.inside), g.outer)
	}
}

func TestCheck(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		opts []Option
		want string
	}{
		{
			name: "empty document",
			doc:  "",
			want: "clean",
		},
		{
			name: "aliases without a cycle",
			doc:  "a: &a [x]\nb: &b [*a, *a]\nc: [*b, *b]\n",
			want: "clean",
		},
		{
			name: "cycle through a sequence",
			doc:  "a: &a [*a]\n",
			want: "cycle at *a, line 1",
		},
		{
			name: "cycle through a mapping value",
			doc:  "a: &a\n  b: *a\n",
			want: "cycle at *a, line 2",
		},
		{
			name: "cycle through a mapping key",
			doc:  "a: &a\n  *a : x\n",
			want: "cycle at *a, line 2",
		},
		{
			name: "cycle through a merge key",
			doc:  "a: &a\n  <<: *a\n",
			want: "cycle at *a, line 2",
		},
		{
			name: "cycle through two anchors",
			doc:  "a: &a\n  b: &b\n    c: *a\nd: *b\n",
			want: "cycle at *a, line 3",
		},
		{
			name: "node bound passed outside any alias",
			doc:  "[x, y, z]\n",
			opts: []Option{WithMaxNodes(3)},
			want: "past max nodes at y, line 1",
		},
		{
			name: "node bound passed inside nested aliases",
			doc:  "a: &a [x]\nb: &b [*a]\nc: [*b]\n",
			opts: []Option{WithMaxNodes(15)},
			want: "past max nodes at *b, line 3",
		},
		{
			name: "aliased-node bound passed in nested fan-out",
			doc:  fanOut(8, 9),
			opts: []Option{WithMaxAliasedNodes(100000)},
			want: "past max nodes at *a4, line 6",
		},
		{
			name: "depth bound passed",
			doc:  "a: [[x]]\n",
			opts: []Option{WithMaxDepth(3)},
			want: "past max depth at x, line 1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var doc yaml.Node
			if err := yaml.Unmarshal([]byte(tt.doc), &doc); err != nil {
				t.Fatalf("parse: %v", err)
			}
			// The depth bound ends the walk if Follow fails to refuse a cycle.
			g := New(append([]Option{WithMaxDepth(1000)}, tt.opts...)...)
			if got := describe(g.Check(&doc)); got != tt.want {
				t.Errorf("Check found %q, want %q", got, tt.want)
			}
			wantIdle(t, g)
		})
	}
}

// TestCheckStream checks one Guard over the documents of one stream, where an
// alias may refer to a node in an earlier document.
func TestCheckStream(t *testing.T) {
	tests := []struct {
		name   string
		stream string
		opts   []Option
		want   []string
	}{
		{
			name:   "an alias to an earlier document",
			stream: "a: &a [x, y]\n--- *a\n",
			want:   []string{"clean", "clean"},
		},
		{
			name:   "the node budget carries across documents",
			stream: "a: &a [x, y]\n--- *a\n--- *a\n",
			opts:   []Option{WithMaxAliasedNodes(3)},
			want:   []string{"clean", "clean", "past max nodes at *a, line 3"},
		},
		{
			name:   "a cycle leaves no alias followed for the next document",
			stream: "a: &a [x]\n--- &b [*b]\n--- [*a, *a]\n",
			want:   []string{"clean", "cycle at *b, line 2", "clean"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dec := yaml.NewDecoder(strings.NewReader(tt.stream))
			g := New(tt.opts...)
			var got []string
			for {
				var doc yaml.Node
				if err := dec.Decode(&doc); err != nil {
					if !errors.Is(err, io.EOF) {
						t.Fatalf("decode: %v", err)
					}
					break
				}
				got = append(got, describe(g.Check(&doc)))
				wantIdle(t, g)
			}
			if fmt.Sprint(got) != fmt.Sprint(tt.want) {
				t.Errorf("Check found %q, want %q", got, tt.want)
			}
		})
	}
}
