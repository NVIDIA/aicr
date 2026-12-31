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
	"fmt"
	"maps"
	"slices"
	"strings"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/inventory"
)

// releaseKey identifies a release by name and install namespace, as helm list
// reports them.
type releaseKey struct {
	name      string
	namespace string
}

// ownership records which Helm releases cleanup treats as AICR's.
type ownership struct {
	// names are release names AICR owns in any namespace.
	names map[string]bool

	// releases maps a release AICR owns in one namespace to the reason phase
	// 1 leaves it to a controller, or to "" if phase 1 uninstalls it.
	releases map[releaseKey]string
}

// owns reports whether AICR owns rel. managedBy is the reason phase 1 leaves
// rel to a controller, or empty if phase 1 uninstalls it.
func (o ownership) owns(rel helmRelease) (owned bool, managedBy string) {
	if reason, ok := o.releases[releaseKey{rel.Name, rel.Namespace}]; ok {
		return true, reason
	}
	return o.names[rel.Name], ""
}

func (o *ownership) set(key releaseKey, managedBy string) {
	if o.releases == nil {
		o.releases = map[releaseKey]string{}
	}
	o.releases[key] = managedBy
}

// fluxManaged is the reason phase 1 skips a Flux release. helm-controller
// stores its record outside the namespace helm list reports, where helm
// uninstall cannot find it, and reinstalls a release removed underneath it.
const fluxManaged = "Flux's helm-controller manages it, so delete its HelmRelease, which uninstalls it"

// releaseReader has the signature of inventory.ReadReleases.
type releaseReader func(context.Context, inventory.Options) (inventory.Releases, error)

// inventoryDeployers lists one deployer per distinct release naming. helm
// covers helmfile, terraform and fleet, and argocd covers argocd-helm. helm
// is read before flux, so its match decides a release both namings claim.
var inventoryDeployers = []inventory.Deployer{inventory.DeployerHelm, inventory.DeployerFlux, inventory.DeployerArgoCD}

// readInstalled sets c.held and, without --bundle, adds to c.owners every
// Helm release the inventory attributes to a component under any naming, and
// every release carrying the AICR stamp. Under --bundle ownership stays the
// bundle's, and a release the inventory attributes to a component is only
// exempt from the hold.
//
// Only the helm and flux namings read Helm storage records, where a
// dual-driver release lives. A failed read under one may have hidden a release
// cleanup must hold, so it is returned as an error, which stops the run.
// Under --dry-run it only warns, and the naming falls back to the catalog
// names, as a failed argocd read, which reads Applications, always does.
func (c *cleaner) readInstalled(ctx context.Context) error {
	if c.readReleases == nil {
		return nil
	}
	widen := c.bundle == nil
	var stamped []inventory.Record
	var dualDriver []inventory.UnprovenRecord
	attributed := map[releaseKey]bool{}
	var applications []string
	for _, d := range inventoryDeployers {
		// Under --bundle the read only finds releases to hold, and an argocd
		// read can find none.
		if !widen && d == inventory.DeployerArgoCD {
			continue
		}
		got, err := c.readReleases(ctx, inventory.Options{Deployer: d, Components: c.components})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout, "cleanup interrupted while reading the installed releases")
		}
		switch {
		case err == nil:
		case d == inventory.DeployerArgoCD:
			c.log.Warn("could not read installed Argo CD Applications, so cleanup cannot warn about the ones that re-sync what it removes",
				"naming", d, "error", err)
			c.skip("ownership read under "+string(d)+" naming", err)
			continue
		case c.opts.dryRun:
			c.log.Warn("could not read the installed helm releases, so without --dry-run cleanup would stop here",
				"naming", d, "error", err)
			continue
		default:
			return errors.Wrap(reportedCode(err), "could not read the installed helm releases under "+string(d)+
				" naming, so cleanup stopped before changing the cluster. Fix the cause and retry", err)
		}
		dualDriver = append(dualDriver, got.UnmatchedDualDriver...)
		if !widen {
			for _, recs := range got.Components {
				for _, rec := range recs {
					attributed[recordKey(rec)] = true
				}
			}
			continue
		}
		for _, component := range slices.Sorted(maps.Keys(got.Components)) {
			for _, rec := range got.Components[component] {
				if d == inventory.DeployerArgoCD {
					applications = append(applications, rec.Name)
					continue
				}
				key := recordKey(rec)
				// A component with no namespace has the same release name
				// under the helm and flux namings.
				if _, claimed := c.owners.releases[key]; claimed && d == inventory.DeployerFlux {
					continue
				}
				c.owners.set(key, managedBy(d, rec))
			}
		}
		stamped = append(stamped, got.Stamped...)
	}
	// A stamped record matching no component under one naming can match one
	// under another, and that match decides how phase 1 treats it.
	for _, rec := range stamped {
		key := recordKey(rec)
		if _, known := c.owners.releases[key]; known {
			continue
		}
		c.log.Info("recognized helm release by its AICR stamp", "release", rec.Name, "namespace", key.namespace)
		c.owners.set(key, managedBy("", rec))
	}
	c.holdDualDriver(dualDriver, attributed)
	if len(applications) > 0 {
		c.log.Warn("Argo CD Applications deploy AICR components and re-sync what cleanup removes, so delete them or their parent Application first",
			"applications", applications)
	}
	return nil
}

// holdDualDriver sets c.held to the releases among records that cleanup must
// hold. Each naming lists a release it attributes to no component, so a
// release named for a component is listed by every other naming. Only one
// that c.owners does not own once every naming is read, and that attributed
// does not hold, is held: phase 1 uninstalls an owned release or leaves it
// to the controller that manages it. attributed holds the releases a naming
// attributes to a component, which --bundle does not own.
func (c *cleaner) holdDualDriver(records []inventory.UnprovenRecord, attributed map[releaseKey]bool) {
	var held []string
	for _, rec := range records {
		owned, _ := c.owners.owns(helmRelease{Name: rec.Name, Namespace: rec.Namespace})
		if owned || attributed[releaseKey{rec.Name, rec.Namespace}] || !c.inRecordScope(rec.Namespace) {
			continue
		}
		held = append(held, rec.Namespace+"/"+rec.Name)
	}
	slices.Sort(held)
	c.held = slices.Compact(held)
	for _, key := range c.held {
		ns, name, _ := strings.Cut(key, "/")
		c.log.Warn("holding helm release, which has records under both helm storage drivers and matches no component, "+
			"so cleanup cannot tell whether AICR installed it", "release", name, "namespace", ns)
	}
}

// checkHeld stops cleanup when it holds a release. Phase 1 would delete each
// CRD that a chart it uninstalls templates without a helm.sh/resource-policy
// annotation, whatever the keep flags, and phase 3 the rest. The held
// release's custom resources go with their CRDs. Under --dry-run it only
// warns.
func (c *cleaner) checkHeld() error {
	switch {
	case len(c.held) == 0:
		return nil
	case c.opts.dryRun:
		c.log.Warn("without --dry-run cleanup would stop here, since it holds helm releases", "releases", c.held)
		return nil
	}
	return errors.New(errors.ErrCodeConflict, fmt.Sprintf("cannot tell whether AICR installed %d helm releases with records "+
		"under both storage drivers (%s), so cleanup stopped before changing the cluster. Reconcile the records of each to one "+
		"storage driver, or keep it with --exclude-ns <namespace> --keep-crds, as \"Releases Cleanup Holds\" in DEVELOPMENT.md describes",
		len(c.held), someReleases(c.held)))
}

func recordKey(rec inventory.Record) releaseKey {
	return releaseKey{name: rec.Name, namespace: rec.InstallNamespace}
}

// managedBy returns the reason phase 1 leaves rec, read under d's naming, to a
// controller, or "" if phase 1 uninstalls it.
func managedBy(d inventory.Deployer, rec inventory.Record) string {
	// Only helm-controller stores a record outside its install namespace,
	// whatever naming matched it.
	if d == inventory.DeployerFlux || rec.Namespace != rec.InstallNamespace {
		return fluxManaged
	}
	return ""
}
