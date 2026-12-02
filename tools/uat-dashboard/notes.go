// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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
	stderrors "errors"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"

	"aicr.run/pkg/errors"
	"gopkg.in/yaml.v3"
)

// Notes is the parsed infra/uat/lane-notes.yaml: the human half of the
// dashboard. Everything else on the page is derived, so this is the only
// place a person writes, and it is reviewed like any other change.
type Notes struct {
	Notes []LaneNote `yaml:"notes"`
}

// LaneNote annotates one lane. Keep the text to one line: it shares a table
// row with the failure detail, and a paragraph there pushes the link off the
// screen. Link an issue rather than explaining the whole history.
type LaneNote struct {
	// Lane is the lane ID — "<reservation>/<intent>", or the bare
	// reservation name for an opted-out lane.
	Lane string `yaml:"lane"`
	Note string `yaml:"note"`
}

// LoadNotes reads the annotations file. A missing file yields no notes: the
// dashboard is useful unannotated, and requiring the file would make it a
// deployment prerequisite for no gain.
func LoadNotes(path string) (*Notes, error) {
	if path == "" {
		return &Notes{}, nil
	}
	data, err := os.ReadFile(path) //nolint:gosec // operator-supplied path
	if err != nil {
		if os.IsNotExist(err) {
			return &Notes{}, nil
		}
		return nil, errors.Wrap(errors.ErrCodeInternal, "read lane notes", err)
	}
	return ParseNotes(data)
}

// ParseNotes parses and validates a lane-notes.yaml document. Unknown fields
// are rejected so a typo'd key is a build failure rather than a note that
// silently never renders.
func ParseNotes(data []byte) (*Notes, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var n Notes
	if err := dec.Decode(&n); err != nil {
		// An empty document decodes as io.EOF. A file holding only the header
		// comment is the normal steady state, so that is "no notes", not a
		// parse failure.
		if !stderrors.Is(err, io.EOF) {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "parse lane notes", err)
		}
		return &Notes{}, nil
	}
	seen := make(map[string]bool, len(n.Notes))
	for i, note := range n.Notes {
		if strings.TrimSpace(note.Lane) == "" {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				"lane notes entry "+strconv.Itoa(i)+" has an empty lane")
		}
		if strings.TrimSpace(note.Note) == "" {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				"lane note for "+note.Lane+" is empty; delete the entry instead")
		}
		if strings.ContainsAny(note.Note, "\n|") {
			// The note renders inside a Markdown table cell, where a newline
			// ends the row and a pipe starts a new column. Reject rather than
			// escape: a note needing either wants an issue link instead.
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				"lane note for "+note.Lane+" must be a single line with no '|'")
		}
		if seen[note.Lane] {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				"duplicate lane note for "+note.Lane)
		}
		seen[note.Lane] = true
	}
	return &n, nil
}

// Validate rejects a note whose lane no longer exists. This is what keeps the
// file from rotting: a reservation renamed or retired without its note being
// updated fails the dashboard build, where a lenient match would leave a note
// that quietly annotates nothing.
func (n *Notes) Validate(known map[string]bool) error {
	var unknown []string
	for _, note := range n.Notes {
		if !known[note.Lane] {
			unknown = append(unknown, note.Lane)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)
	return errors.New(errors.ErrCodeInvalidRequest,
		"lane notes reference lanes that do not exist in the reservation registry: "+
			strings.Join(unknown, ", "))
}

// For returns the note text for a lane, or "" when it has none.
func (n *Notes) For(laneID string) string {
	for _, note := range n.Notes {
		if note.Lane == laneID {
			return note.Note
		}
	}
	return ""
}
