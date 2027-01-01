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
	"strings"
	"text/tabwriter"
)

// Reasons a run leaves CRDOwnersReport unchecked: one that refused the
// at-risk scan, which the check runs with, three that scanned the cluster all
// the same, one for releases listed under Unchecked and one for CRDs listed
// under Conflicts, which takes second place when both apply. A run that never
// asked for a cluster gives the at-risk section's reason. The rest are
// composed as the check runs: a bundle built for another deployer and a read
// that failed, which carries its error.
const (
	CRDOwnersDeclined       = "the CRD owner check runs with the at-risk scan, which was explicitly turned off"
	CRDOwnersNoHelmRelease  = "this deployer installs no Helm release, so nothing checks who owns a CRD"
	CRDOwnersNoDeployer     = "no deployer was named, and the release a CRD is installed from depends on it"
	CRDOwnersBundleNoRecord = "the target bundle has no bundle-info.yaml, so the release each of its " +
		"manifest files installs from is unknown. It was built before build-record stamping; rebuild " +
		"it with a current AICR to include this check"
	CRDOwnersPartial = "the CRDs some releases install from manifest files are not all known, or have no " +
		"namespace to be compared in, so the check covers only the others; each such release is listed " +
		"under unchecked with its reason"
	CRDOwnersConflicting = "the target installs some CRDs from more than one release; each is listed under " +
		"conflicts, and none of them was compared"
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
// those an upstream chart or a Kustomize build carries. A release whose CRDs
// cannot all be known, or have no namespace to be compared in, is listed under
// Unchecked, and every other CRD that is known is still compared: those of
// other releases, of the release's other files, and of a file with no
// template action, which installs the same CRDs whatever the values. A
// release is listed for a file that does not render,
// for a flux release with a templated file that takes values through
// valuesFrom, from a ConfigMap or Secret that helm-controller reads only when
// it reconciles the release, for a flux release whose CRDs change with the
// artifact digest helm-controller adds to an OCI chart's version, for a flux
// recipe component with no namespace and a templated file, which
// helm-controller renders in the bundle's Flux namespace, a setting the
// recipe does not record, and for any other release with no namespace that
// installs a CRD, which then has no namespace to be compared in.
type CRDOwnersReport struct {
	// Checked reports the check having run: every CRD it covers, as the type
	// doc defines them, was compared with the cluster, or there were none.
	Checked bool `json:"checked" yaml:"checked"`

	// Reason says why not, and is empty exactly when Checked.
	Reason string `json:"reason,omitempty" yaml:"reason,omitempty"`

	// Expected is how many CRDs the target installs from manifest files, and
	// Installed how many of those the cluster already holds; when not Checked,
	// only of the CRDs compared. A CRD that is not installed has no owner to
	// disagree with.
	Expected  int `json:"expected" yaml:"expected"`
	Installed int `json:"installed" yaml:"installed"`

	// Findings are found among the CRDs compared, so they stand when Reason
	// is CRDOwnersPartial or CRDOwnersConflicting.
	Findings []CRDOwnerFinding `json:"findings,omitempty" yaml:"findings,omitempty"`

	// Unchecked is the releases whose CRDs could not all be known, or have no
	// namespace to be compared in. Any of them may install a CRD a finding or
	// a conflict names.
	Unchecked []CRDOwnersGap `json:"unchecked,omitempty" yaml:"unchecked,omitempty"`

	// Conflicts is the CRDs the target installs from more than one release.
	// They are not compared: Helm records one owning release per object, so
	// whichever release installs second fails Helm's ownership check or, where
	// the deployer takes ownership, takes the CRD from the first.
	Conflicts []CRDOwnerConflict `json:"conflicts,omitempty" yaml:"conflicts,omitempty"`
}

// CRDOwnerRelease is a release the target installs manifest files from.
type CRDOwnerRelease struct {
	Component string `json:"component" yaml:"component"`

	// Release and Namespace are the Helm release and the namespace it
	// installs into.
	Release   string `json:"release" yaml:"release"`
	Namespace string `json:"namespace" yaml:"namespace"`
}

// CRDOwnersGap is a release whose CRDs could not all be known, or have no
// namespace to be compared in. Namespace is empty for a component with no
// namespace, and Release too under flux, where helm-controller names the
// release from the bundle's Flux namespace.
type CRDOwnersGap struct {
	Component string `json:"component" yaml:"component"`
	Release   string `json:"release,omitempty" yaml:"release,omitempty"`
	Namespace string `json:"namespace,omitempty" yaml:"namespace,omitempty"`
	Reason    string `json:"reason" yaml:"reason"`
}

// CRDOwnerConflict is a CRD the target installs from more than one release.
type CRDOwnerConflict struct {
	Name string `json:"name" yaml:"name"`

	InstalledFrom []CRDOwnerRelease `json:"installedFrom" yaml:"installedFrom"`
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
	out.Unchecked = slices.Clone(c.Unchecked)
	out.Conflicts = slices.Clone(c.Conflicts)
	for i := range out.Conflicts {
		out.Conflicts[i].InstalledFrom = slices.Clone(c.Conflicts[i].InstalledFrom)
	}

	return out
}

const (
	crdOwnersIntro = "CustomResourceDefinitions the target installs from manifest files, compared with the " +
		"Helm release each one names as its owner on the cluster. A CRD that names another release, or " +
		"none, has to change hands before the target owns it. Advisory only: this never changes the " +
		"exit code."

	crdOwnersClean = "Nothing changes hands: every one of them that is installed belongs to the release " +
		"the target installs it from."

	crdOwnersPartlyClean = "No CRD compared changes hands, but this is not a clean result: a release " +
		"listed above may install one that does."

	crdOwnersOthersClean = "No other CRD changes hands: every other one that is installed belongs to the " +
		"release the target installs it from."

	crdOwnersPartial = "Partly checked. The CRDs these releases install from manifest files are not all " +
		"known, or have no namespace to be compared in, so what follows covers only the others. Resolve " +
		"each reason and run the check again " +
		"before you act on it:"

	crdOwnersConflict = "The target installs each of these from more than one release. Helm records one " +
		"owning release per object, so whichever release installs second fails Helm's ownership check or, " +
		"where the deployer takes ownership, takes the CRD from the first. Hand none of them over: fix the " +
		"target first, by enabling only one of the components or dropping the file that carries the CRD " +
		"from one of them."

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

	if !c.Checked && len(c.Unchecked)+len(c.Conflicts) == 0 {
		writeParagraph(ew, "  ", "not checked: "+c.Reason)
		ew.println("")

		return nil
	}
	if len(c.Unchecked) > 0 {
		writeParagraph(ew, "  ", crdOwnersPartial)
		ew.println("")
		for _, gap := range c.Unchecked {
			release := "release unknown"
			if gap.Release != "" || gap.Namespace != "" {
				release = releaseCell(gap.Namespace, gap.Release)
			}
			writeParagraph(ew, "    ", fmt.Sprintf("%s, %s: %s", gap.Component, release, gap.Reason))
		}
		ew.println("")
	}
	counted := "%s in the target's manifest files, %d installed on the cluster."
	if len(c.Unchecked)+len(c.Conflicts) > 0 {
		counted = "%s from the target's manifest files compared with the cluster, %d of them installed there."
	}
	writeParagraph(ew, "  ", fmt.Sprintf(counted, plural(c.Expected, "CRD", "CRDs"), c.Installed))
	ew.println("")
	if len(c.Conflicts) > 0 {
		var rows [][]string
		for _, conflict := range c.Conflicts {
			for i, from := range conflict.InstalledFrom {
				name := escapeControlChars(conflict.Name)
				if i > 0 {
					name = ""
				}
				rows = append(rows, []string{name, tableCell(from.Component), releaseCell(from.Namespace, from.Release)})
			}
		}
		if err := writeCRDTable(w, []string{"CRD", "COMPONENT", "INSTALLED FROM"}, rows); err != nil {
			return err
		}
		ew.println("")
		writeParagraph(ew, "  ", crdOwnersConflict)
		ew.println("")
	}
	if len(c.Findings) == 0 {
		switch {
		case len(c.Unchecked) > 0:
			writeParagraph(ew, "  ", crdOwnersPartlyClean)
		case len(c.Conflicts) > 0:
			writeParagraph(ew, "  ", crdOwnersOthersClean)
		default:
			writeParagraph(ew, "  ", crdOwnersClean)
		}
		ew.println("")

		return nil
	}

	rows := make([][]string, 0, len(c.Findings))
	for _, f := range c.Findings {
		owner := crdOwnersNoOwner
		if f.LiveRelease != "" || f.LiveNamespace != "" {
			owner = releaseCell(f.LiveNamespace, f.LiveRelease)
		}
		rows = append(rows, []string{tableCell(f.Component), escapeControlChars(f.Name),
			owner, releaseCell(f.Namespace, f.Release)})
	}
	if err := writeCRDTable(w, []string{"COMPONENT", "CRD", "OWNED BY", "INSTALLED FROM"}, rows); err != nil {
		return err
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

// writeCRDTable writes rows of escaped cells under header, aligned.
func writeCRDTable(w io.Writer, header []string, rows [][]string) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	out := &errWriter{w: tw}
	rules := make([]string, len(header))
	for i, h := range header {
		rules[i] = strings.Repeat("-", len(h))
	}
	for _, row := range append([][]string{header, rules}, rows...) {
		out.println("  " + strings.Join(row, "\t"))
	}
	if out.err != nil {
		return wrapTableErr(out.err)
	}
	if err := tw.Flush(); err != nil {
		return wrapTableErr(err)
	}

	return nil
}

// releaseCell names a release as namespace/name.
func releaseCell(namespace, release string) string {
	return tableCell(namespace) + "/" + tableCell(release)
}
