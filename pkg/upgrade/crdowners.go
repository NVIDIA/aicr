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

package upgrade

import (
	"fmt"
	"io"
	"slices"
	"text/tabwriter"
)

// Reasons a run that scanned the cluster still leaves CRDOwnersReport
// unchecked. A run that did not scan gives the at-risk section's reason.
const (
	CRDOwnersNoHelmRelease = "this deployer installs no Helm release, so nothing checks who owns a CRD"
	CRDOwnersNoDeployer    = "no deployer was named, and the release a CRD is installed from depends on it"
)

// CRDOwnersReport is the advisory check of the CustomResourceDefinitions the
// target installs from manifest files against the Helm release each one
// belongs to on the cluster. Helm refuses to install a release over an object
// whose ownership metadata names another release or none, so each finding is
// a release that would fail to install.
//
// Like AtRisk it is always present and never reaches FailsRun. CRDs an
// upstream chart installs from its own crds/ directory are not covered: Helm
// applies those without an ownership check.
type CRDOwnersReport struct {
	// Checked reports the cluster's CRDs having been read.
	Checked bool `json:"checked" yaml:"checked"`

	// Reason says why not, and is empty exactly when Checked.
	Reason string `json:"reason,omitempty" yaml:"reason,omitempty"`

	// Expected is how many CRDs the target installs from manifest files, and
	// Installed how many of those the cluster already holds. A CRD that is
	// not installed has no owner to disagree with.
	Expected  int `json:"expected" yaml:"expected"`
	Installed int `json:"installed" yaml:"installed"`

	Findings []CRDOwnerFinding `json:"findings,omitempty" yaml:"findings,omitempty"`
}

// CRDOwnerFinding is an installed CRD that the release installing it in the
// target cannot adopt.
type CRDOwnerFinding struct {
	// Name is the CRD's metadata.name.
	Name string `json:"name" yaml:"name"`

	// Component is the target component whose manifests carry the CRD.
	Component string `json:"component" yaml:"component"`

	// Release and Namespace are the Helm release the target installs the CRD
	// from and the namespace it installs into.
	Release   string `json:"release" yaml:"release"`
	Namespace string `json:"namespace" yaml:"namespace"`

	// LiveRelease and LiveNamespace are the release the CRD's metadata names
	// on the cluster. Both are empty when it carries no Helm ownership.
	LiveRelease   string `json:"liveRelease,omitempty" yaml:"liveRelease,omitempty"`
	LiveNamespace string `json:"liveNamespace,omitempty" yaml:"liveNamespace,omitempty"`
}

func (c *CRDOwnersReport) clone() CRDOwnersReport {
	out := *c
	out.Findings = slices.Clone(c.Findings)

	return out
}

const (
	crdOwnersIntro = "CustomResourceDefinitions the target installs from manifest files, compared with the " +
		"Helm release that owns each one on the cluster. Helm refuses to install a release over a CRD " +
		"another release owns. Advisory only: this never changes the exit code."

	crdOwnersClean = "Nothing to hand over: every one of them that is installed belongs to the release " +
		"the target installs it from."

	crdOwnersAdvice = "Before applying, set app.kubernetes.io/managed-by=Helm and the " +
		"meta.helm.sh/release-name and meta.helm.sh/release-namespace annotations on each CRD to the " +
		"release under INSTALLED FROM, shown as namespace/name. First confirm that the release under " +
		"OWNED BY keeps the CRD when it is uninstalled."

	// crdOwnersNoOwner is the OWNED BY cell of a CRD carrying no Helm
	// ownership, which Helm refuses as it does another release's.
	crdOwnersNoOwner = "(no Helm release)"
)

// writeCRDOwners renders the section on every run, as writeAtRisk does.
func writeCRDOwners(w io.Writer, ew *errWriter, c *CRDOwnersReport) error {
	ew.println("CRD OWNERS (advisory)")
	writeParagraph(ew, "  ", crdOwnersIntro)
	ew.println("")

	if !c.Checked {
		writeParagraph(ew, "  ", "not checked: "+c.Reason)
		ew.println("")

		return nil
	}
	writeParagraph(ew, "  ", fmt.Sprintf("%s in the target's manifest files, %d installed on the cluster.",
		plural(c.Expected, "CRD", "CRDs"), c.Installed))
	ew.println("")
	if len(c.Findings) == 0 {
		writeParagraph(ew, "  ", crdOwnersClean)
		ew.println("")

		return nil
	}

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	rows := &errWriter{w: tw}
	rows.println("  COMPONENT\tCRD\tOWNED BY\tINSTALLED FROM")
	rows.println("  ---------\t---\t--------\t--------------")
	for _, f := range c.Findings {
		owner := crdOwnersNoOwner
		if f.LiveRelease != "" || f.LiveNamespace != "" {
			owner = releaseCell(f.LiveNamespace, f.LiveRelease)
		}
		rows.printf("  %s\t%s\t%s\t%s\n", tableCell(f.Component), escapeControlChars(f.Name),
			owner, releaseCell(f.Namespace, f.Release))
	}
	if rows.err != nil {
		return wrapTableErr(rows.err)
	}
	if err := tw.Flush(); err != nil {
		return wrapTableErr(err)
	}
	ew.println("")
	writeParagraph(ew, "  ", fmt.Sprintf("%s owned by something else. %s",
		plural(len(c.Findings), "CRD", "CRDs"), crdOwnersAdvice))
	ew.println("")

	return nil
}

// releaseCell names a release as namespace/name.
func releaseCell(namespace, release string) string {
	return tableCell(namespace) + "/" + tableCell(release)
}
