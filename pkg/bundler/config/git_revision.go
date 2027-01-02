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

package config

import (
	"fmt"
	"strings"
	"unicode"

	"aicr.run/pkg/errors"
)

// ValidateRepoRevision checks the pinned branch or tag against the deployer and
// the repository. A Config without a pin is always valid; only argocd, flux and
// fleet read a Git revision.
func (c *Config) ValidateRepoRevision() error {
	if c.repoBranch == "" && c.repoTag == "" {
		return nil
	}
	if c.repoBranch != "" && c.repoTag != "" {
		return errors.New(errors.ErrCodeInvalidRequest,
			"--repo-branch and --repo-tag (deployment.repoBranch, deployment.repoTag) are mutually exclusive")
	}
	name, value := "--repo-branch", c.repoBranch
	if c.repoTag != "" {
		name, value = "--repo-tag", c.repoTag
	}
	if c.deployer != DeployerArgoCD && c.deployer != DeployerFlux && c.deployer != DeployerFleet {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("%s is only valid with --deployer argocd, --deployer flux, or --deployer fleet", name))
	}
	if !isGitRefName(value) {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("invalid %s %q: not a valid Git ref name (see git check-ref-format)", name, value))
	}
	// Flux and Fleet prefix the name themselves, so a full ref is never found.
	if short, full := strings.CutPrefix(value, "refs/"); full {
		short = strings.TrimPrefix(strings.TrimPrefix(short, "heads/"), "tags/")
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("invalid %s %q: give the short name %q, without the refs/ prefix", name, value, short))
	}
	if strings.HasPrefix(c.repoURL, "oci://") || (c.deployer == DeployerFlux && c.ociSourceName != "") {
		return errors.New(errors.ErrCodeInvalidRequest,
			"--repo-branch and --repo-tag are not supported with an OCI repository: it has no Git branch or tag")
	}
	if c.deployer == DeployerFleet && c.fleetMode == FleetModeHelmOp {
		return errors.New(errors.ErrCodeInvalidRequest,
			"--repo-branch and --repo-tag are not supported with --fleet-mode helmop: HelmOps reference charts, not a Git repository")
	}
	return nil
}

// isGitRefName applies the git check-ref-format rules to a branch or tag name.
func isGitRefName(name string) bool {
	if name == "@" || strings.HasPrefix(name, "-") || strings.HasSuffix(name, ".") ||
		strings.Contains(name, "..") || strings.Contains(name, "@{") ||
		strings.ContainsAny(name, " ~^:?*[\\") || strings.ContainsFunc(name, unicode.IsControl) {

		return false
	}
	// An empty part is a leading, trailing or doubled "/".
	for _, part := range strings.Split(name, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}
