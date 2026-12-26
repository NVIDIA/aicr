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

package validator

import (
	"context"
	stderrors "errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	applycorev1 "k8s.io/client-go/applyconfigurations/core/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"

	"aicr.run/pkg/constraints"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	k8sclient "aicr.run/pkg/k8s/client"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/validator/catalog"
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/job"
	"aicr.run/pkg/validator/labels"
	"aicr.run/pkg/validator/outcome"
	v1 "aicr.run/pkg/validator/v1"
)

// validatorFieldManager identifies AICR's server-side-apply writes against the
// validator namespace. Matches the value used in pkg/validator/job/rbac.go so
// namespace, RBAC, and Job objects share a single conflict domain.
const validatorFieldManager = "aicr"

// keyRunID is the structured error context key carrying the run ID.
const keyRunID = "runID"

// checkReadiness evaluates the recipe's readiness constraints against the
// snapshot: the top-level constraint set plus the readiness phase's own
// constraints (validation.readiness.constraints — declared for recipes whose
// pre-flight gates must not participate in generation-time overlay
// filtering, e.g. the GKE device-plugin ownership check, issue #1755).
// Returns an error if any constraint fails, nil if all pass or none exist.
func checkReadiness(validationInput *v1.ValidationInput, snap *snapshotter.Snapshot) error {
	if validationInput == nil {
		return nil
	}
	cs := validationInput.Constraints
	if r := validationInput.Config.Readiness; r != nil {
		cs = append(cs[:len(cs):len(cs)], r.Constraints...)
	}
	if len(cs) == 0 {
		return nil
	}
	// Declared readiness constraints with no snapshot to evaluate them
	// against must fail closed — silently skipping the gate would let a
	// direct SDK caller bypass it by passing a nil snapshot.
	if snap == nil {
		return errors.New(errors.ErrCodeInvalidRequest,
			"readiness constraints are declared but no snapshot is available to evaluate them — supply a snapshot")
	}

	slog.Info("readiness pre-flight", "constraints", len(cs))

	for _, c := range cs {
		result := constraints.EvaluateReadiness(c, snap)
		if result.Error != nil {
			// Deliberately flattens the evaluator's code (incl. the
			// ErrCodeNotFound gpu_nodes.go returns for empty-universe /
			// missing readings): the readiness contract is one uniform
			// fail-closed exit, and "constraint cannot be evaluated" is an
			// invalid request at this boundary.
			return errors.WrapWithContext(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("readiness check could not evaluate: %s", c.Name),
				result.Error,
				map[string]any{"constraint": c.Name, "expected": c.Value})
		}
		if !result.Passed {
			msg := fmt.Sprintf("readiness check failed: %s expected %s, got %s", c.Name, c.Value, result.Actual)
			if c.Remediation != "" {
				msg += "\n" + strings.TrimSpace(c.Remediation)
			}
			return errors.New(errors.ErrCodeInvalidRequest, msg)
		}
		slog.Info("readiness constraint passed", "name", c.Name, "expected", c.Value, "actual", result.Actual)
	}

	return nil
}

// New creates a new Validator with the provided options.
func New(opts ...Option) *Validator {
	v := &Validator{
		Namespace:   defaults.ValidationNamespace,
		RunID:       v1.GenerateRunID(),
		Cleanup:     true,
		Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
	}
	for _, opt := range opts {
		opt(v)
	}
	return v
}

// clusterState holds shared state from cluster preparation, used by both
// ValidatePhases and ValidatePhase.
type clusterState struct {
	clientset kubernetes.Interface
	factory   informers.SharedInformerFactory
	stopCh    chan struct{}
}

// kubeClientFactory constructs a run-scoped Kubernetes client for an explicit
// kubeconfig path. Tests inject this seam to verify explicit-path propagation
// without reading kubeconfig files or contacting a live cluster.
type kubeClientFactory func(kubeconfig string) (kubernetes.Interface, error)

// kubeClient returns the Kubernetes client for this run.
func (v *Validator) kubeClient() (clientset kubernetes.Interface, err error) {
	kubeconfig := strings.TrimSpace(v.Kubeconfig)
	switch {
	case kubeconfig == "":
		// With no per-run override, use the package-wide default client so all
		// consumers retain standard discovery and connection reuse semantics.
		clientset, _, err = k8sclient.GetKubeClient()
	case v.kubeClientFactory != nil:
		clientset, err = v.kubeClientFactory(kubeconfig)
	default:
		// Explicit overrides are run-scoped: reload the file instead of retaining
		// the client in the process-wide path cache. clusterState reuses this client
		// for every phase and cleanup operation within the current run.
		clientset, _, err = k8sclient.BuildKubeClient(kubeconfig)
	}
	if err != nil {
		// Use PropagateOrWrap so a coded inner error (e.g. an invalid kubeconfig
		// classified as a deterministic config error) survives instead of being
		// blanket-relabeled ErrCodeInternal, which would mask it as retryable.
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to create kubernetes client")
	}
	return clientset, nil
}

// managesRBAC reports whether this run creates, and later deletes, its own
// ServiceAccount and cluster-admin ClusterRoleBinding.
func (v *Validator) managesRBAC() bool {
	return v.ServiceAccountName == ""
}

// PreflightServiceAccount verifies the administrator-provisioned
// ServiceAccount named by ServiceAccountName exactly as a run does before
// deploying anything, so a caller that does its own cluster work first can
// fail before it. It issues only reads, and returns nil without contacting
// the cluster when ServiceAccountName is empty or NoCluster is set.
func (v *Validator) PreflightServiceAccount(ctx context.Context) error {
	if v.managesRBAC() || v.NoCluster {
		return nil
	}
	clientset, err := v.kubeClient()
	if err != nil {
		return err
	}
	return job.VerifyServiceAccount(ctx, clientset, v.Namespace, v.ServiceAccountName)
}

// prepareCluster sets up the namespace and per-run RBAC (or, with
// ServiceAccountName, verifies the administrator-provisioned ServiceAccount
// instead), then data ConfigMaps and the informer factory. The caller must
// close stopCh and handle cleanup deferrals.
func (v *Validator) prepareCluster(
	ctx context.Context,
	validationInput *v1.ValidationInput,
	snap *snapshotter.Snapshot,
) (cs *clusterState, err error) {

	clientset, err := v.kubeClient()
	if err != nil {
		return nil, err
	}

	if v.managesRBAC() {
		if nsErr := ensureNamespace(ctx, clientset, v.Namespace); nsErr != nil {
			return nil, errors.PropagateOrWrap(nsErr, errors.ErrCodeInternal, "failed to ensure validation namespace")
		}

		if rbacErr := job.EnsureRBAC(ctx, clientset, v.Namespace, v.RunID); rbacErr != nil {
			return nil, errors.PropagateOrWrap(rbacErr, errors.ErrCodeInternal, "failed to ensure RBAC")
		}
	} else {
		// The namespace is not applied either: the administrator created it
		// along with the ServiceAccount, and applying it needs cluster-scoped
		// permission a caller in this mode is not expected to hold.
		if saErr := job.VerifyServiceAccount(ctx, clientset, v.Namespace, v.ServiceAccountName); saErr != nil {
			return nil, saErr
		}
		slog.Info("validator Jobs run as an existing ServiceAccount; this run creates and deletes no RBAC",
			"serviceAccount", v.ServiceAccountName,
			"namespace", v.Namespace,
			"runID", v.RunID)
	}

	// Privileged RBAC (the per-run cluster-admin ClusterRoleBinding) now exists
	// unless the run uses an existing ServiceAccount, where rollbackRBAC has
	// nothing to revoke. Register an immediate rollback so any later failure in
	// prepareCluster revokes it before returning, instead of leaking a
	// privileged identity until manual cleanup. On the success path err is nil
	// and the binding is retained — the caller's deferClusterCleanup owns
	// success-path teardown, so this defer must not double-clean.
	//
	//nolint:contextcheck // rollbackRBAC uses a fresh context: parent may be canceled
	defer func() {
		if err != nil {
			if rollbackErr := v.rollbackRBAC(clientset); rollbackErr != nil {
				// The privileged binding could not be revoked after a
				// preparation failure. Fold the rollback failure into the
				// returned error so the operator sees BOTH the original cause
				// and the leaked cluster-admin binding — the prep error alone
				// would hide that manual cleanup is now required. Keep it a
				// coded StructuredError wrapping the joined causes so callers
				// can still match ErrCodeInternal and inspect either error.
				err = errors.WrapWithContext(errors.ErrCodeInternal,
					"preparation failed and RBAC rollback failed; cluster-admin binding may be orphaned",
					stderrors.Join(err, rollbackErr),
					map[string]any{keyRunID: v.RunID, "namespace": v.Namespace})
			}
		}
	}()

	if cmErr := v.ensureDataConfigMaps(ctx, clientset, snap, validationInput); cmErr != nil {
		return nil, errors.PropagateOrWrap(cmErr, errors.ErrCodeInternal, "failed to create data ConfigMaps")
	}

	factory := informers.NewSharedInformerFactoryWithOptions(
		clientset, 0, informers.WithNamespace(v.Namespace),
	)
	stopCh := make(chan struct{})
	factory.Start(stopCh)

	return &clusterState{
		clientset: clientset,
		factory:   factory,
		stopCh:    stopCh,
	}, nil
}

// deferClusterCleanup performs success-path teardown of the run's per-run
// RBAC, when it created any, and data ConfigMaps. Both cleanup steps share a single deadline so a stalled apiserver
// cannot extend total post-run blocking time to 2 * K8sCleanupTimeout.
//
// RBAC is privileged (a per-run cluster-admin ClusterRoleBinding), so a failure
// to revoke it is returned to the caller and promoted into the run's error —
// fail closed, never leak cluster-admin silently. ConfigMap cleanup is not
// privileged, so its failure stays warning-only and does not fail the run.
func (v *Validator) deferClusterCleanup(clientset kubernetes.Interface) error {
	if !v.Cleanup {
		return nil
	}
	//nolint:contextcheck // Fresh context: parent may be canceled during cleanup
	cleanupCtx, cancel := context.WithTimeout(context.Background(), defaults.K8sCleanupTimeout)
	defer cancel()

	var rbacErr error
	if v.managesRBAC() {
		if cleanupErr := job.CleanupRBAC(cleanupCtx, clientset, v.Namespace, v.RunID); cleanupErr != nil {
			slog.Error("failed to cleanup RBAC; cluster-admin binding may be orphaned",
				"runID", v.RunID, "namespace", v.Namespace, "error", cleanupErr)
			rbacErr = errors.PropagateOrWrap(cleanupErr, errors.ErrCodeInternal, "failed to revoke privileged RBAC")
		}
	}
	if cmErr := v.cleanupDataConfigMaps(cleanupCtx, clientset); cmErr != nil {
		slog.Warn("failed to cleanup ConfigMaps; resources may be orphaned",
			"runID", v.RunID, "namespace", v.Namespace, "error", cmErr)
	}
	return rbacErr
}

// clusterCleanupError preserves existing error precedence except when a run
// stopped by cancellation or a timeout also fails its privileged revocation:
// both causes must reach the caller with the potentially orphaned binding
// classified as internal, since that binding outranks why the run stopped.
func (v *Validator) clusterCleanupError(runErr, cleanupErr error) error {
	if cleanupErr == nil {
		return runErr
	}
	if runErr == nil {
		return cleanupErr
	}
	if reported, ok := stderrors.AsType[*errors.StructuredError](runErr); ok &&
		(reported.Code == errors.ErrCodeCanceled || reported.Code == errors.ErrCodeTimeout) {

		stopped := "canceled"
		if reported.Code == errors.ErrCodeTimeout {
			stopped = "timed out"
		}
		return errors.WrapWithContext(errors.ErrCodeInternal,
			"validation "+stopped+" and privileged RBAC revocation failed; cluster-admin binding may be orphaned",
			stderrors.Join(runErr, cleanupErr),
			map[string]any{keyRunID: v.RunID, "namespace": v.Namespace})
	}
	return runErr
}

// rollbackRBAC revokes the per-run RBAC created earlier in prepareCluster when a
// later preparation step fails. It uses a fresh bounded context because the
// caller's ctx may already be canceled — the very condition that can trigger the
// failure. Revoking the cluster-admin ClusterRoleBinding closes the privilege
// escalation window immediately; the surrounding prepareCluster call still
// returns its error, so the run fails closed regardless of this rollback's
// outcome. Respects v.Cleanup for parity with the success-path teardown: a
// caller that disabled cleanup has opted into managing teardown manually, so a
// disabled-cleanup run performs no rollback and returns nil. A run using an
// existing ServiceAccount created no RBAC, so it has none to roll back either.
//
// Returns the CleanupRBAC error (still logged) so the caller can fold a failed
// revocation into the run's error and surface that cluster-admin may be
// orphaned; returns nil when there is nothing to revoke or the revocation
// succeeds.
func (v *Validator) rollbackRBAC(clientset kubernetes.Interface) error {
	if !v.Cleanup || !v.managesRBAC() {
		return nil
	}
	//nolint:contextcheck // Fresh context: parent may be canceled during rollback
	cleanupCtx, cancel := context.WithTimeout(context.Background(), defaults.K8sCleanupTimeout)
	defer cancel()

	if cleanupErr := job.CleanupRBAC(cleanupCtx, clientset, v.Namespace, v.RunID); cleanupErr != nil {
		slog.Error("failed to roll back RBAC after preparation failure; cluster-admin binding may be orphaned",
			"runID", v.RunID, "namespace", v.Namespace, "error", cleanupErr)
		return cleanupErr
	}
	return nil
}

// ValidatePhases runs the specified phases sequentially and returns one
// PhaseResult per phase. Pass nil or empty phases to run all phases.
// By default all phases run and produce results regardless of failures.
// Set FailFast to stop after the first phase that reports StatusFailed.
func (v *Validator) ValidatePhases(
	ctx context.Context,
	phases []Phase,
	validationInput *v1.ValidationInput,
	snap *snapshotter.Snapshot,
) (results []*PhaseResult, err error) {

	if len(phases) == 0 {
		phases = PhaseOrder
	}

	slog.Info("running validation phases", "runID", v.RunID, "phases", phases)

	// The scale phase is explicit-only and exclusive; it resolves its own
	// contract and never reaches the readiness, catalog-input or cluster steps.
	if slices.Contains(phases, PhaseScale) {
		if err = requireScaleAlone(phases); err != nil {
			return nil, err
		}
		return v.validateScale(ctx, validationInput)
	}

	// Lower any nccl-benchmark-runtime-ref into its inline carrier by reading the
	// referenced template from the --data tree. Fails fast on a bad ref before
	// deploying any Jobs.
	if refErr := v.resolveBenchmarkRuntimeRef(ctx, validationInput); refErr != nil {
		return nil, refErr
	}

	// Pre-flight: evaluate the top-level and readiness-phase constraints
	// against the snapshot. Fails fast before deploying any Jobs if
	// prerequisites aren't met.
	if readyErr := checkReadiness(validationInput, snap); readyErr != nil {
		return nil, readyErr
	}

	cat, err := catalog.LoadWithDataProvider(ctx, v.dataProvider, v.Version, v.Commit)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to load validator catalog")
	}

	// Fail closed on unmatched, cross-phase, or duplicate declared checks
	// before preparing the cluster or running any Job. Runs for the normalized
	// phase set and in --no-cluster mode too, so an unresolved required gate
	// cannot masquerade as a skipped (spuriously passing) phase (issue #2121).
	if err = v.preflightDeclaredChecks(cat, phases, validationInput); err != nil {
		return nil, err
	}

	// And on a skip list that would not act as its author meant, for the same
	// reason and at the same point: before any cluster work.
	if err = v.preflightSkipChecks(cat, phases, validationInput); err != nil {
		return nil, err
	}
	if err = v.preflightSelectedEntries(cat, phases, validationInput); err != nil {
		return nil, err
	}
	if err = v.preflightBundle(ctx); err != nil {
		return nil, err
	}

	// --no-cluster: report all as skipped, no K8s calls
	if v.NoCluster {
		return v.phasesSkipped(cat, phases, validationInput, "skipped - no-cluster mode", ctrf.SkipReasonNoCluster), nil
	}

	selected := v.selectedCatalog()
	if err = v.deriveCatalogInputs(ctx, cat, phases, validationInput); err != nil {
		return nil, err
	}
	selected = selected.forInput(validationInput)

	cs, err := v.prepareCluster(ctx, validationInput, snap)
	if err != nil {
		return nil, err
	}
	defer close(cs.stopCh)
	//nolint:contextcheck // deferClusterCleanup uses a fresh context: parent may be canceled
	defer func() {
		err = v.clusterCleanupError(err, v.deferClusterCleanup(cs.clientset))
	}()

	results, err = v.runPhases(ctx, func(phase Phase) (*PhaseResult, error) {
		return v.runPhase(ctx, cs.clientset, cs.factory, cat, selected, phase, validationInput)
	}, cat, phases, validationInput)
	if err != nil {
		return results, err
	}

	slog.Info("all phases completed", "runID", v.RunID, "phases", len(results))
	return results, nil
}

// runPhases drives the phase loop for ValidatePhases. It is extracted
// as a separate method so the orchestration logic (fail-fast, skip
// recording) can be unit-tested without a live cluster by injecting a
// fake runner.
func (v *Validator) runPhases(
	ctx context.Context,
	runner func(Phase) (*PhaseResult, error),
	cat *catalog.ValidatorCatalog,
	phases []Phase,
	validationInput *v1.ValidationInput,
) ([]*PhaseResult, error) {

	results := make([]*PhaseResult, 0, len(phases))
	anyFailed := false

	for _, phase := range phases {
		select {
		case <-ctx.Done():
			// Hand the next phase to the runner, which records it as
			// interrupted, so the report does not end on a completed phase
			// and read as passing.
			pr, phaseErr := runner(phase)
			if pr != nil {
				results = append(results, pr)
			}
			if phaseErr == nil {
				phaseErr = errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "iterating validation phases")
			}
			return results, phaseErr
		default:
		}

		if anyFailed && v.FailFast {
			pr := v.phaseSkipped(cat, phase, validationInput, "skipped due to previous phase failure", ctrf.SkipReasonFailFast)
			results = append(results, pr)
			slog.Info("skipping phase due to fail-fast", "phase", phase)
			continue
		}

		pr, phaseErr := runner(phase)
		if phaseErr != nil {
			// A phase interrupted mid-run hands back the results gathered so
			// far; dropping them would discard completed validators' verdicts.
			if pr != nil {
				results = append(results, pr)
			}
			return results, phaseErr
		}
		results = append(results, pr)

		if ctrf.IsFailingStatus(pr.Status) {
			anyFailed = true
		}
	}
	return results, nil
}

// ValidatePhase runs a single validation phase. The readiness pre-flight
// runs first, exactly as in ValidatePhases: per-phase SDK callers must not
// be able to execute a phase against a cluster that fails the recipe's
// readiness gates (e.g. the GKE device-plugin ownership constraint, issue
// #1755).
func (v *Validator) ValidatePhase(
	ctx context.Context,
	phase Phase,
	validationInput *v1.ValidationInput,
	snap *snapshotter.Snapshot,
) (result *PhaseResult, err error) {

	if phase == PhaseScale {
		results, scaleErr := v.validateScale(ctx, validationInput)
		if scaleErr != nil {
			return nil, scaleErr
		}
		return results[0], nil
	}

	// Lower any nccl-benchmark-runtime-ref into its inline carrier before the
	// phase runs (or is skipped), so a bad ref fails fast even offline.
	if refErr := v.resolveBenchmarkRuntimeRef(ctx, validationInput); refErr != nil {
		return nil, refErr
	}

	// Readiness pre-flight — before the no-cluster short-circuit, matching
	// ValidatePhases: constraints are evaluated inline against the snapshot
	// even in test mode.
	if readyErr := checkReadiness(validationInput, snap); readyErr != nil {
		return nil, readyErr
	}

	cat, err := catalog.LoadWithDataProvider(ctx, v.dataProvider, v.Version, v.Commit)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to load validator catalog")
	}

	// Fail closed on unmatched, cross-phase, or duplicate declared checks
	// before the no-cluster short-circuit and before any cluster preparation,
	// matching ValidatePhases: a per-phase caller must not be able to skip an
	// unresolved required gate into a spuriously passing run (issue #2121).
	if err = v.preflightDeclaredChecks(cat, []Phase{phase}, validationInput); err != nil {
		return nil, err
	}
	if err = v.preflightSkipChecks(cat, []Phase{phase}, validationInput); err != nil {
		return nil, err
	}
	if err = v.preflightSelectedEntries(cat, []Phase{phase}, validationInput); err != nil {
		return nil, err
	}
	if err = v.preflightBundle(ctx); err != nil {
		return nil, err
	}

	if v.NoCluster {
		return v.phaseSkipped(cat, phase, validationInput, "skipped - no-cluster mode", ctrf.SkipReasonNoCluster), nil
	}

	selected := v.selectedCatalog()
	if err = v.deriveCatalogInputs(ctx, cat, []Phase{phase}, validationInput); err != nil {
		return nil, err
	}
	selected = selected.forInput(validationInput)

	cs, err := v.prepareCluster(ctx, validationInput, snap)
	if err != nil {
		return nil, err
	}
	defer close(cs.stopCh)
	//nolint:contextcheck // deferClusterCleanup uses a fresh context: parent may be canceled
	defer func() {
		err = v.clusterCleanupError(err, v.deferClusterCleanup(cs.clientset))
	}()

	return v.runPhase(ctx, cs.clientset, cs.factory, cat, selected, phase, validationInput)
}

// catalogSelection describes the recipe catalog a run reads.
type catalogSelection struct {
	// identity is the catalog's recorded identity, nil when it records none.
	identity *ctrf.CatalogIdentity
	// artifacts identifies the artifact inventory and bindings composed over
	// that catalog, nil when no inventory is active.
	artifacts *ctrf.ArtifactComposition
	// external reports a catalog whose files can differ from the catalog
	// built into a validator image: a layered or standalone catalog, one
	// that records no identity, or one composed with an artifact inventory.
	external bool
	// bundle reports a run given the bundle that deployed the recipe
	// (WithBundle), whose secondary networks an image that derives them
	// itself does not see.
	bundle bool
	// olderImageGatewayDiffers reports an input whose inference gateway an
	// image before v1.InferenceGatewayInputVersion resolves differently
	// (v1.OlderImageResolvesAnotherInferenceGateway).
	olderImageGatewayDiffers bool
	// perfBypassesGateway reports an input on which inference-perf takes the
	// dynamo-router path and reads no gateway declaration
	// (v1.InferencePerfReadsInferenceGateway), so neither cutoff applies to it.
	perfBypassesGateway bool
}

// forInput returns s with what it records about vi, the input the run's Jobs
// read once deriveCatalogInputs has filled it.
func (s catalogSelection) forInput(vi *v1.ValidationInput) catalogSelection {
	s.olderImageGatewayDiffers = v1.OlderImageResolvesAnotherInferenceGateway(vi)
	s.perfBypassesGateway = !v1.InferencePerfReadsInferenceGateway(vi)
	return s
}

// selectedCatalog identifies the catalog of v's data provider. A Validator
// without a provider reads the embedded catalog and reports no identity. A
// catalog whose identity cannot be computed is logged and treated as one that
// records none: the run needed no identity before, and an unidentified
// catalog is held to the external rule.
func (v *Validator) selectedCatalog() catalogSelection {
	selected := v.selectedCatalogIdentity()
	selected.bundle = v.bundleDir != ""
	return selected
}

// selectedCatalogIdentity is selectedCatalog without the bundle.
func (v *Validator) selectedCatalogIdentity() catalogSelection {
	if v.dataProvider == nil {
		return catalogSelection{}
	}
	cmp, err := (&recipe.RecipeResult{}).CompareCatalogIdentity(v.dataProvider)
	if err != nil {
		slog.Warn("could not identify the recipe catalog; the validation report will not name it", "error", err)
		return catalogSelection{external: true}
	}
	if cmp.Selected == nil {
		return catalogSelection{external: true}
	}
	selected := catalogSelection{
		identity: &ctrf.CatalogIdentity{Mode: cmp.Selected.Mode, Digest: cmp.Selected.Digest},
		external: cmp.Selected.Mode != recipe.CatalogModeEmbedded,
	}
	if composed, ok := v.dataProvider.(*recipe.ArtifactProvider); ok {
		// An artifact inventory rewrites chart pins and image values in the
		// files the caller reads, so they can differ from an image's built-in
		// catalog even when the base, which the mode names, is embedded. The
		// base digest leaves the inventory and bindings out, so the report
		// names them as a recipe's metadata.artifacts does.
		provenance := composed.ArtifactProvenance()
		selected.external = true
		selected.artifacts = &ctrf.ArtifactComposition{
			InventoryDigest: provenance.InventoryDigest,
			BindingsDigest:  provenance.BindingsDigest,
		}
	}
	return selected
}

// requireCatalogInputVersion withholds the verdict of check, the check the
// result's Job ran (v1.ValidatorEntry.Check), when that check derives its
// expectations from the recipe catalog and its image did not report the
// ValidationInput version that carries them. Such an image read the catalog
// built into it, which the selected catalog can differ from. Under any catalog
// it withholds an older image's inference-gateway and inference-perf verdicts
// when the input declares a gateway that image resolves differently
// (catalogSelection.olderImageGatewayDiffers). inference-perf is exempt from
// both when it takes the dynamo-router path, which reads no gateway. A
// failure or skip whose logs could not be read carries no version either, and
// is withheld the same way. A result that is not the container's own verdict
// is left as it is: a timeout, a crash, or an outcome the orchestrator
// derived from Job state, such as a Job stopped at its deadline.
func requireCatalogInputVersion(selected catalogSelection, check string, result *ctrf.ValidatorResult) {
	required, derives := v1.CatalogInputVersion(check)
	if check == v1.InferencePerfCheckName && selected.perfBypassesGateway {
		derives = false
	}
	fromBundle := selected.bundle && check == v1.SecondaryNetworkAttachmentCheckName
	fromRecipe := selected.olderImageGatewayDiffers &&
		(check == v1.InferenceGatewayCheckName || check == v1.InferencePerfCheckName)
	if (!selected.external && !fromBundle && !fromRecipe) || !derives || !result.FromContainer || result.InputVersion >= required {
		return
	}
	verdict := result.CTRFStatus()
	if verdict == ctrf.StatusOther {
		return
	}
	// A result without a version is also what unread or rotated logs leave,
	// so the message does not blame the image alone.
	cause := "the result reports no version, so the image predates it or its output could not be read"
	if result.InputVersion > 0 {
		cause = "the image reads version " + strconv.Itoa(result.InputVersion) + ", so it read the catalog built into the image"
	}
	result.ExitCode = -1
	if !selected.external && fromRecipe {
		result.TerminationMsg = fmt.Sprintf(
			"check %q is not credited with the inference gateway the recipe declares, which an image that "+
				"predates the declaration does not read: it needs validation input version %d and %s; its %s verdict is withheld",
			result.Name, required, cause, verdict)
		return
	}
	if !selected.external {
		result.TerminationMsg = fmt.Sprintf(
			"check %q is not credited with the bundle that deployed the recipe, whose secondary networks an image "+
				"that derives them itself does not see: it needs validation input version %d and %s; its %s verdict is withheld",
			result.Name, required, cause, verdict)
		return
	}
	result.TerminationMsg = fmt.Sprintf(
		"check %q is not credited with the selected recipe catalog, which can differ from the one built into the validator "+
			"image (a layered or standalone catalog, one composed with an artifact inventory, or one with no identity): "+
			"it needs validation input version %d and %s; its %s verdict is withheld",
		result.Name, required, cause, verdict)
}

// preflightDeclaredChecks fails closed when any declared check name does not
// resolve to exactly one catalog entry in its declared phase. It aggregates
// three defects across every requested phase into a single error so mixed
// valid/invalid lists surface every problem in one pass:
//
//   - unmatched: a name matching no validator in the catalog at all (typo, a
//     check missing from an incomplete external --data catalog, or a missing
//     embedded validator);
//   - cross-phase: a name that exists but under a different phase (a
//     misplacement, e.g. a performance check declared under deployment);
//   - duplicate: a name declared more than once in one phase's checks list.
//
// This runs BEFORE the cluster is prepared or any Job is deployed, in both
// live and --no-cluster modes. Without it an all-unmatched phase silently
// filters down to zero tests → StatusSkipped → nonblocking, so
// `aicr validate --fail-on-error` exits 0 on a recipe that names a required
// gate the catalog cannot supply (issue #2121). Returns nil when every
// declared check for every requested phase resolves exactly once.
func (v *Validator) preflightDeclaredChecks(
	cat *catalog.ValidatorCatalog,
	phases []Phase,
	validationInput *v1.ValidationInput,
) error {

	var problems []string
	for _, phase := range phases {
		for _, u := range cat.UnmatchedChecks(phase, validationInput) {
			if u.OtherPhase != "" {
				problems = append(problems, fmt.Sprintf(
					"declared check %q in phase %s matches no validator in that phase (found under phase: %s)",
					u.Name, u.Phase, u.OtherPhase))
				continue
			}
			problems = append(problems, fmt.Sprintf(
				"declared check %q in phase %s matches no validator in the catalog",
				u.Name, u.Phase))
		}
		for _, name := range v1.DuplicateChecks(phase, validationInput) {
			problems = append(problems, fmt.Sprintf(
				"declared check %q is declared more than once in phase %s", name, phase))
		}
	}

	if len(problems) == 0 {
		return nil
	}

	return errors.New(errors.ErrCodeInvalidRequest,
		"validation declares checks that do not match the validator catalog:\n  - "+
			strings.Join(problems, "\n  - "))
}

// preflightSelectedEntries checks only Jobs this run will deploy. A
// workload namespace is shared across phases for a given check and run ID.
// Reject aliases that would reuse it before either Job starts, even when
// the caller requests multiple phases or validates offline.
func (v *Validator) preflightSelectedEntries(
	cat *catalog.ValidatorCatalog,
	phases []Phase,
	validationInput *v1.ValidationInput,
) error {

	owners := make(map[string]string)
	for _, phase := range phases {
		for _, entry := range v1.FilterEntriesByValidation(cat.ForPhase(phase), phase, validationInput) {
			if v.skipsCheck(entry.Name) {
				continue
			}
			if err := v1.ValidateForwardedEnv(entry); err != nil {
				return err
			}
			target := checkWorkloadNamespace(entry, v.RunID)
			if target == "" {
				continue
			}
			if previous, ok := owners[target]; ok {
				return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
					"%s and %s/%s share the workload namespace for %q: select only one entry per run",
					previous, phase, entry.Name, entry.Check()))
			}
			owners[target] = string(phase) + "/" + entry.Name
		}
	}
	return nil
}

// runPhase executes all validators for a single phase sequentially.
//
//nolint:funlen // Orchestration function with sequential lifecycle steps
func (v *Validator) runPhase(
	ctx context.Context,
	clientset kubernetes.Interface,
	factory informers.SharedInformerFactory,
	cat *catalog.ValidatorCatalog,
	selected catalogSelection,
	phase Phase,
	validationInput *v1.ValidationInput,
) (*PhaseResult, error) {

	start := time.Now()
	allEntries := cat.ForPhase(phase)

	builder := ctrf.NewBuilder("aicr", v.Version, string(phase))
	if selected.identity != nil {
		builder.SetEnvironment(&ctrf.Environment{Extra: &ctrf.EnvironmentExtra{
			Catalog: selected.identity, Artifacts: selected.artifacts,
		}})
	}

	// Filter catalog entries by checks declared in the validation for this
	// phase, then withhold the ones the caller skipped, recording each on the
	// builder as it goes. Returns an empty set if no checks are declared.
	entries := v.selectEntries(builder, phase, allEntries, validationInput)
	slog.Info("running validation phase", "phase", phase,
		"catalog", len(allEntries), "selected", len(entries),
		"skipped", len(v.SkipChecks))

	// Note: unmatched, cross-phase, and duplicate declared checks are rejected
	// up front by preflightDeclaredChecks (in ValidatePhase/ValidatePhases)
	// before this phase ever runs, so by here every declared check for the
	// phase resolves to exactly one catalog entry. preflightSkipChecks rejects
	// a skip list that would leave this phase with nothing to run.

	// Pre-flight: validate all dependencyAffinity for required components
	// resolve before any Job is deployed. This honors the per-validator
	// contract (BuildOrchestratorAffinity returns ErrCodeInvalidRequest for
	// missing required components) at phase scope, so a single misconfigured
	// entry doesn't strand a partial deploy of earlier entries.
	for _, entry := range entries {
		select {
		case <-ctx.Done():
			return v.cancelPhase(ctx, clientset, builder, phase, entries, start)
		default:
		}
		if err := v1.ValidateDependencyAffinity(entry.DependencyAffinity, validationInput.GetComponentRefs()); err != nil {
			return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest,
				fmt.Sprintf("dependencyAffinity pre-flight failed for validator %q", entry.Name))
		}
	}

	excludeCP := len(entries) > 0 && excludeControlPlaneNodes(ctx, clientset, phase)

	// TODO(perf): entries within a phase are independent Jobs and can be
	// fan-out with errgroup + a small worker pool. Deferred from the
	// principal-review sweep because parallelism interacts with shared-
	// namespace ConfigMap writes, RBAC cleanup ordering, and GPU resource
	// contention; the change needs its own PR with e2e validation.
	for i, entry := range entries {
		select {
		case <-ctx.Done():
			return v.cancelPhase(ctx, clientset, builder, phase, entries[i:], start)
		default:
		}

		slog.Info("running validator", "name", entry.Name, "phase", phase)

		deployer := job.NewDeployer(job.Config{
			Clientset:                clientset,
			Factory:                  factory,
			Namespace:                v.Namespace,
			RunID:                    v.RunID,
			ServiceAccountName:       v.ServiceAccountName,
			Entry:                    entry,
			CLIVersion:               v.Version,
			CLICommit:                v.Commit,
			ImagePullSecrets:         v.ImagePullSecrets,
			Tolerations:              v.Tolerations,
			NodeSelector:             v.NodeSelector,
			ImageRegistryOverride:    v.ImageRegistryOverride,
			ImageTagOverride:         v.ImageTagOverride,
			ComponentRefs:            validationInput.GetComponentRefs(),
			ExcludeControlPlaneNodes: excludeCP,
		})

		// Deploy
		if deployErr := deployer.DeployJob(ctx); deployErr != nil {
			slog.Warn("failed to deploy validator Job", "name", entry.Name, "error", deployErr)
			builder.AddResult(&ctrf.ValidatorResult{
				Name:           entry.Name,
				Phase:          entry.Phase,
				ExitCode:       -1,
				TerminationMsg: fmt.Sprintf("failed to deploy Job: %v", deployErr),
			})
			if ctx.Err() != nil {
				// An interrupted apply may have persisted the Job before its
				// response was lost. Its run-scoped name is already known.
				cleanupCtx, cleanupCancel := detachedCleanupContext(ctx)
				var deleted time.Time
				if v.Cleanup {
					if cleanupErr := deployer.CleanupJob(cleanupCtx); cleanupErr != nil {
						slog.Warn("failed to cleanup interrupted Job apply", "name", entry.Name, "error", cleanupErr)
					}
					deleted = time.Now()
				}
				partial, cancelErr := v.interruptedPhase(ctx, cleanupCtx, clientset, builder, phase, entries[i+1:], start)
				if v.Cleanup {
					waitForInterruptedPodTermination(cleanupCtx, deployer, entry.Name, deleted)
				}
				cleanupCancel()
				return partial, cancelErr
			}
			continue
		}

		// Wait
		timeout := entry.Timeout
		if timeout == 0 {
			timeout = defaults.ValidatorDefaultTimeout
		}

		waitErr := deployer.WaitForCompletion(ctx, timeout)

		// Without cancellation, normal capture and Job deletion keep the
		// caller's context (the CLI leaves it uncapped), and timeout/infra
		// capture keeps its own fresh cleanup window. Once cancellation is
		// observed, capture, deletion and report persistence share that one
		// detached budget, which the interrupted pod wait extends only to
		// cover the pod's SIGTERM grace from Job deletion.
		live := waitErr == nil && ctx.Err() == nil
		captureCtx, captureCancel := ctx, context.CancelFunc(func() {})
		if !live {
			captureCtx, captureCancel = detachedCleanupContext(ctx)
		}
		var result *ctrf.ValidatorResult
		if waitErr != nil {
			// Timeout or infra error — extract what we can.
			// Thread waitErr so the rendered message reflects the ACTUAL cause
			// (infra/unavailable vs a genuine deadline), not always the
			// configured catalog timeout (issue #1966).
			result = deployer.HandleTimeout(captureCtx, waitErr)
			slog.Warn("validator wait failed", "name", entry.Name, "phase", phase, "runID", v.RunID, "error", waitErr)
		} else {
			// Normal completion — extract exit code, termination msg, stdout
			result = deployer.ExtractResult(captureCtx)
		}
		if live && ctx.Err() != nil {
			// Cancellation may have cut the live capture short; repeat it
			// within the detached budget rather than lose the verdict.
			live = false
			captureCtx, captureCancel = detachedCleanupContext(ctx)
			result = deployer.ExtractResult(captureCtx)
		}
		// A Job that ended Failed because its pod was killed (OOM, lost
		// node, eviction) skipped the check's own teardown just as an
		// abandoned one did. Classified only when the reap below could run;
		// a pod whose fate is unknown is not reaped, since the reap deletes.
		var killed bool
		if waitErr == nil && v.Cleanup && ctx.Err() == nil && !v1.RetainsWorkloadNamespace(entry) {
			var killedErr error
			if killed, killedErr = deployer.KilledBeforeTeardown(); killedErr != nil {
				slog.Warn("leaving workload namespaces of failed validator: could not tell whether its pod was killed",
					"name", entry.Name, "runID", v.RunID, "error", killedErr)
			}
		}
		requireCatalogInputVersion(selected, entry.Check(), result)

		builder.AddResult(result)
		slog.Info("validator completed", "name", entry.Name, "status", result.CTRFStatus())

		// Surface per-check summary lines to the CLI's own output. The preceding
		// "validator completed" line already names the validator, so echoed
		// summaries are emitted without a redundant key.
		for _, summary := range extractResultSummaries(result.Stdout) {
			slog.Info(summary)
		}

		// Cleanup Job
		var deleted time.Time
		var jobCleanupErr, podTerminationErr error
		if v.Cleanup {
			jobCleanupErr = deployer.CleanupJob(captureCtx)
			if live && ctx.Err() != nil {
				// Cancellation may have cut the live delete short.
				live = false
				captureCtx, captureCancel = detachedCleanupContext(ctx)
				jobCleanupErr = deployer.CleanupJob(captureCtx)
			}
			if jobCleanupErr != nil {
				slog.Warn("validator Job deletion request failed", "name", entry.Name, "error", jobCleanupErr)
			}
			deleted = time.Now()
		}

		if ctx.Err() != nil {
			if live {
				captureCtx, captureCancel = detachedCleanupContext(ctx)
			}
			partial, cancelErr := v.interruptedPhase(ctx, captureCtx, clientset, builder, phase, entries[i+1:], start)
			if v.Cleanup {
				waitForInterruptedPodTermination(captureCtx, deployer, entry.Name, deleted)
			}
			captureCancel()
			return partial, cancelErr
		}
		captureCancel()

		abandoned := v.Cleanup && (waitErr != nil || killed) && !v1.RetainsWorkloadNamespace(entry)
		identityChanged := stderrors.Is(waitErr, errors.New(errors.ErrCodeConflict, ""))
		target := checkWorkloadNamespace(entry, v.RunID)
		if v.Cleanup {
			termCtx, termCancel := context.WithTimeout(ctx, defaults.K8sPodTerminationWaitTimeout)
			canReap := abandoned && !identityChanged && target != ""
			// A transient error may hide an accepted DELETE. Confirm absence
			// once within the termination budget. Any Job (including a
			// replacement) or an inconclusive read keeps the original error.
			if canReap && jobCleanupErr != nil && isTransientAPIError(jobCleanupErr) && termCtx.Err() == nil {
				_, getErr := clientset.BatchV1().Jobs(v.Namespace).Get(termCtx, deployer.JobName(), metav1.GetOptions{})
				if apierrors.IsNotFound(getErr) {
					jobCleanupErr = nil
				}
			}
			podTerminationErr = deployer.WaitForPodTermination(termCtx)
			// Only retry when confirming Pod termination can still permit
			// namespace cleanup. Keep the original termination deadline.
			if canReap && jobCleanupErr == nil {
				for podTerminationErr != nil && isTransientAPIError(podTerminationErr) && termCtx.Err() == nil {
					if pauseBeforeRetry(termCtx) != nil {
						break
					}
					podTerminationErr = deployer.WaitForPodTermination(termCtx)
				}
			}
			if podTerminationErr != nil {
				slog.Warn("failed to wait for pod termination", "name", entry.Name, "error", podTerminationErr)
			}
			termCancel()
		}

		// Reap after the Job delete was accepted (or the Job was absent) and
		// no active pods remained. An identity conflict does not establish
		// abandonment of the workload.
		if abandoned && ctx.Err() == nil {
			switch {
			case identityChanged:
				builder.AppendMessage(result.Name, result.Phase, "workload namespace cleanup skipped: validator Job identity changed")
			case jobCleanupErr != nil:
				builder.AppendMessage(result.Name, result.Phase, "workload namespace cleanup skipped: validator Job deletion was not confirmed")
			case podTerminationErr != nil:
				builder.AppendMessage(result.Name, result.Phase, "workload namespace cleanup skipped: validator Pod termination was not confirmed")
			default:
				v.cleanupAbandonedCheck(ctx, clientset, builder, result, target)
			}
		}

		if ctx.Err() != nil {
			// Cancellation can interrupt the normal termination watch after
			// capture's budget ended. Persist first, then resume the known
			// pod wait within the same fresh phase budget, extended only to
			// cover the pod's grace from the earlier Job deletion.
			cleanupCtx, cleanupCancel := detachedCleanupContext(ctx)
			partial, cancelErr := v.interruptedPhase(ctx, cleanupCtx, clientset, builder, phase, entries[i+1:], start)
			if v.Cleanup {
				waitForInterruptedPodTermination(cleanupCtx, deployer, entry.Name, deleted)
			}
			cleanupCancel()
			return partial, cancelErr
		}
	}

	report := builder.Build()
	v.writeCTRFReport(ctx, clientset, phase, report)
	if ctx.Err() != nil {
		// The write may have been cut short; interruptedPhase rewrites the
		// report within a detached cleanup budget.
		return v.cancelPhase(ctx, clientset, builder, phase, nil, start)
	}
	status := phaseStatus(report)

	duration := time.Since(start)
	slog.Info("phase completed",
		"phase", phase,
		"status", status,
		"validators", report.Results.Summary.Tests,
		"passed", report.Results.Summary.Passed,
		"failed", report.Results.Summary.Failed,
		// Printed for the same reason passed and failed are: the three
		// together account for the validator count, and without it a phase
		// that withheld half its checks is indistinguishable from one that ran
		// them all.
		"skipped", report.Results.Summary.Skipped,
		"duration", duration)

	return &PhaseResult{
		Phase:    phase,
		Status:   status,
		Report:   report,
		Duration: duration,
	}, nil
}

// detachedCleanupContext bounds cleanup and capture independently of a
// parent that may have been canceled by the operator.
func detachedCleanupContext(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), defaults.K8sCleanupTimeout)
}

// waitForInterruptedPodTermination waits, after an interrupted run deleted the
// Job at deleted, until the Job's pods are terminal or absent. It keeps the
// shared phase deadline, extending it only as far as the pod's full SIGTERM
// grace from Job deletion plus a delivery margin, so per-run RBAC is not
// revoked while a cooperative check is still running its in-grace cleanup.
// The wait still returns as soon as the pods stop.
func waitForInterruptedPodTermination(shared context.Context, deployer *job.Deployer, name string, deleted time.Time) {
	waitCtx := shared
	graceEnd := deleted.Add(defaults.ValidatorTerminationGracePeriod + defaults.ValidatorTerminationWaitMargin)
	if d, ok := shared.Deadline(); ok && d.Before(graceEnd) {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithDeadline(context.WithoutCancel(shared), graceEnd)
		defer cancel()
	}
	if err := deployer.WaitForPodTermination(waitCtx); err != nil {
		slog.Warn("failed to wait for interrupted pod termination", "name", name, "error", err)
	}
}

// writeCTRFReport persists the report within the caller's cleanup budget.
func (v *Validator) writeCTRFReport(ctx context.Context, clientset kubernetes.Interface, phase Phase, report *ctrf.Report) {
	if err := ctrf.WriteCTRFConfigMap(ctx, clientset, v.Namespace, v.RunID, string(phase), report); err != nil {
		slog.Warn("failed to write CTRF ConfigMap", "phase", phase, "error", err)
	}
}

// phaseStatus derives a phase's status from its report summary.
func phaseStatus(report *ctrf.Report) string {
	switch {
	case report.Results.Summary.Failed > 0:
		return ctrf.StatusFailed
	case report.Results.Summary.Other > 0:
		return ctrf.StatusOther
	case report.Results.Summary.Tests == 0:
		return ctrf.StatusSkipped
	default:
		return ctrf.StatusPassed
	}
}

// cancelPhase finalizes a phase interrupted outside an in-flight Job.
func (v *Validator) cancelPhase(
	ctx context.Context,
	clientset kubernetes.Interface,
	builder *ctrf.Builder,
	phase Phase,
	notRun []catalog.ValidatorEntry,
	start time.Time,
) (*PhaseResult, error) {

	cleanupCtx, cancel := detachedCleanupContext(ctx)
	defer cancel()
	return v.interruptedPhase(ctx, cleanupCtx, clientset, builder, phase, notRun, start)
}

// interruptedPhase preserves completed verdicts and records unstarted entries
// within the existing cleanup budget, returning both the report and cause.
func (v *Validator) interruptedPhase(
	ctx context.Context,
	cleanupCtx context.Context,
	clientset kubernetes.Interface,
	builder *ctrf.Builder,
	phase Phase,
	notRun []catalog.ValidatorEntry,
	start time.Time,
) (*PhaseResult, error) {

	reason, code := notRunCanceledReason, ctrf.SkipReasonCanceled
	if stderrors.Is(ctx.Err(), context.DeadlineExceeded) {
		reason, code = "not run: validation timed out", ctrf.SkipReasonTimedOut
	}
	for _, entry := range notRun {
		builder.AddSkippedWithExtra(entry.Name, entry.Phase, reason, map[string]string{ctrf.ExtraKeySkipReason: code})
	}
	report := builder.Build()
	if !ctrf.IsFailingStatus(phaseStatus(report)) {
		// No entry records the interruption when it landed outside an
		// in-flight check, so the persisted and merged CTRF summary would
		// read as passing. Record it as an indeterminate entry instead.
		message := "canceled: validation run was interrupted before the phase completed"
		if stderrors.Is(ctx.Err(), context.DeadlineExceeded) {
			message = "timeout: validation deadline expired before the phase completed"
		}
		builder.AddResult(&ctrf.ValidatorResult{
			Name:           interruptedTestName,
			Phase:          string(phase),
			ExitCode:       -1,
			TerminationMsg: message,
		})
		report = builder.Build()
	}
	v.writeCTRFReport(cleanupCtx, clientset, phase, report)

	status := phaseStatus(report)
	slog.Warn("validation phase interrupted",
		"phase", phase, "status", status, "notRun", len(notRun), "cause", ctx.Err())

	return &PhaseResult{
		Phase:    phase,
		Status:   status,
		Report:   report,
		Duration: time.Since(start),
	}, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "validation interrupted before all validators ran")
}

// notRunCanceledReason is the CTRF message for a validator that never started
// because the run was interrupted first.
const notRunCanceledReason = "not run: validation canceled"

// interruptedTestName names the synthetic CTRF entry, with status other, that
// records an interrupted phase when no check entry already blocks it. It is
// not a catalog validator, and the classifier reads it as a phase mark.
const interruptedTestName = outcome.InterruptedTestName

// resultSummaryPrefix marks check stdout lines that should be surfaced to the
// CLI's own output (not only the CTRF stdout array). Any check may emit one
// or more lines like `RESULT: <human-readable summary>` and the validator
// runtime will echo the trailing text at INFO level so users see key metrics
// (throughput, bandwidth, TTFT, etc.) in the live CLI output. Non-prefixed
// stdout stays in the CTRF report only.
const resultSummaryPrefix = "RESULT: "

// extractResultSummaries returns the trailing text of every stdout line that
// begins with resultSummaryPrefix, preserving order and de-duplicating empty
// leftovers. Pure function — extracted so the echo behavior is unit-testable
// without a full validator run.
func extractResultSummaries(stdout []string) []string {
	summaries := make([]string, 0, len(stdout))
	for _, line := range stdout {
		if summary, ok := strings.CutPrefix(line, resultSummaryPrefix); ok && summary != "" {
			summaries = append(summaries, summary)
		}
	}
	return summaries
}

func (v *Validator) phasesSkipped(cat *catalog.ValidatorCatalog, phases []Phase, validationInput *v1.ValidationInput, reason, code string) []*PhaseResult {
	results := make([]*PhaseResult, 0, len(phases))
	for _, phase := range phases {
		results = append(results, v.phaseSkipped(cat, phase, validationInput, reason, code))
	}
	return results
}

// phaseSkipped records a phase the run did not start: each check the recipe
// declares for it, skipped with code for why (#4623). A check the caller
// withheld with --skip-check stays withheld.
func (v *Validator) phaseSkipped(cat *catalog.ValidatorCatalog, phase Phase, validationInput *v1.ValidationInput, reason, code string) *PhaseResult {
	builder := ctrf.NewBuilder("aicr", v.Version, string(phase))
	for _, entry := range v.selectEntries(builder, phase, cat.ForPhase(phase), validationInput) {
		builder.AddSkippedWithExtra(entry.Name, entry.Phase, reason, map[string]string{ctrf.ExtraKeySkipReason: code})
	}
	report := builder.Build()

	return &PhaseResult{
		Phase:  phase,
		Status: ctrf.StatusSkipped,
		Report: report,
	}
}

// validationInputKey is the key of the validation input in its ConfigMap.
const validationInputKey = "validation.yaml"

// EnsureDataConfigMaps creates or updates snapshot and validation ConfigMaps.
// Creates ConfigMaps named aicr-snapshot-{runID} and aicr-validation-{runID}
// (defaults.SnapshotConfigMapPrefix / defaults.ValidationConfigMapPrefix + the
// run ID) with create-or-update semantics. External controllers should call
// this after generating a runID and before rendering validator Jobs. The Jobs
// mount these ConfigMaps at /data/snapshot and /data/validation.
//
// The validation input is written with v1.ValidationInputVersion as its
// InputVersion. An input too large for a ConfigMap returns
// ErrCodeInvalidRequest before either ConfigMap is written.
func EnsureDataConfigMaps(
	ctx context.Context,
	clientset kubernetes.Interface,
	namespace string,
	runID string,
	snap *snapshotter.Snapshot,
	validationInput *v1.ValidationInput,
) error {

	snapshotYAML, err := yaml.Marshal(snap)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to serialize snapshot", err)
	}

	stamped := validationInput
	if validationInput != nil {
		versioned := *validationInput
		versioned.InputVersion = v1.ValidationInputVersion
		stamped = &versioned
	}
	validationYAML, err := yaml.Marshal(stamped)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to serialize validation", err)
	}
	if len(validationYAML) > defaults.ConfigMapMaxBytes {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"validation input is %d bytes, over the %d-byte limit of the ConfigMap that carries it to the validator Jobs",
			len(validationYAML), defaults.ConfigMapMaxBytes))
	}

	snapshotCMName := defaults.SnapshotConfigMapPrefix + runID
	validationCMName := defaults.ValidationConfigMapPrefix + runID

	for _, cm := range []struct {
		name string
		key  string
		data string
	}{
		{snapshotCMName, "snapshot.yaml", string(snapshotYAML)},
		{validationCMName, validationInputKey, string(validationYAML)},
	} {
		configMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      cm.name,
				Namespace: namespace,
				Labels: map[string]string{
					labels.Name:      labels.ValueAICR,
					labels.Component: labels.ValueValidation,
					labels.ManagedBy: labels.ValueAICR,
					labels.RunID:     runID,
				},
			},
			Data: map[string]string{
				cm.key: cm.data,
			},
		}

		_, createErr := clientset.CoreV1().ConfigMaps(namespace).Create(ctx, configMap, metav1.CreateOptions{})
		if createErr != nil && !apierrors.IsAlreadyExists(createErr) {
			return errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("failed to create ConfigMap %s", cm.name), createErr)
		}
		if apierrors.IsAlreadyExists(createErr) {
			// Fetch existing ConfigMap and mutate it in place to preserve metadata
			existing, getErr := clientset.CoreV1().ConfigMaps(namespace).Get(ctx, cm.name, metav1.GetOptions{})
			if getErr != nil {
				return errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("failed to get ConfigMap %s", cm.name), getErr)
			}
			// Update labels in place
			if existing.Labels == nil {
				existing.Labels = map[string]string{}
			}
			existing.Labels[labels.Name] = labels.ValueAICR
			existing.Labels[labels.Component] = labels.ValueValidation
			existing.Labels[labels.ManagedBy] = labels.ValueAICR
			existing.Labels[labels.RunID] = runID
			// Update data
			existing.Data = map[string]string{
				cm.key: cm.data,
			}
			_, updateErr := clientset.CoreV1().ConfigMaps(namespace).Update(ctx, existing, metav1.UpdateOptions{})
			if updateErr != nil {
				return errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("failed to update ConfigMap %s", cm.name), updateErr)
			}
		}
	}

	slog.Debug("data ConfigMaps ensured", "runID", runID)
	return nil
}

// ensureDataConfigMaps creates snapshot and validation ConfigMaps for this run.
// Delegates to the public EnsureDataConfigMaps function.
func (v *Validator) ensureDataConfigMaps(
	ctx context.Context,
	clientset kubernetes.Interface,
	snap *snapshotter.Snapshot,
	validationInput *v1.ValidationInput,
) error {

	return EnsureDataConfigMaps(ctx, clientset, v.Namespace, v.RunID, snap, v.withoutSkippedCREConstraints(validationInput))
}

// cleanupDataConfigMaps removes snapshot and validation ConfigMaps for this run.
// Returns a joined error covering every delete that failed for a reason other
// than NotFound, so the caller can decide log severity and operators see when
// ConfigMaps may have been left behind in the validator namespace.
func (v *Validator) cleanupDataConfigMaps(ctx context.Context, clientset kubernetes.Interface) error {
	var errs []error
	for _, name := range []string{
		defaults.SnapshotConfigMapPrefix + v.RunID,
		defaults.ValidationConfigMapPrefix + v.RunID,
	} {
		err := clientset.CoreV1().ConfigMaps(v.Namespace).Delete(ctx, name, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("failed to delete ConfigMap %s", name), err))
		}
	}

	// Also cleanup CTRF ConfigMaps
	for _, phase := range PhaseOrder {
		if err := ctrf.DeleteCTRFConfigMap(ctx, clientset, v.Namespace, v.RunID, string(phase)); err != nil {
			errs = append(errs, errors.Wrap(errors.ErrCodeInternal,
				fmt.Sprintf("failed to delete CTRF ConfigMap for phase %s", phase), err))
		}
	}

	return stderrors.Join(errs...)
}

// ensureNamespace ensures the validator namespace exists with the current
// label schema using server-side apply. SSA is idempotent and conflict-free
// for label reconciliation, so concurrent `aicr validate` runs against a
// shared cluster don't race each other into update-conflict failures the way
// a get-then-update sequence would. Namespace names are immutable; only the
// labels are reconciled.
func ensureNamespace(ctx context.Context, clientset kubernetes.Interface, namespace string) error {
	ns := applycorev1.Namespace(namespace).
		WithLabels(map[string]string{
			labels.Name:      labels.ValueAICR,
			labels.Component: labels.ValueValidation,
			labels.ManagedBy: labels.ValueAICR,
		})
	_, err := clientset.CoreV1().Namespaces().Apply(
		ctx, ns, metav1.ApplyOptions{FieldManager: validatorFieldManager, Force: true},
	)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to apply namespace", err)
	}
	return nil
}
