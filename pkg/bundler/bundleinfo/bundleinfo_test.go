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

package bundleinfo_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	stderrors "errors"

	"golang.org/x/sys/unix"

	"aicr.run/pkg/bundler/bundleinfo"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/header"
)

func sample() *bundleinfo.BundleInfo {
	// The one pointer field this fixture would otherwise leave nil. Nil, it is
	// never serialized by any test, so nothing would catch a yaml-tag or
	// omitempty change to it.
	tolerationSeconds := int64(300)

	return &bundleinfo.BundleInfo{
		APIVersion: header.StableGroupVersion,
		Kind:       string(header.KindBundleInfo),
		Metadata:   bundleinfo.Metadata{Version: "v0.24.1"},
		Build: bundleinfo.Build{
			Deployer: "argocd",
			Recipe: bundleinfo.Recipe{
				Path:    "recipe.yaml",
				Digest:  "sha256:3b1f8c2ad9e7546102bb8f4c7d0e9a1358cc4f6b2e8d70a94f1c5b3e6d820947",
				Version: "v0.22.0",
			},
			Settings: bundleinfo.Settings{
				Checksums:  true,
				Attested:   true,
				Components: []string{"cert-manager", "nfd"},
				RepoURL:    "https://github.com/my-org/gitops.git",
				NodeScheduling: &bundleinfo.NodeScheduling{
					System: &bundleinfo.Scheduling{
						// Multiple keys: single-key maps cannot detect sort loss.
						Selector: map[string]string{
							"zzz-last":  "true",
							"aaa-first": "true",
							"mmm-mid":   "true",
						},
						Tolerations: []bundleinfo.Toleration{
							{Key: "nvidia.com/aicr-system", Operator: "Exists", Effect: "NoSchedule"},
							{Key: "node.kubernetes.io/not-ready", Operator: "Exists",
								Effect: "NoExecute", TolerationSeconds: &tolerationSeconds},
						},
					},
				},
			},
		},
		Layout: bundleinfo.Layout{
			Entrypoint: "app-of-apps.yaml",
			Releases: []bundleinfo.Release{
				{Name: "cert-manager", Component: "cert-manager", Namespace: "cert-manager",
					Path: "001-cert-manager", Manifest: "001-cert-manager/application.yaml"},
				{Name: "nfd", Component: "nfd", Namespace: "node-feature-discovery",
					Path: "002-nfd", Manifest: "002-nfd/application.yaml"},
			},
		},
	}
}

// TestWriteReadRoundTrip compares the whole record, not a chosen few fields.
// Every optional field carries omitempty and several are maps, slices or
// pointers whose serialization a spot check cannot reach, so a tag or
// omitempty change on one of them shows up only as a whole-struct difference.
//
// want is a second sample() rather than the value handed to Write: Write
// stamps APIVersion and Kind in place, so reusing that value would make those
// two fields agree by construction.
func TestWriteReadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := sample()
	if _, err := bundleinfo.Write(context.Background(), dir, sample()); err != nil {
		t.Fatalf("Write: %v", err)
	}

	got, err := bundleinfo.Read(context.Background(), dir)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		raw, readErr := os.ReadFile(filepath.Join(dir, bundleinfo.FileName))
		if readErr != nil {
			t.Fatalf("read back %s: %v", bundleinfo.FileName, readErr)
		}
		t.Errorf("round trip changed the record;\non disk:\n%s\ngot:  %+v\nwant: %+v", raw, got, want)
	}

	if len(got.Layout.Releases) != 2 {
		t.Fatalf("releases = %d, want 2", len(got.Layout.Releases))
	}
	// Order is normative: sequence carries deployment order, so a reader
	// must see the same order the writer emitted. DeepEqual already covers
	// it; this names the failure when it is the order that broke.
	if got.Layout.Releases[0].Name != "cert-manager" || got.Layout.Releases[1].Name != "nfd" {
		t.Errorf("release order = [%s %s], want [cert-manager nfd]",
			got.Layout.Releases[0].Name, got.Layout.Releases[1].Name)
	}
}

func TestWriteIsDeterministic(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	if _, err := bundleinfo.Write(context.Background(), first, sample()); err != nil {
		t.Fatalf("Write first: %v", err)
	}
	if _, err := bundleinfo.Write(context.Background(), second, sample()); err != nil {
		t.Fatalf("Write second: %v", err)
	}

	a, err := os.ReadFile(filepath.Join(first, bundleinfo.FileName))
	if err != nil {
		t.Fatalf("read first: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(second, bundleinfo.FileName))
	if err != nil {
		t.Fatalf("read second: %v", err)
	}
	if string(a) != string(b) {
		t.Errorf("bundle-info.yaml is not byte-stable across runs;\nfirst:\n%s\nsecond:\n%s", a, b)
	}
}

// TestWriteRejectsEscapingPaths guards the constraint that no path escaping
// the bundle directory ever reaches bundle-info.yaml: downstream readers
// resolve emitted paths with filepath.Join(outDir, path), which returns an
// absolute right-hand argument unchanged and Cleans a leading "../" away, so
// either shape would silently resolve outside outDir.
func TestWriteRejectsEscapingPaths(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*bundleinfo.BundleInfo)
	}{
		{
			name: "absolute entrypoint",
			mutate: func(info *bundleinfo.BundleInfo) {
				info.Layout.Entrypoint = "/etc/passwd"
			},
		},
		{
			name: "absolute release path",
			mutate: func(info *bundleinfo.BundleInfo) {
				info.Layout.Releases[0].Path = "/etc/passwd"
			},
		},
		{
			name: "parent-traversal entrypoint",
			mutate: func(info *bundleinfo.BundleInfo) {
				info.Layout.Entrypoint = "../../../etc/passwd"
			},
		},
		{
			name: "parent-traversal release path",
			mutate: func(info *bundleinfo.BundleInfo) {
				info.Layout.Releases[0].Path = "../../../etc"
			},
		},
		{
			name: "parent-traversal release manifest",
			mutate: func(info *bundleinfo.BundleInfo) {
				info.Layout.Releases[0].Manifest = "001-cert-manager/../../../etc/passwd"
			},
		},
		{
			name: "parent-traversal recipe path",
			mutate: func(info *bundleinfo.BundleInfo) {
				info.Build.Recipe.Path = "../recipe.yaml"
			},
		},
		{
			// layout.provenance is populated only by a run that vendors
			// charts, which needs upstream chart bytes and so has no
			// unit-test coverage on the producing side.
			name: "parent-traversal provenance path",
			mutate: func(info *bundleinfo.BundleInfo) {
				info.Layout.Provenance = "../provenance.yaml"
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := sample()
			tt.mutate(info)
			_, err := bundleinfo.Write(context.Background(), t.TempDir(), info)
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
				t.Errorf("error = %v, want code %s", err, errors.ErrCodeInvalidRequest)
			}
			// Write rejects a malformed record for several reasons under this
			// one code, so the code alone would let a case pass on a rejection
			// it never meant to trigger.
			if !strings.Contains(err.Error(), relativePathErr) {
				t.Errorf("error = %v, want it to name %q", err, relativePathErr)
			}
		})
	}
}

// relativePathErr is the fragment validateRelativePaths puts in its message.
// A path case asserts on it because ErrCodeInvalidRequest is shared with the
// required-field, size and filesystem-entry rejections, so the code alone
// cannot say which check fired.
const relativePathErr = "relative path"

// TestWriteRejectsNilInfo covers the nil guard, which runs before Write
// stamps APIVersion and Kind onto the record. Without it that stamp
// dereferences the nil pointer and the process panics.
func TestWriteRejectsNilInfo(t *testing.T) {
	_, err := bundleinfo.Write(context.Background(), t.TempDir(), nil)
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Errorf("error = %v, want code %s", err, errors.ErrCodeInvalidRequest)
	}
}

// TestWriteRejectsIncompleteRecord guards the gap Write otherwise leaves
// open: Write is exported, so without this check an external caller could
// persist a record missing a required field, and Read — which runs this same
// check — would then reject exactly what Write had just produced.
func TestWriteRejectsIncompleteRecord(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*bundleinfo.BundleInfo)
	}{
		{
			name: "empty deployer",
			mutate: func(info *bundleinfo.BundleInfo) {
				info.Build.Deployer = ""
			},
		},
		{
			name: "empty recipe path",
			mutate: func(info *bundleinfo.BundleInfo) {
				info.Build.Recipe.Path = ""
			},
		},
		{
			name: "empty recipe digest",
			mutate: func(info *bundleinfo.BundleInfo) {
				info.Build.Recipe.Digest = ""
			},
		},
		{
			name: "empty entrypoint",
			mutate: func(info *bundleinfo.BundleInfo) {
				info.Layout.Entrypoint = ""
			},
		},
		{
			name: "release without a name",
			mutate: func(info *bundleinfo.BundleInfo) {
				info.Layout.Releases[0].Name = ""
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := sample()
			tt.mutate(info)
			_, err := bundleinfo.Write(context.Background(), t.TempDir(), info)
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
				t.Errorf("error = %v, want code %s", err, errors.ErrCodeInvalidRequest)
			}
		})
	}
}

// TestReadRejectsOversizeFile guards the defaults.MaxBundleInfoBytes cap.
// The oversize content is generated in memory rather than committed as a
// fixture.
func TestReadRejectsOversizeFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, bundleinfo.FileName)
	oversize := bytes.Repeat([]byte("a"), int(defaults.MaxBundleInfoBytes+1))
	if err := os.WriteFile(path, oversize, 0600); err != nil {
		t.Fatalf("seed: %v", err)
	}

	_, err := bundleinfo.Read(context.Background(), dir)
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Errorf("error = %v, want code %s", err, errors.ErrCodeInvalidRequest)
	}
}

// TestReadRejectsNonRegularFile guards the filesystem entry Read opens, which
// is a separate question from the paths inside the document.
//
// validateRelativePaths inspects decoded fields, and deployer.SafeJoin is
// purely lexical over the constant FileName — neither ever stats the entry. A
// bundle that arrived from an OCI registry or a GitOps clone can therefore
// carry a bundle-info.yaml that is a symlink to anywhere the process can
// reach, and a following open would feed up to MaxBundleInfoBytes of it to the
// YAML decoder.
func TestReadRejectsNonRegularFile(t *testing.T) {
	tests := []struct {
		name  string
		plant func(t *testing.T, path string)
	}{
		{
			name: "symlink to a file outside the bundle",
			plant: func(t *testing.T, path string) {
				t.Helper()
				// The target parses as a valid record on purpose. A target the
				// decoder would reject anyway makes this pass whether or not
				// the link was followed, which is the wrong reason.
				outside := filepath.Join(t.TempDir(), "elsewhere.yaml")
				if err := os.WriteFile(outside, []byte(completeRecord()), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, path); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "fifo",
			plant: func(t *testing.T, path string) {
				t.Helper()
				if err := unix.Mkfifo(path, 0600); err != nil {
					t.Skipf("FIFO unsupported: %v", err)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			tt.plant(t, filepath.Join(dir, bundleinfo.FileName))

			_, err := bundleinfo.Read(context.Background(), dir)
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
				t.Errorf("error = %v, want code %s", err, errors.ErrCodeInvalidRequest)
			}
		})
	}
}

func TestReadFailsClosed(t *testing.T) {
	tests := []struct {
		name    string
		content string // empty means: write no file at all
		code    errors.ErrorCode
		wantMsg string // optional: substring naming which check must have fired
	}{
		{
			name: "missing file",
			code: errors.ErrCodeNotFound,
		},
		{
			name:    "unknown apiVersion",
			content: "apiVersion: aicr.run/v1alpha1\nkind: BundleInfo\n",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// BundleInfo shipped at the ADR-022 stable target with no alpha
			// predecessor, so this names a document that never legitimately
			// existed. Retired outright at N+2, but keep the case: the
			// BundleInfo-specific predicate is what has always rejected it,
			// and collapsing it into the generic one would go unnoticed now
			// that the two accept the same set.
			name:    "retired alpha apiVersion",
			content: "apiVersion: " + header.RetiredGroupVersionV1Alpha2 + "\nkind: BundleInfo\n",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name:    "wrong kind",
			content: "apiVersion: " + header.StableGroupVersion + "\nkind: RecipeResult\n",
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "unknown field",
			content: "apiVersion: " + header.StableGroupVersion + "\nkind: BundleInfo\n" +
				"somethingNobodyDeclared: true\n",
			code: errors.ErrCodeInvalidRequest,
		},
		{
			// The record on this side arrived from an OCI registry or a
			// GitOps clone, so a path that resolves outside the bundle has to
			// fail here — Write's guard never saw this file.
			//
			// recordWithLayout supplies the build block on purpose:
			// validateRequiredFields runs ahead of validateRelativePaths, so
			// a header-only document is rejected for a missing field and
			// never reaches the path check at all.
			name: "parent-traversal release path",
			content: recordWithLayout("layout:\n  entrypoint: deploy.sh\n  releases:\n" +
				"    - name: cert-manager\n      component: cert-manager\n" +
				"      path: ../../../etc\n"),
			code:    errors.ErrCodeInvalidRequest,
			wantMsg: relativePathErr,
		},
		{
			name:    "absolute entrypoint",
			content: recordWithLayout("layout:\n  entrypoint: /etc/passwd\n"),
			code:    errors.ErrCodeInvalidRequest,
			wantMsg: relativePathErr,
		},
		{
			// The read half of the layout.provenance branch. Populating it
			// takes a run that vendors charts, which needs upstream chart
			// bytes, so no test reaches this field through a real bundle.
			name: "parent-traversal provenance path",
			content: recordWithLayout("layout:\n  entrypoint: deploy.sh\n" +
				"  provenance: ../../../etc/passwd\n"),
			code:    errors.ErrCodeInvalidRequest,
			wantMsg: relativePathErr,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.content != "" {
				path := filepath.Join(dir, bundleinfo.FileName)
				if err := os.WriteFile(path, []byte(tt.content), 0600); err != nil {
					t.Fatalf("seed: %v", err)
				}
			}
			_, err := bundleinfo.Read(context.Background(), dir)
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			if errorstest.ReportedCode(err) != tt.code {
				t.Errorf("error = %v, want code %s", err, tt.code)
			}
			if tt.wantMsg != "" && !strings.Contains(err.Error(), tt.wantMsg) {
				t.Errorf("error = %v, want it to name %q", err, tt.wantMsg)
			}
		})
	}
}

// completeRecord is the smallest document Read must accept: every
// non-optional semantic field set, and no releases. A bundle whose recipe
// resolved to no components emits exactly this, so an empty release list is
// a legitimate record rather than a truncated one.
func completeRecord() string {
	return recordWithLayout("layout:\n  entrypoint: deploy.sh\n")
}

// recordWithLayout returns completeRecord's header and build block followed by
// the caller's layout block, so a case that targets a check running after
// validateRequiredFields can still satisfy it.
func recordWithLayout(layout string) string {
	return "apiVersion: " + header.StableGroupVersion + "\nkind: BundleInfo\n" +
		"build:\n  deployer: helm\n  recipe:\n    path: recipe.yaml\n" +
		"    digest: sha256:3b1f8c2ad9e7546102bb8f4c7d0e9a1358cc4f6b2e8d70a94f1c5b3e6d820947\n" +
		layout
}

// TestReadRejectsIncompleteRecord covers the half of "fails closed" that the
// kind, apiVersion and path checks leave open: a document that clears all
// three and still says nothing. Every field below is required by its struct
// tag, so a record missing one did not come from Write — it was hand-written
// or truncated in transit, and the file Read parses arrived from an OCI
// registry or a GitOps clone.
func TestReadRejectsIncompleteRecord(t *testing.T) {
	const header0 = "apiVersion: " + header.StableGroupVersion + "\nkind: BundleInfo\n"
	const recipeFields = "  recipe:\n    path: recipe.yaml\n" +
		"    digest: sha256:3b1f8c2ad9e7546102bb8f4c7d0e9a1358cc4f6b2e8d70a94f1c5b3e6d820947\n"

	tests := []struct {
		name    string
		content string
		wantErr string // substring naming the offending field
	}{
		{
			name:    "header only",
			content: header0,
			wantErr: "build.deployer",
		},
		{
			name: "missing deployer",
			content: header0 + "build:\n" + recipeFields +
				"layout:\n  entrypoint: deploy.sh\n",
			wantErr: "build.deployer",
		},
		{
			name: "deployer outside the accepted set",
			content: header0 + "build:\n  deployer: kustomize\n" + recipeFields +
				"layout:\n  entrypoint: deploy.sh\n",
			wantErr: "build.deployer",
		},
		{
			name: "missing recipe path",
			content: header0 + "build:\n  deployer: helm\n  recipe:\n" +
				"    digest: sha256:3b1f8c2ad9e7546102bb8f4c7d0e9a1358cc4f6b2e8d70a94f1c5b3e6d820947\n" +
				"layout:\n  entrypoint: deploy.sh\n",
			wantErr: "build.recipe.path",
		},
		{
			name: "missing recipe digest",
			content: header0 + "build:\n  deployer: helm\n  recipe:\n    path: recipe.yaml\n" +
				"layout:\n  entrypoint: deploy.sh\n",
			wantErr: "build.recipe.digest",
		},
		{
			name:    "missing entrypoint",
			content: header0 + "build:\n  deployer: helm\n" + recipeFields,
			wantErr: "layout.entrypoint",
		},
		{
			name: "release without a name",
			content: header0 + "build:\n  deployer: helm\n" + recipeFields +
				"layout:\n  entrypoint: deploy.sh\n  releases:\n" +
				"    - component: cert-manager\n      path: 001-cert-manager\n",
			wantErr: "layout.releases[0].name",
		},
		{
			name: "release without a component",
			content: header0 + "build:\n  deployer: helm\n" + recipeFields +
				"layout:\n  entrypoint: deploy.sh\n  releases:\n" +
				"    - name: cert-manager\n      path: 001-cert-manager\n",
			wantErr: "layout.releases[0].component",
		},
		{
			name: "release without a path",
			content: header0 + "build:\n  deployer: helm\n" + recipeFields +
				"layout:\n  entrypoint: deploy.sh\n  releases:\n" +
				"    - name: cert-manager\n      component: cert-manager\n",
			wantErr: "layout.releases[0].path",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, bundleinfo.FileName),
				[]byte(tt.content), 0600); err != nil {
				t.Fatalf("seed: %v", err)
			}
			_, err := bundleinfo.Read(context.Background(), dir)
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
				t.Errorf("error = %v, want code %s", err, errors.ErrCodeInvalidRequest)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %v, want it to name %q", err, tt.wantErr)
			}
		})
	}
}

// TestReadAcceptsCompleteRecord is the positive half of the rejection table:
// a record with every required field and no releases must still round-trip,
// so the new gate cannot be satisfied by rejecting everything.
func TestReadAcceptsCompleteRecord(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, bundleinfo.FileName),
		[]byte(completeRecord()), 0600); err != nil {
		t.Fatalf("seed: %v", err)
	}

	info, err := bundleinfo.Read(context.Background(), dir)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if info.Build.Deployer != "helm" {
		t.Errorf("deployer = %q, want helm", info.Build.Deployer)
	}
	if len(info.Layout.Releases) != 0 {
		t.Errorf("releases = %d, want 0", len(info.Layout.Releases))
	}
}

// TestReadRejectsTrailingDocument guards the untrusted read path against
// content that rides after the first YAML document: yaml.Decoder.Decode
// consumes only one document per call, so a second one would pass every
// check in Read unseen while a different YAML consumer, or a human opening
// the file, could still act on it.
//
// The single-document case pins the boundary empirically rather than by
// assumption: completeRecord ends in a plain trailing newline (what Write
// itself produces), which the decoder reports as io.EOF on the second
// Decode. A bare trailing "---" with nothing meaningful after it does not —
// the decoder reports a clean decode of a nil document — so it is rejected
// same as a populated second document, per Read's fail-closed contract.
func TestReadRejectsTrailingDocument(t *testing.T) {
	tests := []struct {
		name    string
		content string
		wantErr bool
	}{
		{
			name:    "single document, trailing newline only",
			content: completeRecord(),
			wantErr: false,
		},
		{
			name:    "second document with content",
			content: completeRecord() + "---\nextra: true\n",
			wantErr: true,
		},
		{
			name:    "trailing document separator with nothing after",
			content: completeRecord() + "---\n",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, bundleinfo.FileName),
				[]byte(tt.content), 0600); err != nil {
				t.Fatalf("seed: %v", err)
			}

			_, err := bundleinfo.Read(context.Background(), dir)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("Read: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
				t.Errorf("error = %v, want code %s", err, errors.ErrCodeInvalidRequest)
			}
		})
	}
}

// TestWriteRefusesSymlinkedTarget covers the window ValidateOutputRoot cannot
// close: it rejects a symlinked bundle-info.yaml at preflight, but anything
// with write access to the output directory can plant one between that check
// and the write. os.WriteFile follows the final symlink and truncates its
// target (CWE-59), so the open itself has to refuse.
func TestWriteRefusesSymlinkedTarget(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "victim.yaml")
	const original = "do not truncate me\n"
	if err := os.WriteFile(target, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, bundleinfo.FileName)); err != nil {
		t.Fatal(err)
	}

	_, err := bundleinfo.Write(context.Background(), dir, sample())
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Errorf("error = %v, want code %s", err, errors.ErrCodeInvalidRequest)
	}

	got, readErr := os.ReadFile(target) //nolint:gosec // test-local temp path
	if readErr != nil {
		t.Fatalf("read symlink target: %v", readErr)
	}
	if string(got) != original {
		t.Errorf("symlink target was written through: content = %q, want %q", got, original)
	}
}

// TestContextErrorsAreCodedByCause pins cancellation to ErrCodeCanceled and
// only a deadline to ErrCodeTimeout. Collapsing both onto the timeout code
// makes a deliberate Ctrl-C look retryable: errors.IsTransient reports true
// for a timeout and false for a cancellation.
func TestContextErrorsAreCodedByCause(t *testing.T) {
	canceled := func() context.Context {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx
	}
	expired := func() context.Context {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Hour))
		t.Cleanup(cancel)
		return ctx
	}

	tests := []struct {
		name     string
		ctx      context.Context
		call     func(context.Context, string) error
		wantCode errors.ErrorCode
		wantErr  error
	}{
		{
			name: "write canceled",
			ctx:  canceled(),
			call: func(ctx context.Context, dir string) error {
				_, err := bundleinfo.Write(ctx, dir, sample())
				return err
			},
			wantCode: errors.ErrCodeCanceled,
			wantErr:  context.Canceled,
		},
		{
			name: "write deadline exceeded",
			ctx:  expired(),
			call: func(ctx context.Context, dir string) error {
				_, err := bundleinfo.Write(ctx, dir, sample())
				return err
			},
			wantCode: errors.ErrCodeTimeout,
			wantErr:  context.DeadlineExceeded,
		},
		{
			name: "read canceled",
			ctx:  canceled(),
			call: func(ctx context.Context, dir string) error {
				_, err := bundleinfo.Read(ctx, dir)
				return err
			},
			wantCode: errors.ErrCodeCanceled,
			wantErr:  context.Canceled,
		},
		{
			name: "read deadline exceeded",
			ctx:  expired(),
			call: func(ctx context.Context, dir string) error {
				_, err := bundleinfo.Read(ctx, dir)
				return err
			},
			wantCode: errors.ErrCodeTimeout,
			wantErr:  context.DeadlineExceeded,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.call(tt.ctx, t.TempDir())
			if err == nil {
				t.Fatal("expected an error, got nil")
			}
			if errorstest.ReportedCode(err) != tt.wantCode {
				t.Errorf("error = %v, want code %s", err, tt.wantCode)
			}
			if !stderrors.Is(err, tt.wantErr) {
				t.Errorf("error = %v, want the original %v preserved as the cause", err, tt.wantErr)
			}
		})
	}
}

// TestWriteRejectsOversizeRecord keeps Write from producing a file Read
// refuses: without the check the bundle ships, checksums cover the oversize
// record, and the failure surfaces only when a consumer tries to read it.
func TestWriteRejectsOversizeRecord(t *testing.T) {
	info := sample()
	filler := strings.Repeat("c", 1024)
	for len(info.Build.Settings.Components)*len(filler) <= int(defaults.MaxBundleInfoBytes) {
		info.Build.Settings.Components = append(info.Build.Settings.Components, filler)
	}

	_, err := bundleinfo.Write(context.Background(), t.TempDir(), info)
	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Errorf("error = %v, want code %s", err, errors.ErrCodeInvalidRequest)
	}
}

// TestSettingsKeysAreAllowlisted is the gate that makes the "already
// observable in the bundle" admission rule enforceable instead of
// remembered. A new Config accessor wired into Settings fails here until
// someone reviews whether its effect is visible in the bundle at all.
func TestSettingsKeysAreAllowlisted(t *testing.T) {
	allowed := map[string]bool{
		"checksums": true, "attested": true, "vendorCharts": true,
		"readinessHooks": true, "serial": true, "components": true,
		"repoURL": true, "targetRevision": true, "appName": true,
		"storageClass": true, "sharedStorageClass": true, "nodeScheduling": true,
	}

	typ := reflect.TypeOf(bundleinfo.Settings{})
	for i := range typ.NumField() {
		tag := typ.Field(i).Tag.Get("yaml")
		key, _, _ := strings.Cut(tag, ",")
		if !allowed[key] {
			t.Errorf("Settings has undeclared key %q. bundle-info.yaml is pushed to "+
				"registries and committed to GitOps repos: a setting belongs here only "+
				"when its effect is ALREADY observable in the bundle's own files. "+
				"Endpoints, credentials and security posture are excluded. If this key "+
				"passes that test, add it to the allowlist and say why in the PR.", key)
		}
		delete(allowed, key)
	}
	for key := range allowed {
		t.Errorf("allowlist declares %q but Settings has no such field; remove the stale entry", key)
	}
}

// TestReadAcceptsWarnings is the readers-first half of #3223: a record that
// carries warnings must read back intact, so a later release can write them
// without this one rejecting the bundle. The strict decoder fails on any
// field the type does not declare, which is the failure this guards against.
func TestReadAcceptsWarnings(t *testing.T) {
	withWarnings := func() *bundleinfo.BundleInfo {
		info := sample()
		info.Warnings = []bundleinfo.Warning{
			{Code: "STORAGE_CLASS_UNRESOLVED", Component: "nvsentinel", Message: "no default StorageClass to resolve"},
			{Code: "DRA_EVICTION_UNVERIFIED", Message: "cannot verify DRA eviction coordination"},
		}
		return info
	}

	dir := t.TempDir()
	if _, err := bundleinfo.Write(context.Background(), dir, withWarnings()); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := bundleinfo.Read(context.Background(), dir)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !reflect.DeepEqual(got.Warnings, withWarnings().Warnings) {
		t.Errorf("Warnings = %+v, want %+v", got.Warnings, withWarnings().Warnings)
	}

	// The case that matters across releases: a record a later writer
	// produced, read by this binary's strict decoder. Appended by hand so it
	// does not depend on this binary's own writer emitting the field.
	t.Run("record written elsewhere", func(t *testing.T) {
		dir := t.TempDir()
		if _, err := bundleinfo.Write(context.Background(), dir, sample()); err != nil {
			t.Fatalf("Write: %v", err)
		}
		path := filepath.Join(dir, bundleinfo.FileName)
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		raw = append(raw, []byte("warnings:\n  - code: STORAGE_CLASS_UNRESOLVED\n    component: nvsentinel\n    message: no default StorageClass to resolve\n")...)
		if writeErr := os.WriteFile(path, raw, 0o600); writeErr != nil {
			t.Fatalf("WriteFile: %v", writeErr)
		}
		got, err := bundleinfo.Read(context.Background(), dir)
		if err != nil {
			t.Fatalf("Read() error = %v; this binary must accept a record that carries warnings", err)
		}
		want := []bundleinfo.Warning{{Code: "STORAGE_CLASS_UNRESOLVED", Component: "nvsentinel", Message: "no default StorageClass to resolve"}}
		if !reflect.DeepEqual(got.Warnings, want) {
			t.Errorf("Warnings = %+v, want %+v", got.Warnings, want)
		}
	})
}

// TestReadRejectsWarningShapeDrift pins the two ways a record can disagree
// with this release's Warning: a key the type does not declare, which the
// strict decoder refuses, and a bad entry after a good one, which must be
// reported at its own index.
func TestReadRejectsWarningShapeDrift(t *testing.T) {
	tests := []struct {
		name     string
		warnings string
		wantErr  string
	}{
		{
			name:     "unknown key in a warning",
			warnings: "warnings:\n  - code: STORAGE_CLASS_UNRESOLVED\n    message: m\n    severity: high\n",
			wantErr:  "failed to parse bundle info",
		},
		{
			name:     "bad entry after a good one",
			warnings: "warnings:\n  - code: STORAGE_CLASS_UNRESOLVED\n    message: m\n  - code: bad\n    message: m\n",
			wantErr:  "warnings[1].code",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if _, err := bundleinfo.Write(context.Background(), dir, sample()); err != nil {
				t.Fatalf("Write: %v", err)
			}
			path := filepath.Join(dir, bundleinfo.FileName)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			if writeErr := os.WriteFile(path, append(raw, []byte(tt.warnings)...), 0o600); writeErr != nil {
				t.Fatalf("WriteFile: %v", writeErr)
			}
			_, err = bundleinfo.Read(context.Background(), dir)
			if err == nil {
				t.Fatal("Read() error = nil, want the record rejected")
			}
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Read() error = %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

// TestWarningsAreValidated pins the shape a warning must have on both sides:
// a stable UPPER_SNAKE code automation can key on, and a message for people.
func TestWarningsAreValidated(t *testing.T) {
	tests := []struct {
		name    string
		warning bundleinfo.Warning
		wantErr string
	}{
		{name: "empty code", warning: bundleinfo.Warning{Message: "m"}, wantErr: "warnings[0].code"},
		{name: "lowercase code", warning: bundleinfo.Warning{Code: "storage_class", Message: "m"}, wantErr: "warnings[0].code"},
		{name: "code with a space", warning: bundleinfo.Warning{Code: "STORAGE CLASS", Message: "m"}, wantErr: "warnings[0].code"},
		{name: "code with a trailing underscore", warning: bundleinfo.Warning{Code: "STORAGE_", Message: "m"}, wantErr: "warnings[0].code"},
		{name: "code with a trailing newline", warning: bundleinfo.Warning{Code: "STORAGE\n", Message: "m"}, wantErr: "warnings[0].code"},
		{name: "code with a non-ASCII letter", warning: bundleinfo.Warning{Code: "STOR\u0410GE", Message: "m"}, wantErr: "warnings[0].code"},
		{name: "empty message", warning: bundleinfo.Warning{Code: "STORAGE_CLASS_UNRESOLVED"}, wantErr: "warnings[0].message"},
		{name: "whitespace-only message", warning: bundleinfo.Warning{Code: "STORAGE_CLASS_UNRESOLVED", Message: "  "}, wantErr: "warnings[0].message"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := sample()
			info.Warnings = []bundleinfo.Warning{tt.warning}

			_, err := bundleinfo.Write(context.Background(), t.TempDir(), info)
			if err == nil {
				t.Fatal("Write() error = nil, want the malformed warning rejected")
			}
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Write() error = %v, want it to name %s", err, tt.wantErr)
			}

			// Read must refuse the same record when it arrives from elsewhere,
			// so write it by hand past Write's own check.
			dir := t.TempDir()
			valid := sample()
			if _, writeErr := bundleinfo.Write(context.Background(), dir, valid); writeErr != nil {
				t.Fatalf("Write(valid): %v", writeErr)
			}
			path := filepath.Join(dir, bundleinfo.FileName)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			raw = append(raw, []byte("warnings:\n  - code: \""+tt.warning.Code+"\"\n    message: \""+tt.warning.Message+"\"\n")...)
			if writeErr := os.WriteFile(path, raw, 0o600); writeErr != nil {
				t.Fatalf("WriteFile: %v", writeErr)
			}
			_, err = bundleinfo.Read(context.Background(), dir)
			if err == nil {
				t.Fatal("Read() error = nil, want the malformed warning rejected")
			}
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Read() error = %v, want it to name %s", err, tt.wantErr)
			}
		})
	}
}

// ReadFile confines a read of a bundle's content as Read confines the record:
// a bundle from an OCI registry or a GitOps clone can carry a symlink or a
// FIFO where a file is expected.
func TestReadFileIsConfinedToTheBundle(t *testing.T) {
	const rel = "010-release/templates/manifest.yaml"
	plantFile := func(t *testing.T, path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name    string
		rel     string
		plant   func(t *testing.T, dir string)
		want    string
		exists  bool
		wantErr bool
	}{
		{
			name:   "a regular file",
			rel:    rel,
			plant:  func(t *testing.T, dir string) { plantFile(t, filepath.Join(dir, rel), "kind: ConfigMap\n") },
			want:   "kind: ConfigMap\n",
			exists: true,
		},
		{
			name:  "no such file",
			rel:   rel,
			plant: func(*testing.T, string) {},
		},
		{
			name: "a symlink to a file outside the bundle",
			rel:  rel,
			plant: func(t *testing.T, dir string) {
				outside := filepath.Join(t.TempDir(), "elsewhere.yaml")
				plantFile(t, outside, "kind: Secret\n")
				if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(dir, rel)); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: true,
		},
		{
			name: "a release directory that is a symlink",
			rel:  rel,
			plant: func(t *testing.T, dir string) {
				outside := t.TempDir()
				plantFile(t, filepath.Join(outside, "templates", "manifest.yaml"), "kind: Secret\n")
				if err := os.Symlink(outside, filepath.Join(dir, "010-release")); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: true,
		},
		{
			name: "a fifo",
			rel:  rel,
			plant: func(t *testing.T, dir string) {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := unix.Mkfifo(filepath.Join(dir, rel), 0o600); err != nil {
					t.Skipf("FIFO unsupported: %v", err)
				}
			},
			wantErr: true,
		},
		{
			name:    "a path that leaves the bundle",
			rel:     "../outside.yaml",
			plant:   func(*testing.T, string) {},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			tt.plant(t, dir)
			data, exists, err := bundleinfo.ReadFile(dir, tt.rel)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ReadFile() error = %v, wantErr %v", err, tt.wantErr)
			}
			if exists != tt.exists || string(data) != tt.want {
				t.Errorf("ReadFile() = %q, %v; want %q, %v", data, exists, tt.want, tt.exists)
			}
		})
	}
}
