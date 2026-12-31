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

// Package yamlalias guards a recursive walk of a yaml.Node tree that follows
// aliases. gopkg.in/yaml.v3 parses an alias that refers to a node containing
// it, such as a: &a [*a], and a walk that follows such an alias never ends.
// Aliases nested in aliases make a walk take time exponential in the size of
// the document even without a cycle. The guard reports which of these it
// found, and the caller writes the error.
//
// Text reads the scalar a node is, or aliases.
//
// The package imports no other package of this module, so that every package
// can import it without a cycle.
package yamlalias

import (
	"math"

	"gopkg.in/yaml.v3"
)

// Guard holds the state of one walk. Enter and Leave bound the walk's depth
// and the nodes it steps into. Follow and Unfollow refuse an alias cycle. A
// walk may use either pair or both, and Check walks a whole tree with both.
// Make a Guard with New. A Guard is not safe for concurrent use.
type Guard struct {
	maxDepth   int
	maxNodes   int
	maxAliased int
	depth      int
	nodes      int
	aliased    int
	inside     map[*yaml.Node]bool
	outer      *yaml.Node
}

// Option sets a bound of a Guard.
type Option func(*Guard)

// WithMaxDepth makes Enter refuse a node when the walk is already inside more
// than n nodes. An alias and its target count as a node each.
func WithMaxDepth(n int) Option {
	return func(g *Guard) { g.maxDepth = n }
}

// WithMaxNodes makes Enter refuse every node after the walk's nth. A node
// counts each time the walk steps into it, so a node reached through several
// aliases counts once for each.
func WithMaxNodes(n int) Option {
	return func(g *Guard) { g.maxNodes = n }
}

// WithMaxAliasedNodes makes Enter refuse every node after the nth it steps
// into while the walk is inside an alias target it entered with Follow. The
// nodes of a document without aliases cost nothing against it, and neither
// does any node of a walk that never calls Follow. It counts like
// WithMaxNodes.
func WithMaxAliasedNodes(n int) Option {
	return func(g *Guard) { g.maxAliased = n }
}

// New returns a Guard for one walk. Without an option, Enter bounds nothing.
func New(opts ...Option) *Guard {
	g := &Guard{
		maxDepth:   math.MaxInt,
		maxNodes:   math.MaxInt,
		maxAliased: math.MaxInt,
		inside:     map[*yaml.Node]bool{},
	}
	for _, opt := range opts {
		opt(g)
	}
	return g
}

// Bound is what Enter found.
type Bound int

// Enter returns Within when the walk may step into the node, TooDeep when the
// walk is past its WithMaxDepth bound, and TooManyNodes when it is past its
// WithMaxNodes or WithMaxAliasedNodes bound.
const (
	Within Bound = iota
	TooDeep
	TooManyNodes
)

// Enter records that the walk steps into a node and returns Within, and the
// walk calls Leave as it steps out of the node. When the walk is past a bound,
// Enter returns that bound and records nothing.
func (g *Guard) Enter() Bound {
	following := len(g.inside) > 0
	if g.depth > g.maxDepth {
		return TooDeep
	}
	if g.nodes >= g.maxNodes || following && g.aliased >= g.maxAliased {
		return TooManyNodes
	}
	g.nodes++
	if following {
		g.aliased++
	}
	g.depth++
	return Within
}

// Leave records that the walk steps out of the node it last entered.
func (g *Guard) Leave() {
	g.depth--
}

// Follow records that the walk follows alias, an AliasNode, into its target.
// It reports false, and records nothing, when the walk is already inside that
// target through an alias it has not left, since following it again would
// never end. When it reports true, the walk calls Unfollow with the same
// alias as it leaves the target. An anchor may be followed from any number
// of aliases in turn.
func (g *Guard) Follow(alias *yaml.Node) bool {
	if g.inside[alias.Alias] {
		return false
	}
	if len(g.inside) == 0 {
		g.outer = alias
	}
	g.inside[alias.Alias] = true
	return true
}

// Unfollow records that the walk has left the target of alias.
func (g *Guard) Unfollow(alias *yaml.Node) {
	delete(g.inside, alias.Alias)
	if len(g.inside) == 0 {
		g.outer = nil
	}
}

// Finding is what Check found.
type Finding int

// Check returns Clean when it found nothing, Cycle for an alias that refers
// to a node containing it, PastMaxDepth when the walk passed its WithMaxDepth
// bound, and PastMaxNodes when it passed its WithMaxNodes or
// WithMaxAliasedNodes bound.
const (
	Clean Finding = iota
	Cycle
	PastMaxDepth
	PastMaxNodes
)

// Check walks n and every node under it, following each alias, mapping keys
// included, and stops at the first cycle or bound. For a cycle, at is the
// alias. For a bound, at is the outermost alias the walk was following, or
// the node it was stepping into when it was following none. When found is
// Clean, at is nil. n is a tree a yaml.v3 decoder produced.
//
// Check returns with no node entered and no alias followed, and the nodes it
// stepped into stay counted. One Guard checks every document of a stream
// against one budget, and an alias in a later document may refer to a node
// in an earlier one.
func (g *Guard) Check(n *yaml.Node) (found Finding, at *yaml.Node) {
	switch g.Enter() {
	case TooDeep:
		return PastMaxDepth, g.at(n)
	case TooManyNodes:
		return PastMaxNodes, g.at(n)
	case Within:
	}
	defer g.Leave()
	if n.Kind == yaml.AliasNode {
		if !g.Follow(n) {
			return Cycle, n
		}
		defer g.Unfollow(n)
		return g.Check(n.Alias)
	}
	for _, c := range n.Content {
		if found, at = g.Check(c); found != Clean {
			return found, at
		}
	}
	return Clean, nil
}

// at returns the node Check reports for a bound passed while stepping into n.
func (g *Guard) at(n *yaml.Node) *yaml.Node {
	if g.outer != nil {
		return g.outer
	}
	return n
}
