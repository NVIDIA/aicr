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

package imagefs

import (
	"archive/tar"
	stderrors "errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	ociregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestRead(t *testing.T) {
	srv := httptest.NewServer(ociregistry.New(ociregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	img, err := crane.Image(map[string][]byte{"opt/a.txt": []byte("a")})
	if err != nil {
		t.Fatal(err)
	}
	ref, err := name.ParseReference(host + "/op:1")
	if err != nil {
		t.Fatal(err)
	}
	if err = remote.Write(ref, img, remote.WithContext(t.Context())); err != nil {
		t.Fatal(err)
	}
	names := func(r io.Reader) ([]string, error) {
		var out []string
		tr := tar.NewReader(r)
		for {
			hdr, nextErr := tr.Next()
			if stderrors.Is(nextErr, io.EOF) {
				return out, nil
			}
			if nextErr != nil {
				return nil, nextErr
			}
			out = append(out, hdr.Name)
		}
	}

	got, err := Read(t.Context(), host+"/op:1", names)
	if err != nil {
		t.Fatalf("Read() error = %v", err)
	}
	if strings.Join(got, ",") != "opt/a.txt" {
		t.Errorf("Read() = %q, want [opt/a.txt]", got)
	}

	tests := []struct {
		name  string
		image string
		read  func(io.Reader) ([]string, error)
		code  errors.ErrorCode
	}{
		{"unknown tag", host + "/op:9", names, errors.ErrCodeUnavailable},
		{"malformed reference", "UPPER/Case:tag", names, errors.ErrCodeInvalidRequest},
		{"read error", host + "/op:1", func(io.Reader) ([]string, error) {
			return nil, errors.New(errors.ErrCodeConflict, "read failed")
		}, errors.ErrCodeConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Read(t.Context(), tt.image, tt.read)
			errorstest.WantReportedCode(t, err, tt.code)
		})
	}

	t.Run("lower layer fails after the upper layer", func(t *testing.T) {
		lower, err := crane.Layer(map[string][]byte{"opt/lower.txt": []byte("l")})
		if err != nil {
			t.Fatal(err)
		}
		upper, err := crane.Layer(map[string][]byte{"opt/upper.txt": []byte("u")})
		if err != nil {
			t.Fatal(err)
		}
		layered, err := mutate.AppendLayers(empty.Image, lower, upper)
		if err != nil {
			t.Fatal(err)
		}
		lowerDigest, err := lower.Digest()
		if err != nil {
			t.Fatal(err)
		}
		registry := ociregistry.New(ociregistry.Logger(log.New(io.Discard, "", 0)))
		failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/blobs/"+lowerDigest.String()) {
				http.Error(w, "blob unknown", http.StatusNotFound)
				return
			}
			registry.ServeHTTP(w, r)
		}))
		t.Cleanup(failing.Close)
		layeredRef, err := name.ParseReference(strings.TrimPrefix(failing.URL, "http://") + "/layered:1")
		if err != nil {
			t.Fatal(err)
		}
		if err = remote.Write(layeredRef, layered, remote.WithContext(t.Context())); err != nil {
			t.Fatal(err)
		}
		_, err = Read(t.Context(), layeredRef.String(), names)
		errorstest.WantReportedCode(t, err, errors.ErrCodeUnavailable)
	})
}
