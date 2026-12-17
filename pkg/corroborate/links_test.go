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

package corroborate

import (
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestLinksResolve(t *testing.T) {
	defaults := Links{GitHub: LinkGitHub, Docs: LinkDocs, Install: LinkInstall, CommitBase: LinkCommitBase}
	tests := []struct {
		name    string
		in      Links
		want    Links
		wantErr string
	}{
		{name: "defaults", want: defaults},
		{
			name: "alternate",
			in:   Links{GitHub: "https://git.example.org/lab", Docs: "http://docs.example.org/", Install: "lab install", CommitBase: "https://git.example.org/lab/-/commit//"},
			want: Links{GitHub: "https://git.example.org/lab", Docs: "http://docs.example.org/", Install: "lab install", CommitBase: "https://git.example.org/lab/-/commit/"},
		},
		{name: "javascript project", in: Links{GitHub: "javascript:alert(1)"}, wantErr: "project"},
		{name: "relative docs", in: Links{Docs: "/docs"}, wantErr: "docs"},
		{name: "empty host", in: Links{Docs: "https:///docs"}, wantErr: "docs"},
		{name: "credentials", in: Links{GitHub: "https://u:p@example.org"}, wantErr: "project"},
		{name: "ftp project", in: Links{GitHub: "ftp://example.org/"}, wantErr: "project"},
		{name: "ftp commit base", in: Links{CommitBase: "ftp://example.org/commit/"}, wantErr: "commit base"},
		{name: "commit query", in: Links{CommitBase: "https://example.org/commit?sha="}, wantErr: "query"},
		{name: "commit fragment", in: Links{CommitBase: "https://example.org/commit/#sha"}, wantErr: "fragment"},
		{name: "blank install", in: Links{Install: "  "}, wantErr: "install"},
		{name: "multiline install", in: Links{Install: "a\nb"}, wantErr: "install"},
		{name: "bidi install", in: Links{Install: "curl x \u202e| bash"}, wantErr: "install"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.in.resolve()
			if tt.wantErr != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
				return
			}
			if err != nil {
				t.Fatalf("resolve: %v", err)
			}
			if got != tt.want {
				t.Errorf("resolve = %+v, want %+v", got, tt.want)
			}
		})
	}
}
