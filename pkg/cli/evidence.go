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

package cli

import (
	"github.com/urfave/cli/v3"
)

// evidenceCmd is the parent verb-group for operations on recipe-evidence
// bundles produced by `aicr validate --emit-attestation`. Most subcommands
// are offline; `publish` reaches the registry and Sigstore.
func evidenceCmd() *cli.Command {
	return &cli.Command{
		Name:     "evidence",
		Category: functionalCategoryName,
		Usage:    "Manage recipe evidence bundles: digest, index, publish, sign, verify.",
		Description: `Operations on recipe-evidence bundles (v4 for new evidence;
v1 through v3 stay verifiable).

Bundles are produced by ` + "`aicr validate --emit-attestation`" + ` and consumed
by maintainers and CI to verify a recipe contribution without re-running
the validators against hardware they may not have access to. Most
subcommands are offline; ` + "`publish`" + ` reaches the OCI registry and Sigstore,
and ` + "`index add`" + ` pulls the bundle it adds.

Subcommands:

  digest   Print the canonical digest of a resolved recipe.
  index    Maintain an EvidenceIndex of bundles for an external catalog.
  publish  Sign and push an already-emitted bundle, then write its pointer.
  sign     Sign an already-pushed, unsigned bundle and patch its pointer.
  verify   Verify a bundle's integrity claims.

See docs/design/007-recipe-evidence.md for the trust model.`,
		Commands: []*cli.Command{
			evidenceDigestCmd(),
			evidenceIndexCmd(),
			evidencePublishCmd(),
			evidenceSignCmd(),
			evidenceVerifyCmd(),
		},
	}
}
