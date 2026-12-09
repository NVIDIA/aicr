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

package server

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strconv"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
)

// Response headers that name the catalog the server serves.
const (
	headerCatalogMode   = "X-Catalog-Mode"
	headerCatalogDigest = "X-Catalog-Digest"
)

// catalogSelection is the one catalog a server instance serves: the embedded
// catalog, an external directory layered on it, or the directory alone.
type catalogSelection struct {
	dataDir      string
	externalOnly bool
}

// catalogSelectionFromEnv reads the selection from defaults.EnvServerDataDir
// and defaults.EnvServerExternalOnly. A value that does not parse is an
// error rather than a default, so a typo never serves another catalog.
func catalogSelectionFromEnv() (catalogSelection, error) {
	sel := catalogSelection{dataDir: os.Getenv(defaults.EnvServerDataDir)}
	if raw := os.Getenv(defaults.EnvServerExternalOnly); raw != "" {
		externalOnly, err := strconv.ParseBool(raw)
		if err != nil {
			return catalogSelection{}, errors.Wrap(errors.ErrCodeInvalidRequest,
				defaults.EnvServerExternalOnly+" is not a boolean", err)
		}
		sel.externalOnly = externalOnly
	}
	if sel.externalOnly && sel.dataDir == "" {
		return catalogSelection{}, errors.New(errors.ErrCodeInvalidRequest,
			defaults.EnvServerExternalOnly+" requires "+defaults.EnvServerDataDir)
	}
	return sel, nil
}

// source returns the recipe source the CLI builds for the same --data and
// --external-only.
func (s catalogSelection) source() aicr.RecipeSourceOption {
	switch {
	case s.dataDir == "":
		return aicr.EmbeddedSource()
	case s.externalOnly:
		return aicr.ExternalFilesystemSource(s.dataDir)
	default:
		return aicr.FilesystemSource(s.dataDir)
	}
}

// newCatalogClient builds the Client that serves sel, stamping resolved
// recipes with serverVersion and fencing it with the AICR_ALLOWED_*
// allowlists parsed against the selected catalog, and checks its catalog
// before the server accepts a request: the catalog must load, and it must
// serve every values file and manifest its recipes read. It returns the
// catalog's identity. The caller closes the Client.
func newCatalogClient(ctx context.Context, sel catalogSelection, serverVersion string) (*aicr.Client, *aicr.CatalogIdentity, error) {
	if sel.dataDir != "" {
		slog.Info("initializing external data provider", "directory", sel.dataDir, "external_only", sel.externalOnly)
	}
	client, err := aicr.NewClientContext(ctx,
		aicr.WithRecipeSource(sel.source()),
		aicr.WithVersion(serverVersion),
		aicr.WithAllowListsFromEnv(),
		aicr.WithRequiredCatalogCapture(),
	)
	if recipe.IsCatalogNotCaptured(err) {
		return nil, nil, errors.Wrap(errors.ErrCodeInvalidRequest,
			defaults.EnvServerDataDir+" could not be captured, and the server serves only a captured catalog: "+
				"mount it as a directory of regular files within the catalog limits, on a case-sensitive filesystem, "+
				"such as an image layer, an emptyDir an init container fills, or a persistent volume", err)
	}
	if err != nil {
		return nil, nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to construct aicr client")
	}
	identity, err := checkCatalog(ctx, client)
	if err != nil {
		if closeErr := client.Close(); closeErr != nil {
			slog.Warn("aicr client close failed", "error", closeErr)
		}
		return nil, nil, err
	}
	return client, identity, nil
}

// checkCatalog identifies the Client's catalog, loads it, and verifies its
// references. A catalog that cannot be identified was not captured, so the
// server would read its files live and could serve bytes the check never
// saw; it refuses the start. Loading eagerly makes a data defect, such as a
// malformed overlay or a non-addressable constraint path (#1783), refuse the
// start instead of failing an arbitrary later request.
func checkCatalog(ctx context.Context, client *aicr.Client) (*aicr.CatalogIdentity, error) {
	identity, err := client.CatalogIdentity()
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to identify recipe catalog")
	}
	if identity == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"the catalog directory could not be captured, so the server cannot serve the bytes it checks; "+
				"see the startup warning for the reason")
	}
	if err := client.LoadCatalog(ctx); err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to load recipe catalog")
	}
	if err := client.VerifyCatalogReferences(ctx); err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to verify recipe catalog references")
	}
	slog.Info("serving recipe catalog", "mode", identity.Mode, "digest", identity.Digest)
	return identity, nil
}

// withCatalogHeaders sets the catalog identity headers on every response of
// each route. It returns routes unchanged when identity is nil.
func withCatalogHeaders(routes map[string]http.HandlerFunc, identity *aicr.CatalogIdentity) map[string]http.HandlerFunc {
	if identity == nil {
		return routes
	}
	mode, digest := identity.Mode, identity.Digest
	out := make(map[string]http.HandlerFunc, len(routes))
	for path, handler := range routes {
		out[path] = func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(headerCatalogMode, mode)
			w.Header().Set(headerCatalogDigest, digest)
			handler(w, r)
		}
	}
	return out
}
