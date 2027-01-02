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
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
)

func TestURLCarriesCredential(t *testing.T) {
	tests := []struct {
		raw  string
		want bool
	}{
		{"https://github.com/org/repo", false},
		{"git@github.com:org/repo", false},
		{"SSH://git@host.example/org/repo", false},
		{"GIT::ssh://git@host.example/org/repo", false},
		{"ssh://zfaketoken@github.com/org/repo", false},
		{"https://zfaketoken@github.com/org/repo", true},
		{"ssh://zuser:ZFAKESECRET@host.example/org/repo", true},
		{"ssh://@host.example/org/repo", true},
		{"git@host.example:org/a@b", true},
		{"github.com/org/repo@v1", true},
		{"https://host.example/org/repo?token=ZFAKESECRET", true},
		{"ssh://git@host.example/org/repo?token=ZFAKESECRET", true},
	}
	for _, tt := range tests {
		if got := URLCarriesCredential(tt.raw); got != tt.want {
			t.Errorf("URLCarriesCredential(%q) = %v, want %v", tt.raw, got, tt.want)
		}
	}
}

func TestUnlessCredential(t *testing.T) {
	const note = "(not shown because it can carry a credential)"
	for value, want := range map[string]string{
		"":                                          "",
		"https://git.example.com/org/repo":          "https://git.example.com/org/repo",
		"git@git.example.com:org/repo":              "git@git.example.com:org/repo",
		"https://zuser:ZFAKESECRET@host/repo":       note,
		"https://host/repo?token=ZFAKESECRET":       note,
		"host/ORG/repo@sha256:abc":                  "host/ORG/repo@sha256:abc",
		"oci://host:5000/repo:v1@sha256:abc":        "oci://host:5000/repo:v1@sha256:abc",
		"zuser:ZFAKESECRET@host/repo@sha256:":       note,
		"host/repo@sha256:?token=ZFAKESECRET":       note,
		"https://zuser:ZFAKESECRET@sha256:443":      note,
		"https://zuser:ZFAKESECRET@sha256:443/repo": note,
		"https://zuser:ZFAKESECRET@sha256:":         note,
		"https://zuser:ZFAKESECRET@sha256:abc":      note,
		"zuser:ZFAKESECRET@sha256:abc":              note,
		"https://zuser:ZFAKE/SECRET@sha256:abc":     note,
		"zuser:ZFAKE/SECRET@sha256:abc":             note,
	} {
		if got := UnlessCredential(value); got != want {
			t.Errorf("UnlessCredential(%q) = %q, want %q", value, got, want)
		}
	}
}

func TestCauseUnlessCredential(t *testing.T) {
	const plain, credential = "http://host:bad", "http://zuser:ZFAKESECRET@host:bad"
	parse := func(raw string) error { _, err := url.Parse(raw); return err }
	plainErr, credentialErr := parse(plain), parse(credential)
	_, openErr := os.Open("HTTPS://host/missing?token=ZFAKESECRET")
	tests := []struct {
		name  string
		value string
		err   error
		want  error
	}{
		{"parse error of a plain value", plain, plainErr, plainErr},
		{"parse error of a credential", credential, credentialErr, nil},
		{"open error of a plain value", "missing", openErr, openErr},
		{"open error of a credential", credential, openErr, errors.Unwrap(openErr)},
		{"no error", credential, nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			//nolint:errorlint // The returned error itself is under test, not its chain.
			if got := CauseUnlessCredential(tt.value, tt.err); got != tt.want {
				t.Errorf("CauseUnlessCredential() = %v, want %v", got, tt.want)
			}
		})
	}
	if err := CauseUnlessCredential(credential, openErr); !errors.Is(err, fs.ErrNotExist) || !os.IsNotExist(err) {
		t.Errorf("CauseUnlessCredential() = %v, want it to report a missing file", err)
	}
}

func TestCauseWithoutURL(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:1/?token=ZFAKESECRET", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := new(http.Client).Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("the request with a canceled context succeeded")
	}
	if got := CauseWithoutURL(err); fmt.Sprint(got) != context.Canceled.Error() || !errors.Is(got, context.Canceled) {
		t.Errorf("CauseWithoutURL() = %v, want context.Canceled", got)
	}
	badTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "http://host:bad/?token=ZFAKESECRET")
		w.WriteHeader(http.StatusFound)
	}))
	defer badTarget.Close()
	req, err = http.NewRequestWithContext(t.Context(), http.MethodGet, badTarget.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = new(http.Client).Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("the request with a redirect target that does not parse succeeded")
	}
	if got := CauseWithoutURL(err); fmt.Sprint(got) != "failed to parse Location header" {
		t.Errorf("CauseWithoutURL() = %v, want the reason without the redirect target", got)
	}
	if got := CauseWithoutURL(fs.ErrExist); !errors.Is(got, fs.ErrExist) {
		t.Errorf("CauseWithoutURL() = %v, want the error unchanged", got)
	}
}
