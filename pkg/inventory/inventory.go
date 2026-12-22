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
	stderrors "errors"
	"fmt"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"aicr.run/pkg/errors"
)

// Keys the package publishes in a structured error's context, alongside the
// release key releaseContext carries.
const (
	ctxKeyObject    = "object"
	ctxKeyNamespace = "namespace"
	ctxKeyResource  = "resource"
)

// What a canceled read was reading, as ctxErr names it.
const (
	helmSubject = "Helm release records"
	argoSubject = "Argo CD Applications"
)

// releaseSource names the reader an installedRelease came from. It is what
// makes the zero fields readable: a consumer cannot otherwise tell a chart
// whose metadata carried no annotations from an Argo CD Application, which has
// no annotations to carry. A version rule that treats a present annotation as
// authoritative needs that distinction, because the absence means a different
// thing on each side.
type releaseSource string

const (
	sourceHelm releaseSource = "helm"
	sourceArgo releaseSource = "argocd"
)

// installedRelease is one installed component as the cluster holds it: its
// chart identity, and the namespace it was installed into. A Helm release
// fills every field, from the newest revision of its storage record. An Argo
// CD Application fills only those Argo has an answer for, because a field it
// leaves zero is one the cluster genuinely does not record; Source says which
// of the two is being read.
type installedRelease struct {
	Source       releaseSource
	Name         string
	Namespace    string
	Revision     int
	Status       string
	ChartName    string
	ChartVersion string
	AppVersion   string
	Annotations  map[string]string

	// TargetNamespace is the namespace a Helm release says it installed into,
	// from its payload. It differs from Namespace, where the record is stored,
	// for a Flux release; see installNamespace.
	TargetNamespace string

	// ComponentLabel is the value of the header.LabelComponent label on the
	// release's storage object, empty when the installer set none or when
	// the release is unproven, whose records are built without reading the
	// label. It is read from object metadata for both storage drivers,
	// never from the decoded payload.
	ComponentLabel string

	// Unproven marks a record that places the component but cannot establish
	// its version: one that could not be read, or a loose match outside the
	// component's namespaces. The component then reads as installed and
	// unversioned, which fails the run, rather than as absent, which reads as
	// newly installed and does not.
	Unproven bool

	// UnprovenReason is why Unproven is set, and empty for a record that
	// could not be read.
	UnprovenReason UnprovenReason
}

// The storage resources the readers list, as they appear in a GVR, an RBAC
// rule and an error.
const (
	resourceSecrets    = "secrets"
	resourceConfigMaps = "configmaps"
)

// installNamespace is where r's workload runs: the release's own target when
// the payload states one, else where the record is stored, which for the helm,
// helmfile and terraform deployers and for an Argo CD destination is the same
// place.
func (r installedRelease) installNamespace() string {
	if r.TargetNamespace != "" {
		return r.TargetNamespace
	}

	return r.Namespace
}

// inventoryRead is one reader's answer: what it read, and what it did not.
//
// The two counts are different facts and a report names them differently.
// Unattributed is a record that carried no name at all, so not even a guess
// can be made about it. Unreadable is a release, not a record: one that some
// component's name matched only loosely and that could not then be read. It
// may be a foreign workload drawn in by a shared token, or a real component
// whose storage is damaged, and this package cannot tell which. The Helm
// reader also counts there a dual-driver release, whose version is withheld
// even when its records decode. Summing the two would merge "we
// know nothing about this" with "we could not read this".
//
// Neither counts the ordinary case of a record that names something perfectly
// well and matches no component. Those are the overwhelming majority of a real
// cluster and are dropped uncounted by design: reporting them would be a tally
// of everything else installed anywhere, which is noise rather than a finding.
//
// Records is the denominator the two are read against: every object the
// reader examined, in-scope or not. Its unit differs per reader — Helm storage
// records, of which one release contributes one per retained revision, against
// Argo Applications, of which a component has one — so the two are never
// summed.
//
// A reader returns the zero value alongside an error; the counts describe a
// completed read.
type inventoryRead struct {
	Releases     []installedRelease
	Records      int
	Unattributed int
	Unreadable   int
	// Remote is Argo CD Applications in scope that deploy to another cluster.
	Remote int
}

// compareInstallOrder orders two installed things by name, then by namespace.
//
// The namespace is not decoration: a release name is unique within a namespace
// and not across the cluster, so two tenants' installs of one chart differ only
// there. Both readers sort on it, and it is named rather than inlined so the
// tiebreak can be asserted directly: through a sort it cannot be, because the
// comparator is a total order over unique identities and dropping the
// tiebreak leaves an order that depends on Go map iteration.
func compareInstallOrder(nameA, namespaceA, nameB, namespaceB string) int {
	if nameA != nameB {
		return strings.Compare(nameA, nameB)
	}

	return strings.Compare(namespaceA, namespaceB)
}

// advance moves opts to the page next names. It returns ErrCodeInternal if
// next repeats the token opts already holds, which would otherwise page
// forever, as a proxy echoing back the token it was sent does. An expired
// token is the apiserver's to reject, with a 410. A server cycling through
// several tokens is bounded only by the caller's deadline, and the at-risk
// scan has none.
func advance(opts *metav1.ListOptions, next, resource string) error {
	if next == opts.Continue {
		return errors.NewWithContext(errors.ErrCodeInternal,
			fmt.Sprintf("the apiserver returned the same continue token twice while listing %s, "+
				"so paging cannot make progress", resource),
			map[string]any{ctxKeyResource: resource})
	}
	opts.Continue = next

	return nil
}

// ctxErr reports a context abort as a structured error, naming the subject the
// caller was reading. Paging and decoding both outlive a single round trip,
// and an aborted run must return an error rather than the short list it had
// reached.
func ctxErr(ctx context.Context, subject string) error {
	if err := ctx.Err(); err != nil {
		return abortError(err, subject, nil)
	}

	return nil
}

// abortError shapes a context abort so a deliberate operator cancellation
// stays distinguishable from an environmental deadline.
//
// The distinction is load-bearing rather than cosmetic. errors.IsTransient
// reports true for ErrCodeTimeout and false for ErrCodeCanceled, so coding a
// Ctrl-C as a timeout puts an operator's abort into a caller's retry loop and
// into the transient-infrastructure bucket, and hands the CLI ExitTimeout
// where ExitCanceled is owed. Mirrors serializer.abortError and
// boundedio.boundaryError; this package carries its own because each of its
// call sites names a different subject and publishes different error context.
//
// The verb moves with the code. "canceled" on a deadline would report an
// environmental fault as something the operator did, which is the same
// conflation one level down.
func abortError(cause error, subject string, errCtx map[string]any) error {
	if stderrors.Is(cause, context.Canceled) {
		return errors.WrapWithContext(errors.ErrCodeCanceled,
			"canceled while reading "+subject, cause, errCtx)
	}

	return errors.WrapWithContext(errors.ErrCodeTimeout,
		"timed out reading "+subject, cause, errCtx)
}
