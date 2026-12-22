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

package oci

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2/registry/remote/auth"

	apperrors "aicr.run/pkg/errors"

	"aicr.run/pkg/errors/errorstest"
)

func TestRemoteRecipeArtifactRepositoryUsesORASDockerCredentials(t *testing.T) {
	manifest := []byte(`{"schemaVersion":2}`)
	manifestDigest := digest.FromBytes(manifest)
	username := "registry-user"
	password := "registry-secret"
	wantAuthorization := "Basic " + base64.StdEncoding.EncodeToString(
		[]byte(username+":"+password))

	var authenticated atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != wantAuthorization {
			w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		authenticated.Store(true)
		w.Header().Set("Content-Type", ociv1.MediaTypeImageManifest)
		w.Header().Set("Docker-Content-Digest", manifestDigest.String())
		w.Header().Set("Content-Length", strconv.Itoa(len(manifest)))
		if request.Method != http.MethodHead {
			_, _ = w.Write(manifest)
		}
	}))
	defer server.Close()

	host := strings.TrimPrefix(server.URL, "http://")
	configDir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", configDir)
	authValue := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
	writeTestFile(t, filepath.Join(configDir, "config.json"), []byte(
		fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, host, authValue)))

	repository, err := newRemoteRecipeArtifactRepository(t.Context(), host+"/recipes")
	if err != nil {
		t.Fatalf("newRemoteRecipeArtifactRepository() error = %v", err)
	}
	defer repository.CloseIdleConnections()
	repository.(*remoteRecipeArtifactRepository).setPlainHTTP()
	descriptor, err := repository.Resolve(t.Context(), "v1")
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if descriptor.Digest != manifestDigest {
		t.Errorf("resolved digest = %s, want %s", descriptor.Digest, manifestDigest)
	}
	if !authenticated.Load() {
		t.Error("registry request never used the Docker credential")
	}
}

// TestRemoteRecipeArtifactRepositoryReferrersFromTagSchema covers a registry
// without the referrers API, such as GHCR. It answers the API with 404 and
// serves the referrers index under the sha256-<hex> tag only to a request that
// accepts an image index.
func TestRemoteRecipeArtifactRepositoryReferrersFromTagSchema(t *testing.T) {
	const artifactType = "application/vnd.dev.sigstore.bundle.v0.3+json"
	subject := ociv1.Descriptor{MediaType: ociv1.MediaTypeImageManifest,
		Digest: digest.FromString("catalog"), Size: 512}
	referrer := ociv1.Descriptor{MediaType: ociv1.MediaTypeImageManifest,
		Digest: digest.FromString("signature"), Size: 812, ArtifactType: artifactType}
	index, err := json.Marshal(ociv1.Index{Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociv1.MediaTypeImageIndex, Manifests: []ociv1.Descriptor{referrer}})
	if err != nil {
		t.Fatal(err)
	}
	notFound := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"errors":[{"code":"MANIFEST_UNKNOWN","message":"manifest unknown"}]}`))
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch {
		case request.URL.Path == "/v2/recipes/manifests/sha256-"+subject.Digest.Encoded() &&
			strings.Contains(request.Header.Get("Accept"), ociv1.MediaTypeImageIndex):
			w.Header().Set("Content-Type", ociv1.MediaTypeImageIndex)
			w.Header().Set("Docker-Content-Digest", digest.FromBytes(index).String())
			w.Header().Set("Content-Length", strconv.Itoa(len(index)))
			if request.Method != http.MethodHead {
				_, _ = w.Write(index)
			}
		default:
			notFound(w)
		}
	}))
	defer server.Close()

	t.Setenv("DOCKER_CONFIG", t.TempDir())
	repository, err := newRemoteRecipeArtifactRepository(t.Context(), strings.TrimPrefix(server.URL, "http://")+"/recipes")
	if err != nil {
		t.Fatalf("newRemoteRecipeArtifactRepository() error = %v", err)
	}
	defer repository.CloseIdleConnections()
	repository.(*remoteRecipeArtifactRepository).setPlainHTTP()

	var got []ociv1.Descriptor
	err = repository.Referrers(t.Context(), subject, artifactType, func(page []ociv1.Descriptor) error {
		got = append(got, page...)
		return nil
	})
	if err != nil {
		t.Fatalf("Referrers() error = %v", err)
	}
	if len(got) != 1 || got[0].Digest != referrer.Digest {
		t.Errorf("Referrers() = %v, want the one referrer in the tag-schema index", got)
	}
}

func TestRemoteRecipeArtifactRepositoryMissingDockerConfigUsesAnonymousAuth(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	repository, err := newRemoteRecipeArtifactRepository(
		t.Context(), "registry.example.test/aicr/recipes")
	if err != nil {
		t.Fatalf("newRemoteRecipeArtifactRepository() error = %v", err)
	}
	defer repository.CloseIdleConnections()

	remoteRepository := repository.(*remoteRecipeArtifactRepository)
	authClient := remoteRepository.repository.Client.(*auth.Client)
	credential, err := authClient.Credential(t.Context(), "registry.example.test")
	if err != nil {
		t.Fatalf("Credential() error = %v", err)
	}
	if credential != auth.EmptyCredential {
		t.Errorf("Credential() = %#v, want empty credential", credential)
	}
}

func TestRemoteRecipeArtifactRepositoryRejectsMalformedDockerConfig(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", configDir)
	writeTestFile(t, filepath.Join(configDir, "config.json"), []byte(`{"auths":`))

	_, err := newRemoteRecipeArtifactRepository(
		t.Context(), "registry.example.test/aicr/recipes")
	if errorstest.ReportedCode(err) != apperrors.ErrCodeInvalidRequest {
		t.Fatalf("newRemoteRecipeArtifactRepository() error = %v, want ErrCodeInvalidRequest", err)
	}
}

func TestRemoteRecipeArtifactRepositoryRejectsMalformedRegistryCredential(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", configDir)
	writeTestFile(t, filepath.Join(configDir, "config.json"), []byte(
		`{"auths":{"registry.example.test":{"auth":"not-base64"}}}`))

	repository, err := newRemoteRecipeArtifactRepository(
		t.Context(), "registry.example.test/aicr/recipes")
	if err != nil {
		t.Fatalf("newRemoteRecipeArtifactRepository() error = %v", err)
	}
	defer repository.CloseIdleConnections()

	remoteRepository := repository.(*remoteRecipeArtifactRepository)
	authClient := remoteRepository.repository.Client.(*auth.Client)
	_, err = authClient.Credential(t.Context(), "registry.example.test")
	if errorstest.ReportedCode(err) != apperrors.ErrCodeInvalidRequest {
		t.Fatalf("Credential() error = %v, want ErrCodeInvalidRequest", err)
	}
}
