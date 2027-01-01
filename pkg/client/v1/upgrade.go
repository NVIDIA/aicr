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

package aicr

import (
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"aicr.run/pkg/artifact"
	"aicr.run/pkg/bundler"
	"aicr.run/pkg/bundler/bundleinfo"
	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/bundler/deployer/flux"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/inventory"
	k8sclient "aicr.run/pkg/k8s/client"
	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/serializer"
	"aicr.run/pkg/upgrade"
	"aicr.run/pkg/validator/derive"
	"gopkg.in/yaml.v3"
)

// FromCluster is the UpgradeCheckRequest.From value that reads the `from`
// table off a live cluster rather than an artifact. It is a third kind of
// source beside a file path and a cm:// URI, not a mode flag: it answers the
// same question the artifact forms do, from the one place that knows what is
// actually installed.
const FromCluster = "cluster"

// UpgradeCheckRequest names the two sides of an upgrade check and the deployer
// its steps are scoped to.
type UpgradeCheckRequest struct {
	// From is the source artifact: a recipe file, a cm:// ConfigMap URI, or a
	// bundle directory (recognized by the recipe.yaml at its root).
	// FromCluster reads the installed inventory off the cluster instead.
	From string

	// To is the target artifact, in the same forms as From except
	// FromCluster. Empty re-resolves From's own criteria against this binary's
	// registry, which answers "am I behind, and does catching up hurt?" rather
	// than "is this move safe?", and is rejected when From is the cluster,
	// which carries no criteria to re-resolve.
	To string

	// Deployer scopes the rendered steps. Required whenever any result carries
	// a manual or blocked verdict; see upgrade.RequiresDeployer for why it
	// cannot be inferred. A cluster read requires it unconditionally and
	// earlier, because the release names it maps encode the deployer.
	Deployer string

	// Kubeconfig is the cluster both the cm:// artifact form and the cluster
	// read resolve through, and is resolved once for every client either
	// builds: a second authentication path could land on a different context,
	// and a report assembled from two clusters is a confident wrong answer.
	Kubeconfig string

	// ScanAtRisk turns on or off the two advisory cluster checks: the
	// at-risk scan, which reports the objects the crossed transition records
	// name that carry no deployer ownership marker, and the CRD owner check,
	// which lists the CRDs the target installs from manifest files that
	// another Helm release, or no release, owns, and reads every CRD on the
	// cluster to do so. upgrade.CRDOwnersReport says which CRDs it covers.
	//
	// It is an axis of its own rather than a consequence of From, per ADR-021
	// Decision 5: the scan needs a cluster wherever the `from` table came
	// from, so comparing two bundles while scanning a live cluster is a
	// legitimate combination. A FromCluster run implies it.
	//
	// Three-valued because of that implication, which a bool cannot argue
	// with: nil leaves the implication in force, a pointer to true asks for
	// the scan whatever the source, and a pointer to false suppresses it even
	// for a cluster read. An explicit refusal wins, and the report then
	// accounts for the two empty sections with NotScannedDeclined and
	// CRDOwnersDeclined rather than reporting a cluster that was there as one
	// never offered.
	ScanAtRisk *bool
}

// UpgradeReport is the report UpgradeCheck returns. It is a transparent alias
// of upgrade.Report rather than a restatement of it: the report is already a
// projection built for consumers, so copying it here would add a second shape
// to keep in step with the first for no gain.
type UpgradeReport = upgrade.Report

// WriteUpgradeReportTable writes a human-readable upgrade-check table.
//
// Re-exported so pkg/cli renders the report without importing pkg/upgrade,
// mirroring WriteSnapshotDiffTable. The rendering itself stays beside the
// report shape and its goldens.
func WriteUpgradeReportTable(w io.Writer, report *UpgradeReport) error {
	if w == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "upgrade report table writer is required (got nil)")
	}
	if report == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "upgrade report is required (got nil)")
	}
	return upgrade.WriteTable(w, report)
}

// UpgradeCheck compares two artifacts against the ADR-021 transition records
// this binary's registry references, and returns the report.
//
// The recipe and bundle input forms share this one code path: a bundle is read
// through the recipe.yaml it embeds, never by fingerprinting deployer-specific
// layout files. A directory without one is neither a recipe nor a bundle and is
// rejected rather than misread.
//
// Records are loaded and validated before matching. Both fail closed, because
// "a record exists and I could not read it" is not "no record exists", and a
// record the well-formedness rules would reject must not lend a component a
// verdict it cannot support.
//
// The operation adds no facade timeout of its own: the underlying LoadRecipe
// and record reads are each bounded, and the caller's context governs the whole.
//
// A FromCluster run reads the installed inventory instead of a `from`
// artifact. Records, matching and reporting are otherwise the same, with one
// asymmetry: the read states a version and no namespace, so the identity axis
// has nothing to compare and no relocation is reported against a cluster
// source. clusterIdentities says why the read cannot state one. A cluster that
// recognizes nothing is reported and never failed; the report's Source block
// is what separates an empty cluster from a kubeconfig on the wrong context.
//
// A Helm-sourced cluster read also logs one warning per run through the
// process logger, naming the removed components whose ownership it cannot
// establish from a stamp, with `components`, `reason`, and `remedy`
// attributes. A removed row carrying `unreadable` or `dual-driver`
// unproven records is left out of the warning, and nothing logs when no
// other unstamped removal remains. Absence of a warning does not
// establish that AICR installed the release either. The report carries
// no field for that set, so a caller that replaces the logger still
// receives it; only a handler that drops WARN records loses it. The
// deployed bundle or recipe remains the record of what AICR installed.
//
// Errors:
//   - ErrCodeInvalidRequest when the Client is nil or closed, ctx is nil, From
//     is empty, a bundle directory holds no recipe.yaml, To is omitted for an
//     artifact carrying no criteria or for a cluster read, a cluster read was
//     asked for without a Deployer, or a manual or blocked result needs a
//     Deployer that was not supplied.
//   - Loader, resolver, cluster-read and record errors propagate with their
//     own codes. The two advisory cluster checks, the at-risk scan and the
//     CRD owner check, are the exception: a failure of either is reported in
//     the section it could not fill, unless the caller's own context died,
//     which is ErrCodeCanceled or ErrCodeTimeout like anywhere else.
func (c *Client) UpgradeCheck(ctx context.Context, req UpgradeCheckRequest) (*UpgradeReport, error) {
	if c == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}
	c.mu.RLock()
	_, inventoryEnabled := c.dp.(*recipe.ArtifactProvider)
	c.mu.RUnlock()
	if inventoryEnabled {
		return nil, artifact.Invalid("artifact-upgrade-unsupported", "upgrade-check does not support an inventory-enabled client")
	}

	if req.From == "" {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"a source artifact is required: set --from (SDK: UpgradeCheckRequest.From)")
	}

	// Validated here, not only in pkg/cli: an unrecognized name matches no
	// explicit step group, so it would silently collect the remainder group,
	// which was authored for the deployers nobody named. Rendering somebody
	// else's steps is the failure deployer-scoping exists to prevent, so an
	// unknown value is rejected rather than approximated.
	deployer := req.Deployer
	if deployer != "" {
		parsed, perr := config.ParseDeployerType(deployer)
		if perr != nil {
			return nil, perr
		}
		deployer = parsed.String()
	}

	fromCluster := req.From == FromCluster
	// Stricter than the RequiresDeployer rule below, and checked before any
	// I/O rather than after the verdicts are in: that rule asks whether steps
	// will be rendered, while this one is what makes the read possible at all.
	if fromCluster && deployer == "" {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"a deployer is required to read the cluster: a release name encodes it (flux composes "+
				"<targetNamespace>-<name>, Argo CD prepends a user-settable prefix), so without one no "+
				"installed release maps to a component and the read could only report an empty cluster. "+
				"Set --deployer (SDK: UpgradeCheckRequest.Deployer) to one of: "+
				strings.Join(config.GetDeployerTypes(), ", "))
	}

	// The sentinel names the source side only. Left to the artifact path, it
	// would be read as a file named "cluster" and fail as not found.
	if req.To == FromCluster {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"--to must be an artifact (a recipe, a bundle, or a cm:// URI): a cluster carries no target to "+
				"upgrade to. A directory named cluster is reached as ./cluster")
	}

	var from *RecipeResult
	if !fromCluster {
		fromPath, err := artifactRecipePath(req.From)
		if err != nil {
			return nil, err
		}
		from, err = c.loadRecipe(ctx, fromPath, req.Kubeconfig, false)
		if err != nil {
			return nil, artifactConsumerError(err, "artifact-upgrade-unsupported")
		}
	}

	to, err := c.upgradeCheckTarget(ctx, req, from)
	if err != nil {
		return nil, err
	}

	// Snapshot the per-Client provider under the read lock so a concurrent
	// Close can't race the read; Add to inflight under the lock so Close's
	// drain observes the increment. Same protocol as LoadRecipe. Every call
	// that takes the lock itself is already done above, so the increment
	// cannot outlive a Close waiting on it.
	c.mu.RLock()
	if c.builder == nil {
		c.mu.RUnlock()
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized (or already closed)")
	}
	dp := c.dp
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	fromNames, toNames, skipped := c.objectNames(ctx, req, to)
	distinct := distinctRenamedManifests(ctx, req.From, from, req.To, to)
	fromTable, toTable := componentIdentities(from, fromNames, distinct), componentIdentities(to, toNames, distinct)
	var cluster clusterRead
	if fromCluster {
		cluster, err = c.clusterVersions(ctx, dp, req, deployer, to)
		if err != nil {
			return nil, err
		}
		fromTable = clusterIdentities(cluster.versions, toTable)
	}

	set, comps, err := recipe.LoadUpgradeRecords(ctx, dp)
	if err != nil {
		return nil, err
	}
	if err := set.Validate(comps); err != nil {
		return nil, err
	}

	results := upgrade.MatchIdentities(set, fromTable, toTable)
	var predecessorUnproven map[string][]upgrade.ReportUnproven
	if fromCluster {
		// Name the removals whose ownership this read cannot establish;
		// see warnUnattributedRemovals and inventory.Result.Stamped.
		// Nothing is suppressed.
		_, helmSourced := inventory.HelmReleaseName(inventory.Deployer(deployer), "", "")
		warnUnattributedRemovals(results, cluster.stamped, cluster.unproven, helmSourced)
		predecessorUnproven = carryReplacementDiagnostics(results, cluster.unproven, cluster.passedOverStamped)
	}
	if deployer == "" && upgrade.RequiresDeployer(results) {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"a deployer is required: at least one component needs operator steps, and steps differ per deployer. "+
				"Set --deployer (SDK: UpgradeCheckRequest.Deployer) to one of: "+
				strings.Join(config.GetDeployerTypes(), ", "))
	}

	atRisk, crdOwners, advisoryErr := c.upgradeCheckAdvisories(ctx, req, deployer, to, results)
	if advisoryErr != nil {
		return nil, advisoryErr
	}

	return upgrade.NewReport(results, upgrade.ReportOptions{
		From:                req.From,
		To:                  req.To,
		Deployer:            deployer,
		Source:              cluster.source,
		Unproven:            cluster.unproven,
		PredecessorUnproven: predecessorUnproven,
		PassedOverStamped:   cluster.passedOverStamped,
		AtRisk:              atRisk,
		CRDOwners:           crdOwners,
		ObjectNamesCompared: skipped == "",
		ObjectNamesSkipped:  skipped,
	}), nil
}

// clusterRead is a cluster read restated for the report. The zero value is an
// artifact comparison.
type clusterRead struct {
	versions map[string]string
	// stamped is the read's stamp provenance, carried through untouched:
	// warnUnattributedRemovals spends it, reportSourceFrom does not.
	stamped           map[string]bool
	source            *upgrade.ReportSource
	unproven          map[string][]upgrade.ReportUnproven
	passedOverStamped map[string][]upgrade.ReportPassedOver
}

// clusterVersions reads the installed inventory as the `from` table, and
// accounts for what produced it.
//
// A read that recognizes nothing is not an error. Every row then reads
// "added", and the Source block this returns beside the table is the only
// thing separating a bare cluster from a mapping that no longer matches what
// AICR installed.
func (c *Client) clusterVersions(ctx context.Context, dp recipe.DataProvider, req UpgradeCheckRequest,
	deployer string, to *RecipeResult) (clusterRead, error) {

	registry, err := recipe.GetComponentRegistryFor(dp)
	if err != nil {
		return clusterRead{}, err
	}
	result, err := c.deps.readInventory(ctx, inventory.Options{
		Kubeconfig: req.Kubeconfig,
		Deployer:   inventory.Deployer(deployer),
		Components: withRecipeNamespaces(recipe.InventoryComponents(registry), to),
	})
	if err != nil {
		return clusterRead{}, err
	}

	unproven := reportUnprovenFrom(result.Unproven)
	// Passed-over stamped candidates ride their own field, never unproven:
	// they did not leave the component unversioned, because the chosen
	// record supplied its version. They name a stamped install selection
	// passed over, without authenticating the chosen version.
	passedOver := reportPassedOverFrom(result.PassedOverStamped)

	return clusterRead{
		versions: result.Versions,
		stamped:  result.Stamped,
		// Matched is the read count: it accounts for what the read
		// resolved, including records the warning names as unattributed.
		source: reportSourceFrom(result.Source, k8sclient.ResolveKubeconfigPath(req.Kubeconfig),
			len(result.Versions)),
		unproven:          unproven,
		passedOverStamped: passedOver,
	}, nil
}

// reportUnprovenFrom restates the records behind each component a read placed
// without a version.
func reportUnprovenFrom(unproven map[string][]inventory.UnprovenRecord) map[string][]upgrade.ReportUnproven {
	if len(unproven) == 0 {
		return nil
	}
	out := make(map[string][]upgrade.ReportUnproven, len(unproven))
	for component, records := range unproven {
		restated := make([]upgrade.ReportUnproven, len(records))
		for i, r := range records {
			restated[i] = upgrade.ReportUnproven{
				Source:    r.Source,
				Name:      r.Name,
				Namespace: r.Namespace,
				Reason:    string(r.Reason),
			}
		}
		out[component] = restated
	}

	return out
}

// reportPassedOverFrom restates stamped records selection passed over for
// an unstamped chosen install, per component.
func reportPassedOverFrom(passedOver map[string][]inventory.Record) map[string][]upgrade.ReportPassedOver {
	if len(passedOver) == 0 {
		return nil
	}
	out := make(map[string][]upgrade.ReportPassedOver, len(passedOver))
	for component, records := range passedOver {
		restated := make([]upgrade.ReportPassedOver, len(records))
		for i, r := range records {
			restated[i] = upgrade.ReportPassedOver{
				Source:    r.Source,
				Name:      r.Name,
				Namespace: r.Namespace,
			}
		}
		out[component] = restated
	}

	return out
}

// withRecipeNamespaces adds, to each component, the namespace the target
// recipe resolves it into.
//
// The registry default is not always where a component runs. An overlay or
// mixin can move it (os-talos moves gpu-operator to privileged-gpu-operator),
// and --inherit-from keeps a running component where it already was, which
// the target recipe then records. Flux composes the release name from that
// namespace and Argo CD deploys into it, so without it those installs match
// nothing and read as newly installed.
func withRecipeNamespaces(comps []inventory.Component, to *RecipeResult) []inventory.Component {
	if to == nil {
		return comps
	}
	resolved := make(map[string]string, len(to.Components))
	for _, ref := range to.Components {
		resolved[ref.Name] = ref.Namespace
	}
	for i := range comps {
		if ns := resolved[comps[i].Name]; ns != "" && ns != comps[i].Namespace {
			comps[i].Namespaces = append(comps[i].Namespaces, ns)
		}
	}

	return comps
}

// clusterIdentities is a cluster read restated as the matcher's `from` table.
//
// The read recovers a version and no other identity field, which is not an
// omission it could fill. It attributes a release to a component by name, and
// for flux and Argo CD that name is composed from candidate namespaces: a
// namespace is an input to the attribution rather than a fact recovered from
// it, and helm, helmfile and terraform match on the bare name and recover none
// at all.
// Chart, source, path, type and the manifest file sets are likewise in no
// record the read decodes.
//
// So each component takes its identity from the target, toTable, and only its
// version from the cluster: the read claims no move it cannot see. Leaving the
// fields empty instead is not neutral, because upgrade.identityChanges reads
// an empty manifest file set as a stated one, and every manifest-based
// component would then report its files as added.
func clusterIdentities(versions map[string]string, toTable map[string]upgrade.Identity) map[string]upgrade.Identity {
	if versions == nil {
		return nil
	}
	table := make(map[string]upgrade.Identity, len(versions))
	for name, version := range versions {
		id := toTable[name]
		id.Version = version
		table[name] = id
	}

	return table
}

// carryReplacementDiagnostics moves diagnostics keyed by a departing
// component onto its arriving component's replaced row. Matching consumes
// the departing component, and the report looks diagnostics up by the
// arriving row's name only, so without the move a predecessor's unproven or
// passed-over stamped records would vanish when a declared replacement
// joins it. Predecessor unproven records move into their own returned map
// so ReportComponent.Unproven keeps its component-only contract; verdict
// and steps are the declaration's and are not touched.
func carryReplacementDiagnostics(
	results []upgrade.ComponentResult,
	unproven map[string][]upgrade.ReportUnproven,
	passedOver map[string][]upgrade.ReportPassedOver,
) map[string][]upgrade.ReportUnproven {

	var predecessorUnproven map[string][]upgrade.ReportUnproven
	for _, r := range results {
		if r.Change != upgrade.ChangeReplaced || r.ReplacedComponent == "" {
			continue
		}
		if records, ok := unproven[r.ReplacedComponent]; ok {
			if predecessorUnproven == nil {
				predecessorUnproven = make(map[string][]upgrade.ReportUnproven)
			}
			predecessorUnproven[r.Component] = append(predecessorUnproven[r.Component], records...)
			delete(unproven, r.ReplacedComponent)
		}
		if records, ok := passedOver[r.ReplacedComponent]; ok {
			passedOver[r.Component] = append(passedOver[r.Component], records...)
			delete(passedOver, r.ReplacedComponent)
		}
	}
	return predecessorUnproven
}

// announceUnattributedRemovals is the warning hook for removed rows whose
// ownership the cluster read cannot establish, a variable so tests can
// observe the announcement without logger setup.
var announceUnattributedRemovals = func(components []string) {
	slog.Warn("upgrade-check reports removed rows whose ownership cannot be established from a release stamp",
		"components", components,
		"reason", "AICR direct upstream installs are also unstamped, and a stamp is recorded chart metadata, not verified ownership",
		"remedy", "compare against the bundle or recipe you deployed, which is your record of what AICR installed")
}

// warnUnattributedRemovals logs once, naming the ordinary removed rows
// whose ownership this read cannot establish. It changes no row, and
// nothing is suppressed.
//
// The named set is the decision this function owns: rows from a
// Helm-sourced read (helmSourced) whose component is absent from
// stamped, where stamped is inventory.Result.Stamped. Rows carrying
// unproven records are left out, since that diagnostic already explains
// the row; a passed-over stamp in PassedOverStamped does not settle
// ownership, so a row whose only diagnostic is a passed-over stamp is
// still named. Stamped rows are not named, and silence on them is not
// verified ownership: see inventory.Result.Stamped for what a stamp
// does and does not establish. An Argo CD read passes helmSourced
// false and never warns.
//
// The set is defined against matched results, never the from table: a
// declared replacement has already joined its predecessor during
// matching, so no removed row exists for a joined predecessor. Version
// and replaced rows are never named, and artifact comparisons never
// reach this function.
func warnUnattributedRemovals(results []upgrade.ComponentResult, stamped map[string]bool,
	unproven map[string][]upgrade.ReportUnproven, helmSourced bool) {

	if !helmSourced {
		return
	}
	var names []string
	for _, r := range results {
		if r.Change != upgrade.ChangeRemoved || stamped[r.Component] {
			continue
		}
		if len(unproven[r.Component]) == 0 {
			names = append(names, r.Component)
		}
	}
	if len(names) > 0 {
		announceUnattributedRemovals(names)
	}
}

// reportSourceFrom restates a read's account of itself for the report.
//
// The two readers keep their own shapes and their own field names, and their
// counts are never summed: the Helm side counts storage records, so one
// release with ten retained revisions contributes ten, while the Argo side
// counts Applications, of which a component has one.
//
// Matched is len(Versions) rather than a count of report rows, which cannot
// answer it: a component installed at the target version produces no row, so
// the rows do not distinguish "found, unchanged" from "never found".
//
// Context is left unset. The read recovers no single answer for it: a merged
// KUBECONFIG names several files and an in-cluster run names none. The
// renderer prints the gap as unknown rather than dropping the line.
func reportSourceFrom(info inventory.SourceInfo, kubeconfig string, matched int) *upgrade.ReportSource {
	return &upgrade.ReportSource{
		Kubeconfig: kubeconfig,
		Matched:    matched,
		Helm: upgrade.ReportSourceHelm{
			Read:             info.Helm.Read,
			Records:          info.Helm.Records,
			Unattributed:     info.Helm.Unattributed,
			Unreadable:       info.Helm.Unreadable,
			Uninstalled:      info.Helm.Uninstalled,
			StampedUnmatched: info.Helm.StampedUnmatched,
		},
		Argo: upgrade.ReportSourceArgo{
			Read:         info.Argo.Read,
			Applications: info.Argo.Applications,
			Unattributed: info.Argo.Unattributed,
			Unreadable:   info.Argo.Unreadable,
			Remote:       info.Argo.Remote,
			Unplaced:     info.Argo.Unplaced,
		},
	}
}

// upgradeCheckAdvisories fills the report's two advisory sections, which read
// the cluster on the same terms: a cluster read implies them, ScanAtRisk asks
// for or refuses them, and a nil section is one NewReport reports as offline.
func (c *Client) upgradeCheckAdvisories(ctx context.Context, req UpgradeCheckRequest, deployer string,
	to *RecipeResult, results []upgrade.ComponentResult) (*upgrade.AtRiskReport, *upgrade.CRDOwnersReport, error) {

	// After the match and not before it: the scan looks only for the kinds the
	// crossed records name, and an upgrade that is not being made cannot put
	// anything at risk. Scanning the whole record set instead would list
	// objects no jump here goes near.
	scanRequested := req.ScanAtRisk != nil && *req.ScanAtRisk
	scanRefused := req.ScanAtRisk != nil && !*req.ScanAtRisk

	switch {
	case scanRefused:
		// Tested before the implication rather than after it: a refusal the
		// caller stated is the one thing FromCluster must not talk over. The
		// sections are filled here instead of being left to NewReport's offline
		// default, which would report access that existed as access nobody had.
		return &upgrade.AtRiskReport{Reason: upgrade.NotScannedDeclined},
			&upgrade.CRDOwnersReport{Reason: upgrade.CRDOwnersDeclined}, nil
	case req.From == FromCluster || scanRequested:
		atRisk, err := c.upgradeCheckScan(ctx, req.Kubeconfig, upgrade.AffectedKinds(results))
		if err != nil {
			return nil, nil, err
		}
		crdOwners, err := c.upgradeCheckCRDOwners(ctx, req, deployer, to)
		if err != nil {
			return nil, nil, err
		}

		return atRisk, crdOwners, nil
	}

	return nil, nil, nil
}

// upgradeCheckScan runs the advisory at-risk scan, and returns a report for
// every failure the caller did not cause.
//
// A scan failure, such as an RBAC gap on a CRD or an apiserver that went
// away, fills the section's reason instead of aborting the run. The findings already stay
// out of the exit code per ADR-021 Decision 3, and an advisory feature taking
// down the comparison it annotates is that same trade made backwards.
//
// An abort is the exception, because it is not a finding. Decision 3 is about
// objects the scan reports: AICR blocking an upgrade over resources it does
// not own is a claim it has not earned. A caller who pressed Ctrl-C, or whose
// deadline expired, asked for no answer at all, and handing them a report with
// a nil error says the comparison stands.
func (c *Client) upgradeCheckScan(ctx context.Context, kubeconfig string,
	kinds []upgrade.ResourceKind) (*upgrade.AtRiskReport, error) {

	result, err := c.deps.scanAtRisk(ctx, inventory.AtRiskOptions{
		Kubeconfig: kubeconfig,
		Kinds:      atRiskKinds(kinds),
	})
	if err != nil {
		// The caller's context, not err, tells an abort from a failure.
		// pkg/inventory codes its own step timeout exactly as it codes the
		// caller's deadline.
		if aborted := ctx.Err(); aborted != nil {
			return nil, errors.WrapCtxErrWithContext(aborted, errors.ErrCodeTimeout,
				"the upgrade check was aborted while scanning for resources an upgrade could disturb",
				map[string]any{"scanError": err.Error()})
		}
		slog.Warn("at-risk scan failed; the upgrade comparison is unaffected", "error", err)

		return &upgrade.AtRiskReport{Reason: "the scan failed: " + err.Error()}, nil
	}

	return atRiskReportFrom(result), nil
}

// bundleCRDOwners returns the release the bundle at dir installs each CRD in
// its recipe's manifest files from, read from the bundle's own copy of each
// file and its own record of the release that renders it, and each release
// whose CRDs cannot all be known or have no namespace to be compared in.
// reason is set, with neither, for a bundle that cannot answer: one with no
// record, or one built for a deployer other than d.
func bundleCRDOwners(ctx context.Context, dir string, d inventory.Deployer,
	to *RecipeResult) (owners []inventory.CRDOwner, unknown []inventory.UnknownRelease, reason string, err error) {

	info, err := bundleinfo.Read(ctx, dir)
	if err != nil {
		if stderrors.Is(err, errors.New(errors.ErrCodeNotFound, "")) {
			return nil, nil, upgrade.CRDOwnersBundleNoRecord, nil
		}
		return nil, nil, "", err
	}
	if info.Build.Deployer != string(d) {
		return nil, nil, fmt.Sprintf("the target bundle was built for the %q deployer, and the check was asked "+
			"about %q; check a bundle built for that deployer", info.Build.Deployer, d), nil
	}
	// Only a deployed component takes a release name. recipe.yaml also keeps
	// one the selected profile's install gate turned off.
	var deployed []string
	for i := range to.internal.ComponentRefs {
		if to.internal.ComponentRefs[i].IsEnabled() {
			deployed = append(deployed, to.internal.ComponentRefs[i].Name)
		}
	}
	for i := range to.internal.ComponentRefs {
		ref := &to.internal.ComponentRefs[i]
		if !ref.IsEnabled() {
			continue
		}
		for _, pre := range []bool{true, false} {
			files := ref.ManifestFiles
			if pre {
				files = ref.PreManifestFiles
			}
			if len(files) == 0 {
				continue
			}
			release := manifestRelease(info.Layout.Releases, deployed, ref.Name, pre)
			if release == nil && pre && d != inventory.DeployerFlux {
				// The writer emits no "-pre" release when every pre-manifest
				// renders empty, so its absence installs no CRD. That is also
				// the only case in which it deploys a component of that name.
				// Flux emits one whenever pre-manifest files are listed.
				continue
			}
			if release == nil {
				return nil, nil, "", errors.New(errors.ErrCodeNotFound, fmt.Sprintf(
					"the bundle records no release for the manifest files of component %s", ref.Name))
			}
			installedAs, _ := inventory.HelmReleaseName(d, release.Name, release.Namespace)
			if d == inventory.DeployerFlux && release.Namespace == "" {
				// helm-controller names it from the bundle's Flux namespace.
				installedAs = ""
			}
			var names []string
			var unread string
			if d == inventory.DeployerFlux {
				names, unread, err = fluxCRDNames(ctx, dir, release, ref.Name, files)
			} else {
				names, unread, err = bundledCRDNames(ctx, dir, d, release, ref.Name, files)
			}
			if err != nil {
				return nil, nil, "", err
			}
			if unread == "" && len(names) > 0 && (installedAs == "" || release.Namespace == "") {
				unread = fmt.Sprintf("the bundle records no namespace for release %s of component %s, so the "+
					"CRDs it installs cannot be compared with the cluster", release.Name, ref.Name)
			}
			if unread != "" {
				unknown = append(unknown, inventory.UnknownRelease{Component: ref.Name, Release: installedAs,
					Namespace: release.Namespace, Reason: unread})
			}
			if installedAs == "" || release.Namespace == "" {
				// Nowhere to compare its known CRDs; see inventory.CRDOwners.
				continue
			}
			for _, name := range names {
				owners = append(owners, inventory.CRDOwner{Name: name, Component: ref.Name,
					Release: installedAs, Namespace: release.Namespace})
			}
		}
	}

	return owners, unknown, "", nil
}

// fluxReleaseChart is a Flux bundle's copies of the manifest files of one
// release, by the template name helm-controller gives each, and those names in
// the order the recipe lists the files. A file the bundle does not hold
// installs nothing and is left out of both.
type fluxReleaseChart struct {
	files map[string][]byte
	order []string
	// source is the file each template name stands for.
	source map[string]string
}

// fluxCRDNames returns the CRD names the release's manifest files install
// once helm-controller renders them. It renders the files as one chart, so a
// template can include a define from a partial beside it, in the context the
// bundle states: the release's chart name, version and namespace
// (derive.ReadFluxChart), the HelmRelease's values as the whole of .Values
// (the chart carries no values.yaml), and Helm's default and missing-key
// rule. A release the bundle holds none of the files for installs no CRD from
// them, and its chart and values are not read: with no "-post" release it is
// the upstream chart's.
//
// A reason the names cannot all be known comes second, with the names known
// all the same. Values the HelmRelease takes through valuesFrom are in a
// ConfigMap or Secret helm-controller reads only when it reconciles the
// release, so they leave the files with a template action unknown, and only
// those.
func fluxCRDNames(ctx context.Context, dir string, release *bundleinfo.Release, component string,
	files []string) ([]string, string, error) {

	held := fluxReleaseChart{files: map[string][]byte{}, source: map[string]string{}}
	for _, file := range files {
		data, err := bundledManifest(ctx, dir, inventory.DeployerFlux, release, component, file)
		if err != nil {
			return nil, "", err
		}
		if data == nil {
			continue
		}
		name := manifest.ChartTemplateName(release.Name, file)
		held.order = append(held.order, name)
		held.files[name] = data
		held.source[name] = file
	}
	if len(held.files) == 0 {
		return nil, "", nil
	}
	chart, built, err := derive.ReadFluxChart(dir, *release)
	if err != nil {
		return nil, "", err
	}
	if !built {
		return nil, "", errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"the bundle holds no Chart.yaml for release %s; the bundle is incomplete", release.Name))
	}
	values, err := bundleinfo.ReadHelmReleaseValues(dir, release.Manifest)
	if stderrors.Is(err, errors.New(errors.ErrCodeUnavailable, "")) {
		if _, static := manifest.StaticFiles(held.files); !static {
			return manifest.StaticCRDNames(held.order, held.files), fmt.Sprintf("release %s takes values through "+
				"spec.valuesFrom, which helm-controller reads from a ConfigMap or Secret only when it reconciles "+
				"the release, so the CRDs its templated manifest files install are not known until it renders",
				release.Name), nil
		}
		values, err = nil, nil
	}
	if err != nil {
		return nil, "", err
	}
	rendered, digest, err := renderFluxChart(held.files, manifest.RenderInput{
		ComponentName:  component,
		Namespace:      chart.Namespace,
		ChartName:      release.Name,
		RootValues:     values,
		SprigDefault:   true,
		HelmMissingKey: true,
	}, chart)
	if err != nil {
		return manifest.StaticCRDNames(held.order, held.files), fmt.Sprintf("the manifest files of component %s do not "+
			"render with release %s's values, so not all the CRDs they install are known: %s",
			component, release.Name, errors.Text(err)), nil
	}
	if digest {
		return manifest.StaticCRDNames(held.order, held.files), fmt.Sprintf("the CRDs the manifest files of "+
			"component %s install change with the artifact digest helm-controller adds to the chart version "+
			"of release %s, which the bundle does not record", component, release.Name), nil
	}
	var names []string
	var unread string
	for _, name := range held.order {
		found, err := manifest.CRDNames(rendered[name])
		if err != nil {
			if unread == "" {
				unread = fmt.Sprintf("the CRDs manifest file %s of component %s installs cannot be read: %s",
					held.source[name], component, errors.Text(err))
			}
			continue
		}
		names = append(names, found...)
	}
	return names, unread, nil
}

// renderFluxChart renders files, keyed by template name, as the one chart
// helm-controller renders them as, at the first of chart's versions. digest
// reports that the CRDs of a file differ at another, so they depend on an
// artifact digest no bundle or recipe records. Static files are returned as
// they are: nothing they install depends on input, nor on a partial or notes
// beside them that calls a function pkg/manifest does not provide.
func renderFluxChart(files map[string][]byte, input manifest.RenderInput, chart derive.FluxChart) (
	rendered map[string][]byte, digest bool, err error) {

	if static, complete := manifest.StaticFiles(files); complete {
		return static, false, nil
	}
	for _, version := range chart.Versions() {
		input.ChartVersion = version
		at, err := manifest.RenderChart(files, input)
		if err != nil {
			return nil, false, err
		}
		if rendered == nil {
			rendered = at
			continue
		}
		for name, data := range rendered {
			if !sameCRDs(data, at[name]) {
				return nil, true, nil
			}
		}
	}
	return rendered, false, nil
}

// sameCRDs reports whether two renders of one manifest file install the same
// CRDs, in any order, or hold ones that cannot be read alike.
func sameCRDs(a, b []byte) bool {
	if bytes.Equal(a, b) {
		return true
	}
	namesA, errA := manifest.CRDNames(a)
	namesB, errB := manifest.CRDNames(b)
	slices.Sort(namesA)
	slices.Sort(namesB)
	return (errA == nil) == (errB == nil) && slices.Equal(slices.Compact(namesA), slices.Compact(namesB))
}

// bundledCRDNames returns the CRD names in the bundle's copies of the
// manifest files the recipe lists under component, which the release installs
// as the deployer rendered them, passing over the partials and notes Helm
// does not deploy. A reason they cannot all be known comes second, with the
// names of the other files.
func bundledCRDNames(ctx context.Context, dir string, d inventory.Deployer, release *bundleinfo.Release,
	component string, files []string) ([]string, string, error) {

	var names []string
	var unread string
	for _, file := range files {
		if manifest.IsHelmPartial(file) || manifest.IsHelmNotes(file) {
			continue
		}
		data, err := bundledManifest(ctx, dir, d, release, component, file)
		if err != nil {
			return nil, "", err
		}
		found, err := manifest.CRDNames(data)
		if err != nil {
			if unread == "" {
				unread = fmt.Sprintf("the CRDs manifest file %s of component %s installs cannot be read: %s",
					file, component, errors.Text(err))
			}
			continue
		}
		names = append(names, found...)
	}
	return names, unread, nil
}

// fluxManifestRender renders a recipe's manifest files as a Flux bundle built
// by AICR version would have helm-controller render them: each release's
// files as one chart, named as the bundler names it and versioned with the
// AICR build, with Helm's default and missing-key rule. It refuses what a
// recipe does not record when the CRDs depend on it: for a component with no
// namespace, the bundle's Flux namespace, which helm-controller renders its
// templates in, and the artifact digest helm-controller adds to the chart
// version when the bundle is pulled from an OCI registry.
func fluxManifestRender(version string) recipe.ManifestRender {
	return func(ref *recipe.ComponentRef, pre bool, values map[string]any,
		files map[string][]byte) (map[string][]byte, error) {

		chartName := flux.ManifestChartName(*ref, pre)
		if _, static := manifest.StaticFiles(files); ref.Namespace == "" && !static {
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"component %s sets no namespace, so helm-controller renders release %s in the bundle's "+
					"Flux namespace, which a recipe does not record; the CRDs its templated manifest files "+
					"install are unknown", ref.Name, chartName))
		}
		input := ref.ManifestRenderInput(values)
		input.ChartName = chartName
		input.SprigDefault = true
		input.HelmMissingKey = true
		chart := make(map[string][]byte, len(files))
		for file, data := range files {
			chart[manifest.ChartTemplateName(chartName, file)] = data
		}
		rendered, digest, err := renderFluxChart(chart, input,
			derive.FluxChart{Version: deployer.NormalizeChartVersion(version), OCI: true})
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"the manifest files of component %s do not render as Flux renders release %s, "+
					"so not all the CRDs they install are known", ref.Name, chartName), err)
		}
		if digest {
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"the CRDs the manifest files of component %s install change with the artifact digest "+
					"helm-controller adds to the chart version of release %s when it pulls the bundle from "+
					"an OCI registry, which a recipe does not record", ref.Name, chartName))
		}
		out := make(map[string][]byte, len(files))
		for file := range files {
			if data, deployed := rendered[manifest.ChartTemplateName(chartName, file)]; deployed {
				out[file] = data
			}
		}
		return out, nil
	}
}

// bundledManifest returns the bundle's copy of a manifest file the recipe
// lists under component. Flux writes the file into the release's templates
// directory under its whole catalog path, unrendered; the other deployers
// write it rendered under its file name, leaving out a file whose render is
// empty, so a file missing from a release that is there is nil and installs
// no CRD.
func bundledManifest(ctx context.Context, dir string, d inventory.Deployer, release *bundleinfo.Release,
	component, file string) ([]byte, error) {

	if err := ctx.Err(); err != nil {
		return nil, errors.WrapCtxErr(err, errors.ErrCodeTimeout, "CRD owner check canceled")
	}
	if !filepath.IsLocal(filepath.FromSlash(file)) {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"manifest file %s of component %s is not a path inside a release", file, component))
	}
	name := path.Base(file)
	if d == inventory.DeployerFlux {
		name = file
	}
	data, exists, err := bundleinfo.ReadFile(dir, path.Join(release.Path, "templates", name))
	if err != nil {
		return nil, err
	}
	if exists {
		return data, nil
	}

	folder, err := os.Stat(filepath.Join(dir, filepath.FromSlash(release.Path)))
	if err != nil || !folder.IsDir() {
		return nil, errors.New(errors.ErrCodeNotFound, fmt.Sprintf(
			"the bundle holds no folder for release %s, so the CRDs component %s installs from %s are unknown",
			release.Name, component, file))
	}

	return nil, nil
}

// upgradeCheckCRDOwners compares the CRDs to installs from manifest files
// with the Helm release that owns each one on the cluster. It is advisory as
// upgradeCheckScan is: a failure fills the section's reason, and only the
// caller's own dead context fails the run.
//
// The manifest files are read from this client's data for a recipe and for
// no target at all, which both ask what would deploy now, and from a bundle's
// own copies for a bundle.
func (c *Client) upgradeCheckCRDOwners(ctx context.Context, req UpgradeCheckRequest, deployer string,
	to *RecipeResult) (*upgrade.CRDOwnersReport, error) {

	if deployer == "" {
		return &upgrade.CRDOwnersReport{Reason: upgrade.CRDOwnersNoDeployer}, nil
	}
	failed := func(err error) (*upgrade.CRDOwnersReport, error) {
		if aborted := ctx.Err(); aborted != nil {
			return nil, errors.WrapCtxErrWithContext(aborted, errors.ErrCodeTimeout,
				"the upgrade check was aborted while checking who owns the CRDs the target installs",
				map[string]any{"checkError": err.Error()})
		}
		slog.Warn("CRD owner check failed; the upgrade comparison is unaffected", "error", err)

		return &upgrade.CRDOwnersReport{Reason: "the check failed: " + err.Error()}, nil
	}

	if _, ok := inventory.HelmReleaseName(inventory.Deployer(deployer), "", ""); !ok {
		return &upgrade.CRDOwnersReport{Reason: upgrade.CRDOwnersNoHelmRelease}, nil
	}
	var owners []inventory.CRDOwner
	var unknown []inventory.UnknownRelease
	if dir, targetIsBundle := bundleDirectory(req.To); targetIsBundle {
		bundled, unread, reason, err := bundleCRDOwners(ctx, dir, inventory.Deployer(deployer), to)
		if err != nil {
			return failed(err)
		}
		if reason != "" {
			return &upgrade.CRDOwnersReport{Reason: reason}, nil
		}
		owners, unknown = bundled, unread
	} else {
		var render recipe.ManifestRender
		if inventory.Deployer(deployer) == inventory.DeployerFlux {
			render = fluxManifestRender(c.version)
		}
		comps, err := to.internal.ManifestCRDs(ctx, render)
		if err != nil {
			return failed(err)
		}
		owners, unknown, _ = inventory.CRDOwners(inventory.Deployer(deployer), comps)
	}
	out := &upgrade.CRDOwnersReport{Checked: true}
	for _, gap := range unknown {
		out.Unchecked = append(out.Unchecked, upgrade.CRDOwnersGap{Component: gap.Component, Release: gap.Release,
			Namespace: gap.Namespace, Reason: gap.Reason})
	}
	if len(out.Unchecked) > 0 {
		out.Checked, out.Reason = false, upgrade.CRDOwnersPartial
	}
	if len(owners) == 0 {
		return out, nil
	}
	result, err := c.deps.scanCRDOwners(ctx, inventory.CRDOwnersOptions{Kubeconfig: req.Kubeconfig, Owners: owners})
	if err != nil {
		return failed(err)
	}
	out.Expected, out.Installed = result.Compared, result.Installed
	for _, conflict := range result.Conflicts {
		entry := upgrade.CRDOwnerConflict{Name: conflict.Name}
		for _, owner := range conflict.Owners {
			entry.InstalledFrom = append(entry.InstalledFrom, upgrade.CRDOwnerRelease{Component: owner.Component,
				Release: owner.Release, Namespace: owner.Namespace})
		}
		out.Conflicts = append(out.Conflicts, entry)
	}
	if len(out.Conflicts) > 0 && out.Checked {
		out.Checked, out.Reason = false, upgrade.CRDOwnersConflicting
	}
	for _, finding := range result.Findings {
		out.Findings = append(out.Findings, upgrade.CRDOwnerFinding{
			Name:          finding.Name,
			Component:     finding.Component,
			Release:       finding.Release,
			Namespace:     finding.Namespace,
			LiveRelease:   finding.LiveRelease,
			LiveNamespace: finding.LiveNamespace,
		})
	}

	return out, nil
}

// atRiskKinds hands the crossed records' kinds to the scanner.
//
// Components travels with each kind rather than being dropped as scan-time
// noise: the object's identity says what might be lost and this says whose
// upgrade would do it, which is the whole actionability of the warning.
func atRiskKinds(kinds []upgrade.ResourceKind) []inventory.ResourceKind {
	if len(kinds) == 0 {
		return nil
	}
	out := make([]inventory.ResourceKind, len(kinds))
	for i, k := range kinds {
		// The two shapes differ only in their tags, so the conversion is
		// exact. A field added to either stops compiling here, which is the
		// point: whether the scan should carry it is a decision, not a
		// default.
		out[i] = inventory.ResourceKind(k)
	}

	return out
}

// atRiskReportFrom restates a completed scan.
//
// Scanned is set because the scan ran and not because it found anything: a
// scan that examined every object and found none at risk and a run that
// contacted no cluster both leave Findings empty, and those are opposite
// facts. A scan that had no kind to look for is the former: the crossed
// records name no resources, so there is nothing an upgrade here could
// disturb.
func atRiskReportFrom(result inventory.AtRiskResult) *upgrade.AtRiskReport {
	out := &upgrade.AtRiskReport{Scanned: true}
	for _, kind := range result.Kinds {
		out.Kinds = append(out.Kinds, upgrade.AtRiskKind{
			Group:      kind.Group,
			Kind:       kind.Kind,
			Components: kind.Components,
			Present:    kind.Present,
			Examined:   kind.Examined,
		})
	}
	for _, finding := range result.Findings {
		out.Findings = append(out.Findings, upgrade.AtRiskFinding{
			Group:      finding.Group,
			Kind:       finding.Kind,
			Components: finding.Components,
			Namespace:  finding.Namespace,
			Name:       finding.Name,
		})
	}

	return out
}

// objectNames resolves the object-name tables for both sides, or reports why
// it could not.
//
// The source side governs. A resolved recipe records valuesFile as a PATH, so
// reading a recipe file's merged values would read whichever data THIS binary
// ships rather than what the artifact deployed — for two recipe files that
// compares today's values against themselves, and the drop this axis exists to
// catch would be invisible. Only a bundle wrote the merged values down.
//
// When either side cannot supply them, both are discarded. A table on one side
// and nothing on the other would read as every component having just acquired
// the names it has always had.
//
// A target that is not a bundle is the one case that needs no bundle: a recipe
// file, or no --to at all, asks what would deploy NOW, and the current
// provider answers exactly that. A target that IS a bundle is read as one,
// and an unreadable bundle skips rather than falling back — resolving that
// artifact's values against this binary would answer a question nobody asked.
// It reports a reason rather than an error in every failing case; see
// bundleObjectNames for why.
func (c *Client) objectNames(
	ctx context.Context, req UpgradeCheckRequest, to *RecipeResult,
) (fromNames, toNames map[string]map[string]string, skipped string) {

	// clusterIdentities copies the target's identity onto every installed
	// component, so names left in place here would compare the target with
	// itself and report that they held.
	if req.From == FromCluster {
		return nil, nil, "a cluster read recovers each component's version and not the values it was " +
			"installed with, so the object names it runs under are unknown. Compare against the " +
			"bundle directory you deployed instead"
	}

	fromNames, reason := bundleObjectNames(ctx, req.From)
	if reason != "" {
		return nil, nil, reason
	}

	if _, targetIsBundle := bundleDirectory(req.To); targetIsBundle {
		toNames, reason = bundleObjectNames(ctx, req.To)
		if reason != "" {
			return nil, nil, reason
		}
		return fromNames, toNames, ""
	}

	toNames, err := resolvedObjectNames(ctx, to)
	if err != nil {
		// Withdraw the axis rather than the whole run. The target's values
		// come from THIS binary's data, and a recipe from another release can
		// name a values file this one does not ship — a component's values
		// file being renamed between releases is enough. Every other
		// unreadable-artifact path here degrades to a reason and still reports
		// the version axis; failing the command outright would make a check
		// that used to work stop working over an axis it never had.
		return nil, nil, fmt.Sprintf(
			"the target's values could not be resolved against this binary's data (%v), so the "+
				"object names it would deploy with are unknown", err)
	}
	return fromNames, toNames, ""
}

// bundleObjectNames reads the object names a bundle recorded, returning the
// reason it could not when ref is not a bundle that wrote them down.
//
// It reports a reason rather than an error in every failing case, deliberately:
// nothing that goes wrong reading this one axis should cost the caller the
// version comparison, which is answerable from the artifacts either way.
func bundleObjectNames(ctx context.Context, ref string) (map[string]map[string]string, string) {
	dir, isBundle := bundleDirectory(ref)
	if !isBundle {
		return nil, "a recipe file records its values by reference, not by value, so it does not " +
			"state the object names it deployed with. Compare against the bundle directory instead"
	}

	values, err := bundleinfo.ReadReleaseValues(ctx, dir)
	if err != nil {
		// A bundle predating build-record stamping has no bundle-info.yaml to
		// locate its values through. That is a real state to report, not a
		// failure: the rest of the check is still worth running.
		if stderrors.Is(err, errors.New(errors.ErrCodeNotFound, "")) {
			return nil, "the bundle at " + ref + " has no " + bundleinfo.FileName +
				", so the values it installed cannot be located. It was built before build-record " +
				"stamping; rebuild it with a current AICR to include this axis"
		}
		// Every other read failure — malformed, oversize, symlinked, or not a
		// regular file — withdraws this axis alone, for the same reason the
		// target path does. Returning the error would cost the operator the
		// version comparison too, which is answerable and is what the check
		// did before this axis existed.
		return nil, fmt.Sprintf(
			"the values recorded by the bundle at %s could not be read (%v), so the object names "+
				"it installed with are unknown", ref, err)
	}
	names, err := projectObjectNames(values)
	if err != nil {
		return nil, fmt.Sprintf("the values recorded by the bundle at %s could not be projected onto "+
			"object names (%v)", ref, err)
	}
	return names, ""
}

// resolvedObjectNames projects a resolved recipe's merged values, read through
// the provider the result is bound to.
func resolvedObjectNames(ctx context.Context, r *RecipeResult) (map[string]map[string]string, error) {
	// Empty rather than nil: a facade result carrying no internal recipe
	// states no object names, which is a table with no entries, not a failure
	// to build one.
	return internalObjectNames(ctx, r.Resolved())
}

// internalObjectNames resolves every ref's merged values and projects the
// object names out of them. Disabled refs are included: the caller keys into
// the result by name, and building two different tables for the two callers
// would be a way for them to disagree.
func internalObjectNames(
	ctx context.Context, internal *recipe.RecipeResult,
) (map[string]map[string]string, error) {

	values, err := internalMergedValues(ctx, internal)
	if err != nil {
		return nil, err
	}
	return projectObjectNames(values)
}

// internalMergedValues returns the merged values of each of internal's
// components, keyed by component name.
func internalMergedValues(ctx context.Context, internal *recipe.RecipeResult) (map[string]map[string]any, error) {
	if internal == nil {
		return map[string]map[string]any{}, nil
	}
	values := make(map[string]map[string]any, len(internal.ComponentRefs))
	for i := range internal.ComponentRefs {
		component := internal.ComponentRefs[i].Name
		merged, err := internal.GetValuesForComponentWithContext(ctx, component)
		if err != nil {
			// The adapter already returns structured errors with the right code.
			return nil, err
		}
		values[component] = merged
	}
	return values, nil
}

// projectObjectNames narrows merged values to the keys that name objects.
//
// A component that pins none keeps an entry holding an empty map, which is a
// different statement from having no entry at all: the first says the artifact
// deployed this component and it pinned nothing, the second that the artifact
// says nothing about it. Inheritance turns on exactly that difference — the
// first is a name the current values must not introduce, the second a first
// deploy.
func projectObjectNames(values map[string]map[string]any) (map[string]map[string]string, error) {
	names := make(map[string]map[string]string, len(values))
	for component, merged := range values {
		pinned, err := recipe.ObjectNameValues(merged)
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("object names of component %q", component), err)
		}
		names[component] = pinned
	}
	return names, nil
}

// bundleDirectory reports whether ref names a bundle directory, which is the
// only artifact form carrying merged values. It mirrors artifactRecipePath's
// recognition rule: a directory holding the recipe the bundler embedded.
// The trimmed reference is what every check below uses, so the trimming has
// one meaning here. That cannot disagree with artifactRecipePath, which stats
// the reference as given: the loader runs first, so a reference that only
// resolves after trimming has already failed the command before this is
// reached.
func bundleDirectory(ref string) (string, bool) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" || strings.HasPrefix(trimmed, serializer.ConfigMapURIScheme) {
		return "", false
	}
	info, err := os.Stat(trimmed)
	if err != nil || !info.IsDir() {
		return "", false
	}
	if _, err := os.Stat(filepath.Join(trimmed, bundler.RecipeFileName)); err != nil {
		return "", false
	}
	return trimmed, true
}

// upgradeCheckTarget resolves the `to` side, synthesizing it from the source's
// own criteria when the caller named no target.
//
// The synthesized target carries the source's profile selection. Re-resolving
// without it would answer a different question: an unprofiled resolve of
// profiled criteria yields a different component set, and the check would
// report that difference as components added and removed.
func (c *Client) upgradeCheckTarget(
	ctx context.Context,
	req UpgradeCheckRequest,
	from *RecipeResult,
) (*RecipeResult, error) {

	if req.To != "" {
		toPath, err := artifactRecipePath(req.To)
		if err != nil {
			return nil, err
		}
		target, err := c.loadRecipe(ctx, toPath, req.Kubeconfig, false)
		if err != nil {
			return nil, artifactConsumerError(err, "artifact-upgrade-unsupported")
		}
		return target, nil
	}

	if req.From == FromCluster {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"the cluster's installed inventory is a state, not a query, so there is nothing to re-resolve "+
				"against this binary's registry; name a target with --to (SDK: UpgradeCheckRequest.To)")
	}

	internal := from.Resolved()
	if internal == nil || internal.Criteria == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s carries no criteria, so there is nothing to re-resolve against this binary's registry; "+
				"name a target with --to (SDK: UpgradeCheckRequest.To)", req.From))
	}
	if p := from.SelectedProfile; p != nil && p.Name != "" && p.Value != "" {
		return c.ResolveRecipeFromCriteriaWithProfile(ctx, WrapCriteria(internal.Criteria), p.Name+"="+p.Value)
	}
	return c.ResolveRecipeFromCriteria(ctx, WrapCriteria(internal.Criteria))
}

// artifactRecipePath maps an artifact reference to the recipe document to read.
// A directory holding a bundle's embedded recipe resolves to that file;
// everything else, including a cm:// URI, is already the document.
func artifactRecipePath(ref string) (string, error) {
	if strings.HasPrefix(strings.TrimSpace(ref), serializer.ConfigMapURIScheme) {
		return ref, nil
	}
	info, err := os.Stat(ref)
	if err != nil {
		// Not resolvable here is not necessarily absent: let LoadRecipe
		// report against the path the caller actually gave.
		return ref, nil //nolint:nilerr // the loader owns the real diagnosis
	}
	if !info.IsDir() {
		return ref, nil
	}
	embedded := filepath.Join(ref, bundler.RecipeFileName)
	if _, err := os.Stat(embedded); err != nil {
		return "", errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s is a directory with no %s in it, so it is neither a recipe nor a bundle",
			ref, bundler.RecipeFileName))
	}
	return embedded, nil
}

// inheritedRecipePath maps a RecipeRequest.InheritFrom reference to the recipe
// document to read, reusing artifactRecipePath's file and bundle-directory
// forms but not its cm:// pass-through.
//
// cm:// is rejected before delegating so the unsupported form fails closed
// here rather than inside a loader that would try to reach a cluster for it;
// upgrade-check's --from keeps accepting the scheme (#2830).
//
// A reference that resolves to nothing is rejected here too. artifactRecipePath
// leaves that to the loader, which reports ErrCodeNotFound; for inheritance the
// distinction matters, because a silently absent prior artifact would resolve
// as a first deploy and relocate exactly the components this is meant to pin.
func inheritedRecipePath(ref string) (string, error) {
	if strings.HasPrefix(strings.TrimSpace(ref), serializer.ConfigMapURIScheme) {
		return "", errors.New(errors.ErrCodeInvalidRequest,
			"inherit-from does not support cm:// locations yet; pass a recipe file or a bundle directory")
	}
	if _, err := os.Stat(ref); err != nil {
		return "", errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"inherit-from %s is not readable as a recipe file or a bundle directory", ref), err)
	}
	return artifactRecipePath(ref)
}

// componentIdentities projects a resolved recipe onto the component-to-identity
// table the matcher compares. Unversioned components are carried rather than
// dropped: the matcher classifies them as unversioned, which is a reportable
// blind spot, while dropping them would read as a component removal.
//
// A Kustomize component pins Tag where a Helm one pins Version, and records
// apply to both (pinnedVersionFor checks a record's ceiling against whichever
// the registry declares). Reading Version alone would compare "" to "" for
// every Kustomize component, and the matcher skips equal pins, so a tag move
// would vanish from the report rather than be carried as unversioned.
//
// Namespace, chart, source, path, kind and manifest lists ride along because a
// recipe is regenerated from scratch on every AICR upgrade. A moved registry
// default relocates or replaces the install, and Helm cannot move a release
// between namespaces, so applying the new recipe installs a second copy beside
// the running one. A version-only projection reports that as no change at all.
//
// Path and the manifest lists are not on the public ComponentRef, so they are
// read from the resolved recipe behind it when there is one.
//
// Object names ride along for the same reason, one step further out: they live
// in the merged values rather than on the ref, and they name the objects the
// chart owns. Dropping a component's fullnameOverride renames every one of
// them, which Helm applies as delete-and-recreate. objectNames supplies the
// table, or nil where the artifacts could not state it.
//
// distinctManifests holds, per component, the earlier paths of renamed manifests that are not
// read as their current path; see distinctRenamedManifests.
func componentIdentities(
	r *RecipeResult, objectNames map[string]map[string]string, distinctManifests map[string]map[string]bool,
) map[string]upgrade.Identity {

	if r == nil {
		return nil
	}
	table := make(map[string]upgrade.Identity, len(r.Components))
	for _, c := range r.Components {
		version := c.Version
		if version == "" {
			version = c.Tag
		}
		id := upgrade.Identity{
			Version:     version,
			Namespace:   c.Namespace,
			Chart:       c.Chart,
			Source:      c.Source,
			Type:        c.Kind,
			ObjectNames: objectNames[c.Name],
		}
		if r.internal != nil {
			if ref := r.internal.GetComponentRef(c.Name); ref != nil {
				id.Path = ref.Path
				// A recipe saved by an earlier release names a renamed
				// manifest by its earlier path; it is the same manifest
				// unless a site replaced it.
				id.ManifestFiles = recipe.CurrentManifestPaths(ref.ManifestFiles, distinctManifests[c.Name])
				id.PreManifestFiles = recipe.CurrentManifestPaths(ref.PreManifestFiles, distinctManifests[c.Name])
			}
		}
		table[c.Name] = id
	}
	return table
}

// distinctRenamedManifests returns the earlier paths of the renamed component
// manifests that the two artifacts are shown to differ in.
//
// A manifest renamed between releases is one manifest, so its two paths
// compare as equal: the comparison is of identity by path, here as for every
// other manifest, and the rename moved the path and nothing else. The one
// exception is evidence to the contrary. When both artifacts are bundles
// that hold the manifest rendered, and the two renderings are not the same
// YAML, a site changed the file along with its name, and the earlier path
// stands so that the manifest list is reported as changed. A recipe file, a
// bundle that keeps the manifest as a template and an omitted target hold no
// rendering to compare, as they hold no object names.
//
// A recipe lists a manifest under a component, and any component may list
// it, so the rendering is looked for in the release of the component the
// source recipe lists it under. The result is keyed by that component.
func distinctRenamedManifests(ctx context.Context, fromRef string, from *RecipeResult, toRef string, to *RecipeResult) map[string]map[string]bool {
	if from == nil || from.internal == nil {
		return nil
	}
	// Each bundle is read with its own recipe: a component one declares
	// may be an injected release's name to the other.
	declared, declaredTo := declaredComponents(from), declaredComponents(to)
	var distinct map[string]map[string]bool
	for earlier, current := range recipe.RenamedManifests() {
		for _, ref := range from.internal.ComponentRefs {
			// A manifest listed to apply before the chart and one listed
			// to apply after it are rendered into different releases.
			for _, pre := range []bool{false, true} {
				listed := ref.ManifestFiles
				if pre {
					listed = ref.PreManifestFiles
				}
				if !slices.Contains(recipe.CurrentManifestPaths(listed, nil), current) {
					continue
				}
				source, sourceOK := renderedManifest(ctx, fromRef, declared, ref.Name, pre, earlier, current)
				target, targetOK := renderedManifest(ctx, toRef, declaredTo, ref.Name, pre, earlier, current)
				if !sourceOK || !targetOK || slices.EqualFunc(source, target, sameYAML) {
					continue
				}
				if distinct == nil {
					distinct = make(map[string]map[string]bool)
				}
				if distinct[ref.Name] == nil {
					distinct[ref.Name] = make(map[string]bool)
				}
				distinct[ref.Name][earlier] = true
			}
		}
	}
	return distinct
}

// renderedManifest returns the YAML documents the bundle at ref rendered for
// the manifest renamed from earlier to current, which the recipe lists under
// component, to apply before the chart when pre is set and after it
// otherwise. declared names the recipe's components. It reports false when ref is not a bundle directory, when the
// bundle does not record the release that renders the manifest, when that
// release holds the manifest under both names or not at all, when the
// rendering cannot be read whole or is not YAML, and when it is still a
// template.
//
// The release is the one the bundle's own record names, not one guessed from
// a directory name: another release may hold a file of the same name.
func renderedManifest(ctx context.Context, ref string, declared []string, component string, pre bool, earlier, current string) ([]*yaml.Node, bool) {
	dir, isBundle := bundleDirectory(ref)
	if !isBundle {
		return nil, false
	}
	info, err := bundleinfo.Read(ctx, dir)
	if err != nil {
		return nil, false
	}
	release := manifestRelease(info.Layout.Releases, declared, component, pre)
	if release == nil {
		return nil, false
	}
	// A deployer writes the manifest into the release's templates
	// directory, under its file name or under its whole catalog path.
	// The read is confined to the bundle as its other content is: a
	// symlink is not followed, and only a regular file is read.
	var data []byte
	found := 0
	for _, catalogPath := range []string{earlier, current} {
		for _, file := range []string{path.Base(catalogPath), catalogPath} {
			content, exists, readErr := bundleinfo.ReadFile(dir, path.Join(release.Path, "templates", file))
			if readErr != nil {
				return nil, false
			}
			if exists {
				data = content
				found++
			}
		}
	}
	if found != 1 {
		return nil, false
	}
	// A deployer that leaves the manifest a template renders it later,
	// from the file name and from values this file does not hold, so its
	// bytes are no proof of what is deployed.
	if bytes.Contains(data, []byte("{{")) {
		return nil, false
	}
	var documents []*yaml.Node
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var document yaml.Node
		err := decoder.Decode(&document)
		if stderrors.Is(err, io.EOF) {
			return documents, true
		}
		if err != nil {
			return nil, false
		}
		documents = append(documents, &document)
	}
}

// sameYAML reports whether two YAML nodes hold the same data: the same
// structure, with sequences in the same order, and the same type and text
// for every scalar. Comments and layout are not data. Scalars are compared as
// written and not as the values they parse to, because what reads the
// manifest may keep two spellings of one date or number apart.
func sameYAML(a, b *yaml.Node) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Kind != b.Kind || a.ShortTag() != b.ShortTag() || a.Value != b.Value || a.Anchor != b.Anchor {
		return false
	}
	// A plain scalar is typed by whatever reads it, and readers differ:
	// "on" is a string to one and true to another. A quoted or block
	// scalar is a string to all of them, so the two are not the same.
	// An explicit tag fixes the type too: "!!str on" is a string to every
	// reader, a bare "on" is not.
	const fixed = yaml.TaggedStyle
	if a.Kind == yaml.ScalarNode && (plainScalar(a) != plainScalar(b) || a.Style&fixed != b.Style&fixed) {
		return false
	}
	if !sameYAML(a.Alias, b.Alias) {
		return false
	}
	if a.Kind == yaml.MappingNode {
		return sameYAMLMapping(a, b)
	}
	return slices.EqualFunc(a.Content, b.Content, sameYAML)
}

// sameYAMLMapping reports whether two mappings hold the same keys with the
// same values. The order of the keys is layout, not data: no reader of the
// manifest tells two orders apart. A mapping with a repeated key is never
// the same as another, since readers differ on which value they keep.
func sameYAMLMapping(a, b *yaml.Node) bool {
	if len(a.Content) != len(b.Content) || len(a.Content)%2 != 0 {
		return false
	}
	matched := make([]bool, len(b.Content)/2)
	for i := 0; i < len(a.Content); i += 2 {
		found := false
		for j := 0; j < len(b.Content); j += 2 {
			if !sameYAML(a.Content[i], b.Content[j]) {
				continue
			}
			if found || matched[j/2] {
				return false
			}
			found, matched[j/2] = true, true
			if !sameYAML(a.Content[i+1], b.Content[j+1]) {
				return false
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// declaredComponents returns the names of the components a recipe declares.
func declaredComponents(r *RecipeResult) []string {
	if r == nil || r.internal == nil {
		return nil
	}
	names := make([]string, 0, len(r.internal.ComponentRefs))
	for _, ref := range r.internal.ComponentRefs {
		names = append(names, ref.Name)
	}
	return names
}

// manifestRelease returns the release that renders the manifests a recipe
// lists for component: the "-pre" release for those applied before the
// chart, and for the others the "-post" release, or the component's own
// release when the bundle records no "-post" one: a component with no chart
// gets none, and one with a chart gets none when the bundler left all its
// manifest files out, so its own release then holds none of them. It returns
// nil when the bundle records no such release.
//
// Releases are told apart by name and by the recipe, not by the component a
// bundle records for them: some deployers record the release of a component
// named "<component>-post" under this component. So a release named
// "<component>-post" is one injected around component only when owners, the
// component names the caller treats as owning a release of their own, does
// not hold that name, and a component's own release is the one that carries
// its name.
func manifestRelease(releases []bundleinfo.Release, owners []string, component string, pre bool) *bundleinfo.Release {
	named := func(name string) *bundleinfo.Release {
		for i := range releases {
			if releases[i].Name == name {
				return &releases[i]
			}
		}
		return nil
	}
	injected := func(name string) *bundleinfo.Release {
		if slices.Contains(owners, name) {
			return nil
		}
		return named(name)
	}
	if pre {
		return injected(component + "-pre")
	}
	if release := injected(component + "-post"); release != nil {
		return release
	}
	return named(component)
}

// plainScalar reports whether a scalar is written without quotes and not as
// a block.
func plainScalar(n *yaml.Node) bool {
	return n.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle|yaml.LiteralStyle|yaml.FoldedStyle) == 0
}
