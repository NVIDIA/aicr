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
	"bytes"
	"fmt"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/fileformat"
)

// Table is the routing table: which workflow groups consume which
// .settings.yaml keys. The committed table must route every key; -check and
// TestRepoTable fail otherwise. At run time a changed key that no route
// matches still selects every group, so a gap costs CI time, not coverage.
type Table struct {
	// Groups declares every group name a route may select.
	Groups []string `yaml:"groups"`
	// Routes are matched in full: a key selects the union of the groups of
	// every route whose pattern matches it.
	Routes []Route `yaml:"routes"`
}

// Route maps key patterns to the groups that consume those keys. Patterns are
// dot-separated key paths; `*` matches one segment (a map key or a list
// index) and a trailing `**` matches one or more remaining segments. An empty
// Groups list marks keys that none of the routed workflows read.
type Route struct {
	Keys   []string `yaml:"keys"`
	Groups []string `yaml:"groups"`
}

// Result is the classification of one .settings.yaml change.
type Result struct {
	// All is true when the change must run every group.
	All bool
	// Groups is the sorted set of selected groups; every declared group when
	// All is true.
	Groups []string
	// Reasons explains each decision, one line per changed key.
	Reasons []string
}

// ParseTable decodes and validates a routing table.
func ParseTable(data []byte) (*Table, error) {
	var t Table
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	switch found, err := fileformat.DecodeOne(dec, &t, new(yaml.Node)); found {
	case fileformat.NoDocument, fileformat.BadDocument:
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "decode routing table", err)
	case fileformat.ExtraDocument, fileformat.BadExtraDocument:
		return nil, errors.New(errors.ErrCodeInvalidRequest, "routing table must be a single YAML document")
	case fileformat.OneDocument:
	}
	if len(t.Groups) == 0 {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "routing table declares no groups")
	}
	declared := make(map[string]bool, len(t.Groups))
	for _, g := range t.Groups {
		if g == "" || declared[g] {
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("routing table group %q is empty or repeated", g))
		}
		declared[g] = true
	}
	for i, r := range t.Routes {
		if len(r.Keys) == 0 {
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("route %d has no keys", i))
		}
		for _, k := range r.Keys {
			if err := validatePattern(k); err != nil {
				return nil, errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf("route %d", i), err)
			}
		}
		// A nil list means `groups` was omitted or null. Treating that as the
		// explicit `[]` would silently turn a route off.
		if r.Groups == nil {
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("route %d must declare groups; use [] for keys no routed workflow reads", i))
		}
		for _, g := range r.Groups {
			if !declared[g] {
				return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("route %d selects undeclared group %q", i, g))
			}
		}
	}
	return &t, nil
}

func validatePattern(p string) error {
	if p == "" {
		return errors.New(errors.ErrCodeInvalidRequest, "empty key pattern")
	}
	segs := strings.Split(p, ".")
	for i, s := range segs {
		if s == "" {
			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("key pattern %q has an empty segment", p))
		}
		if s == "**" && i != len(segs)-1 {
			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("key pattern %q uses ** before its last segment", p))
		}
	}
	return nil
}

// matchKey reports whether the dot-separated key matches pattern.
func matchKey(pattern, key string) bool {
	ps := strings.Split(pattern, ".")
	ks := strings.Split(key, ".")
	for i, p := range ps {
		if p == "**" {
			return len(ks) > i
		}
		if i >= len(ks) {
			return false
		}
		if p != "*" && p != ks[i] {
			return false
		}
	}
	return len(ps) == len(ks)
}

// maxLeaves bounds how many keys a settings document may flatten to. The
// real file has about a hundred; the bound stops an acyclic chain of aliases
// from expanding exponentially.
const maxLeaves = 10000

// Leaves flattens a YAML document into dot-separated key paths mapped to a
// canonical encoding of their scalar value. Empty maps and lists are leaves
// too, so emptying a section is seen as a change.
func Leaves(data []byte) (map[string]string, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var root yaml.Node
	switch found, err := fileformat.DecodeOne(dec, &root, new(yaml.Node)); found {
	case fileformat.NoDocument:
		return map[string]string{}, nil
	case fileformat.BadDocument:
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "parse settings", err)
	// A second document would be invisible to every reader of the file, so
	// a change hidden there must not pass as no change.
	case fileformat.ExtraDocument, fileformat.BadExtraDocument:
		return nil, errors.New(errors.ErrCodeInvalidRequest, "settings must be a single YAML document")
	case fileformat.OneDocument:
	}
	out := map[string]string{}
	if len(root.Content) == 0 {
		return out, nil
	}
	if err := flatten(root.Content[0], "", out, map[*yaml.Node]bool{}); err != nil {
		return nil, err
	}
	return out, nil
}

// flatten walks n into out. active holds the alias targets being expanded on
// the current path, so a self-referencing anchor is an error, not unbounded
// recursion.
func flatten(n *yaml.Node, prefix string, out map[string]string, active map[*yaml.Node]bool) error {
	join := func(seg string) string {
		if prefix == "" {
			return seg
		}
		return prefix + "." + seg
	}
	switch n.Kind {
	case yaml.MappingNode:
		if len(n.Content) == 0 {
			return addLeaf(out, prefix, "{}")
		}
		seen := make(map[string]bool, len(n.Content)/2)
		for i := 0; i+1 < len(n.Content); i += 2 {
			kn := n.Content[i]
			k := kn.Value
			// Only a non-empty scalar key names the path a YAML reader sees.
			// An empty key at the root flattens onto its child's path and
			// overwrites that leaf. An alias key flattens to the anchor's
			// name, and a merge key to a path through "<<", so each would
			// hide the key a reader actually resolves.
			if kn.Kind != yaml.ScalarNode || k == "" || kn.Tag == "!!merge" {
				return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("key %q under %q is empty, an alias, a merge key or not a scalar", k, prefix))
			}
			// A dotted key would flatten like a nested one, and a key starting
			// with "[" like a list index.
			if strings.Contains(k, ".") || strings.HasPrefix(k, "[") {
				return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("key %q cannot be told apart from nesting or a list index", join(k)))
			}
			if seen[k] {
				return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("duplicate key %q", join(k)))
			}
			seen[k] = true
			if err := flatten(n.Content[i+1], join(k), out, active); err != nil {
				return err
			}
		}
	case yaml.SequenceNode:
		if len(n.Content) == 0 {
			return addLeaf(out, prefix, "[]")
		}
		for i, c := range n.Content {
			// "[i]", not "i": a map keyed "0" must not flatten like a list.
			if err := flatten(c, join(fmt.Sprintf("[%d]", i)), out, active); err != nil {
				return err
			}
		}
	case yaml.AliasNode:
		if active[n.Alias] {
			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("alias at %q refers to a node that contains it", prefix))
		}
		active[n.Alias] = true
		defer delete(active, n.Alias)
		return flatten(n.Alias, prefix, out, active)
	case yaml.ScalarNode:
		return addLeaf(out, prefix, n.Tag+":"+n.Value)
	case yaml.DocumentNode:
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("unexpected nested document at %q", prefix))
	}
	return nil
}

// addLeaf records one flattened key, failing once the document passes
// maxLeaves keys.
func addLeaf(out map[string]string, key, value string) error {
	out[key] = value
	if len(out) > maxLeaves {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("settings flatten to more than %d keys", maxLeaves))
	}
	return nil
}

// Classify compares two versions of .settings.yaml and returns the groups the
// change selects. Fail-safe rules select every group: a deleted key, or a
// changed or added key that no route matches.
func Classify(t *Table, base, head []byte) (*Result, error) {
	b, err := Leaves(base)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "base settings", err)
	}
	h, err := Leaves(head)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "head settings", err)
	}

	keys := make([]string, 0, len(b)+len(h))
	for k := range b {
		keys = append(keys, k)
	}
	for k := range h {
		if _, ok := b[k]; !ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	res := &Result{}
	selected := map[string]bool{}
	for _, k := range keys {
		bv, inBase := b[k]
		hv, inHead := h[k]
		switch {
		case inBase && inHead && bv == hv:
			continue
		case !inHead:
			res.All = true
			res.Reasons = append(res.Reasons, fmt.Sprintf("%s: deleted, runs all", k))
			continue
		}
		groups, matched := route(t, k)
		if !matched {
			res.All = true
			res.Reasons = append(res.Reasons, fmt.Sprintf("%s: no route, runs all", k))
			continue
		}
		for _, g := range groups {
			selected[g] = true
		}
		verb := "changed"
		if !inBase {
			verb = "added"
		}
		if len(groups) == 0 {
			res.Reasons = append(res.Reasons, fmt.Sprintf("%s: %s, no routed workflow reads it", k, verb))
		} else {
			res.Reasons = append(res.Reasons, fmt.Sprintf("%s: %s, selects %s", k, verb, strings.Join(groups, ",")))
		}
	}

	if res.All {
		res.Groups = slices.Clone(t.Groups)
	} else {
		for g := range selected {
			res.Groups = append(res.Groups, g)
		}
	}
	sort.Strings(res.Groups)
	if res.Groups == nil {
		res.Groups = []string{}
	}
	return res, nil
}

// route returns the union of groups of every route matching key, and whether
// any route matched.
func route(t *Table, key string) ([]string, bool) {
	set := map[string]bool{}
	matched := false
	for _, r := range t.Routes {
		for _, p := range r.Keys {
			if matchKey(p, key) {
				matched = true
				for _, g := range r.Groups {
					set[g] = true
				}
				break
			}
		}
	}
	out := make([]string, 0, len(set))
	for g := range set {
		out = append(out, g)
	}
	sort.Strings(out)
	return out, matched
}

// Unmatched returns the keys of a settings document that no route matches,
// sorted. A stale table shows up here: those keys run every group.
func Unmatched(t *Table, settings []byte) ([]string, error) {
	leaves, err := Leaves(settings)
	if err != nil {
		return nil, err
	}
	var out []string
	for k := range leaves {
		if _, ok := route(t, k); !ok {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out, nil
}

// DeadPatterns returns the route patterns that match no key in settings,
// which usually means a key was renamed and the route no longer applies.
func DeadPatterns(t *Table, settings []byte) ([]string, error) {
	leaves, err := Leaves(settings)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, r := range t.Routes {
		for _, p := range r.Keys {
			hit := false
			for k := range leaves {
				if matchKey(p, k) {
					hit = true
					break
				}
			}
			if !hit {
				out = append(out, p)
			}
		}
	}
	sort.Strings(out)
	return out, nil
}
