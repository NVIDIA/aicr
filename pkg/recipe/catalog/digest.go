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

package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/recipe"
)

// digestAlgoSHA256 is the algorithm key used in SLSA-style digest maps.
const digestAlgoSHA256 = "sha256"

// catalogSubjectName is the AttestSubject.Name reported for catalog signing.
const catalogSubjectName = "recipe-catalog"

// ComputeDigest reads registry.yaml and validators/catalog.yaml through
// provider and returns an attestation.AttestSubject whose Digest is the
// SHA-256 of an injective length-prefixed encoding of the two raw byte
// streams: u64-BE(len(reg)) || reg || u64-BE(len(cat)) || cat.
//
// The combined digest covers the exact shipped bytes (no YAML normalization),
// so it preserves comments and tolerates multi-document YAML — what the
// consumer pulls out of the binary or release archive is what is signed.
// The length prefixes make (registry, catalog) injectively encoded so two
// different file-boundary splits cannot collide on the same combined digest.
// Per-file SHA-256s are recorded in ResolvedDependencies for auditability.
func ComputeDigest(ctx context.Context, provider recipe.DataProvider) (attestation.AttestSubject, error) {
	regBytes, err := provider.ReadFile(ctx, recipe.RegistryFileName)
	if err != nil {
		return attestation.AttestSubject{}, errors.PropagateOrWrap(err, errors.ErrCodeNotFound,
			"failed to read registry file")
	}

	catBytes, err := provider.ReadFile(ctx, recipe.CatalogFileName)
	if err != nil {
		return attestation.AttestSubject{}, errors.PropagateOrWrap(err, errors.ErrCodeNotFound,
			"failed to read catalog file")
	}

	regHash := sha256.Sum256(regBytes)
	catHash := sha256.Sum256(catBytes)

	// Length-prefix each input so the encoding is injective: (regA, catBC) and
	// (regAB, catC) hash differently. sha256.Hash.Write never errors.
	combined := sha256.New()
	var lenBuf [8]byte
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(regBytes)))
	_, _ = combined.Write(lenBuf[:])
	_, _ = combined.Write(regBytes)
	binary.BigEndian.PutUint64(lenBuf[:], uint64(len(catBytes)))
	_, _ = combined.Write(lenBuf[:])
	_, _ = combined.Write(catBytes)
	combinedHex := hex.EncodeToString(combined.Sum(nil))

	return attestation.AttestSubject{
		Name: catalogSubjectName,
		Digest: map[string]string{
			digestAlgoSHA256: combinedHex,
		},
		ResolvedDependencies: []attestation.Dependency{
			{
				URI:    "file://" + recipe.RegistryFileName,
				Digest: map[string]string{digestAlgoSHA256: hex.EncodeToString(regHash[:])},
			},
			{
				URI:    "file://" + recipe.CatalogFileName,
				Digest: map[string]string{digestAlgoSHA256: hex.EncodeToString(catHash[:])},
			},
		},
	}, nil
}

// artifactInventoryFile is the artifact inventory a catalog tree can hold.
// Artifact composition, not NewCatalogSnapshot, identifies such a catalog.
const artifactInventoryFile = "artifacts/inventory.yaml"

// ContentDigest returns the standalone catalog identity of the catalog tree at
// dir: the digest a recipe resolved from it with --data dir --external-only
// records.
func ContentDigest(ctx context.Context, dir string) (string, error) {
	snapshot, err := CaptureDir(ctx, dir)
	if err != nil {
		return "", err
	}
	return snapshotDigest(snapshot)
}

// CaptureDir captures the catalog tree at dir alone, without the embedded
// catalog under it, so that its name and its content digest can be read from
// the same bytes. A tree that holds artifacts/inventory.yaml is
// ErrCodeInvalidRequest: it has no content digest.
func CaptureDir(ctx context.Context, dir string) (*recipe.CatalogSnapshot, error) {
	layered, err := openExternalOnly(ctx, dir)
	if err != nil {
		return nil, err
	}
	hasInventory, err := holdsInventory(ctx, layered)
	if err != nil {
		return nil, err
	}
	if hasInventory {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "catalog directory "+dir+" holds "+artifactInventoryFile+
			"; a content digest is computed only for a catalog without an artifact inventory")
	}
	return capture(ctx, layered)
}

// openExternalOnly opens the catalog tree at dir alone, without the embedded
// catalog under it.
func openExternalOnly(ctx context.Context, dir string) (*recipe.LayeredDataProvider, error) {
	layered, err := recipe.NewLayeredDataProvider(ctx, nil, recipe.LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true})
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest, "load the catalog at "+dir)
	}
	return layered, nil
}

// holdsInventory reports whether the tree layered opened holds an artifact
// inventory. Callers check it before capture: NewCatalogSnapshot takes an
// inventory to have appeared after the tree was opened. A differently cased
// file is the inventory when the filesystem resolves the inventory path to it.
func holdsInventory(ctx context.Context, layered *recipe.LayeredDataProvider) (bool, error) {
	files := layered.ExternalFiles()
	if slices.Contains(files, artifactInventoryFile) {
		return true, nil
	}
	if !slices.ContainsFunc(files, func(f string) bool { return strings.EqualFold(f, artifactInventoryFile) }) {
		return false, nil
	}
	_, err := recipe.StatExternal(ctx, filepath.Join(layered.ExternalDir(), filepath.FromSlash(artifactInventoryFile)), lstat)
	if ctx.Err() != nil {
		return false, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "check catalog inventory")
	}
	return err == nil, nil
}

// lstat is os.Lstat, replaced in tests to stand in for a case-insensitive
// filesystem.
var lstat = os.Lstat

func contentDigest(ctx context.Context, layered *recipe.LayeredDataProvider) (string, error) {
	snapshot, err := capture(ctx, layered)
	if err != nil {
		return "", err
	}
	return snapshotDigest(snapshot)
}

func capture(ctx context.Context, layered *recipe.LayeredDataProvider) (*recipe.CatalogSnapshot, error) {
	snapshot, err := recipe.NewCatalogSnapshot(ctx, layered)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "capture the catalog")
	}
	return snapshot, nil
}

func snapshotDigest(snapshot *recipe.CatalogSnapshot) (string, error) {
	identity, err := snapshot.CatalogIdentity()
	if err != nil {
		return "", errors.PropagateOrWrap(err, errors.ErrCodeInternal, "identify the catalog")
	}
	return identity.Digest, nil
}
