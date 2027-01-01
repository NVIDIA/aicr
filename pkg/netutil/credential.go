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

package netutil

import (
	"errors"
	"io/fs"
	"net/url"
	"regexp"
	"strings"
)

// endingDigest matches a sha256 digest, whole or cut short, that ends a value,
// and captures the end of the repository path in front of it. Without a path
// the text there can be a password, since a host can be named sha256.
var endingDigest = regexp.MustCompile(`(?i)([^:/]/[^/@]+)@sha256:[0-9a-f]*$`)

// URLCarriesCredential reports whether raw, a URL, reference or path a user
// gave, can carry a credential. A "?" counts, since a query can hold a token.
// Any "@" counts except a single one that ends a plain ssh login name, as in
// ssh://git@host/org/repo or git@host:org/repo, since ssh never sends that
// name as a secret. The name may not be empty or hold ":" or "/". A leading
// "git::" is ignored.
func URLCarriesCredential(raw string) bool {
	if strings.Contains(raw, "?") {
		return true
	}
	login, rest, found := strings.Cut(raw, "@")
	if !found {
		return false
	}
	for _, prefix := range []string{"git::", "ssh://"} {
		if len(login) >= len(prefix) && strings.EqualFold(login[:len(prefix)], prefix) {
			login = login[len(prefix):]
		}
	}
	return login == "" || strings.ContainsAny(login, ":/") || strings.Contains(rest, "@")
}

// withheld reports whether messages leave value out. They do when it can carry
// a credential by the rule of URLCarriesCredential, where the "@" between a
// repository path and its digest, as in host/repo@sha256:<hex>, does not count.
func withheld(value string) bool {
	return URLCarriesCredential(value) && strings.ContainsAny(endingDigest.ReplaceAllString(value, "$1"), "?@")
}

// UnlessCredential returns value, or a note in its place when value can carry
// a credential. The digest of an OCI reference does not count as one.
func UnlessCredential(value string) string {
	if withheld(value) {
		return "(not shown because it can carry a credential)"
	}
	return value
}

// CauseUnlessCredential returns err, the error of parsing value or of a file
// operation on it, for use beside UnlessCredential(value). When that leaves
// value out, it returns only the reason inside an fs.PathError, and nil for any
// other error, since the text of err may quote value.
func CauseUnlessCredential(value string, err error) error {
	if !withheld(value) {
		return err
	}
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		return pathErr.Err
	}
	return nil
}

// CauseWithoutURL returns the reason inside err, an error of http.Client.Do,
// without the URL it names. That URL keeps its query, which can hold a token,
// and after a redirect it is one the caller never gave.
func CauseWithoutURL(err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		// For a redirect target that does not parse, net/http quotes it here.
		const badTarget = "failed to parse Location header"
		if strings.HasPrefix(urlErr.Err.Error(), badTarget) {
			return errors.New(badTarget)
		}
		return urlErr.Err
	}
	return err
}
