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

package aicr

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"aicr.run/pkg/deprecation"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/logging/loggingtest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
	"gopkg.in/yaml.v3"
)

const otherCatalogDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"

// identityClients returns a Client over the embedded catalog, one over a
// standalone catalog, and one over that catalog with a file added.
func identityClients(t *testing.T) (embedded, standalone, edited *Client) {
	t.Helper()
	files := standaloneIdentityCatalog()
	open := func(source RecipeSourceOption) *Client {
		client, err := NewClientContext(t.Context(), WithRecipeSource(source))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
	standalone = open(ExternalFilesystemSource(providertest.WriteDir(t, files)))
	files["components/custom/extra.yaml"] = []byte("added: true\n")
	edited = open(ExternalFilesystemSource(providertest.WriteDir(t, files)))
	return open(EmbeddedSource()), standalone, edited
}

// resolvedForIdentity resolves a recipe from client and returns a copy the
// caller may edit.
func resolvedForIdentity(t *testing.T, client *Client) *recipe.RecipeResult {
	t.Helper()
	result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks"})
	if err != nil {
		t.Fatal(err)
	}
	if result.internal.Metadata.Catalog == nil {
		t.Fatal("resolved recipe records no catalog identity")
	}
	return result.internal.DeepCopy()
}

// identityLogLevels returns the level of every captured record, keyed by its
// message.
func identityLogLevels(t *testing.T, logs []byte) map[string]string {
	t.Helper()
	levels := map[string]string{}
	dec := json.NewDecoder(bytes.NewReader(logs))
	for dec.More() {
		var rec struct {
			Level string `json:"level"`
			Msg   string `json:"msg"`
		}
		if err := dec.Decode(&rec); err != nil {
			t.Fatalf("decoding captured log: %v", err)
		}
		levels[rec.Msg] = rec.Level
	}
	return levels
}

func TestRecipeCatalogIdentityCheck(t *testing.T) {
	embedded, standalone, edited := identityClients(t)
	const (
		mismatchMsg   = "recipe was resolved from a different catalog than the selected one; its values files and manifests are read from the selected catalog"
		revisedMsg    = "recipe was resolved from an embedded catalog with different contents, as after an aicr upgrade"
		unrecordedMsg = "recipe records no catalog identity, so it cannot be checked against the selected catalog"
	)

	tests := []struct {
		name      string
		resolver  *Client
		loader    *Client
		edit      func(*recipe.RecipeResult)
		wantMsg   string
		wantLevel string
		deprecate bool
	}{
		{name: "same standalone catalog", resolver: standalone, loader: standalone},
		{name: "same embedded catalog", resolver: embedded, loader: embedded},
		{
			name: "embedded catalog of another release", resolver: embedded, loader: embedded,
			edit:    func(r *recipe.RecipeResult) { r.Metadata.Catalog.Digest = otherCatalogDigest },
			wantMsg: revisedMsg, wantLevel: "INFO",
		},
		{
			name: "standalone catalog edited since", resolver: standalone, loader: edited,
			wantMsg: mismatchMsg, wantLevel: "WARN", deprecate: true,
		},
		{
			name: "layered recipe without its --data directory", resolver: embedded, loader: embedded,
			edit:    func(r *recipe.RecipeResult) { r.Metadata.Catalog.Mode = recipe.CatalogModeLayered },
			wantMsg: mismatchMsg, wantLevel: "WARN", deprecate: true,
		},
		{
			name: "no record, embedded catalog", resolver: embedded, loader: embedded,
			edit:    func(r *recipe.RecipeResult) { r.Metadata.Catalog = nil },
			wantMsg: unrecordedMsg, wantLevel: "WARN",
		},
		{
			name: "no record, standalone catalog", resolver: standalone, loader: standalone,
			edit:    func(r *recipe.RecipeResult) { r.Metadata.Catalog = nil },
			wantMsg: unrecordedMsg, wantLevel: "WARN",
		},
	}
	for _, tt := range tests {
		rec := resolvedForIdentity(t, tt.resolver)
		if tt.edit != nil {
			tt.edit(rec)
		}
		data, err := yaml.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "recipe.yaml")
		if err = os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		entries := map[string]func() (*RecipeResult, error){
			"LoadRecipe":  func() (*RecipeResult, error) { return tt.loader.LoadRecipe(t.Context(), path, "") },
			"AdoptRecipe": func() (*RecipeResult, error) { return tt.loader.AdoptRecipe(t.Context(), rec) },
		}
		for entry, call := range entries {
			t.Run(tt.name+"/"+entry, func(t *testing.T) {
				var notices []deprecation.Notice
				t.Cleanup(func() { warnDeprecation = deprecation.Warn })
				warnDeprecation = func(n deprecation.Notice) { notices = append(notices, n) }
				logs := loggingtest.CaptureJSON(t, slog.LevelInfo)
				tt.loader.unrecordedIdentityWarned.Store(false)

				result, callErr := call()
				if callErr != nil {
					t.Fatalf("%s = %v, want the recipe accepted through v1.x", entry, callErr)
				}
				levels := identityLogLevels(t, logs.Bytes())
				for _, msg := range []string{mismatchMsg, revisedMsg, unrecordedMsg} {
					if msg == tt.wantMsg {
						continue
					}
					if _, logged := levels[msg]; logged {
						t.Errorf("logged %q, want only %q", msg, tt.wantMsg)
					}
				}
				if tt.wantMsg != "" && levels[tt.wantMsg] != tt.wantLevel {
					t.Errorf("level of %q = %q, want %q; captured:\n%s", tt.wantMsg, levels[tt.wantMsg], tt.wantLevel, logs.Bytes())
				}
				if tt.wantMsg != "" {
					// The record names no recipe source: a URL can carry credentials.
					allowed := map[string]bool{
						"time": true, "level": true, "msg": true, "recordedMode": true,
						"recordedDigest": true, "selectedMode": true, "selectedDigest": true,
					}
					for key := range loggingtest.FindRecord(t, logs.Bytes(), tt.wantMsg) {
						if !allowed[key] {
							t.Errorf("log record carries attribute %q, want only catalog identities", key)
						}
					}
				}
				if tt.wantMsg == unrecordedMsg {
					if _, callErr = call(); callErr != nil {
						t.Fatal(callErr)
					}
					if count := bytes.Count(logs.Bytes(), []byte(unrecordedMsg)); count != 1 {
						t.Errorf("the no-record warning was logged %d times on one Client, want once", count)
					}
				}
				notice, deprecated := result.CatalogNotice()
				if deprecated != tt.deprecate || (deprecated && notice != catalogMismatchNotice) {
					t.Errorf("CatalogNotice() = %+v, %v; want deprecated %v", notice, deprecated, tt.deprecate)
				}
				if got := len(notices) == 1 && notices[0] == catalogMismatchNotice; got != tt.deprecate || (!tt.deprecate && len(notices) != 0) {
					t.Errorf("deprecation notices = %+v, want mismatch notice %v", notices, tt.deprecate)
				}
				if tt.wantMsg == "" {
					return
				}
				selected, err := tt.loader.dp.(interface {
					CatalogIdentity() (*recipe.CatalogIdentity, error)
				}).CatalogIdentity()
				if err != nil {
					t.Fatal(err)
				}
				want := map[string]any{"selectedDigest": selected.Digest}
				switch tt.wantMsg {
				case mismatchMsg:
					want["selectedMode"] = selected.Mode
					want["recordedMode"] = rec.Metadata.Catalog.Mode
					want["recordedDigest"] = rec.Metadata.Catalog.Digest
				case revisedMsg:
					want["recordedDigest"] = rec.Metadata.Catalog.Digest
				case unrecordedMsg:
					want["selectedMode"] = selected.Mode
				}
				record := loggingtest.FindRecord(t, logs.Bytes(), tt.wantMsg)
				for _, key := range []string{"recordedMode", "recordedDigest", "selectedMode", "selectedDigest"} {
					if record[key] != want[key] {
						t.Errorf("log attribute %s = %v, want %v", key, record[key], want[key])
					}
				}
			})
		}
	}
}

// An upgrade check compares two saved recipes with each other, so neither
// one's difference from the selected catalog is reported.
func TestUpgradeCheckCatalogIdentity(t *testing.T) {
	_, standalone, edited := identityClients(t)
	write := func(client *Client) string {
		data, err := yaml.Marshal(resolvedForIdentity(t, client))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "recipe.yaml")
		if err = os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	other, selected := write(standalone), write(edited)

	tests := []struct {
		name     string
		from, to string
	}{
		{"source from another catalog", other, selected},
		{"target from another catalog", selected, other},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			notices, _ := captureOutputNotices(t)
			if _, err := edited.UpgradeCheck(t.Context(), UpgradeCheckRequest{From: tt.from, To: tt.to}); err != nil {
				t.Fatal(err)
			}
			if len(*notices) != 0 {
				t.Fatalf("deprecation notices = %+v, want none", *notices)
			}
		})
	}
}

// The comparison can outlast the caller's context, so a context that ends
// before or during it fails the load without waiting for it.
func TestCatalogIdentityCheckHonorsContext(t *testing.T) {
	embedded, _, _ := identityClients(t)
	rec := resolvedForIdentity(t, embedded)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, release := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer release()

	for _, tt := range []struct {
		name string
		ctx  context.Context
		want aicrerrors.ErrorCode
	}{
		{"canceled", canceled, aicrerrors.ErrCodeCanceled},
		{"deadline exceeded", expired, aicrerrors.ErrCodeTimeout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := embedded.checkCatalogIdentity(tt.ctx, rec, embedded.dp)
			errorstest.WantReportedCode(t, err, tt.want)
		})
	}
	if _, err := embedded.checkCatalogIdentity(t.Context(), rec, embedded.dp); err != nil {
		t.Fatalf("live context: %v", err)
	}

	// A caller whose context ends returns while the catalog is still being
	// identified.
	t.Run("canceled during the comparison", func(t *testing.T) {
		provider := blockingProvider{DataProvider: embedded.dp, started: make(chan struct{}), release: make(chan struct{})}
		defer close(provider.release)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		go func() {
			<-provider.started
			stop()
		}()
		checked := make(chan error, 1)
		go func() {
			_, err := embedded.checkCatalogIdentity(ctx, rec, provider)
			checked <- err
		}()
		select {
		case err := <-checked:
			errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
		case <-time.After(10 * time.Second):
			t.Fatal("the check waited for the provider after its context was canceled")
		}
	})
}

// LoadRecipe and AdoptRecipe fail when their context ends during the
// comparison, rather than returning a recipe that was not checked.
func TestRecipeLoadFailsWhenIdentityCheckInterrupted(t *testing.T) {
	embedded, _, _ := identityClients(t)
	rec := resolvedForIdentity(t, embedded)
	data, err := yaml.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "recipe.yaml")
	if err = os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	entries := map[string]func(context.Context, *Client) (*RecipeResult, error){
		"LoadRecipe":  func(ctx context.Context, c *Client) (*RecipeResult, error) { return c.LoadRecipe(ctx, path, "") },
		"AdoptRecipe": func(ctx context.Context, c *Client) (*RecipeResult, error) { return c.AdoptRecipe(ctx, rec) },
	}
	for entry, call := range entries {
		t.Run(entry, func(t *testing.T) {
			client, err := NewClientContext(t.Context(), WithRecipeSource(EmbeddedSource()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			provider := blockingProvider{DataProvider: client.dp, started: make(chan struct{}), release: make(chan struct{})}
			defer close(provider.release)
			client.dp = provider

			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			go func() {
				<-provider.started
				stop()
			}()
			type outcome struct {
				result *RecipeResult
				err    error
			}
			returned := make(chan outcome, 1)
			go func() {
				result, err := call(ctx, client)
				returned <- outcome{result, err}
			}()
			select {
			case got := <-returned:
				errorstest.WantReportedCode(t, got.err, aicrerrors.ErrCodeCanceled)
				if got.result != nil {
					t.Errorf("%s returned a recipe after its context ended", entry)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s waited for the provider after its context was canceled", entry)
			}
		})
	}
}

// The comparison runs on a goroutine that can outlive the call. It must not
// read the caller's recipe after the call returns, and it must finish once the
// provider answers, with nobody left to receive its result.
func TestCatalogIdentityCheckAbandonedComparison(t *testing.T) {
	embedded, _, _ := identityClients(t)
	resolved := resolvedForIdentity(t, embedded)

	for _, tt := range []struct {
		name        string
		cancelFirst bool
	}{
		{"context ended before the call", true},
		{"context ended during the comparison", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// The bubble fails the test if the comparison goroutine is still
			// blocked when the function returns.
			synctest.Test(t, func(t *testing.T) {
				rec := resolved.DeepCopy()
				provider := blockingProvider{DataProvider: embedded.dp, started: make(chan struct{}), release: make(chan struct{})}
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				if tt.cancelFirst {
					stop()
				} else {
					go func() {
						<-provider.started
						stop()
					}()
				}
				_, err := embedded.checkCatalogIdentity(ctx, rec, provider)
				errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)

				// The caller owns rec again. Under the race detector this
				// write conflicts with any read the goroutine still makes.
				rec.Metadata.Catalog.Digest = otherCatalogDigest
				rec.Metadata.Catalog = nil
				close(provider.release)
				synctest.Wait()
			})
		})
	}
}

// blockingProvider reports that it started identifying its catalog, then
// blocks until released.
type blockingProvider struct {
	recipe.DataProvider
	started chan struct{}
	release chan struct{}
}

func (p blockingProvider) CatalogIdentity() (*recipe.CatalogIdentity, error) { //nolint:unparam // the provider identity interface returns an error
	close(p.started)
	<-p.release
	return &recipe.CatalogIdentity{Mode: recipe.CatalogModeEmbedded, Digest: otherCatalogDigest}, nil
}

// A catalog that reports no identity, as an OCI source or an uncaptured
// --data directory does, makes no comparison and reports nothing.
func TestCatalogIdentityCheckUnidentifiedCatalog(t *testing.T) {
	embedded, _, _ := identityClients(t)
	unidentified := struct{ recipe.DataProvider }{embedded.dp}
	recorded := resolvedForIdentity(t, embedded)
	recorded.Metadata.Catalog.Digest = otherCatalogDigest
	unrecorded := resolvedForIdentity(t, embedded)
	unrecorded.Metadata.Catalog = nil

	for name, rec := range map[string]*recipe.RecipeResult{"recorded": recorded, "no record": unrecorded} {
		t.Run(name, func(t *testing.T) {
			embedded.unrecordedIdentityWarned.Store(false)
			notices, _ := captureOutputNotices(t)
			logs := loggingtest.CaptureJSON(t, slog.LevelInfo)
			mismatch, err := embedded.checkCatalogIdentity(t.Context(), rec, unidentified)
			if err != nil || mismatch || len(*notices) != 0 || len(logs.Bytes()) != 0 {
				t.Fatalf("mismatch = %v, err = %v, notices = %+v, logs = %q; want nothing reported", mismatch, err, *notices, logs)
			}
		})
	}
}

// Through v1.x the comparison refuses nothing, so a catalog whose identity
// cannot be computed leaves a loadable recipe loadable.
func TestCatalogIdentityCheckLookupFailure(t *testing.T) {
	embedded, _, _ := identityClients(t)
	rec := resolvedForIdentity(t, embedded)
	notices, logs := captureOutputNotices(t)

	mismatch, err := embedded.checkCatalogIdentity(t.Context(), rec, failingProvider{DataProvider: embedded.dp})
	if err != nil || mismatch || len(*notices) != 0 {
		t.Fatalf("mismatch = %v, err = %v, notices = %+v; want the recipe accepted", mismatch, err, *notices)
	}
	warning := loggingtest.FindRecord(t, logs.Bytes(),
		"could not identify the selected catalog, so the recipe's recorded catalog was not checked")
	if text, _ := warning["error"].(string); !strings.Contains(text, "catalog unreadable") {
		t.Errorf("warning error = %v, want the lookup failure", warning["error"])
	}
}

// failingProvider cannot identify its catalog.
type failingProvider struct{ recipe.DataProvider }

func (failingProvider) CatalogIdentity() (*recipe.CatalogIdentity, error) {
	return nil, aicrerrors.New(aicrerrors.ErrCodeUnavailable, "catalog unreadable")
}

func TestCatalogNoticeNilRecipe(t *testing.T) {
	var result *RecipeResult
	if notice, ok := result.CatalogNotice(); ok || notice != (deprecation.Notice{}) {
		t.Fatalf("CatalogNotice() on nil = %+v, %v; want none", notice, ok)
	}
}

// CatalogIdentity reports the identity every recipe the Client resolves
// records.
func TestClientCatalogIdentity(t *testing.T) {
	embedded, standalone, _ := identityClients(t)
	for name, client := range map[string]*Client{"embedded": embedded, "standalone": standalone} {
		got, err := client.CatalogIdentity()
		if err != nil {
			t.Fatalf("%s: CatalogIdentity() error = %v", name, err)
		}
		want := resolvedForIdentity(t, client).Metadata.Catalog
		if got == nil || *got != *want {
			t.Errorf("%s: CatalogIdentity() = %+v, want the resolved recipe's %+v", name, got, want)
		}
	}
	if got, _ := standalone.CatalogIdentity(); got.Mode != recipe.CatalogModeStandalone {
		t.Errorf("standalone CatalogIdentity().Mode = %q, want %q", got.Mode, recipe.CatalogModeStandalone)
	}

	closed, err := NewClientContext(t.Context(), WithRecipeSource(EmbeddedSource()))
	if err != nil {
		t.Fatal(err)
	}
	if err = closed.Close(); err != nil {
		t.Fatal(err)
	}
	_, err = closed.CatalogIdentity()
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
	var nilClient *Client
	_, err = nilClient.CatalogIdentity()
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
}

func TestVerifyCatalogReferences(t *testing.T) {
	open := func(t *testing.T, edit func(files map[string][]byte)) *Client {
		t.Helper()
		files := standaloneIdentityCatalog()
		if edit != nil {
			edit(files)
		}
		client, err := NewClientContext(t.Context(), WithRecipeSource(ExternalFilesystemSource(providertest.WriteDir(t, files))))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		return client
	}

	t.Run("complete", func(t *testing.T) {
		if err := open(t, nil).VerifyCatalogReferences(t.Context()); err != nil {
			t.Fatalf("VerifyCatalogReferences() = %v, want nil", err)
		}
	})

	// The check builds recipes from the store requests resolve from, so it
	// must not write to shared overlays while a request reads them.
	t.Run("concurrent with recipe resolution", func(t *testing.T) {
		client := open(t, nil)
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for range 4 {
			wg.Go(func() {
				if err := client.VerifyCatalogReferences(t.Context()); err != nil {
					errs <- err
				}
			})
			wg.Go(func() {
				if _, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks"}); err != nil {
					errs <- err
				}
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
	})

	// A catalog of only a base serves its recipe to a request without
	// criteria, so the base recipe's files must be there.
	t.Run("values file only the base recipe reads", func(t *testing.T) {
		client := open(t, func(files map[string][]byte) {
			delete(files, "overlays/eks.yaml")
			delete(files, "components/custom/values.yaml")
		})
		err := client.VerifyCatalogReferences(t.Context())
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
		if err == nil || !strings.Contains(err.Error(), `"components/custom/values.yaml"`) {
			t.Errorf("VerifyCatalogReferences() = %v, want an error naming the base values file", err)
		}
	})

	t.Run("embedded", func(t *testing.T) {
		embedded, _, _ := identityClients(t)
		if err := embedded.VerifyCatalogReferences(t.Context()); err != nil {
			t.Fatalf("VerifyCatalogReferences() = %v, want nil", err)
		}
	})

	t.Run("values file a recipe reads", func(t *testing.T) {
		client := open(t, func(files map[string][]byte) { delete(files, "components/custom/values.yaml") })
		err := client.VerifyCatalogReferences(t.Context())
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
		for _, want := range []string{"base spec.componentRefs[0].valuesFile", `"components/custom/values.yaml"`} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("VerifyCatalogReferences() = %v, want it to name %s", err, want)
			}
		}
	})

	t.Run("values file no recipe reads", func(t *testing.T) {
		client := open(t, func(files map[string][]byte) {
			files["overlays/unselected.yaml"] = []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: unselected\n" +
				"spec:\n  base: base\n  componentRefs:\n    - name: custom\n      valuesFile: components/custom/absent.yaml\n")
		})
		logs := loggingtest.CaptureJSON(t, slog.LevelInfo)
		if err := client.VerifyCatalogReferences(t.Context()); err != nil {
			t.Fatalf("VerifyCatalogReferences() = %v, want nil", err)
		}
		if !strings.Contains(logs.String(), "components/custom/absent.yaml") {
			t.Errorf("logs = %q, want a warning naming the missing file", logs.String())
		}
	})

	t.Run("credential in a URL no recipe reads", func(t *testing.T) {
		client := open(t, func(files map[string][]byte) {
			files["registry.yaml"] = append(files["registry.yaml"], []byte("  - name: unused\n    displayName: Unused\n    class: ops\n"+
				"    helm:\n      defaultRepository: https://zuser:ZFAKESECRET@private.example.com/charts\n"+
				"      defaultChart: unused\n      defaultVersion: 1.0.0\n")...)
		})
		logs := loggingtest.CaptureJSON(t, slog.LevelDebug)
		if err := client.VerifyCatalogReferences(t.Context()); err != nil {
			t.Fatalf("VerifyCatalogReferences() = %v, want nil", err)
		}
		record := loggingtest.FindRecord(t, logs.Bytes(), "no bundle can be made from this catalog")
		const field = `helm.defaultRepository of component "unused" in "registry.yaml"`
		if named, _ := record["error"].(string); !strings.Contains(named, field) {
			t.Errorf("the warning is %q, want it to name %s", named, field)
		}
		if strings.Contains(logs.String(), "ZFAKE") || strings.Contains(logs.String(), "zuser") {
			t.Errorf("the log holds the credential: %s", logs.String())
		}
	})

	// A refusal still reports the references no recipe reads.
	t.Run("values file no recipe reads with a failed build", func(t *testing.T) {
		client := open(t, func(files map[string][]byte) {
			files["overlays/eks.yaml"] = []byte("apiVersion: aicr.run/v1beta2\nkind: RecipeMetadata\nmetadata:\n  name: external-eks\n" +
				"spec:\n  base: base\n  criteria:\n    service: eks\n" +
				"  profile:\n    name: tier\n    description: Tier\n    default: a\n    values:\n      a:\n" +
				"        componentRefs:\n          - name: custom\n            overrides:\n              externalMarker: p\n")
			files["components/custom/values.yaml"] = []byte("externalMarker: [unclosed\n")
			files["registry.yaml"] = append(files["registry.yaml"], []byte("    upgrades:\n      file: components/custom/upgrades.yaml\n")...)
		})
		logs := loggingtest.CaptureJSON(t, slog.LevelInfo)
		err := client.VerifyCatalogReferences(t.Context())
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
		if !strings.Contains(logs.String(), "components/custom/upgrades.yaml") {
			t.Errorf("logs = %q, want a warning naming the missing file", logs.String())
		}
	})

	t.Run("canceled", func(t *testing.T) {
		client := open(t, nil)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		errorstest.WantReportedCode(t, client.VerifyCatalogReferences(ctx), aicrerrors.ErrCodeCanceled)
	})

	t.Run("closed or nil", func(t *testing.T) {
		client := open(t, nil)
		if err := client.Close(); err != nil {
			t.Fatal(err)
		}
		errorstest.WantReportedCode(t, client.VerifyCatalogReferences(t.Context()), aicrerrors.ErrCodeInvalidRequest)
		var nilClient *Client
		errorstest.WantReportedCode(t, nilClient.VerifyCatalogReferences(t.Context()), aicrerrors.ErrCodeInvalidRequest)
		//nolint:staticcheck // a nil context is the case under test
		errorstest.WantReportedCode(t, open(t, nil).VerifyCatalogReferences(nil), aicrerrors.ErrCodeInvalidRequest)
	})
}
