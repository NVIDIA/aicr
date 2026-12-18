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
	"log/slog"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clienttesting "k8s.io/client-go/testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/logging/loggingtest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/validator/catalog"
	"aicr.run/pkg/validator/ctrf"
	v1 "aicr.run/pkg/validator/v1"
)

const testCatalogDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"

// identifiedProvider reports a fixed catalog identity, or fails to.
type identifiedProvider struct {
	recipe.DataProvider
	identity *recipe.CatalogIdentity
	err      error
}

func (p identifiedProvider) CatalogIdentity() (*recipe.CatalogIdentity, error) {
	return p.identity, p.err
}

func TestSelectedCatalog(t *testing.T) {
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	identified := func(mode string) recipe.DataProvider {
		return identifiedProvider{DataProvider: embedded, identity: &recipe.CatalogIdentity{Mode: mode, Digest: testCatalogDigest}}
	}
	tests := []struct {
		name         string
		provider     recipe.DataProvider
		wantMode     string
		wantExternal bool
	}{
		{name: "no provider reads the embedded catalog"},
		{name: "embedded", provider: identified(recipe.CatalogModeEmbedded), wantMode: recipe.CatalogModeEmbedded},
		{name: "layered", provider: identified(recipe.CatalogModeLayered), wantMode: recipe.CatalogModeLayered, wantExternal: true},
		{name: "standalone", provider: identified(recipe.CatalogModeStandalone), wantMode: recipe.CatalogModeStandalone, wantExternal: true},
		{name: "catalog that records no identity", provider: struct{ recipe.DataProvider }{embedded}, wantExternal: true},
		{name: "identity cannot be computed", provider: identifiedProvider{DataProvider: embedded,
			err: errors.New(errors.ErrCodeUnavailable, "catalog unreadable")}, wantExternal: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := New(WithDataProvider(tt.provider)).selectedCatalog()
			if got.external != tt.wantExternal {
				t.Errorf("external = %v, want %v", got.external, tt.wantExternal)
			}
			if tt.wantMode == "" {
				if got.identity != nil {
					t.Errorf("identity = %+v, want none", got.identity)
				}
				return
			}
			if want := (ctrf.CatalogIdentity{Mode: tt.wantMode, Digest: testCatalogDigest}); got.identity == nil || *got.identity != want {
				t.Errorf("identity = %+v, want %+v", got.identity, want)
			}
		})
	}
}

// A catalog that cannot be identified does not stop the run: the report names
// no catalog, and the failure is logged.
func TestSelectedCatalogLogsAnIdentityFailure(t *testing.T) {
	logs := loggingtest.CaptureJSON(t, slog.LevelInfo)
	provider := identifiedProvider{DataProvider: recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ""),
		err: errors.New(errors.ErrCodeUnavailable, "catalog unreadable")}

	got := New(WithDataProvider(provider)).selectedCatalog()

	if got.identity != nil || !got.external {
		t.Errorf("selection = %+v, want an unidentified external catalog", got)
	}
	warning := loggingtest.FindRecord(t, logs.Bytes(), "could not identify the recipe catalog; the validation report will not name it")
	if text, _ := warning["error"].(string); warning["level"] != "WARN" || !strings.Contains(text, "catalog unreadable") {
		t.Errorf("log record = %v, want a warning carrying the lookup failure", warning)
	}
}

func TestSelectedCatalogIdentifiesTheEmbeddedCatalog(t *testing.T) {
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	got := New(WithDataProvider(embedded)).selectedCatalog()
	want, err := embedded.CatalogIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if got.external || got.identity == nil || got.identity.Mode != recipe.CatalogModeEmbedded || got.identity.Digest != want.Digest {
		t.Errorf("selection = %+v (identity %+v), want the embedded catalog %+v", got, got.identity, want)
	}
}

func TestRequireCatalogInputVersion(t *testing.T) {
	const derived, plain = "derives-from-catalog", "reads-no-catalog"
	t.Cleanup(v1.SetCatalogInputVersionForTesting(derived, 2))
	external := catalogSelection{external: true}

	tests := []struct {
		name     string
		selected catalogSelection
		check    string
		exitCode int32
		reported int
		derived  bool   // the orchestrator derived the outcome from Job state
		entry    string // the catalog entry's name, when it differs from check
		withheld string // the verdict named in the message, empty when credited
	}{
		{name: "image reports the needed version", selected: external, check: derived, reported: 2},
		{name: "image reports a later version", selected: external, check: derived, reported: 3},
		{name: "pass from an image without a version", selected: external, check: derived, withheld: ctrf.StatusPassed},
		{name: "pass from an image with an older version", selected: external, check: derived, reported: 1, withheld: ctrf.StatusPassed},
		{name: "failure from an older image", selected: external, check: derived, exitCode: 1, withheld: ctrf.StatusFailed},
		{name: "skip from an older image", selected: external, check: derived, exitCode: 2, withheld: ctrf.StatusSkipped},
		{name: "timeout is reported as it is", selected: external, check: derived, exitCode: -1},
		{name: "crash is reported as it is", selected: external, check: derived, exitCode: 137},
		{name: "Job stopped at its deadline is reported as it is", selected: external, check: derived, exitCode: 1, derived: true},
		{name: "embedded catalog", check: derived},
		{name: "check that derives nothing from the catalog", selected: external, check: plain},
		{name: "entry named otherwise that runs a listed check", selected: external, check: derived, entry: "site-resources", withheld: ctrf.StatusPassed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const message = "validator Job did not complete within its 2m0s Job deadline; no pod remains for it"
			name := tt.check
			if tt.entry != "" {
				name = tt.entry
			}
			result := &ctrf.ValidatorResult{Name: name, ExitCode: tt.exitCode, TerminationMsg: message,
				InputVersion: tt.reported, FromContainer: !tt.derived}

			requireCatalogInputVersion(tt.selected, tt.check, result)

			if tt.withheld == "" {
				if result.ExitCode != tt.exitCode || result.TerminationMsg != message {
					t.Errorf("result = exit %d, %q; want it unchanged", result.ExitCode, result.TerminationMsg)
				}
				return
			}
			if result.CTRFStatus() != ctrf.StatusOther {
				t.Errorf("status = %s, want %s", result.CTRFStatus(), ctrf.StatusOther)
			}
			cause := "reports no version, so the image predates it or its output could not be read"
			if tt.reported > 0 {
				cause = "the image reads version 1, so it read the catalog built into the image"
			}
			for _, want := range []string{"is not credited", name, "needs validation input version 2", cause, "its " + tt.withheld + " verdict is withheld"} {
				if !strings.Contains(result.TerminationMsg, want) {
					t.Errorf("message %q lacks %q", result.TerminationMsg, want)
				}
			}
		})
	}
}

// A check whose Job passes is credited or withheld by runPhase according to
// the selected catalog. The fake cluster's pod logs carry no result stamp, as
// an image that predates the input version would.
// An entry that runs a listed check under another name is held to that
// check's version: runPhase keys the guard on the check the Job runs.
func TestRunPhaseWithholdsVerdictOfAnAliasedEntry(t *testing.T) {
	const check = "derives-from-catalog"
	t.Cleanup(v1.SetCatalogInputVersionForTesting(check, 1))
	cat := &catalog.ValidatorCatalog{Validators: []catalog.ValidatorEntry{
		{Name: "site-check", Phase: "deployment", Image: "example.com/check:v1", Args: []string{check}},
	}}
	selected := catalogSelection{identity: &ctrf.CatalogIdentity{Mode: recipe.CatalogModeStandalone, Digest: testCatalogDigest}, external: true}

	got, err := New(WithRunID(testRunID), WithCleanup(false)).runPhase(t.Context(), abandonClient(t, false), nil, cat, selected,
		PhaseDeployment, validationWithChecks(map[Phase][]string{PhaseDeployment: {"site-check"}}))
	if err != nil {
		t.Fatalf("runPhase: %v", err)
	}
	if result := got.Report.Results.Tests[0]; result.Status != ctrf.StatusOther || !strings.Contains(result.Message, "is not credited") {
		t.Errorf("result = %s, %q; want the verdict withheld", result.Status, result.Message)
	}
}

func TestRunPhaseWithholdsVerdictOfOldImage(t *testing.T) {
	const check = "derives-from-catalog"
	t.Cleanup(v1.SetCatalogInputVersionForTesting(check, 1))
	cat := &catalog.ValidatorCatalog{Validators: []catalog.ValidatorEntry{
		{Name: check, Phase: "deployment", Image: "example.com/check:v1"},
	}}
	identity := &ctrf.CatalogIdentity{Mode: recipe.CatalogModeStandalone, Digest: testCatalogDigest}

	for _, tt := range []struct {
		name     string
		selected catalogSelection
		want     string
	}{
		{"standalone catalog", catalogSelection{identity: identity, external: true}, ctrf.StatusOther},
		{"embedded catalog", catalogSelection{}, ctrf.StatusPassed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v := New(WithRunID(testRunID), WithCleanup(false))
			got, err := v.runPhase(t.Context(), abandonClient(t, false), nil, cat, tt.selected, PhaseDeployment,
				validationWithChecks(map[Phase][]string{PhaseDeployment: {check}}))
			if err != nil {
				t.Fatalf("runPhase: %v", err)
			}
			result := got.Report.Results.Tests[0]
			if result.Status != tt.want {
				t.Errorf("status = %s, want %s (message %q)", result.Status, tt.want, result.Message)
			}
			if withheld := strings.Contains(result.Message, "is not credited"); withheld != (tt.want == ctrf.StatusOther) {
				t.Errorf("message = %q, says the verdict is withheld = %v", result.Message, withheld)
			}
			env := got.Report.Results.Environment
			if tt.selected.identity == nil {
				if env != nil {
					t.Errorf("environment = %+v, want none without a catalog identity", env)
				}
				return
			}
			if env == nil || env.Extra == nil || env.Extra.Catalog == nil || *env.Extra.Catalog != *identity {
				t.Errorf("environment = %+v, want catalog %+v", env, identity)
			}
		})
	}
}

// The public entry points identify the catalog of the Validator's provider
// and hand it to the phase: a passing Job of a listed check is withheld with
// a standalone catalog, and the report names that catalog.
func TestValidateEntryPointsApplyTheSelectedCatalog(t *testing.T) {
	const check = "operator-health"
	t.Cleanup(v1.SetCatalogInputVersionForTesting(check, 1))
	declared := validationWithChecks(map[Phase][]string{PhaseDeployment: {check}})
	identity := recipe.CatalogIdentity{Mode: recipe.CatalogModeStandalone, Digest: testCatalogDigest}
	standalone := identifiedProvider{DataProvider: recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ""), identity: &identity}

	entryPoints := map[string]func(*Validator) (*PhaseResult, error){
		"ValidatePhases": func(v *Validator) (*PhaseResult, error) {
			results, err := v.ValidatePhases(t.Context(), []Phase{PhaseDeployment}, declared, nil)
			if err != nil || len(results) != 1 {
				return nil, err
			}
			return results[0], nil
		},
		"ValidatePhase": func(v *Validator) (*PhaseResult, error) {
			return v.ValidatePhase(t.Context(), PhaseDeployment, declared, nil)
		},
	}
	for name, run := range entryPoints {
		t.Run(name, func(t *testing.T) {
			v := New(WithRunID(testRunID), WithKubeconfig("in-memory"), WithCleanup(false),
				WithServiceAccountName(existingServiceAccountName), WithDataProvider(standalone))
			cs := abandonClient(t, false, &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: existingServiceAccountName, Namespace: v.Namespace},
			})
			cs.PrependReactor("create", "subjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
				review := action.(clienttesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
				review.Status.Allowed = true
				return true, review, nil
			})
			v.kubeClientFactory = func(string) (kubernetes.Interface, error) { return cs, nil }

			got, err := run(v)
			if err != nil || got == nil {
				t.Fatalf("%s = %+v, %v", name, got, err)
			}
			result := got.Report.Results.Tests[0]
			if result.Status != ctrf.StatusOther || !strings.Contains(result.Message, "is not credited") {
				t.Errorf("result = %s, %q; want the verdict withheld", result.Status, result.Message)
			}
			env := got.Report.Results.Environment
			want := ctrf.CatalogIdentity{Mode: identity.Mode, Digest: identity.Digest}
			if env == nil || env.Extra == nil || env.Extra.Catalog == nil || *env.Extra.Catalog != want {
				t.Errorf("environment = %+v, want catalog %+v", env, want)
			}
		})
	}
}

// Under the embedded catalog, both public entry points judge an older image's
// gateway verdict on the input as the registry fill leaves it: withheld for a
// Gateway the input declares through the typed field, which that image does
// not read, and credited for a partial declaration the registry completes to
// the Gateway that image resolves.
func TestValidateEntryPointsJudgeAnOlderImagesGatewayVerdictAfterTheFill(t *testing.T) {
	tests := []struct {
		name     string
		ref      recipe.ComponentRef
		withheld bool
	}{
		{
			name: "a typed Gateway the older image does not read",
			ref: recipe.ComponentRef{Name: "edge", Namespace: "edge-system",
				InferenceGateway: &recipe.InferenceGatewayConfig{GatewayClass: "edge-class", Gateway: "edge-gateway"}},
			withheld: true,
		},
		{
			name: "a partial declaration the registry completes to the default",
			ref: recipe.ComponentRef{Name: "agentgateway", Namespace: "agentgateway-system",
				InferenceGateway: &recipe.InferenceGatewayConfig{Gateway: v1.DefaultInferenceGatewayName}},
		},
	}
	// Each run gets its own input: deriving the catalog inputs fills it in
	// place.
	entryPoints := map[string]func(*Validator, *v1.ValidationInput) (*PhaseResult, error){
		"ValidatePhases": func(v *Validator, in *v1.ValidationInput) (*PhaseResult, error) {
			results, err := v.ValidatePhases(t.Context(), []Phase{PhaseConformance}, in, nil)
			if err != nil || len(results) != 1 {
				return nil, err
			}
			return results[0], nil
		},
		"ValidatePhase": func(v *Validator, in *v1.ValidationInput) (*PhaseResult, error) {
			return v.ValidatePhase(t.Context(), PhaseConformance, in, nil)
		},
	}
	for _, tt := range tests {
		for name, run := range entryPoints {
			t.Run(tt.name+"/"+name, func(t *testing.T) {
				v := New(WithRunID(testRunID), WithKubeconfig("in-memory"), WithCleanup(false),
					WithServiceAccountName(existingServiceAccountName))
				cs := abandonClient(t, false, &corev1.ServiceAccount{
					ObjectMeta: metav1.ObjectMeta{Name: existingServiceAccountName, Namespace: v.Namespace},
				})
				cs.PrependReactor("create", "subjectaccessreviews", func(action clienttesting.Action) (bool, runtime.Object, error) {
					review := action.(clienttesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview)
					review.Status.Allowed = true
					return true, review, nil
				})
				v.kubeClientFactory = func(string) (kubernetes.Interface, error) { return cs, nil }

				declared := validationWithChecks(map[Phase][]string{PhaseConformance: {v1.InferenceGatewayCheckName}})
				declared.ComponentRefs = []recipe.ComponentRef{tt.ref}
				got, err := run(v, declared)
				if err != nil || got == nil {
					t.Fatalf("%s = %+v, %v", name, got, err)
				}
				result := got.Report.Results.Tests[0]
				withheld := result.Status == ctrf.StatusOther && strings.Contains(result.Message, "inference gateway the recipe declares")
				if withheld != tt.withheld {
					t.Errorf("result = %s, %q; want withheld %v", result.Status, result.Message, tt.withheld)
				}
				if !tt.withheld && result.Status != ctrf.StatusPassed {
					t.Errorf("status = %s, want the passing verdict credited", result.Status)
				}
			})
		}
	}
}

func TestEnsureDataConfigMapsStampsInputVersion(t *testing.T) {
	cs := newFakeClusterClient()
	in := &v1.ValidationInput{InputVersion: 99}

	if err := EnsureDataConfigMaps(t.Context(), cs, "ns", "run", &snapshotter.Snapshot{}, in); err != nil {
		t.Fatalf("EnsureDataConfigMaps() error = %v", err)
	}
	cm, err := cs.CoreV1().ConfigMaps("ns").Get(t.Context(), defaults.ValidationConfigMapPrefix+"run", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get validation ConfigMap: %v", err)
	}
	var written v1.ValidationInput
	if err = yaml.Unmarshal([]byte(cm.Data[validationInputKey]), &written); err != nil {
		t.Fatal(err)
	}
	if written.InputVersion != v1.ValidationInputVersion {
		t.Errorf("written inputVersion = %d, want %d", written.InputVersion, v1.ValidationInputVersion)
	}
	if in.InputVersion != 99 {
		t.Errorf("caller's input was mutated: inputVersion = %d", in.InputVersion)
	}
}

func TestEnsureDataConfigMapsRejectsOversizedInput(t *testing.T) {
	sized := func(valueBytes int) *v1.ValidationInput {
		return &v1.ValidationInput{Constraints: []recipe.Constraint{{Name: "filler", Value: strings.Repeat("x", valueBytes)}}}
	}
	// The serialized input is the filler plus a fixed overhead, measured here
	// so the two cases straddle the limit exactly.
	probe, err := yaml.Marshal(&v1.ValidationInput{InputVersion: v1.ValidationInputVersion,
		Constraints: []recipe.Constraint{{Name: "filler", Value: ""}}})
	if err != nil {
		t.Fatal(err)
	}
	fits := defaults.ConfigMapMaxBytes - len(probe) + len(`""`)

	t.Run("at the limit", func(t *testing.T) {
		cs := newFakeClusterClient()
		if err := EnsureDataConfigMaps(t.Context(), cs, "ns", "run", &snapshotter.Snapshot{}, sized(fits)); err != nil {
			t.Fatalf("EnsureDataConfigMaps() error = %v, want an input at the limit accepted", err)
		}
	})
	t.Run("one byte over", func(t *testing.T) {
		cs := newFakeClusterClient()
		err := EnsureDataConfigMaps(t.Context(), cs, "ns", "run", &snapshotter.Snapshot{}, sized(fits+1))
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		if err == nil || !strings.Contains(err.Error(), "over the 1048576-byte limit") {
			t.Errorf("error = %v, want it to name the limit", err)
		}
		list, listErr := cs.CoreV1().ConfigMaps("ns").List(t.Context(), metav1.ListOptions{})
		if listErr != nil {
			t.Fatal(listErr)
		}
		if len(list.Items) != 0 {
			t.Errorf("wrote %d ConfigMap(s) before rejecting the input, want none", len(list.Items))
		}
	})
}

// With the deploying bundle, the attachment check's networks come from the
// bundle, which an image that derives them itself does not see, so its
// verdict needs the input version that carries them even when the catalog is
// the embedded one. Other checks are credited as before.
func TestRequireCatalogInputVersionWithABundle(t *testing.T) {
	attachment := v1.SecondaryNetworkAttachmentCheckName
	required, derives := v1.CatalogInputVersion(attachment)
	if !derives {
		t.Fatalf("%s derives nothing from the catalog", attachment)
	}
	embeddedWithBundle := catalogSelection{bundle: true}
	tests := []struct {
		name     string
		check    string
		reported int
		withheld bool
	}{
		{name: "attachment pass from an image without a version", check: attachment, withheld: true},
		{name: "attachment pass from an image one version short", check: attachment, reported: required - 1, withheld: true},
		{name: "attachment pass from an image with the needed version", check: attachment, reported: required},
		{name: "another derived check is credited", check: v1.ExpectedResourcesCheckName},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := &ctrf.ValidatorResult{Name: tt.check, InputVersion: tt.reported, FromContainer: true}
			requireCatalogInputVersion(embeddedWithBundle, tt.check, result)
			if !tt.withheld {
				if result.CTRFStatus() != ctrf.StatusPassed {
					t.Errorf("status = %s, want the pass credited", result.CTRFStatus())
				}
				return
			}
			if result.CTRFStatus() != ctrf.StatusOther {
				t.Errorf("status = %s, want %s", result.CTRFStatus(), ctrf.StatusOther)
			}
			if !strings.Contains(result.TerminationMsg, "bundle that deployed the recipe") {
				t.Errorf("message %q does not name the bundle", result.TerminationMsg)
			}
		})
	}
}

// Under the embedded catalog an image older than the inference gateway
// declaration is credited unless the input declares a gateway that image would
// not resolve, and then only for the checks that read it.
func TestRequireCatalogInputVersionForTheRecipesGateway(t *testing.T) {
	tests := []struct {
		name     string
		selected catalogSelection
		check    string
		withheld bool
	}{
		{name: "gateway the image resolves alike", check: v1.InferenceGatewayCheckName},
		{name: "gateway check", selected: catalogSelection{olderImageGatewayDiffers: true}, check: v1.InferenceGatewayCheckName, withheld: true},
		{name: "inference-perf", selected: catalogSelection{olderImageGatewayDiffers: true}, check: v1.InferencePerfCheckName, withheld: true},
		{name: "check that reads no gateway", selected: catalogSelection{olderImageGatewayDiffers: true}, check: v1.ExpectedResourcesCheckName},
		{name: "inference-perf on the dynamo-router path", selected: catalogSelection{olderImageGatewayDiffers: true, perfBypassesGateway: true},
			check: v1.InferencePerfCheckName},
		{name: "inference-perf on the dynamo-router path under an external catalog",
			selected: catalogSelection{external: true, perfBypassesGateway: true}, check: v1.InferencePerfCheckName},
		{name: "inference-gateway is gated whatever the routing mode",
			selected: catalogSelection{external: true, perfBypassesGateway: true}, check: v1.InferenceGatewayCheckName, withheld: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := &ctrf.ValidatorResult{Name: tt.check, InputVersion: v1.InferenceGatewayInputVersion - 1, FromContainer: true}
			requireCatalogInputVersion(tt.selected, tt.check, result)
			if withheld := result.CTRFStatus() == ctrf.StatusOther; withheld != tt.withheld {
				t.Fatalf("withheld = %v (%q), want %v", withheld, result.TerminationMsg, tt.withheld)
			}
			if tt.withheld && !tt.selected.external && !strings.Contains(result.TerminationMsg, "inference gateway the recipe declares") {
				t.Errorf("message = %q, want it to name the recipe's declaration", result.TerminationMsg)
			}
		})
	}
}

// The selection a run gates results with reads the input as the Jobs do,
// stamped with the current version, though the caller's copy is not.
func TestCatalogSelectionForInput(t *testing.T) {
	agentgateway := recipe.ComponentRef{Name: "agentgateway", Namespace: "agentgateway-system"}
	edge := recipe.ComponentRef{Name: "edge", Namespace: "edge-system",
		InferenceGateway: &recipe.InferenceGatewayConfig{GatewayClass: "edge-class"}}
	gatewayEPP := v1.ValidationConfig{Performance: &v1.ValidationPhase{Constraints: []recipe.Constraint{
		{Name: v1.InferenceRoutingModeConstraint, Value: v1.InferenceRoutingModeGatewayEPP}}}}
	tests := []struct {
		name       string
		refs       []recipe.ComponentRef
		config     v1.ValidationConfig
		want       bool
		wantBypass bool
	}{
		{name: "agentgateway by name", refs: []recipe.ComponentRef{agentgateway}, wantBypass: true},
		{name: "a typed declaration beside agentgateway", refs: []recipe.ComponentRef{agentgateway, edge}, want: true, wantBypass: true},
		{name: "gateway-epp routing", refs: []recipe.ComponentRef{agentgateway}, config: gatewayEPP},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := catalogSelection{external: true}.forInput(&v1.ValidationInput{ComponentRefs: tt.refs, Config: tt.config})
			if got.olderImageGatewayDiffers != tt.want || got.perfBypassesGateway != tt.wantBypass || !got.external {
				t.Errorf("forInput() = %+v, want olderImageGatewayDiffers %v, perfBypassesGateway %v and the selection kept",
					got, tt.want, tt.wantBypass)
			}
		})
	}
}
