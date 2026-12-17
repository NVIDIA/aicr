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

package bom

import (
	"fmt"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/valuepath"
)

// GateOn reports whether the image that enabledBy gates is deployed at values.
// enabledBy is the EnabledBy of a DeclaredImage or a RenderedImage, as the
// "Declared Images" section of docs/contributor/component.md defines it. An
// image with a nil or empty enabledBy is always on. Otherwise it is on when
// the value at the dotted path enabledBy is the bool true, so enabledBy
// "cache.enabled" is on at {"cache": {"enabled": true}} and off at
// {"cache": {"enabled": false}}. A gate is read as a bool because a Chart.yaml
// dependency condition reads only a bool and ignores any other value, so
// such a value cannot turn its subchart off.
//
// Special cases are:
//   - an absent value is off, which holds only when the chart's own default
//     for it is false, so values must set a gate unless the chart defaults it
//     to false,
//   - a set value that is not a bool is an ErrCodeInvalidRequest error,
//     including a null, since Helm removes a key set to null together with
//     the chart's default, so the condition names no value and has no effect,
//   - a scalar, a list or a null on the way to the value is an
//     ErrCodeInvalidRequest error, since Helm cannot read a value there.
//
// enabledBy must come from ParseDeclaredImages, which checks its form, and
// values must hold its nested maps as map[string]any.
func GateOn(enabledBy *string, values map[string]any) (bool, error) {
	if enabledBy == nil || *enabledBy == "" {
		return true, nil
	}
	value, state := valuepath.Lookup(values, *enabledBy)
	if state == valuepath.Absent {
		return false, nil
	}
	if state == valuepath.Blocked {
		return false, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"enabledBy %q cannot be read from the values, since a value on its path is not a map", *enabledBy))
	}
	on, isBool := value.(bool)
	if !isBool {
		return false, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"enabledBy %q is %s in the values. A gate must be the bool true or false", *enabledBy, valueKind(value)))
	}
	return on, nil
}

// valueKind names the kind of a decoded chart value for an error message.
func valueKind(value any) string {
	switch value.(type) {
	case nil:
		return "null"
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return "a number"
	case map[string]any:
		return "a map"
	case []any:
		return "a list"
	}
	return fmt.Sprintf("a %T", value)
}

// GateValues returns the values that turn on every gate in enabledBy, keyed by
// dotted path and each true, for a caller to apply over a component's values.
// A path that several gates name appears once, and a nil or empty gate adds
// nothing. The map is empty, not nil, when no gate adds a path. Applying it
// replaces any map the values hold at a gate's path with true.
//
// The gates must come from one charts entry that ParseDeclaredImages
// accepted, which rules out one gate lying under another.
func GateValues(enabledBy ...*string) map[string]any {
	values := map[string]any{}
	for _, p := range enabledBy {
		if p != nil && *p != "" {
			values[*p] = true
		}
	}
	return values
}
