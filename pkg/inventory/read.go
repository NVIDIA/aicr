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

package inventory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/header"
	k8sclient "aicr.run/pkg/k8s/client"
)

// Release statuses of a Helm storage record's newest revision.
//
// Uninstalled is the one this package treats as not installed:
// `helm uninstall --keep-history` leaves a complete record behind, and
// reporting it would put a deliberately-removed component on the `from` side
// at its last version, manufacturing a verdict for an upgrade nobody is
// performing.
//
// Deployed is the only one that establishes a version. Helm writes an
// upgrade's target revision before it applies anything, so a pending-* or
// failed newest revision names a version the cluster may not be running: a
// pre-upgrade hook fails before any resource changes, and a later failure may
// have changed some. Such a component is still installed, and reads as
// unversioned rather than at its target or at the revision before it.
const (
	helmStatusUninstalled = "uninstalled"
	helmStatusDeployed    = "deployed"
)

// Deployer names the deployer that installed the bundle being compared.
//
// It is supplied by the caller rather than detected, because the cluster does
// not record it and the transform is not invertible: a release named
// gpu-operator-gpu-operator is flux's gpu-operator installed into namespace
// gpu-operator, or helm's component of that literal name, and nothing on the
// record distinguishes them.
//
// Mirrors config.DeployerType, declared here rather than imported for the
// reason pkg/upgrade's canonicalDeployers gives; read_test.go carries that
// import and fails on drift.
type Deployer string

// The deployers a bundle can be installed with, and the only values
// Options.Deployer accepts.
const (
	DeployerHelm       Deployer = "helm"
	DeployerHelmfile   Deployer = "helmfile"
	DeployerFlux       Deployer = "flux"
	DeployerArgoCD     Deployer = "argocd"
	DeployerArgoCDHelm Deployer = "argocd-helm"
	DeployerFleet      Deployer = "fleet"
	DeployerTerraform  Deployer = "terraform"
)

// allDeployers is every deployer this package knows a name transform for.
var allDeployers = []Deployer{
	DeployerHelm,
	DeployerHelmfile,
	DeployerFlux,
	DeployerArgoCD,
	DeployerArgoCDHelm,
	DeployerFleet,
	DeployerTerraform,
}

// Component is what the mapping layer needs to know about a registry entry.
// It is a local type for the reason upgrade.Component is: this package must
// not import pkg/recipe. recipe.InventoryComponents is the adapter.
type Component struct {
	// Name is the registry component name.
	Name string

	// Namespace is the component's helm.defaultNamespace. Flux composes it
	// into the release name, and it is what disambiguates an Argo suffix
	// match and two tenants' installs of one chart.
	Namespace string

	// Namespaces are further namespaces the component may have been installed
	// into, which the caller knows and the registry does not: the target
	// recipe's own, where an overlay or mixin moved the component (os-talos
	// moves gpu-operator to privileged-gpu-operator) or --inherit-from kept
	// it where it was. Every candidate is matched on equally.
	Namespaces []string

	// HasUpstreamChart reports helm.defaultVersion being set, which is the
	// guard on the chart-version fallback: a component with no upstream chart
	// is carried by an AICR-authored wrapper whose chart version is the
	// wrapper's own and never the payload's.
	HasUpstreamChart bool
}

// namespaces is every namespace c may be installed into, registry default
// first, without repeats or empties.
func (c *Component) namespaces() []string {
	out := make([]string, 0, len(c.Namespaces)+1)
	for _, ns := range append([]string{c.Namespace}, c.Namespaces...) {
		if ns != "" && !slices.Contains(out, ns) {
			out = append(out, ns)
		}
	}

	return out
}

// fluxTargetNamespaces is the target namespaces fluxReleaseName composes
// c's release name with: "" alone when c has none, since helm-controller then
// uses the bare name.
func (c *Component) fluxTargetNamespaces() []string {
	if namespaces := c.namespaces(); len(namespaces) > 0 {
		return namespaces
	}
	return []string{""}
}

// Options is one inventory read.
type Options struct {
	// Kubeconfig is the path to read both clients from. Empty uses the
	// ambient resolution pkg/k8s/client applies. Ignored when either client
	// is supplied.
	Kubeconfig string

	// Client supplies the Helm reader's Kubernetes client. DynamicClient
	// supplies the Argo CD reader's client, including named-destination Secret
	// reads. If either is supplied, no ambient client is
	// built; the client required by Deployer must be supplied. Callers own
	// their clients' transport, credentials and lifetime.
	Client        kubernetes.Interface
	DynamicClient dynamic.Interface

	// Namespaces restricts Helm release and Argo CD Application reads to these
	// storage/Application namespaces. It does not filter a release's install
	// destination. When non-empty, Argo CD cluster Secret
	// reads use only ArgoNamespaces (default "argocd"). Empty preserves
	// cluster-wide reads. Entries must be distinct, nonempty namespace names.
	// Unresolved named destinations fail confident matches and leave loose
	// matches unproven. Resolving them requires list Secrets in ArgoNamespaces.
	Namespaces []string

	// ArgoNamespaces names Argo CD instance namespaces for cluster Secret reads
	// when Namespaces is set. Empty defaults to "argocd"; custom or multiple
	// instances must be named explicitly. Entries must be distinct, nonempty
	// namespace names and need not appear in Namespaces.
	// Requires non-empty Namespaces; otherwise validation fails.
	ArgoNamespaces []string

	// MaxPages caps List calls across all namespaces and resources, including
	// empty pages and Argo CD's auxiliary reads. Zero is unlimited. Exhaustion
	// returns ErrCodeInvalidRequest and no partial result; negative is invalid.
	// Page sizes and reader timeouts retain their defaults. Transport
	// retries and response byte limits remain the injected client's concern.
	MaxPages int

	// Deployer is how the bundle being compared was installed.
	Deployer Deployer

	// Components is the set the read answers for.
	Components []Component
}

// Result is the installed inventory: the version table an upgrade comparison
// consumes, and an account of what produced it.
type Result struct {
	// Versions maps component name to installed version. A component absent
	// from the map is not installed when Options.Namespaces is empty. With
	// non-empty Namespaces, absence means no record in the read namespaces;
	// the component may be installed elsewhere. A component present with an
	// empty value is installed at a version nothing in the cluster records
	// comparably; upgrade.Match already reports that as VerdictUnversioned,
	// so there is no sentinel to invent.
	Versions map[string]string

	// Stamped names the components whose chosen install carries an AICR
	// stamp. A stamp records that the release came through AICR's wrapper
	// writer, but it is chart metadata anyone publishing or installing the
	// chart can set, so it is recorded provenance, not verified ownership.
	// A stamped injected folder in the chosen install's namespace also
	// counts toward it, though it never supplies the version. Provenance
	// follows the chosen record because the version came from it: a
	// stamped install in one namespace does not stamp a version another
	// namespace's unstamped record supplied. A component with no chosen
	// install is never named here, because every candidate was unproven
	// then and unproven records carry no stamp annotations. An Argo CD
	// Application carries no stamp and never appears here, a Helm
	// release installed before stamping shipped has none either, and
	// neither does an upstream chart a bundle installs directly:
	// absence proves only that this read found no stamp recorded as
	// AICR's. Nil when no chosen record is stamped and no
	// same-namespace stamped folder counts beside it; a component whose
	// stamped records were all passed over is named in
	// PassedOverStamped instead.
	Stamped map[string]bool

	// PassedOverStamped names, per component, stamped records attributed
	// to it that selection passed over for an unstamped chosen install.
	// Such a record names a stamped install in another namespace
	// (recorded, unverified), without authenticating the chosen record or
	// its version, so a comparison can surface it as a diagnostic while
	// keeping the selected version unattributed. An Argo CD Application
	// carries no stamp and never appears here. Nil when no stamped record
	// was passed over.
	PassedOverStamped map[string][]Record

	// Owned names the components whose chosen install is deployed and
	// carries the header.LabelComponent label with the component's own
	// name. The label lives on the storage object and is written by AICR's
	// Helm installer. A failed, pending or otherwise unfinished revision
	// does not establish it, even when Helm merged the label into that
	// revision: nothing was successfully installed or upgraded there. Helm
	// 3.13 and later merge a release's labels into later upgrades, while an
	// older client's upgrade writes the record without them, and a rollback
	// can drop the label or restore a removed one depending on the Helm
	// version (3.13.0 and 3.13.1 build the rollback revision without the
	// release labels, 3.13.2 and later copy the restored revision's), so it
	// persists only through label-preserving clients and is not proof of
	// current AICR ownership.
	// Like a stamp it is recorded provenance that anyone able to write the
	// namespace can set, not verified ownership. A label naming a different
	// component is ignored: it never re-attributes a record. An Argo CD
	// Application carries no such label and never appears here. Nil when
	// no chosen record is deployed with a matching label.
	Owned map[string]bool

	// Unproven names, per component, the records that left it unversioned.
	// Those are the install chosen for it, when that record could not
	// establish a version, and every unplaced Application matched to it. An
	// unproven record passed over for an install elsewhere is not named. A
	// component unversioned only by records that were read, such as a failed
	// Helm release, has no entry.
	Unproven map[string][]UnprovenRecord

	// Source is what was read and what was skipped.
	Source SourceInfo
}

// UnprovenReason is why a record placed a component without establishing its
// version, or, for an entry of Releases.UnmatchedDualDriver, why a release
// that Components omits could not be read. UnprovenUnreadable is a record the
// reader found and could not decode. UnprovenDualDriver is a Helm release with
// a well-formed record under each storage driver: a Secret of Helm's storage
// type, or a ConfigMap, whose revision label is an integer. Its payloads are
// never decoded, because the drivers' revisions cannot be compared, so neither
// driver's newest is provably the release's. UnprovenUnplaced is a readable Argo CD Application matched by
// a prefixed name whose destination is none of the component's namespaces.
type UnprovenReason string

const (
	UnprovenUnreadable UnprovenReason = "unreadable"
	UnprovenDualDriver UnprovenReason = "dual-driver"
	UnprovenUnplaced   UnprovenReason = "unplaced"
)

// UnprovenRecord is one record that placed a component without establishing
// its version, or a release in Releases.UnmatchedDualDriver, which
// Components omits.
type UnprovenRecord struct {
	// Source is "helm" for a Helm release record or "argocd" for an Argo CD
	// Application.
	Source string

	Name string

	// Namespace is where a Helm record is stored, or an Application's
	// destination. Empty for an unreadable Application that states none.
	Namespace string

	Reason UnprovenReason
}

// SourceInfo accounts for both readers separately. The two sets of counts are
// in different units and must never be summed: the Helm reader counts storage
// records, so one release with ten retained revisions contributes ten, while
// the Argo reader counts Applications, of which a component has one.
type SourceInfo struct {
	Helm HelmInfo
	Argo ArgoInfo
}

// HelmInfo accounts for the Helm storage records.
type HelmInfo struct {
	// Read reports whether the deployer installs through Helm releases at
	// all; see readsHelm. The counts below are zero when it does not.
	Read bool

	// Records is every storage object the read examined, across both drivers
	// and including the ones belonging to no component. It is the denominator
	// the other counts are read against.
	Records int

	// Unattributed is records carrying no release name, which cannot be
	// attributed even to a guess.
	Unattributed int

	// Unreadable is releases whose version was withheld, counted once per
	// release however many revisions were unreadable. That is a release
	// matched loosely whose records could not be read, or a dual-driver
	// release, whose version is withheld even when its records decode.
	Unreadable int

	// Uninstalled is releases excluded because `helm uninstall
	// --keep-history` left the record behind.
	Uninstalled int

	// StampedUnmatched is records stamped as AICR's that matched no
	// component under this deployer's name transform. It is the detector
	// for a broken mapping: anything above zero means this package no
	// longer recognizes a record stamped as its own.
	StampedUnmatched int
}

// ArgoInfo accounts for the Argo CD Applications.
//
// It has no Uninstalled or StampedUnmatched counterpart, and they are absent
// rather than present-and-always-zero. An Application carries no release
// status, so there is nothing to exclude on, and the generated Application
// carries no AICR annotations either — the stamp lives in the wrapper
// Chart.yaml the Application points at, which this never reads. The Helm-side
// mapping detector therefore has no Argo equivalent today.
type ArgoInfo struct {
	// Read reports whether the deployer installs through Argo CD at all; see
	// readsHelm. The counts below are zero when it does not.
	Read bool

	// Applications is every Application the read examined, including the ones
	// belonging to no component.
	Applications int

	// Unattributed is Applications carrying no name.
	Unattributed int

	// Unreadable is Applications matched loosely that could not be projected.
	Unreadable int

	// Remote is Applications matching a component that deploy to another
	// cluster, which on an Argo CD management cluster is most of them.
	Remote int

	// Unplaced is readable Applications matched to a component by a prefixed
	// name whose destination is none of its namespaces.
	Unplaced int
}

// Read reads the installed inventory from the cluster opts names.
//
// By default both clients are built from one resolved kubeconfig: a
// second authentication path could resolve a different context, and an
// inventory assembled from two clusters is a confident wrong answer.
func Read(ctx context.Context, opts Options) (Result, error) {
	if err := opts.validate(); err != nil {
		return Result{}, err
	}

	typed, dyn, err := opts.clients()
	if err != nil {
		return Result{}, err
	}

	return read(ctx, typed, dyn, opts)
}

// clients resolves both default clients together, or uses only caller-owned clients.
func (o Options) clients() (kubernetes.Interface, dynamic.Interface, error) {
	if o.Client != nil || o.DynamicClient != nil {
		return o.Client, o.DynamicClient, nil
	}
	typed, restConfig, err := k8sclient.GetKubeClientWithConfig(o.Kubeconfig)
	if err != nil {
		return nil, nil, err
	}
	dyn, err := k8sclient.NewDynamicClientForConfig(restConfig)
	if err != nil {
		return nil, nil, err
	}

	return typed, dyn, nil
}

// read is Read with the clients supplied.
func read(ctx context.Context, typed kubernetes.Interface, dyn dynamic.Interface, opts Options) (Result, error) {
	if err := opts.validate(); err != nil {
		return Result{}, err
	}

	within := opts.scope()

	var helmRead, argoRead inventoryRead
	var err error
	if readsHelm(opts.Deployer) {
		if helmRead, err = helmReleases(ctx, typed, within); err != nil {
			return Result{}, err
		}
	} else if argoRead, err = argoApplications(ctx, dyn, within); err != nil {
		return Result{}, err
	}

	return combine(opts.Deployer, opts.Components, helmRead, argoRead)
}

// readsHelm reports whether d installs components as Helm releases, which
// decides the one reader a read runs.
//
// The two are exclusive per deployer. helm, helmfile, terraform, flux and fleet
// write a Helm release per component and no Application. argocd and argocd-helm write an
// Application per component and no per-component release; argocd-helm's one
// Helm release is the app-of-apps, which is no component. Reading the other
// source would only let a record the deployer never wrote stand in for the
// component, and would demand permissions the deployer never needed: a 403 on
// applications.argoproj.io would fail a cluster that has no Argo CD at all.
func readsHelm(d Deployer) bool {
	return d != DeployerArgoCD && d != DeployerArgoCDHelm
}

// validate refuses a request that cannot be answered, before any cluster is
// contacted. An unknown deployer is the dangerous one: no record would match
// its transform, and the read would report a fully-deployed cluster as having
// nothing installed.
func (o Options) validate() error {
	known := false
	for _, d := range allDeployers {
		if o.Deployer == d {
			known = true

			break
		}
	}
	if !known {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("the installed inventory was requested for deployer %q, whose release naming this build "+
				"does not know; pass one of %s", o.Deployer, strings.Join(deployerNames(), ", ")))
	}

	if o.Client != nil || o.DynamicClient != nil {
		if readsHelm(o.Deployer) && o.Client == nil || !readsHelm(o.Deployer) && o.DynamicClient == nil {
			field := "Options.DynamicClient"
			if readsHelm(o.Deployer) {
				field = "Options.Client"
			}
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("inventory deployer %q requires %s when injecting a client", o.Deployer, field))
		}
	}
	if o.MaxPages < 0 {
		return errors.New(errors.ErrCodeInvalidRequest, "inventory MaxPages must not be negative")
	}
	if len(o.ArgoNamespaces) > 0 && len(o.Namespaces) == 0 {
		return errors.New(errors.ErrCodeInvalidRequest, "inventory ArgoNamespaces requires non-empty Namespaces")
	}
	for _, namespaces := range [][]string{o.Namespaces, o.ArgoNamespaces} {
		seenNamespaces := make(map[string]struct{}, len(namespaces))
		for _, namespace := range namespaces {
			if problems := validation.IsDNS1123Label(namespace); len(problems) > 0 {
				return errors.New(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("inventory namespace %q is not a namespace name: %s", namespace, strings.Join(problems, "; ")))
			}
			if _, duplicate := seenNamespaces[namespace]; duplicate {
				return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("inventory namespace %q was requested twice", namespace))
			}
			seenNamespaces[namespace] = struct{}{}
		}
	}

	if len(o.Components) == 0 {
		return errors.New(errors.ErrCodeInvalidRequest,
			"the installed inventory was requested for no components, so it could only report that nothing is "+
				"installed; pass the components being compared")
	}

	seen := make(map[string]struct{}, len(o.Components))
	for _, c := range o.Components {
		if c.Name == "" {
			return errors.New(errors.ErrCodeInvalidRequest,
				"the installed inventory was requested for a component with no name")
		}
		if _, duplicate := seen[c.Name]; duplicate {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("component %q was requested twice, and the two entries could name different "+
					"namespaces", c.Name))
		}
		seen[c.Name] = struct{}{}
	}

	return nil
}

func deployerNames() []string {
	names := make([]string, 0, len(allDeployers))
	for _, d := range allDeployers {
		names = append(names, string(d))
	}

	return names
}

// matchKind is how a record name reads as a component's.
//
// The order is the precedence: a primary record beats an injected one, so a
// component genuinely named "<x>-post" claims a record of that name rather
// than ceding it to a non-existent "<x>". Unplaced is a prefixed Argo CD
// Application whose destination is none of the component's namespaces: too
// loose to version from, too close to drop, since a component that drops out
// reads as newly installed.
type matchKind int

const (
	matchNone matchKind = iota
	matchUnplaced
	matchInjected
	matchPrimary
)

// combine maps the reader's records onto one version table.
//
// Only one reader runs per deployer (see readsHelm), so the other's records
// are empty; the merge is kept so the two shapes fold the same way. Presence
// in the table is what counts as an answer, including an empty version: that
// is the reader saying it found the component and could not establish its
// version, which is a finding rather than a gap.
func combine(d Deployer, comps []Component, helmRead, argoRead inventoryRead) (Result, error) {
	helmMapped, err := installedVersions(d, comps, helmRead.Releases)
	if err != nil {
		return Result{}, err
	}
	argoMapped, err := installedVersions(d, comps, argoRead.Releases)
	if err != nil {
		return Result{}, err
	}
	versions, unproven := helmMapped.versions, helmMapped.unproven
	for name, version := range argoMapped.versions {
		if _, answered := versions[name]; answered {
			continue
		}
		versions[name] = version
		if records, ok := argoMapped.unproven[name]; ok {
			if unproven == nil {
				unproven = make(map[string][]UnprovenRecord)
			}
			unproven[name] = records
		}
	}
	// Only Helm records carry a stamp (stamped requires sourceHelm), so
	// provenance comes from the Helm mapping alone.
	return Result{
		Versions:          versions,
		Stamped:           helmMapped.stamped,
		PassedOverStamped: helmMapped.passedOverStamped,
		Owned:             helmMapped.owned,
		Unproven:          unproven,
		Source: SourceInfo{
			Helm: HelmInfo{
				Read:             readsHelm(d),
				Records:          helmRead.Records,
				Unattributed:     helmRead.Unattributed,
				Unreadable:       helmRead.Unreadable,
				Uninstalled:      helmMapped.counts.uninstalled,
				StampedUnmatched: helmMapped.counts.stampedUnmatched,
			},
			Argo: ArgoInfo{
				Read:         !readsHelm(d),
				Applications: argoRead.Records,
				Unattributed: argoRead.Unattributed,
				Unreadable:   argoRead.Unreadable,
				Remote:       argoRead.Remote,
				Unplaced:     argoMapped.counts.unplaced,
			},
		},
	}, nil
}

// mapping is one reader's records mapped onto components.
type mapping struct {
	versions map[string]string

	// stamped names the components whose chosen install carries an AICR
	// stamp, or beside which a stamped injected folder sits in the chosen
	// install's namespace. It is provenance for the comparison to spend,
	// kept beside the versions because the stamp is read off the same
	// records and not recoverable from a version string.
	stamped map[string]bool

	// passedOverStamped names stamped candidates selection passed over
	// for an unstamped chosen install, beside stamped because the two are
	// the provenance split the comparison spends: chosen or not.
	passedOverStamped map[string][]Record

	// owned names the components whose chosen record carries a
	// header.LabelComponent label equal to the component's name.
	owned map[string]bool

	// unproven names the records behind each component this reader left
	// unversioned.
	unproven map[string][]UnprovenRecord

	counts mappingCounts
}

// mappingCounts is what the mapping dropped or could not place, as opposed to
// what the readers did. Only Helm records can be uninstalled or stamped, and
// only Argo records can be unplaced.
type mappingCounts struct {
	uninstalled      int
	stampedUnmatched int
	unplaced         int
}

// installedVersions maps one reader's records onto component versions.
func installedVersions(d Deployer, comps []Component, records []installedRelease) (mapping, error) {
	var counts mappingCounts
	candidates := make(map[int][]installedRelease, len(comps))
	// injectedStampedNS lists, per component, the namespaces of its stamped
	// injected folders that were not uninstalled. It records provenance
	// only: an injected folder never supplies the component version, and
	// it counts only beside a chosen install in the same namespace.
	injectedStampedNS := make(map[int][]string)
	for _, record := range records {
		index, kind := attributeRecord(d, comps, record)
		switch {
		case kind == matchNone:
			// Dropped: the overwhelming majority of a real cluster is
			// workloads this project knows nothing about. A stamped one is
			// counted instead: it means the mapping no longer recognizes
			// a release stamped as AICR's.
			if stamped(record) {
				counts.stampedUnmatched++
			}
		case kind == matchInjected:
			// Absorbed for versioning: an injected folder's chart is
			// AICR-authored scaffolding stamped with the AICR release
			// version, never the component's payload version. A stamped
			// one still records that AICR installed the component where
			// the folder sits, beside a chosen install there.
			if stamped(record) && record.Status != helmStatusUninstalled {
				injectedStampedNS[index] = append(injectedStampedNS[index], record.installNamespace())
			}
		case record.Source == sourceHelm && record.Status == helmStatusUninstalled:
			counts.uninstalled++
		case kind == matchUnplaced:
			// An unreadable record stays unreadable. The reader already
			// counted it.
			if !record.Unproven {
				record.UnprovenReason = UnprovenUnplaced
				counts.unplaced++
			}
			record.Unproven = true
			candidates[index] = append(candidates[index], record)
		default:
			candidates[index] = append(candidates[index], record)
		}
	}

	// Walked in component order rather than map order so that a cluster with
	// two ambiguous components reports the same one every run.
	out := mapping{versions: make(map[string]string, len(candidates)), counts: counts}
	for i := range comps {
		found := candidates[i]
		if len(found) == 0 {
			continue
		}
		// Present with no version, which fails the run. There is no install
		// to choose between when none of them establishes one.
		if allUnproven(found) {
			out.versions[comps[i].Name] = ""
			out.markUnproven(comps[i].Name, found)

			continue
		}
		chosen, err := resolveInstall(comps[i], found)
		if err != nil {
			return mapping{}, err
		}
		// Provenance follows the chosen record, which supplied the version
		// below, with one addition: a stamped injected folder in the
		// chosen install's namespace counts with it, without supplying the
		// version. A stamped install in another namespace must not stamp
		// a version an unstamped record supplied. Stamped candidates it
		// passed over are kept beside that denial, naming a stamped
		// install somewhere without authenticating this version.
		// A label counts only for the component name attribution already
		// chose, and only from a deployed record: Helm merges release
		// labels into a revision even when the upgrade that wrote it
		// failed or is still pending, and an unfinished attempt did not
		// install anything. A value naming another component is ignored
		// rather than used to re-attribute the record.
		if found[chosen].Status == helmStatusDeployed && found[chosen].ComponentLabel == header.LabelComponentValue(comps[i].Name) {
			out.markOwned(comps[i].Name)
		}
		if stamped(found[chosen]) || slices.Contains(injectedStampedNS[i], found[chosen].installNamespace()) {
			out.markStamped(comps[i].Name)
		} else {
			for j, record := range found {
				if j != chosen && stamped(record) {
					if out.passedOverStamped == nil {
						out.passedOverStamped = make(map[string][]Record)
					}
					name := comps[i].Name
					out.passedOverStamped[name] = append(out.passedOverStamped[name], publicRecord(record, false))
				}
			}
		}
		version := versionFor(found[chosen], comps[i])
		out.versions[comps[i].Name] = version
		if named := unversionedBy(found, chosen); version == "" && len(named) > 0 {
			out.markUnproven(comps[i].Name, named)
		}
	}

	return out, nil
}

// unversionedBy is the records to name, in reader order, on a component the
// install at chosen left unversioned. Those are that install when it is
// unproven, and every unplaced Application. Any other unproven record was
// passed over by resolveInstall and did not decide the row, so naming it would
// blame an install the comparison never used.
func unversionedBy(records []installedRelease, chosen int) []installedRelease {
	var out []installedRelease
	for i, record := range records {
		if (i == chosen && record.Unproven) || record.UnprovenReason == UnprovenUnplaced {
			out = append(out, record)
		}
	}

	return out
}

// markStamped records that component's install carries an AICR stamp.
func (m *mapping) markStamped(component string) {
	if m.stamped == nil {
		m.stamped = make(map[string]bool)
	}
	m.stamped[component] = true
}

// markOwned records that component's chosen record carries AICR's component
// label for it.
func (m *mapping) markOwned(component string) {
	if m.owned == nil {
		m.owned = make(map[string]bool)
	}
	m.owned[component] = true
}

// markUnproven names records as the ones that left component unversioned.
func (m *mapping) markUnproven(component string, records []installedRelease) {
	if m.unproven == nil {
		m.unproven = make(map[string][]UnprovenRecord)
	}
	m.unproven[component] = unprovenRecords(records)
}

// unprovenRecords names records none of which could version their component,
// in reader order.
func unprovenRecords(records []installedRelease) []UnprovenRecord {
	out := make([]UnprovenRecord, len(records))
	for i, record := range records {
		reason := record.UnprovenReason
		if reason == "" {
			reason = UnprovenUnreadable
		}
		out[i] = UnprovenRecord{
			Source:    string(record.Source),
			Name:      record.Name,
			Namespace: record.Namespace,
			Reason:    reason,
		}
	}

	return out
}

// allUnproven reports records none of which can establish a version.
func allUnproven(records []installedRelease) bool {
	for i := range records {
		if !records[i].Unproven {
			return false
		}
	}

	return true
}

// resolveInstall picks the one record that is this component's install and
// returns its index in records.
//
// A release name is unique within a namespace and not across the cluster, so
// two tenants can hold the same chart at different versions while the version
// table holds one entry per component. The component's own namespaces, the
// registry default and the target recipe's, are the tiebreak, and failing to
// break the tie is an error rather than a pick:
// guessing which tenant's install the operator meant is not this tool's
// decision, and the wrong guess is an upgrade verdict for a cluster nobody is
// upgrading.
//
// A single install answers whatever namespace it is in. A deployment may
// legitimately sit in a namespace the caller did not name, so demanding one of
// an unambiguous install would fail a check that has nothing ambiguous about
// it.
//
// Ambiguity is not always a namespace conflict, which is why the message
// counts installs and namespaces separately and lists each namespace once. Two
// Argo CD Applications under different name prefixes point at one destination
// namespace, so that shape is two installs in one namespace; repeating the
// namespace per record would assert a conflict that does not exist and hide
// the names that are the actual discriminator.
func resolveInstall(c Component, records []installedRelease) (int, error) {
	if len(records) == 1 {
		return 0, nil
	}

	var expected []int
	names := make([]string, 0, len(records))
	seen := make(map[string]struct{}, len(records))
	namespaces := make([]string, 0, len(records))
	for i, record := range records {
		names = append(names, record.Name)
		if _, duplicate := seen[record.Namespace]; !duplicate {
			seen[record.Namespace] = struct{}{}
			namespaces = append(namespaces, record.Namespace)
		}
		if slices.Contains(c.namespaces(), record.installNamespace()) {
			expected = append(expected, i)
		}
	}
	if len(expected) == 1 {
		return expected[0], nil
	}
	sort.Strings(names)
	sort.Strings(namespaces)

	// len(records) is always above one here, so the plural never has to be
	// conditioned; the namespaces are listed rather than counted for the same
	// reason in reverse.
	return -1, errors.NewWithContext(errors.ErrCodeConflict,
		fmt.Sprintf("component %q resolves to %d installs (%s) in namespaces (%s), and %d of them are in the %q "+
			"the registry declares, so which install to compare cannot be decided here",
			c.Name, len(records), strings.Join(names, ", "), strings.Join(namespaces, ", "),
			len(expected), c.Namespace),
		map[string]any{"component": c.Name, ctxKeyNamespace: c.Namespace})
}

// attributeRecord reports which component a record belongs to under d, as an
// index into comps, and how its name reads. It returns -1 for no match.
//
// The best match wins on the tier first and on the length of the matched
// component-side string second. Length matters only for the Argo rule, whose
// suffix match is not exclusive: a record ending in gpu-operator also ends in
// operator, and the longer name is the more specific reading.
func attributeRecord(d Deployer, comps []Component, record installedRelease) (int, matchKind) {
	best, bestKind, bestLen := -1, matchNone, -1
	for i := range comps {
		kind, matched := matchComponent(d, &comps[i], record)
		if kind == matchNone {
			continue
		}
		if kind < bestKind || (kind == bestKind && len(matched) <= bestLen) {
			continue
		}
		best, bestKind, bestLen = i, kind, len(matched)
	}

	return best, bestKind
}

// matchComponent reports how record's name reads as component c under d, and
// the component-side string that matched.
//
// Each deployer's rule is the inverse of what that deployer writes. helm and
// helmfile install under the component's own name (localformat's
// install-local-helm.sh), terraform's module sets release_name to the
// same name with the same -pre/-post/-readiness suffixes, and fleet sets
// helm.releaseName to that same name in every fleet.yaml and HelmOp, so
// Fleet's agent stores the release under it. Flux writes a HelmRelease with a name
// and a targetNamespace and never a releaseName, so helm-controller composes
// the release name from the two. Argo CD prepends a user-settable namePrefix
// to every child Application, which cannot be enumerated and need not end in a
// separator, so the match is a raw suffix — anchored by requiring the
// Application's destination namespace to be the component's, which is what
// keeps an unrelated workload whose name happens to end in a component's from
// being reported as that component.
func matchComponent(d Deployer, c *Component, record installedRelease) (matchKind, string) {
	switch d {
	case DeployerHelm, DeployerHelmfile, DeployerTerraform, DeployerFleet:
		return matchName(record.Name, c.Name, false)
	case DeployerFlux:
		return matchFlux(c, record)
	case DeployerArgoCD, DeployerArgoCDHelm:
		return matchArgo(c, record)
	default:
		return matchNone, ""
	}
}

// matchFlux reads record as c's under flux, for any namespace c may be in.
//
// The release's own target namespace is a candidate too: it is the
// targetNamespace helm-controller composed the name from. That recovers an install in a
// namespace the caller did not name, such as one the registry default has
// since moved away from.
func matchFlux(c *Component, record installedRelease) (matchKind, string) {
	namespaces := c.fluxTargetNamespaces()
	if ns := record.installNamespace(); ns != "" {
		namespaces = append(namespaces, ns)
	}
	best, matched := matchNone, ""
	for _, namespace := range namespaces {
		if kind := matchFluxName(record.Name, c.Name, namespace); kind > best {
			best, matched = kind, fluxReleaseName(c.Name, namespace)
		}
	}
	// A record that could not be read has no target namespace to compose
	// from, so a name merely ending in the component's places it: the
	// component then reads as installed with no version, which fails the run,
	// rather than vanishing, which reads as newly installed and does not.
	if best == matchNone && record.Unproven && strings.HasSuffix(record.Name, nameSeparator+c.Name) {
		return matchUnplaced, c.Name
	}

	return best, matched
}

// matchArgo reads record as c's under Argo CD.
//
// An Application named exactly as the bundle wrote it is c's wherever it
// deploys, since nothing else writes that name. A prefixed one is matched on
// a raw suffix, which an unrelated Application can share, so its destination
// must be one of c's namespaces; one that is not is unplaced rather than
// dropped, because dropping it would report a component installed under a
// moved namespace as new.
func matchArgo(c *Component, record installedRelease) (matchKind, string) {
	if kind, matched := matchName(record.Name, c.Name, false); kind != matchNone {
		return kind, matched
	}
	kind, matched := matchName(record.Name, c.Name, true)
	switch {
	case kind == matchNone:
		return matchNone, ""
	case slices.Contains(c.namespaces(), record.Namespace):
		return kind, matched
	case kind == matchPrimary:
		return matchUnplaced, matched
	default:
		return matchNone, ""
	}
}

// helm-controller's shortening of a release name: Helm's 53-character limit,
// and the 40 characters and 12 hex digits a longer name is cut to.
const (
	helmReleaseNameLimit = 53
	fluxShortenedHash    = 12
	fluxShortenedPrefix  = helmReleaseNameLimit - fluxShortenedHash - len(nameSeparator)
)

// fluxReleaseName is the release name helm-controller composes for a
// HelmRelease the flux deployer wrote. The deployer always sets
// spec.targetNamespace and never spec.releaseName, so this reproduces
// HelmRelease.GetReleaseName: "<targetNamespace>-<name>", falling back to the
// bare name when no target namespace is set. Either name over Helm's limit is
// cut to fluxShortenedPrefix characters and a hash of the whole.
func fluxReleaseName(name, namespace string) string {
	composed := name
	if namespace != "" {
		composed = namespace + nameSeparator + name
	}
	if len(composed) <= helmReleaseNameLimit {
		return composed
	}
	sum := sha256.Sum256([]byte(composed))

	return composed[:fluxShortenedPrefix] + nameSeparator + hex.EncodeToString(sum[:])[:fluxShortenedHash]
}

// matchFluxName is matchName for a name helm-controller composed. A phase is
// composed on before the name is, because the shortening hashes the whole.
func matchFluxName(recordName, component, namespace string) matchKind {
	if recordName == fluxReleaseName(component, namespace) {
		return matchPrimary
	}
	for _, phase := range injectedFolderPhases {
		if recordName == fluxReleaseName(component+nameSeparator+phase, namespace) {
			return matchInjected
		}
	}

	return matchNone
}

// matchName reads a record name as want, or as one of want's injected folders.
// want is tested before any phase so a component whose own name ends in a
// phase is not stripped down to a component that does not exist.
func matchName(recordName, want string, suffix bool) (matchKind, string) {
	if want == "" {
		return matchNone, ""
	}
	if nameIs(recordName, want, suffix) {
		return matchPrimary, want
	}
	for _, phase := range injectedFolderPhases {
		if nameIs(recordName, want+nameSeparator+phase, suffix) {
			return matchInjected, want
		}
	}

	return matchNone, ""
}

func nameIs(recordName, want string, suffix bool) bool {
	if suffix {
		return strings.HasSuffix(recordName, want)
	}

	return recordName == want
}

// versionFor is the installed version of a component, per ADR-021 Decision 5
// plus the registry guard on the fallback.
//
// The guard is what makes a bundle generated before the stamp existed report
// nothing rather than reporting its wrapper's version as the payload's. A
// manifest-only or Kustomize component has no upstream chart, so the chart
// version of whatever carries it is by construction a wrapper version.
//
// A Helm record answers only when its newest revision is deployed; see
// helmStatusDeployed.
//
// The branch is on Source and not on the annotations being absent: an Argo
// Application carries none at all, which is a different fact from a chart
// whose metadata declared none, and only the latter licenses the fallback. A
// stamp present but empty answers empty rather than falling through, because
// falling through would report the wrapper version the stamp exists to
// replace.
func versionFor(record installedRelease, c Component) string {
	if record.Unproven {
		return ""
	}
	if record.Source == sourceHelm {
		if record.Status != helmStatusDeployed {
			return ""
		}
		if version, ok := record.Annotations[header.AnnotationComponentVersion]; ok {
			if stampsWrapperVersion(record, c) {
				return ""
			}

			return version
		}
	}
	if c.HasUpstreamChart {
		return record.ChartVersion
	}

	return ""
}

// stampsWrapperVersion reports a component-version stamp that carries the
// wrapper's own version rather than the payload's.
//
// The wrapper writer has no payload version to stamp for a component that pins
// neither a chart version nor a Kustomize tag, and stamps the AICR build
// version in its place — into generated-by as well, which is what makes the
// fallback detectable. Reading it as a payload version reports an unchanged
// component as changed, because the recipe side answers nothing at all for the
// same component.
//
// Equality alone would also catch a component genuinely pinned to whatever
// string AICR is released at. An upstream chart pin is what rules that out: it
// is precisely what the fallback lacks, so a component that has one is never
// the case this is looking for.
func stampsWrapperVersion(record installedRelease, c Component) bool {
	if c.HasUpstreamChart {
		return false
	}
	generatedBy, ok := record.Annotations[header.AnnotationGeneratedBy]

	return ok && generatedBy == record.Annotations[header.AnnotationComponentVersion]
}

// stamped reports a record stamped as AICR's. Either annotation counts: a
// wrapper carries both, and a record with one and not the other is still
// stamped as AICR's under a mapping that no longer recognizes it.
func stamped(record installedRelease) bool {
	if record.Source != sourceHelm {
		return false
	}
	if _, ok := record.Annotations[header.AnnotationComponentVersion]; ok {
		return true
	}
	_, ok := record.Annotations[header.AnnotationGeneratedBy]

	return ok
}
