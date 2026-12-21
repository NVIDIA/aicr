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

package main

import (
	"context"
	stderrors "errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/inventory"
	"aicr.run/pkg/k8s"
	k8slabels "aicr.run/pkg/k8s/labels"
	vlabels "aicr.run/pkg/validator/labels"
)

// aicrCRDGroups are the CRD API groups owned by AICR components. A CRD matches
// only when its group is exactly one of these, never by suffix. Other vendors
// also publish *.nvidia.com groups, and deleting a CRD cascades to every CR of
// that kind. Groups an operator applies at runtime from its image, rather than
// shipping in its chart, are listed too.
var aicrCRDGroups = map[string]bool{
	"nfd.k8s-sigs.io":                 true,
	"nvidia.com":                      true,
	"resource.nvidia.com":             true,
	"maintenance.nvidia.com":          true,
	"nv-ipam.nvidia.com":              true,
	"configuration.net.nvidia.com":    true,
	"nvcre.nvidia.com":                true,
	"mellanox.com":                    true,
	"cert-manager.io":                 true,
	"acme.cert-manager.io":            true,
	"skyhook.nvidia.com":              true,
	"nodewright.nvidia.com":           true,
	"nvsentinel.nvidia.com":           true,
	"preflight.nvsentinel.nvidia.com": true,
	"nvsentinel.dgxc.nvidia.com":      true,
	"healthevents.dgxc.nvidia.com":    true,
	"janitor.dgxc.nvidia.com":         true,
	"monitoring.coreos.com":           true,
	"scheduling.run.ai":               true,
	"kai.scheduler":                   true,
	"grove.io":                        true,
	"scheduler.grove.io":              true,
	"agentgateway.dev":                true,
	"apps.nvidia.com":                 true,
	"kueue.x-k8s.io":                  true,
	"jobset.x-k8s.io":                 true,
	"trainer.kubeflow.org":            true,
	"slinky.slurm.net":                true,
}

const (
	driverDaemonSetName = "nvidia-driver-daemonset"
	gpuOperatorRelease  = "gpu-operator"
)

// Helm stamps every object it installs with the release-name and
// release-namespace annotations. helm uninstall deletes only an object whose
// manifest lacks helmResourcePolicyAnnotation: any value, keep or not, empty
// included, leaves it in place.
const (
	helmReleaseNameAnnotation      = "meta.helm.sh/release-name"
	helmReleaseNamespaceAnnotation = "meta.helm.sh/release-namespace"
	helmResourcePolicyAnnotation   = "helm.sh/resource-policy"
)

// disableConversionPatch drops a CRD's conversion webhook. The webhook field
// must be cleared, since the API server rejects it unless the strategy is
// Webhook.
var disableConversionPatch = []byte(`{"spec":{"conversion":{"strategy":"None","webhook":null}}}`)

var crdGVR = schema.GroupVersionResource{
	Group:    "apiextensions.k8s.io",
	Version:  "v1",
	Resource: "customresourcedefinitions",
}

// finalizerRescueSkip are namespaced resources that never block namespace
// deletion.
var finalizerRescueSkip = map[schema.GroupResource]bool{
	{Resource: "events"}:                                    true,
	{Group: "events.k8s.io", Resource: "events"}:            true,
	{Resource: "pods"}:                                      true,
	{Resource: "endpoints"}:                                 true,
	{Group: "discovery.k8s.io", Resource: "endpointslices"}: true,
}

type cleaner struct {
	opts         options
	log          *slog.Logger
	kubeContext  string
	server       string
	kube         kubernetes.Interface
	disc         discovery.DiscoveryInterface
	dyn          dynamic.Interface
	helm         helmClient // nil when helm is not installed
	namespaces   []string   // sorted
	owners       ownership
	readReleases releaseReader // nil skips the inventory read
	// readRecords serves only the check run when helm is not installed.
	// recordNamespaces are the namespaces whose release records that check
	// counts and whose dual-driver releases cleanup holds. It is sorted and,
	// under --bundle, also holds the registry's namespaces, since phase 3
	// deletes CRDs cluster-wide.
	readRecords      releaseReader
	recordNamespaces []string
	// held is the sorted namespace/name of each release cleanup holds: it has
	// records under both helm storage drivers and nothing makes it AICR's, so
	// cleanup cannot tell whether AICR installed it. Its CRDs and namespace
	// are kept, as for a release whose uninstall failed.
	held []string
	// holdReadFailed reports that a read under a naming that reads Helm
	// storage records failed, so a release cleanup must hold may be unheld.
	// The run then keeps every CRD and namespace a held release could need.
	holdReadFailed bool
	// heldKeptNamespace reports that phase 2 or 4 kept a namespace it would
	// otherwise delete because it holds a held release.
	heldKeptNamespace bool
	components        []inventory.Component
	bundle            *bundleScope // nil without --bundle
	namespaceWait     time.Duration
	helmListRetryWait time.Duration
	// skipped names the work a run left undone because a list or delete
	// failed, each with its reason. A run that skipped anything ends
	// incomplete.
	skipped []string
	// uninstalledWebhooks holds the namespace/name of each kept CRD's
	// conversion webhook Service that a release phase 1 uninstalls installed.
	uninstalledWebhooks map[string]bool
}

func (c *cleaner) run(ctx context.Context, confirm prompt) error {
	c.log.Info("target cluster", "context", c.kubeContext, "server", c.server)
	c.reportExclusions()
	c.reportBundle()

	releases, releasesKnown, err := c.listReleases(ctx)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout, "cleanup interrupted while listing helm releases")
		}
		// Without the release list, phase 1 uninstalls nothing, and deleting
		// the CRDs of releases left installed makes them unremovable: helm can
		// no longer map their custom resources.
		if !c.opts.dryRun {
			return errors.Wrap(transientCode(err),
				"could not list helm releases, so cleanup stopped before changing the cluster. Retry", err)
		}
		c.log.Warn("could not list helm releases, skipping helm uninstall", "error", err)
	}
	if c.helm == nil {
		if err := c.checkNoReleaseRecords(ctx); err != nil {
			return err
		}
	}
	if releasesKnown {
		c.readInstalled(ctx)
	}
	driverManaged := c.driverManaged(ctx, releases)
	if driverManaged {
		c.driverGuidance()
	}
	c.warnUninstalledWebhooks(ctx, releases)

	question := fmt.Sprintf("Remove AICR resources from context %q (server %s)?", c.kubeContext, c.server)
	if !c.opts.assumeYes && !c.opts.dryRun && !confirm(ctx, question) {
		if err := ctx.Err(); err != nil {
			return errors.WrapCtxErr(err, errors.ErrCodeTimeout, "cleanup interrupted at the confirmation prompt")
		}
		c.log.Info("cleanup aborted")
		return nil
	}

	failed := c.uninstallReleases(ctx, releases)
	// Checked before phase 2, which can delete a namespace holding one.
	remaining := c.remainingFailedReleases(ctx, failed)
	// Decided before phase 2 too: deleting aicr-validation hangs on a kept
	// CRD's dead webhook just as phase 4's namespaces do, and deleting the
	// namespace serving a live one kills it.
	keepCRDs, webhooks := c.crdRetention(ctx, remaining)
	deletedNamespaces := c.removeValidatorArtifacts(ctx, remaining, webhooks)
	var deletedCRDs []string
	if !keepCRDs {
		deletedCRDs = c.deleteCRDs(ctx)
	}
	switch {
	case c.opts.keepNamespaces:
		c.log.Info("skipping namespace deletion", "flag", "--keep-namespaces")
	case webhooks.dead:
		// Deleting a namespace would hang on the kept CRD's dead webhook.
		c.log.Warn("skipping namespace deletion, since a kept CRD converts through a webhook whose Service is gone")
		c.skip("namespace deletion: a kept CRD converts through a webhook whose Service is gone", nil)
	case webhooks.err != nil:
		c.skip("namespace deletion: could not check the conversion webhooks of kept CRDs", webhooks.err)
	case c.holdReadFailed:
		c.log.Warn("skipping namespace deletion, since a failed helm release read may have hidden a release cleanup must hold in any of them")
		c.skip("namespace deletion: "+holdReadFailedReason, nil)
	case !releasesKnown:
		c.log.Warn("skipping namespace deletion, since deleting a namespace with no helm release list could orphan releases in it")
	default:
		deletedNamespaces = append(deletedNamespaces, c.deleteNamespaces(ctx, releases, remaining, webhooks.serving)...)
	}
	left := c.reportStillTerminating(ctx, deletedCRDs, deletedNamespaces)
	if err := ctx.Err(); err != nil {
		return errors.WrapCtxErr(err, errors.ErrCodeTimeout, "cleanup interrupted")
	}

	// The hold fails a run only for what it kept that the run would
	// otherwise remove and, like skip, never fails --dry-run, which changes
	// nothing. A failed CRD list cannot show that the hold kept no CRD.
	var heldKept []string
	if len(c.held) > 0 && !c.opts.keepCRDs && (webhooks.crds > 0 || !webhooks.listed) {
		heldKept = append(heldKept, "CRDs")
	}
	if c.heldKeptNamespace {
		heldKept = append(heldKept, "the namespaces")
	}
	incomplete := len(failed) > 0 || !left.empty() || len(c.skipped) > 0 || (len(heldKept) > 0 && !c.opts.dryRun)
	if incomplete {
		c.log.Warn("AICR cleanup incomplete, see the warnings above", "failedUninstalls", failed,
			"stillTerminating", left.terminating, "notMarkedForDeletion", left.notMarked, "notConfirmedGone", left.unconfirmed,
			"skipped", c.skipped, "heldReleases", c.held)
	} else {
		c.log.Info("AICR cleanup complete")
	}
	if !c.opts.dryRun {
		c.log.Info("confirm no AICR remnants remain", "check", "kubectl get ns && helm ls -A")
	}
	if driverManaged {
		c.driverGuidance()
	}
	if incomplete {
		return errors.New(errors.ErrCodeInternal, incompleteSummary(failed, left, remaining, c.held, heldKept, c.skipped))
	}
	return nil
}

// crdRetention reports whether phase 3 keeps every CRD: under --keep-crds, for
// a release in remaining or c.held, or after a failed hold read. It returns
// what checkConversionWebhooks found for the CRDs phase 3 keeps (every AICR
// CRD in those cases, otherwise the ones --exclude-crd matches), which phases
// 2 and 4 use to keep namespaces.
func (c *cleaner) crdRetention(ctx context.Context, remaining []string) (bool, webhookCheck) {
	switch {
	case c.opts.keepCRDs:
		c.log.Info("skipping CRD deletion", "flag", "--keep-crds")
	case c.holdReadFailed:
		c.log.Warn("skipping CRD deletion, since a failed helm release read may have hidden a release cleanup must hold")
		c.skip("CRD deletion: "+holdReadFailedReason, nil)
	}
	kept, all := c.keptCRDs(remaining)
	if kept == nil {
		return false, webhookCheck{}
	}
	return all, c.checkConversionWebhooks(ctx, kept)
}

// keptCRDs returns which AICR CRDs phase 3 keeps, or nil when it keeps none,
// and whether it keeps every one.
func (c *cleaner) keptCRDs(remaining []string) (func(name string) bool, bool) {
	switch {
	case c.opts.keepCRDs || len(remaining) > 0 || len(c.held) > 0 || c.holdReadFailed:
		return func(string) bool { return true }, true
	case len(c.opts.excludeCRD) > 0:
		return c.excludedCRD, false
	}
	return nil, false
}

// warnUninstalledWebhooks warns, before the prompt, about each CRD phase 3
// keeps whose conversion webhook Service names, in the annotations Helm
// stamps on it, a release phase 1 uninstalls: the webhook then dies, and
// deleting any namespace hangs until its operator is reinstalled, so without
// --keep-namespaces namespace deletion is skipped. It records each such
// Service in c.uninstalledWebhooks, which a dry run, uninstalling nothing,
// treats as gone. A Service phase 1 does not delete, by deletedBy, is left to
// the live check, and so is a CRD phase 1 deletes, since such a CRD normally
// goes with its release. Its deletion can stall while an instance keeps the
// finalizer of the operator phase 1 removed. Phase 1 then reports that
// release's uninstall as failed, since helm uninstall --wait waits for the
// CRD to be gone, and the check after phase 1 reports the stalled CRD; neither
// this warning nor a dry run reports it. A failure
// to list the CRDs or read a Service is left to checkConversionWebhooks, which
// reads them again and reports it.
func (c *cleaner) warnUninstalledWebhooks(ctx context.Context, releases []helmRelease) {
	kept, _ := c.keptCRDs(nil)
	if kept == nil {
		return
	}
	advice := "Cleanup will skip namespace deletion"
	if c.opts.keepNamespaces {
		advice = "Reinstall the operator before deleting any namespace"
	}
	uninstalled := map[string]bool{}
	for _, rel := range releases {
		if c.uninstalls(rel) {
			uninstalled[rel.Namespace+"/"+rel.Name] = true
		}
	}
	crds, _ := c.listAICRCRDs(ctx)
	for _, crd := range crds {
		if ctx.Err() != nil {
			return
		}
		svcNS, svcName, ok := conversionService(crd)
		if !ok || !kept(crd.GetName()) {
			continue
		}
		if _, deleted := deletedBy(crd.GetAnnotations(), uninstalled); deleted {
			continue
		}
		getCtx, cancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
		svc, err := c.kube.CoreV1().Services(svcNS).Get(getCtx, svcName, metav1.GetOptions{})
		cancel()
		if err != nil {
			continue
		}
		release, deleted := deletedBy(svc.Annotations, uninstalled)
		if !deleted {
			continue
		}
		c.log.Warn("kept CRD converts through a webhook whose Service a release phase 1 uninstalls installed, "+
			"so once phase 1 runs, deleting any namespace hangs until its operator is reinstalled. "+advice,
			"name", crd.GetName(), "service", svcNS+"/"+svcName, "release", release)
		if c.uninstalledWebhooks == nil {
			c.uninstalledWebhooks = map[string]bool{}
		}
		c.uninstalledWebhooks[svcNS+"/"+svcName] = true
	}
}

// deletedBy returns the release, namespace/name, that the release annotations
// Helm stamps name, and whether that release is in uninstalled and helm
// uninstall deletes the object: it does only when the object has no
// helmResourcePolicyAnnotation.
func deletedBy(annotations map[string]string, uninstalled map[string]bool) (string, bool) {
	release := annotations[helmReleaseNamespaceAnnotation] + "/" + annotations[helmReleaseNameAnnotation]
	if _, policy := annotations[helmResourcePolicyAnnotation]; policy {
		return release, false
	}
	return release, uninstalled[release]
}

// incompleteSummary names the releases whose helm uninstall failed and the
// objects not confirmed gone, names the failed releases whose CRDs and
// namespaces were kept, the held releases with what the hold kept, heldKept,
// and the work skipped.
func incompleteSummary(failed []string, left leftovers, remaining, held, heldKept, skipped []string) string {
	var parts []string
	if len(failed) > 0 {
		parts = append(parts, "helm uninstall failed for "+strings.Join(failed, ", "))
	}
	if len(remaining) > 0 {
		parts = append(parts, "CRDs and the namespaces of "+strings.Join(remaining, ", ")+
			" kept, since those releases may still be installed")
	}
	if len(held) > 0 && len(heldKept) > 0 {
		parts = append(parts, strings.Join(heldKept, " and ")+" of "+strings.Join(held, ", ")+
			" kept, since cleanup cannot tell whether AICR installed those releases, "+
			"which have records under both helm storage drivers")
	}
	for _, l := range []struct {
		label   string
		objects []string
	}{
		{"still terminating", left.terminating},
		{"not marked for deletion", left.notMarked},
		{"not confirmed gone", left.unconfirmed},
	} {
		if len(l.objects) > 0 {
			parts = append(parts, l.label+": "+strings.Join(l.objects, ", "))
		}
	}
	if len(skipped) > 0 {
		parts = append(parts, "skipped: "+strings.Join(skipped, ", "))
	}
	return "cleanup incomplete: " + strings.Join(parts, "; ")
}

// remainingFailedReleases returns each release whose helm uninstall failed
// and that may still be installed: helm list still shows its record, or the
// check failed. Deleting its CRDs would leave it unremovable, since helm can no
// longer map its custom resources, and deleting its namespace would delete its
// record, so the next run would delete the CRDs. A failed uninstall whose
// record helm purged anyway is not returned.
func (c *cleaner) remainingFailedReleases(ctx context.Context, failed []string) []string {
	if len(failed) == 0 {
		return nil
	}
	releases, _, err := c.listReleases(ctx)
	if err != nil {
		c.log.Warn("keeping CRDs and the namespaces of releases whose uninstall failed, "+
			"since cleanup could not check whether they are gone", "releases", failed, "error", err)
		return failed
	}
	present := make(map[string]bool, len(releases))
	for _, rel := range releases {
		present[rel.Namespace+"/"+rel.Name] = true
	}
	remaining := slices.DeleteFunc(slices.Clone(failed), func(key string) bool { return !present[key] })
	if len(remaining) > 0 {
		c.log.Warn("keeping CRDs and the namespaces of releases whose uninstall failed, since they are still installed. "+
			"Fix the uninstall failure and re-run cleanup", "releases", remaining)
	}
	return remaining
}

// releasesIn returns the names of the namespace/name releases in namespace ns.
func releasesIn(releases []string, ns string) []string {
	var names []string
	for _, key := range releases {
		if releaseNS, name, _ := strings.Cut(key, "/"); releaseNS == ns {
			names = append(names, name)
		}
	}
	return names
}

// reportedCode returns the code err reports, or ErrCodeInternal when it
// carries none.
func reportedCode(err error) errors.ErrorCode {
	if se, ok := stderrors.AsType[*errors.StructuredError](err); ok {
		return se.Code
	}
	return errors.ErrCodeInternal
}

// skip records work left undone, which makes the run incomplete. It records
// nothing under --dry-run, which changes nothing and so never fails this way.
func (c *cleaner) skip(what string, err error) {
	if c.opts.dryRun {
		return
	}
	reason := what
	if err != nil {
		reason += " (" + err.Error() + ")"
	}
	c.skipped = append(c.skipped, reason)
}

// holdReadFailedReason is why a failed read under a naming that reads Helm
// storage records skips work.
const holdReadFailedReason = "a failed helm release read may have hidden a release cleanup must hold"

// transientCode returns the code err reports when it is ErrCodeTimeout or
// ErrCodeUnavailable, so a retryable failure keeps its exit code, and
// ErrCodeInternal otherwise.
func transientCode(err error) errors.ErrorCode {
	if se, ok := stderrors.AsType[*errors.StructuredError](err); ok &&
		(se.Code == errors.ErrCodeTimeout || se.Code == errors.ErrCodeUnavailable) {

		return se.Code
	}
	return errors.ErrCodeInternal
}

// checkNoReleaseRecords stops cleanup when helm is not installed but the
// cluster holds release records phase 1 would uninstall, or releases cleanup
// would hold, since phase 3 would then delete their CRDs. It also stops when
// it cannot read the records. Under --dry-run it only warns.
func (c *cleaner) checkNoReleaseRecords(ctx context.Context) error {
	owned, held, err := c.releaseRecords(ctx)
	switch {
	case err != nil:
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout, "cleanup interrupted while reading helm release records")
		}
		if c.opts.dryRun {
			c.log.Warn("could not check the cluster for AICR helm releases", "error", err)
			return nil
		}
		return errors.Wrap(reportedCode(err),
			"helm is not installed and the cluster could not be checked for AICR helm releases, "+
				"so cleanup stopped before changing the cluster. Install helm and retry", err)
	case len(owned) == 0 && len(held) == 0:
		return nil
	case c.opts.dryRun:
		if len(owned) > 0 {
			c.log.Warn("helm is not installed, so these AICR helm releases would stay installed", "releases", owned)
		}
		if len(held) > 0 {
			c.log.Warn("helm is not installed, so these helm releases, which AICR may have installed, would stay installed",
				"releases", held)
		}
		return nil
	}
	var found []string
	if len(owned) > 0 {
		found = append(found, fmt.Sprintf("%d AICR helm releases (%s)", len(owned), someReleases(owned)))
	}
	if len(held) > 0 {
		found = append(found, fmt.Sprintf("%d helm releases with records under both storage drivers, "+
			"which AICR may have installed (%s)", len(held), someReleases(held)))
	}
	return errors.New(errors.ErrCodeUnavailable, "helm is not installed, but the cluster holds "+strings.Join(found, " and ")+
		", so cleanup stopped before changing the cluster. Install helm and retry")
}

// someReleases joins releases, naming at most
// defaults.ClusterCleanupNamedReleasesLimit of them.
func someReleases(releases []string) string {
	named := releases
	if len(named) > defaults.ClusterCleanupNamedReleasesLimit {
		named = append(slices.Clone(named[:defaults.ClusterCleanupNamedReleasesLimit]),
			fmt.Sprintf("and %d more", len(releases)-defaults.ClusterCleanupNamedReleasesLimit))
	}
	return strings.Join(named, ", ")
}

// releaseRecords reads the cluster's Helm release records, as helm is not
// installed. owned is the namespace/name of each AICR release that deleting
// CRDs would strand: a record under the Helm naming, or one carrying the AICR
// stamp, in one of recordNamespaces, not excluded, not left to Flux, and not
// left by helm uninstall --keep-history, which holds nothing installed. held
// is each release cleanup would hold in those namespaces. A held release's
// status is never read, so a history left by --keep-history cannot be told
// from a live release, and it is returned.
func (c *cleaner) releaseRecords(ctx context.Context) (owned, held []string, err error) {
	if c.readRecords == nil {
		return nil, nil, errors.New(errors.ErrCodeUnavailable, "no helm release record reader")
	}
	got, err := c.readRecords(ctx, inventory.Options{Deployer: inventory.DeployerHelm, Components: c.components})
	if err != nil {
		return nil, nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "read helm release records")
	}
	records := slices.Clone(got.Stamped)
	for _, component := range slices.Sorted(maps.Keys(got.Components)) {
		records = append(records, got.Components[component]...)
	}
	for _, rec := range records {
		ns := rec.InstallNamespace
		if rec.Status == helmStatusUninstalled || managedBy(inventory.DeployerHelm, rec) != "" || !c.inRecordScope(ns) {
			continue
		}
		owned = append(owned, ns+"/"+rec.Name)
	}
	for _, rec := range got.UnmatchedDualDriver {
		if c.inRecordScope(rec.Namespace) {
			held = append(held, rec.Namespace+"/"+rec.Name)
		}
	}
	slices.Sort(owned)
	// One naming lists each held release once.
	slices.Sort(held)
	return slices.Compact(owned), held, nil
}

// reportExclusions logs the fences and warns on a half-fenced install.
// Protecting only the namespace still lets CRD deletion cascade to the
// install's CRs, and protecting only the CRDs still deletes the namespace.
func (c *cleaner) reportExclusions() {
	ns, crd := len(c.opts.excludeNS) > 0, len(c.opts.excludeCRD) > 0
	if ns {
		c.log.Info("excluding namespaces from helm uninstall and namespace deletion", "namespaces", c.opts.excludeNS)
	}
	if crd {
		c.log.Info("excluding CRDs", "matching", c.opts.excludeCRD)
	}
	// --keep-crds already keeps every CRD and its CRs.
	if ns && !crd && !c.opts.keepCRDs {
		c.log.Warn("--exclude-ns given without --exclude-crd, so the install's CRDs and CRs are still deleted")
	}
	if crd && !ns {
		c.log.Warn("--exclude-crd given without --exclude-ns, so the install's releases and namespace are still deleted")
	}
}

// inRecordScope reports whether a release record stored in ns can hold
// cleanup back: ns is one of recordNamespaces and not excluded.
func (c *cleaner) inRecordScope(ns string) bool {
	_, found := slices.BinarySearch(c.recordNamespaces, ns)
	return found && !c.excludedNS(ns)
}

func (c *cleaner) excludedNS(ns string) bool {
	return slices.Contains(c.opts.excludeNS, ns)
}

// excludedCRD matches by substring, so an owned group such as nvidia.com can
// still be fenced out per install.
func (c *cleaner) excludedCRD(name string) bool {
	return slices.ContainsFunc(c.opts.excludeCRD, func(pat string) bool {
		return strings.Contains(name, pat)
	})
}

func (c *cleaner) owned(ns string) bool {
	_, found := slices.BinarySearch(c.namespaces, ns)
	return found
}

// listReleases reports false when helm is not installed or the listing failed,
// so the caller cannot tell which namespaces hold releases. It retries a failed
// listing, which a slow API server can cause, and returns the last error.
func (c *cleaner) listReleases(ctx context.Context) ([]helmRelease, bool, error) {
	if c.helm == nil {
		c.log.Warn("helm is not installed, skipping helm uninstall")
		return nil, false, nil
	}
	for attempt := 1; ; attempt++ {
		releases, err := c.helm.list(ctx)
		if err == nil {
			return releases, true, nil
		}
		if attempt >= defaults.ClusterCleanupHelmListAttempts || ctx.Err() != nil {
			return nil, false, err
		}
		c.log.Warn("could not list helm releases, retrying", "attempt", attempt, "error", err)
		select {
		case <-ctx.Done():
			return nil, false, err
		case <-time.After(c.helmListRetryWait):
		}
	}
}

// driverManaged reports whether gpu-operator installs the NVIDIA kernel driver
// on this cluster. The nvidia-driver-daemonset is the primary signal, found by
// name in any namespace because Talos recipes move the operator. The release's
// computed driver.enabled value is the fallback. Detection is read-only, runs
// under --dry-run, and fails open.
func (c *cleaner) driverManaged(ctx context.Context, releases []helmRelease) bool {
	ctx, cancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
	defer cancel()

	list, err := c.kube.AppsV1().DaemonSets(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("metadata.name", driverDaemonSetName).String(),
	})
	if err != nil {
		c.log.Debug("could not list DaemonSets for driver detection", "error", err)
	} else if slices.ContainsFunc(list.Items, func(ds appsv1.DaemonSet) bool { return ds.Name == driverDaemonSetName }) {
		return true
	}
	if c.helm == nil {
		return false
	}
	// Without the DaemonSet, fall back to the release's computed driver.enabled.
	for _, rel := range releases {
		if rel.Name != gpuOperatorRelease {
			continue
		}
		values, err := c.helm.values(ctx, rel)
		if err != nil {
			c.log.Debug("could not read gpu-operator values for driver detection", "error", err)
			return false
		}
		driver, _ := values["driver"].(map[string]any)
		enabled, _ := driver["enabled"].(bool)
		return enabled
	}
	return false
}

// driverGuidance warns that the GPU nodes need a reboot before the next
// install. The reboot is left to the operator because it is cloud-specific.
func (c *cleaner) driverGuidance() {
	c.log.Warn("gpu-operator manages the NVIDIA kernel driver here, so reboot the GPU nodes after cleanup and before reinstalling",
		"reason", "nvidia_uvm can stay wedged mid-unload, and the next install fails driver validation with Init:CrashLoopBackOff",
		"steps", "kubectl cordon each GPU node, reboot its instance, kubectl uncordon it once Ready")
}

// uninstallReleases uninstalls the AICR releases and returns the
// namespace/name of each whose helm uninstall failed.
func (c *cleaner) uninstallReleases(ctx context.Context, releases []helmRelease) []string {
	c.log.Info("phase 1: uninstalling AICR helm releases in AICR namespaces")
	var failed []string
	for _, rel := range releases {
		if ctx.Err() != nil {
			return failed
		}
		log := c.log.With("release", rel.Name, "namespace", rel.Namespace)
		owned, managedBy := c.owners.owns(rel)
		switch {
		case c.excludedNS(rel.Namespace):
			log.Info("skipping helm release in excluded namespace")
		case !c.owned(rel.Namespace):
		case !owned:
			log.Info("skipping helm release AICR does not own")
		case !c.uninstalls(rel):
			log.Warn("skipping helm release a controller manages", "reason", managedBy)
		default:
			log.Info("uninstalling helm release")
			if c.opts.dryRun {
				continue
			}
			if err := c.helm.uninstall(ctx, rel); err != nil {
				failed = append(failed, rel.Namespace+"/"+rel.Name)
				args := []any{"error", err}
				if cause := helmFailureCause(err); cause != "" {
					args = append(args, "stderr", cause)
				}
				log.Warn("helm uninstall failed", args...)
			}
		}
	}
	return failed
}

// uninstalls reports whether phase 1 uninstalls rel.
func (c *cleaner) uninstalls(rel helmRelease) bool {
	owned, managedBy := c.owners.owns(rel)
	return !c.excludedNS(rel.Namespace) && c.owned(rel.Namespace) && owned && managedBy == ""
}

// helmFailureCause returns the end of the stderr a failed helm command left
// in its error's context, up to its "Error:" line, which the error message
// already carries. helm prints the cause of a failed uninstall before that
// line. Each line starts with helmLinePrefix. It returns "" when there is
// nothing before it.
func helmFailureCause(err error) string {
	se, ok := stderrors.AsType[*errors.StructuredError](err)
	if !ok {
		return ""
	}
	stderr, _ := se.Context["stderr"].(string)
	lines := strings.Split(stderr, "\n")
	if i := slices.IndexFunc(lines, func(line string) bool {
		return strings.HasPrefix(strings.TrimSpace(line), "Error:")
	}); i >= 0 {
		lines = lines[:i]
	}
	cause := strings.TrimSpace(strings.Join(lines, "\n"))
	if excess := len(cause) - defaults.ClusterCleanupHelmStderrLogLimit; excess > 0 {
		atLineStart := cause[excess-1] == '\n'
		cause = cause[excess:]
		if !atLineStart {
			for len(cause) > 0 && !utf8.RuneStart(cause[0]) {
				cause = cause[1:]
			}
			if _, rest, found := strings.Cut(cause, "\n"); found {
				cause = rest
			}
		}
	}
	if cause == "" {
		return ""
	}
	// A log handler may print the value raw, so mark each line as helm's.
	return helmLinePrefix + strings.ReplaceAll(cause, "\n", helmLinePrefix)
}

// helmLinePrefix starts each line of helm output in a log value.
const helmLinePrefix = "\n  helm| "

// deleteObject deletes one object with del, which it skips under --dry-run.
// It ignores NotFound and logs any other error. It reports whether the object
// was deleted or already gone, which is false under --dry-run.
func (c *cleaner) deleteObject(ctx context.Context, resource, namespace, name string, del func(context.Context) error) bool {
	log := c.log.With("resource", resource, "name", name)
	if namespace != "" {
		log = log.With("namespace", namespace)
	}
	log.Info("deleting")
	if c.opts.dryRun {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
	defer cancel()
	if err := k8s.IgnoreNotFound(del(ctx)); err != nil {
		log.Warn("delete failed", "error", err)
		return false
	}
	return true
}

// deleteCRDs deletes the CRDs in AICR-owned groups. Phase 1 has already
// uninstalled the operators that serve their conversion webhooks and clear
// their instances' finalizers, so a CRD whose instances live on, such as a
// user's workload in a namespace AICR does not own, would stay Terminating:
// its instances keep their finalizers, and every list of the kind, including
// the namespace controller's, fails on the dead webhook. deleteCRDs therefore
// switches each such CRD to no conversion before deleting it, and then
// rescues the instances of CRDs still Terminating. It returns every CRD it
// tried to delete, including those whose delete failed, since a delete whose
// response timed out can still have been accepted. It returns nil under
// --dry-run.
func (c *cleaner) deleteCRDs(ctx context.Context) []string {
	c.log.Info("phase 3: deleting AICR component CRDs")
	crds, err := c.listAICRCRDs(ctx)
	if err != nil {
		c.log.Warn("could not list CRDs, skipping CRD deletion", "error", err)
		c.skip("CRD deletion: listing CRDs failed", err)
		return nil
	}
	var attempted, deleted []string
	for _, crd := range crds {
		if ctx.Err() != nil {
			return nil
		}
		name := crd.GetName()
		if c.excludedCRD(name) {
			c.log.Info("skipping excluded CRD", "name", name)
			continue
		}
		if !c.opts.dryRun {
			attempted = append(attempted, name)
		}
		disabled := c.disableConversionWebhook(ctx, &crd)
		ok := c.deleteObject(ctx, crdGVR.Resource, "", name, func(ctx context.Context) error {
			return c.dyn.Resource(crdGVR).Delete(ctx, name, metav1.DeleteOptions{})
		})
		if !ok {
			if disabled {
				c.log.Warn("CRD left with its conversion webhook disabled after its delete failed. Re-run cleanup, or reinstall its operator with the CRD replaced",
					"name", name)
			}
			continue
		}
		deleted = append(deleted, name)
	}
	if len(deleted) == 0 {
		return attempted
	}

	select {
	case <-ctx.Done():
		return nil
	case <-time.After(c.namespaceWait):
	}
	for _, name := range deleted {
		if ctx.Err() != nil {
			return nil
		}
		c.rescueCRDInstances(ctx, name)
	}
	return attempted
}

// listAICRCRDs returns the CRDs whose group is in aicrCRDGroups.
func (c *cleaner) listAICRCRDs(ctx context.Context) ([]unstructured.Unstructured, error) {
	ctx, cancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
	defer cancel()
	list, err := c.dyn.Resource(crdGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "list CRDs", err)
	}
	return slices.DeleteFunc(list.Items, func(crd unstructured.Unstructured) bool {
		group, _, _ := unstructured.NestedString(crd.Object, "spec", "group")
		return !aicrCRDGroups[group]
	}), nil
}

// webhookCheck is what checkConversionWebhooks found: how many AICR CRDs
// --exclude-crd does not match, which phase 3 deletes unless it keeps every
// CRD (unknown when listed is false), and for the kept CRDs a conversion
// webhook whose Service is gone, the namespaces serving a live one with the
// CRDs each serves, or the error that kept it from checking one.
type webhookCheck struct {
	listed  bool
	crds    int
	dead    bool
	serving map[string][]string
	err     error
}

// checkConversionWebhooks checks the conversion webhook Service of each AICR
// CRD that kept reports phase 3 keeps. One is gone once phase 1 has
// uninstalled its operator, and every list of the kind then fails, so
// deleting any namespace hangs until the operator is reinstalled; it warns
// about each such CRD. Deleting the namespace serving a live one has the same
// effect.
func (c *cleaner) checkConversionWebhooks(ctx context.Context, kept func(name string) bool) webhookCheck {
	crds, err := c.listAICRCRDs(ctx)
	if err != nil {
		c.log.Warn("could not list CRDs to check the conversion webhooks of kept CRDs", "error", err)
		return webhookCheck{err: err}
	}
	check := webhookCheck{listed: true, serving: map[string][]string{}}
	for _, crd := range crds {
		if !c.excludedCRD(crd.GetName()) {
			check.crds++
		}
	}
	for _, crd := range crds {
		if ctx.Err() != nil {
			return check
		}
		svcNS, svcName, ok := conversionService(crd)
		if !ok || !kept(crd.GetName()) {
			continue
		}
		var err error
		// A dry run uninstalls nothing, so it shows the real run by treating
		// the Service of a release phase 1 uninstalls as gone.
		if c.opts.dryRun && c.uninstalledWebhooks[svcNS+"/"+svcName] {
			err = apierrors.NewNotFound(corev1.Resource("services"), svcName)
		} else {
			getCtx, getCancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
			_, err = c.kube.CoreV1().Services(svcNS).Get(getCtx, svcName, metav1.GetOptions{})
			getCancel()
		}
		if err == nil {
			c.checkServingNamespace(ctx, &check, crd.GetName(), svcNS, svcName)
			continue
		}
		// The Service may be gone, so the webhook may be dead.
		if !apierrors.IsNotFound(err) {
			c.log.Warn("could not read a kept CRD's conversion webhook Service", "name", crd.GetName(), "service", svcNS+"/"+svcName, "error", err)
			if check.err == nil {
				check.err = errors.Wrap(errors.ErrCodeInternal, "read conversion webhook Service "+svcNS+"/"+svcName, err)
			}
			continue
		}
		check.dead = true
		// A terminating CRD stays terminating when its operator is
		// reinstalled: an install that waits fails, and one that does not
		// loses the CRD once its instances are gone.
		if crd.GetDeletionTimestamp() != nil {
			c.log.Warn("kept CRD is terminating and converts through a webhook whose Service is gone, so deleting any namespace "+
				"hangs until the CRD is gone. Reinstalling its operator does not recover it. "+
				"Remove the finalizers of its instances, or re-run cleanup without what keeps it",
				"name", crd.GetName(), "service", svcNS+"/"+svcName)
			continue
		}
		advice := "Reinstall the operator before deleting namespaces, or keep them with --keep-namespaces"
		if c.opts.keepNamespaces {
			advice = "Reinstall the operator before deleting any namespace"
		}
		c.log.Warn("kept CRD converts through a webhook whose Service is gone, so deleting any namespace hangs until its operator is reinstalled. "+advice,
			"name", crd.GetName(), "service", svcNS+"/"+svcName)
	}
	return check
}

// conversionService returns the namespace and name of crd's conversion
// webhook Service, and false when crd does not convert through one.
func conversionService(crd unstructured.Unstructured) (namespace, name string, ok bool) {
	strategy, _, _ := unstructured.NestedString(crd.Object, "spec", "conversion", "strategy")
	if strategy != "Webhook" {
		return "", "", false
	}
	// Read the fields one by one: the API server defaults the integer port,
	// which NestedStringMap rejects.
	name, _, _ = unstructured.NestedString(crd.Object, "spec", "conversion", "webhook", "clientConfig", "service", "name")
	namespace, _, _ = unstructured.NestedString(crd.Object, "spec", "conversion", "webhook", "clientConfig", "service", "namespace")
	return namespace, name, name != "" && namespace != ""
}

// checkServingNamespace records svcNS as serving crd's live webhook Service,
// unless svcNS is being deleted: the Service goes with it, so the webhook
// counts as dead.
func (c *cleaner) checkServingNamespace(ctx context.Context, check *webhookCheck, crd, svcNS, svcName string) {
	getCtx, getCancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
	ns, err := c.kube.CoreV1().Namespaces().Get(getCtx, svcNS, metav1.GetOptions{})
	getCancel()
	switch {
	case err == nil && ns.DeletionTimestamp == nil:
		check.serving[svcNS] = append(check.serving[svcNS], crd)
	case err == nil || apierrors.IsNotFound(err):
		c.log.Warn("kept CRD converts through a webhook whose Service is in a namespace being deleted, so deleting any namespace hangs once it goes",
			"name", crd, "service", svcNS+"/"+svcName)
		check.dead = true
	default:
		c.log.Warn("could not read the namespace of a kept CRD's conversion webhook Service", "name", crd, "namespace", svcNS, "error", err)
		if check.err == nil {
			check.err = errors.Wrap(errors.ErrCodeInternal, "read namespace "+svcNS+" of conversion webhook Service "+svcName, err)
		}
	}
}

// reportStillTerminating waits once more, then warns about each CRD and
// namespace this run tried to delete that still exists, naming a namespace's
// deletion failure condition when it has one. An object with no deletion
// timestamp still exists and is not marked for deletion: its delete was
// refused, for example by RBAC or admission, failed before it was applied,
// for example on a timeout, or was never sent because reading the object
// first failed; or a controller recreated it. It returns the objects that
// remain.
func (c *cleaner) reportStillTerminating(ctx context.Context, crds, namespaces []string) leftovers {
	if c.opts.dryRun || len(crds)+len(namespaces) == 0 {
		return leftovers{}
	}
	select {
	case <-ctx.Done():
		return leftovers{}
	case <-time.After(c.namespaceWait):
	}
	var left leftovers
	for _, name := range crds {
		if ctx.Err() != nil {
			return leftovers{}
		}
		getCtx, cancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
		obj, err := c.dyn.Resource(crdGVR).Get(getCtx, name, metav1.GetOptions{})
		cancel()
		switch {
		case apierrors.IsNotFound(err):
		case err != nil:
			left.unconfirmed = append(left.unconfirmed, crdGVR.Resource+"/"+name)
			c.log.Warn("could not confirm the CRD is gone", "name", name, "error", err)
		case obj.GetDeletionTimestamp() == nil:
			left.notMarked = append(left.notMarked, crdGVR.Resource+"/"+name)
			c.log.Warn("CRD still exists and is not marked for deletion", "name", name)
		default:
			left.terminating = append(left.terminating, crdGVR.Resource+"/"+name)
			c.log.Warn("CRD still terminating, so reinstalling its operator fails until it is gone. "+
				"Check its instances for finalizers", "name", name)
		}
	}
	for _, name := range namespaces {
		if ctx.Err() != nil {
			return leftovers{}
		}
		getCtx, cancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
		ns, err := c.kube.CoreV1().Namespaces().Get(getCtx, name, metav1.GetOptions{})
		cancel()
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			left.unconfirmed = append(left.unconfirmed, "namespace/"+name)
			c.log.Warn("could not confirm the namespace is gone", "namespace", name, "error", err)
			continue
		}
		if ns.DeletionTimestamp == nil {
			left.notMarked = append(left.notMarked, "namespace/"+name)
			c.log.Warn("namespace still exists and is not marked for deletion", "namespace", name)
			continue
		}
		args := []any{"namespace", name, "check", "kubectl get ns " + name + " -o yaml"}
		for _, cond := range ns.Status.Conditions {
			if cond.Status == corev1.ConditionTrue && strings.HasPrefix(string(cond.Type), "NamespaceDeletion") {
				args = append(args, "condition", string(cond.Type), "message", cond.Message)
				break
			}
		}
		left.terminating = append(left.terminating, "namespace/"+name)
		c.log.Warn("namespace still terminating", args...)
	}
	return left
}

// leftovers are the objects a run deleted that are not confirmed gone, each
// as <resource>/<name>: still terminating, present but not marked for deletion
// (its delete was refused, failed before it was applied, or was never sent, or
// a controller recreated it), or not readable.
type leftovers struct {
	terminating []string
	notMarked   []string
	unconfirmed []string
}

func (l leftovers) empty() bool {
	return len(l.terminating)+len(l.notMarked)+len(l.unconfirmed) == 0
}

// disableConversionWebhook sets a webhook-converted CRD's conversion strategy
// to None, so its objects can still be listed once the webhook's operator is
// gone. It is called only on CRDs about to be deleted, since a kept CRD would
// keep serving unconverted objects after the operator is reinstalled. It
// reports whether it disabled the webhook, which is false under --dry-run.
func (c *cleaner) disableConversionWebhook(ctx context.Context, crd *unstructured.Unstructured) bool {
	strategy, _, _ := unstructured.NestedString(crd.Object, "spec", "conversion", "strategy")
	if strategy != "Webhook" {
		return false
	}
	log := c.log.With("name", crd.GetName())
	log.Info("disabling conversion webhook before deleting CRD")
	if c.opts.dryRun {
		return false
	}
	patchCtx, cancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
	defer cancel()
	if _, err := c.dyn.Resource(crdGVR).Patch(patchCtx, crd.GetName(), types.MergePatchType, disableConversionPatch, metav1.PatchOptions{}); err != nil {
		log.Warn("could not disable conversion webhook, so listing this kind may fail until the CRD is gone", "error", err)
		return false
	}
	return true
}

// rescueCRDInstances clears the finalizers of the instances of CRD name that
// its deletion has already marked for deletion, if the CRD is still
// Terminating. It leaves instances in excluded namespaces alone.
func (c *cleaner) rescueCRDInstances(ctx context.Context, name string) {
	getCtx, cancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
	crd, err := c.dyn.Resource(crdGVR).Get(getCtx, name, metav1.GetOptions{})
	cancel()
	if err != nil || crd.GetDeletionTimestamp() == nil {
		return
	}
	gvr, ok := crdListGVR(crd)
	if !ok {
		c.log.Warn("CRD stuck terminating with no served version, cannot clear its instances' finalizers", "name", name)
		return
	}
	c.log.Warn("CRD stuck terminating, clearing finalizers of its instances", "name", name)
	listCtx, listCancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
	list, err := c.dyn.Resource(gvr).List(listCtx, metav1.ListOptions{})
	listCancel()
	if err != nil {
		c.log.Warn("could not list CRD instances for finalizer rescue", "name", name, "error", err)
		return
	}
	clearFinalizers := []byte(`{"metadata":{"finalizers":[]}}`)
	for _, obj := range list.Items {
		if ctx.Err() != nil {
			return
		}
		if obj.GetDeletionTimestamp() == nil || len(obj.GetFinalizers()) == 0 {
			continue
		}
		ns := obj.GetNamespace()
		log := c.log.With("resource", gvr.Resource, "name", obj.GetName())
		if ns != "" {
			log = log.With("namespace", ns)
		}
		if c.excludedNS(ns) {
			log.Info("skipping finalizer rescue in excluded namespace")
			continue
		}
		patchCtx, patchCancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
		_, err := c.dyn.Resource(gvr).Namespace(ns).Patch(patchCtx, obj.GetName(), types.MergePatchType, clearFinalizers, metav1.PatchOptions{})
		patchCancel()
		if err != nil {
			log.Warn("could not clear finalizers", "error", err)
			continue
		}
		log.Info("cleared finalizers")
	}
}

// crdListGVR returns the resource to list crd's instances through: its storage
// version if served, else its first served version.
func crdListGVR(crd *unstructured.Unstructured) (schema.GroupVersionResource, bool) {
	group, _, _ := unstructured.NestedString(crd.Object, "spec", "group")
	plural, _, _ := unstructured.NestedString(crd.Object, "spec", "names", "plural")
	versions, _, _ := unstructured.NestedSlice(crd.Object, "spec", "versions")
	var chosen string
	for _, v := range versions {
		version, _ := v.(map[string]any)
		name, _ := version["name"].(string)
		served, _ := version["served"].(bool)
		if !served || name == "" {
			continue
		}
		if storage, _ := version["storage"].(bool); storage {
			chosen = name
			break
		}
		if chosen == "" {
			chosen = name
		}
	}
	if chosen == "" || group == "" || plural == "" {
		return schema.GroupVersionResource{}, false
	}
	return schema.GroupVersionResource{Group: group, Version: chosen, Resource: plural}, true
}

// deleteNamespaces deletes the owned and per-run check namespaces, skipping
// excluded ones. It keeps:
//   - a namespace holding any of releases that AICR does not own, since
//     deleting it deletes the release record and leaves the release's
//     cluster-scoped objects with no way to uninstall them
//   - a namespace holding one of failedReleases, namespace/name releases
//     whose uninstall failed and that may still be installed, for the same
//     reason
//   - a namespace holding an AICR release a controller manages, which would
//     recreate what was deleted
//   - a sharedNamespaces entry, unless releases has an AICR release there
//     that is not uninstalled
//   - a key of serving, a namespace serving a kept CRD's conversion webhook,
//     since deleting it leaves the webhook dead and namespace deletions hanging
//   - a namespace holding one of c.held, when nothing above keeps it
//
// Under --bundle it skips the check namespaces. It returns the namespaces it
// tried to delete, including any whose delete was refused, or nil under
// --dry-run.
func (c *cleaner) deleteNamespaces(ctx context.Context, releases []helmRelease, failedReleases []string, serving map[string][]string) []string {
	c.log.Info("phase 4: deleting AICR component and check namespaces")
	for _, ns := range slices.Sorted(maps.Keys(notOwnedNamespaces)) {
		c.log.Info("skipping namespace AICR does not own", "namespace", ns, "reason", notOwnedNamespaces[ns])
	}
	foreign := map[string][]string{}
	managed := map[string][]string{}
	installed := map[string]bool{}
	failedIn := map[string][]string{}
	for _, key := range failedReleases {
		ns, name, _ := strings.Cut(key, "/")
		failedIn[ns] = append(failedIn[ns], name)
	}
	heldIn := map[string][]string{}
	for _, key := range c.held {
		ns, name, _ := strings.Cut(key, "/")
		heldIn[ns] = append(heldIn[ns], name)
	}
	for _, rel := range releases {
		owned, managedBy := c.owners.owns(rel)
		switch {
		case !owned:
			foreign[rel.Namespace] = append(foreign[rel.Namespace], rel.Name)
		case managedBy != "":
			managed[rel.Namespace] = append(managed[rel.Namespace], rel.Name)
		// A history kept by helm uninstall --keep-history says nothing about
		// who owns the namespace now.
		case rel.Status != helmStatusUninstalled:
			installed[rel.Namespace] = true
		}
	}

	candidates := c.namespaces
	// No bundle installs a check namespace.
	if c.bundle == nil {
		candidates = slices.Concat(candidates, c.checkNamespaces(ctx))
	}
	var targets []string
	for _, ns := range candidates {
		switch {
		case c.excludedNS(ns):
			c.log.Info("skipping excluded namespace", "namespace", ns)
		case len(foreign[ns]) > 0:
			c.log.Info("keeping namespace that holds helm releases AICR does not own", "namespace", ns, "releases", foreign[ns])
		case len(failedIn[ns]) > 0:
			c.log.Warn("keeping namespace that holds helm releases whose uninstall failed", "namespace", ns, "releases", failedIn[ns])
		case len(managed[ns]) > 0:
			c.log.Info("keeping namespace that holds helm releases a controller manages", "namespace", ns, "releases", managed[ns])
		case sharedNamespaces[ns] != "" && !installed[ns]:
			c.log.Info("keeping shared namespace with no AICR helm release found", "namespace", ns, "reason", sharedNamespaces[ns])
		case len(serving[ns]) > 0:
			c.log.Warn("keeping namespace that serves a kept CRD's conversion webhook", "namespace", ns, "crds", serving[ns])
		// Last, so the hold counts only a namespace nothing else keeps. helm
		// list returns a held release as one AICR does not own, unless the
		// release was installed after the list and before the inventory read.
		case len(heldIn[ns]) > 0:
			c.heldKeptNamespace = true
			c.log.Warn("keeping namespace that holds helm releases cleanup holds", "namespace", ns, "releases", heldIn[ns])
		default:
			targets = append(targets, ns)
		}
	}
	for _, ns := range targets {
		if ctx.Err() != nil {
			return nil
		}
		c.deleteNamespace(ctx, ns)
	}
	if c.opts.dryRun {
		return nil
	}

	select {
	case <-ctx.Done():
		return nil
	case <-time.After(c.namespaceWait):
	}
	for _, ns := range targets {
		if ctx.Err() != nil {
			return nil
		}
		c.rescueNamespace(ctx, ns)
	}
	return targets
}

// checkNamespaces returns the sorted per-run namespaces conformance checks
// left behind. When the list fails it logs a warning, records the skipped
// sweep, and returns nil.
func (c *cleaner) checkNamespaces(ctx context.Context) []string {
	ctx, cancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
	defer cancel()
	list, err := c.kube.CoreV1().Namespaces().List(ctx, metav1.ListOptions{})
	if err != nil {
		c.log.Warn("could not list namespaces, so per-run check namespaces were not swept. Re-run cleanup once the API server is reachable",
			"prefix", defaults.GangSchedulingTestNamespacePrefix, "error", err)
		c.skip("check namespace sweep: listing namespaces failed", err)
		return nil
	}
	var found []string
	for _, ns := range list.Items {
		if strings.HasPrefix(ns.Name, defaults.GangSchedulingTestNamespacePrefix) {
			found = append(found, ns.Name)
		}
	}
	slices.Sort(found)
	return found
}

// deleteNamespace deletes ns without waiting, and does nothing if ns does not
// exist.
func (c *cleaner) deleteNamespace(ctx context.Context, ns string) {
	getCtx, cancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
	_, err := c.kube.CoreV1().Namespaces().Get(getCtx, ns, metav1.GetOptions{})
	cancel()
	if err != nil {
		if !apierrors.IsNotFound(err) {
			c.log.Warn("could not read namespace", "namespace", ns, "error", err)
		}
		return
	}
	c.deleteObject(ctx, "namespaces", "", ns, func(ctx context.Context) error {
		return c.kube.CoreV1().Namespaces().Delete(ctx, ns, metav1.DeleteOptions{})
	})
}

// rescueNamespace clears the finalizers of objects in namespace name if it is
// stuck Terminating, as happens when a finalizer's controller is already gone.
func (c *cleaner) rescueNamespace(ctx context.Context, name string) {
	getCtx, cancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
	ns, err := c.kube.CoreV1().Namespaces().Get(getCtx, name, metav1.GetOptions{})
	cancel()
	if err != nil || ns.Status.Phase != corev1.NamespaceTerminating {
		return
	}
	c.log.Warn("namespace stuck terminating, clearing finalizers", "namespace", name)
	clearFinalizers := []byte(`{"metadata":{"finalizers":[]}}`)
	for _, gvr := range c.namespacedResources() {
		if ctx.Err() != nil {
			return
		}
		listCtx, listCancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
		list, err := c.dyn.Resource(gvr).Namespace(name).List(listCtx, metav1.ListOptions{})
		listCancel()
		if err != nil {
			c.log.Debug("could not list objects for finalizer rescue", "resource", gvr.Resource, "namespace", name, "error", err)
			continue
		}
		for _, obj := range list.Items {
			if len(obj.GetFinalizers()) == 0 {
				continue
			}
			log := c.log.With("resource", gvr.Resource, "name", obj.GetName(), "namespace", name)
			patchCtx, patchCancel := context.WithTimeout(ctx, defaults.K8sCleanupTimeout)
			_, err := c.dyn.Resource(gvr).Namespace(name).Patch(patchCtx, obj.GetName(), types.MergePatchType, clearFinalizers, metav1.PatchOptions{})
			patchCancel()
			if err != nil {
				log.Warn("could not clear finalizers", "error", err)
				continue
			}
			log.Info("cleared finalizers")
		}
	}
}

// namespacedResources returns the sorted preferred version of each namespaced
// resource that supports list and patch, minus finalizerRescueSkip. It uses
// partial results when discovery fails for some groups.
func (c *cleaner) namespacedResources() []schema.GroupVersionResource {
	lists, err := discovery.ServerPreferredNamespacedResources(c.disc)
	if err != nil && len(lists) == 0 {
		c.log.Warn("API discovery failed, cannot clear finalizers", "error", err)
		return nil
	}
	lists = discovery.FilteredBy(discovery.SupportsAllVerbs{Verbs: []string{"list", "patch"}}, lists)
	gvrs, err := discovery.GroupVersionResources(lists)
	if err != nil {
		c.log.Warn("API discovery returned an unparsable group version, cannot clear finalizers", "error", err)
		return nil
	}
	var out []schema.GroupVersionResource
	for gvr := range gvrs {
		if !finalizerRescueSkip[gvr.GroupResource()] {
			out = append(out, gvr)
		}
	}
	slices.SortFunc(out, func(a, b schema.GroupVersionResource) int {
		return strings.Compare(a.String(), b.String())
	})
	return out
}

// isAICRClusterRBAC reports whether obj is cluster RBAC from aicr validate or
// the snapshot agent. It is false for objects labeled component=agent-rbac,
// which an operator applied for their own ServiceAccount and only they can
// restore.
func isAICRClusterRBAC(obj metav1.Object) bool {
	l := obj.GetLabels()
	if l[k8slabels.Component] == k8slabels.ValueAgentRBAC {
		return false
	}
	name := obj.GetName()
	// Current objects match by label, and legacy ones by name.
	return l[k8slabels.ManagedBy] == k8slabels.ValueAICR ||
		l[k8slabels.Name] == vlabels.ValueValidator ||
		strings.HasPrefix(name, vlabels.ValueValidator+"-") ||
		name == defaults.AgentName ||
		name == defaults.AgentClusterRoleName
}

// isValidationRunObject reports whether obj was created by an aicr validate
// run.
func isValidationRunObject(obj metav1.Object) bool {
	l := obj.GetLabels()
	return l[k8slabels.Name] == k8slabels.ValueAICR && l[k8slabels.Component] == vlabels.ValueValidation
}

// isSnapshotAgentObject reports whether obj belongs to any snapshot agent run,
// including one still in flight. It is false for objects labeled
// component=agent-rbac.
func isSnapshotAgentObject(obj metav1.Object) bool {
	l := obj.GetLabels()
	if l[k8slabels.Component] == k8slabels.ValueAgentRBAC {
		return false
	}
	// Legacy objects match by their fixed name, and current ones by label.
	return obj.GetName() == defaults.AgentName || isSnapshotAgentRunObject(obj)
}

// isSnapshotAgentRunObject reports whether obj carries the labels a snapshot
// agent run stamps on what it creates. It never matches by name, so an
// unlabeled ServiceAccount an administrator provisioned is not matched.
func isSnapshotAgentRunObject(obj metav1.Object) bool {
	l := obj.GetLabels()
	return l[k8slabels.Name] == k8slabels.ValueAICR && l[k8slabels.Component] == k8slabels.ValueSnapshotAgent
}
