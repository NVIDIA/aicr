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

package localformat

import (
	"context"
	stderrors "errors"
	"fmt"
	"io/fs"
	"net/url"
	"path/filepath"
	"syscall"

	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/netutil"
	"aicr.run/pkg/recipe"
)

// kustomizeTarget returns the build target for a Kustomize-typed component:
// repository//path, plus ?ref=tag when a tag is set, for a git-sourced
// kustomization, or the absolute form of a local directory otherwise.
//
// The tag is query-escaped because kustomize decodes the query: unescaped, a
// "+" in a tag reaches git as a space, and a query that does not parse (a
// ";", a stray "%") is dropped whole, which builds the default branch. A
// local path is made absolute because kustomize reads a relative target as a
// git URL whenever it parses as one.
//
// Returns ErrCodeInvalidRequest when the fields are incomplete or malformed
// (see recipe.KustomizeFieldProblem), or a local path is not a directory.
func kustomizeTarget(c Component) (string, error) {
	// Path is required (kustomize needs somewhere to build from); Tag is only
	// meaningful with a git Repository. Reject the incomplete combinations
	// explicitly so a recipe author sees the misconfiguration rather than a
	// silent empty build.
	if c.Path == "" {
		return "", errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("kustomize component %q has Tag but no Path; Path is required", c.Name))
	}
	if c.Tag != "" && c.Repository == "" {
		return "", errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("kustomize component %q has Tag but no Repository; Tag is only meaningful with a git Repository", c.Name))
	}
	if p := recipe.KustomizeFieldProblem(c.Repository, c.Path, c.Tag); p != "" {
		return "", errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("kustomize component %q has %s", c.Name, p))
	}

	if c.Repository == "" {
		// A git URL given as the path by mistake can carry a credential.
		shown := netutil.UnlessCredential(c.Path)
		dir, err := filepath.Abs(c.Path)
		if err != nil {
			return "", errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("kustomize component %q path %q cannot be resolved", c.Name, shown), err)
		}
		// CleanedAbs is the check the build makes on a local target, so the
		// two cannot disagree. Only "not a directory" is the caller's mistake;
		// any other failure surfaces from the build with its own cause.
		_, file, dirErr := filesys.MakeFsOnDisk().CleanedAbs(dir)
		if stderrors.Is(dirErr, fs.ErrNotExist) || stderrors.Is(dirErr, syscall.ENOTDIR) ||
			(dirErr == nil && file != "") {

			return "", errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("kustomize component %q path %q is not a local directory; "+
					"set a source to build from a git repository", c.Name, shown))
		}
		return dir, nil
	}

	// Only append ?ref= when Tag is non-empty: kustomize distinguishes
	// `repo//path` (no ref, HEAD) from `repo//path?ref=` (empty ref, error).
	target := c.Repository + "//" + c.Path
	if c.Tag != "" {
		target += "?ref=" + url.QueryEscape(c.Tag)
	}
	return target, nil
}

// resolveKustomizeTargets returns the build target of each Kustomize-typed
// component, at the component's index, and "" for every other component.
func resolveKustomizeTargets(components []Component, postManifests map[string]map[string][]byte) ([]string, error) {
	targets := make([]string, len(components))
	for i, c := range components {
		if c.Tag == "" && c.Path == "" {
			continue
		}
		// Each recipe component must declare EITHER kustomize (Tag/Path) OR
		// raw manifests, not both. The bundle shape can only wrap one primary
		// source into the local chart.
		if len(postManifests[c.Name]) > 0 {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("component %q has both kustomize (Tag/Path) and raw manifests; use one", c.Name))
		}
		target, err := kustomizeTarget(c)
		if err != nil {
			return nil, err
		}
		targets[i] = target
	}
	return targets, nil
}

// buildKustomize runs `kustomize build` against path using the in-process
// kustomize Go library, returning the flattened single-YAML-document output.
// Uses filesys.MakeFsOnDisk so relative resource refs inside the kustomization
// resolve as they would on the command line.
//
// Cancellation is best-effort: krusty.Kustomizer.Run does not accept a
// context, so we honor ctx by checking ctx.Err() before invocation. A
// cancellation that fires mid-build is observed only after Run returns;
// for bundle overlays Run completes in milliseconds, so this is acceptable.
//
// Returns ErrCodeInternal on kustomize build or YAML marshal failure;
// ErrCodeTimeout if the context is canceled before invocation.
func buildKustomize(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.Wrap(errors.ErrCodeTimeout, "context cancelled", err)
	}
	fs := filesys.MakeFsOnDisk()
	k := krusty.MakeKustomizer(krusty.MakeDefaultOptions())
	rm, err := k.Run(fs, path)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "kustomize build failed", err)
	}
	out, err := rm.AsYaml()
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "kustomize YAML marshal", err)
	}
	return out, nil
}
