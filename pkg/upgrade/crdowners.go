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

// Reasons a run leaves CRDOwnersReport unchecked: one that refused the
// at-risk scan, which the check runs with, and three that scanned the cluster
// all the same. A run that never asked for a cluster gives the at-risk
// section's reason. The rest are composed as the check runs: a bundle built for
// another deployer, a manifest file that does not render, a flux release that
// takes values through valuesFrom, a flux recipe component with no namespace,
// and a read that failed, which carries its error.
const (
	CRDOwnersDeclined       = "the CRD owner check runs with the at-risk scan, which was explicitly turned off"
	CRDOwnersNoHelmRelease  = "this deployer installs no Helm release, so nothing checks who owns a CRD"
	CRDOwnersNoDeployer     = "no deployer was named, and the release a CRD is installed from depends on it"
	CRDOwnersBundleNoRecord = "the target bundle has no bundle-info.yaml, so the release each of its " +
		"manifest files installs from is unknown. It was built before build-record stamping; rebuild " +
		"it with a current AICR to include this check"
)

// CRDOwnersReport is the advisory check of the CustomResourceDefinitions the
// target installs from manifest files against the Helm release each one
// names as its owner on the cluster. A finding is a CRD that has to change
// hands before the target owns it. What follows depends on the deployer: Helm
// refuses to install a release over an object another release owns unless
// told to take ownership, which Flux does by default and Fleet does for a
// release it has already installed, over another Fleet release.
//
// Like AtRisk it is always present and never reaches FailsRun. Only CRDs in
// a component's manifest files are covered, read from each file's render, not
// those an upstream chart or a Kustomize build carries. A manifest file that
// does not render leaves the check unrun, as does a flux release that takes
// values through valuesFrom, from a ConfigMap or Secret that helm-controller
// reads only when it reconciles the release, and a flux recipe component with
// no namespace, which helm-controller renders in the bundle's Flux namespace,
// a setting the recipe does not record.
type CRDOwnersReport struct {
	// Checked reports the check having run: every CRD it covers, as the type
	// doc defines them, was compared with the cluster, or there were none.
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

// CRDOwnerFinding is an installed CRD whose ownership metadata does not name
// the release the target installs it from.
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
		"Helm release each one names as its owner on the cluster. A CRD that names another release, or " +
		"none, has to change hands before the target owns it. Advisory only: this never changes the " +
		"exit code."

	crdOwnersClean = "Nothing changes hands: every one of them that is installed belongs to the release " +
		"the target installs it from."

	crdOwnersKeep = "Keep it: make sure each one carries helm.sh/resource-policy=keep. When the release " +
		"under OWNED BY is upgraded to a version without the CRD, Helm deletes it with every object of " +
		"its kind, whichever release owns it by then."

	crdOwnersHandOver = "Hand it over if the release under OWNED BY belongs to the AICR bundle you " +
		"applied before: set the CRD's app.kubernetes.io/managed-by=Helm label and its " +
		"meta.helm.sh/release-name and meta.helm.sh/release-namespace annotations to the release under " +
		"INSTALLED FROM, shown as namespace/name. Resolve any other owner, another product's release or " +
		"none, before you apply the target. Until a CRD is handed over helm, helmfile and terraform fail " +
		"the install on Helm's ownership check, as Fleet does for a release it has not installed yet. " +
		"A release Fleet has already installed takes the CRD over from another Fleet release on its next " +
		"upgrade, but not from a release the helm CLI installed: that upgrade fails on a conflict. " +
		"Flux takes the CRD over on its own unless take-ownership is disabled, but hand it over there " +
		"too: Flux can remove the old release before the new one takes the CRD."

	crdOwnersUninstall = "Check the manifest of the release under OWNED BY before it is uninstalled, which " +
		"terraform does when it applies a target without it: Helm older than 4.3, the Helm in helm-controller " +
		"before 1.7 and Fleet before 0.17, and Terraform's Helm " +
		"provider delete on uninstall every CRD that manifest does not mark helm.sh/resource-policy=keep, " +
		"handed over or not."

	// crdOwnersNoOwner is the OWNED BY cell of a CRD carrying no Helm
	// ownership, which Helm treats as it does another release's.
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
	writeParagraph(ew, "  ", fmt.Sprintf("%s owned by something else. Before applying:",
		plural(len(c.Findings), "CRD", "CRDs")))
	ew.println("")
	writeParagraph(ew, "  ", crdOwnersKeep)
	ew.println("")
	writeParagraph(ew, "  ", crdOwnersHandOver)
	ew.println("")
	writeParagraph(ew, "  ", crdOwnersUninstall)
	ew.println("")

	return nil
}

// releaseCell names a release as namespace/name.
func releaseCell(namespace, release string) string {
	return tableCell(namespace) + "/" + tableCell(release)
}
