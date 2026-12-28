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

package v1

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/serializer"
)

// ResolvedScaleTarget is a DisruptiveAction target after the recipe has
// answered which namespace the component deploys into. It is what the run
// prints before the first Job and what the digest binds, so an operator reads
// the same triple the action will be performed on.
type ResolvedScaleTarget struct {
	Operation    ScaleOperation  `json:"operation" yaml:"operation"`
	ComponentRef string          `json:"componentRef" yaml:"componentRef"`
	Namespace    string          `json:"namespace" yaml:"namespace"`
	Kind         ScaleTargetKind `json:"kind" yaml:"kind"`
	Name         string          `json:"name" yaml:"name"`
}

// ScaleDefinition is the effective definition of one scale scenario: the
// catalog entry as selected, the runner configuration content actually read
// (never only its path, per ADR-033), and the disruptive targets as resolved
// against the recipe. These three together are what a reader would have to
// inspect to know what the scenario does, so they are exactly what the digest
// covers.
//
// Namespace resolution is bound only for disruptive targets. A workload or
// observed component is carried by its componentRef, so the same definition
// digest can describe runs that watch different namespaces: the digest
// identifies the scenario, and the recipe says where it lands.
type ScaleDefinition struct {
	// Version is the digest input's own schema version. It is part of the
	// hashed material so that a later change to what a definition contains
	// cannot silently produce the old digest for new content.
	Version int `json:"version" yaml:"version"`

	// Entry is the selected catalog entry.
	Entry ScaleEntry `json:"entry" yaml:"entry"`

	// RunnerConfig is the content of Entry.Runner.ConfigRef, empty when the
	// scenario carries its runner configuration inline or none at all.
	RunnerConfig string `json:"runnerConfig,omitempty" yaml:"runnerConfig,omitempty"`

	// Targets are the resolved disruptive targets, in declaration order.
	Targets []ResolvedScaleTarget `json:"targets,omitempty" yaml:"targets,omitempty"`
}

// ScaleDefinitionVersion is the current ScaleDefinition.Version. Bump it
// whenever the same definition would hash differently, or different
// definitions could hash alike: a field that is renamed, re-ordered, given a
// new meaning, or dropped. Adding an optional field that is omitted when
// unset is not such a change — content written before it hashes to what it
// always did, and content that uses it hashes to something new — so the
// bump is owed for what a change does to existing digests, not for the
// struct having gained a member.
const ScaleDefinitionVersion = 1

// NewScaleDefinition returns the definition of entry with the given resolved
// runner configuration content and targets, stamped with the current version.
//
// The entry and the targets are cloned. A definition travels beside the
// digest taken over it,
// so an entry the caller still holds and mutates — its free-form maps are
// shared with the loaded catalog otherwise — would leave the two describing
// different scenarios, which is exactly what the digest exists to rule out.
func NewScaleDefinition(entry ScaleEntry, runnerConfig string, targets []ResolvedScaleTarget) ScaleDefinition {
	return ScaleDefinition{
		Version:      ScaleDefinitionVersion,
		Entry:        entry.clone(),
		RunnerConfig: runnerConfig,
		Targets:      slices.Clone(targets),
	}
}

// ScaleDefinitionDigest returns "sha256:<hex>" over def's deterministic YAML
// serialization.
//
// Determinism is the whole point: the digest identifies a scenario definition
// across runs, machines and processes, and ADR-033 binds it into signed
// evidence. ScaleEntry carries free-form maps (Load, Runner.Config,
// Workload.Config), and Go randomizes map iteration per process, so this must
// go through serializer.MarshalYAMLDeterministic — plain yaml.Marshal would
// hand two runs of the same input two different digests.
func ScaleDefinitionDigest(def ScaleDefinition) (string, error) {
	raw, err := ScaleDefinitionBytes(def)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// ScaleDefinitionBytes returns the deterministic serialization
// ScaleDefinitionDigest hashes. It is exposed so a caller that must also
// bound how much scenario data a run carries measures the same bytes the
// digest covers, instead of a second serialization that could drift from it.
func ScaleDefinitionBytes(def ScaleDefinition) ([]byte, error) {
	raw, err := serializer.MarshalYAMLDeterministic(def)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to serialize scale definition", err)
	}
	return raw, nil
}
