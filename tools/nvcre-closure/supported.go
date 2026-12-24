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
	"sort"
	"strconv"
	"strings"

	"golang.org/x/mod/semver"

	"aicr.run/pkg/errors"
)

// supportedVersions maps each NVCRE version the tool has been checked against
// to the commit its tag pointed to then. scanImages fails on an image value it
// cannot read, but an image written in a form it does not recognize as one at
// all would drop out of the closure unnoticed, so a new version is accepted
// only after someone has read its catalog changes and recorded it here.
var supportedVersions = map[string]string{
	"v0.16.0": "71938bfb774985a407e0f05bc4b96a0ce404aea3",
}

// requireSupported returns a check against table: it returns an
// ErrCodeConflict error unless table maps version to commit.
func requireSupported(table map[string]string) func(version, commit string) error {
	return func(version, commit string) error {
		fields := map[string]interface{}{"version": version, "commit": commit}
		want, ok := table[version]
		switch {
		case ok && want == commit:
			return nil
		case ok:
			fields["supportedCommit"] = want
			return errors.WrapWithContext(errors.ErrCodeConflict,
				"NVCRE "+version+" is at commit "+commit+", but the tool was checked against "+want+
					"; the tag has moved, so check what changed before updating supportedVersions", nil, fields)
		}
		known := make([]string, 0, len(table))
		for v := range table {
			known = append(known, v)
		}
		sort.Slice(known, func(i, j int) bool { return semver.Compare(known[i], known[j]) < 0 })
		// The diff starts at the commit the last supported version was checked
		// at, not at its tag, which could have moved since.
		diff := "git diff <last supported commit> " + commit + " -- pkg/catalog"
		if len(known) > 0 {
			last := known[len(known)-1]
			diff = "git diff " + table[last] + " " + commit + " -- pkg/catalog, the changes since " + last
		}
		return errors.WrapWithContext(errors.ErrCodeConflict,
			"NVCRE "+version+" is not a version this tool has been checked against (supported: "+
				strings.Join(known, ", ")+"). In a full clone of "+upstreamRepo+", read the catalog changes ("+diff+
				"), confirm every image in a "+
				"catalog entry is a lone literal reference or a single template field and that tcpxo.go's "+
				"profile for each plugin release AICR ships names the intended images, update the tool if "+
				"not, then add this line to supportedVersions in tools/nvcre-closure/supported.go:\n"+
				strconv.Quote(version)+": "+strconv.Quote(commit)+",", nil, fields)
	}
}
