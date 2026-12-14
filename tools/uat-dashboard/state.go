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

import "sort"

// LaneState is one lane reduced to the fields that answer "has anything about
// lane health changed since the last publish".
//
// This exists because the publish guard needs a comparison that is stable
// across a night when nothing happened. Comparing the rendered page cannot
// work (every page embeds its own timestamp), and comparing the JSON report
// with only generatedAt/runUrl/commit removed does not work either: each
// lane's lastRun and its passed/completed tallies move every night a lane
// merely RUNS. That guard therefore never fired, and the workflow committed
// and re-edited the pinned issue every single night — the daily ping that
// teaches a channel to mute a dashboard.
//
// So the projection is explicit and narrow: a field belongs here only if a
// reader would call its change a change in lane health.
type LaneState struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
	Signal string `json:"signal,omitempty"`
	Note   string `json:"note,omitempty"`
}

// State projects a report onto the status-bearing fields, sorted by lane ID.
//
// Sorting by ID rather than keeping the page's status order means a diff of
// two state files reads as "these lanes changed" instead of re-ordering every
// row whenever one lane moves between groups.
func State(r Report) []LaneState {
	out := make([]LaneState, 0, len(r.Lanes))
	for _, l := range r.Lanes {
		out = append(out, LaneState{
			ID:     l.ID,
			Status: l.Status,
			Detail: l.Detail,
			Signal: l.Signal,
			Note:   l.Note,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
