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

package verifier

import (
	bundleattest "aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/trustpolicy"
	"aicr.run/pkg/validator/ctrf"
)

// InputForm enumerates supported bundle transport shapes.
type InputForm string

const (
	InputFormDir     InputForm = "dir"
	InputFormPointer InputForm = "pointer"
	InputFormOCI     InputForm = "oci"
)

// StepStatus is the per-step verdict.
type StepStatus string

const (
	StepPassed        StepStatus = "passed"
	StepFailed        StepStatus = "failed"
	StepSkipped       StepStatus = "skipped"
	StepInformational StepStatus = "informational"
)

// Exit codes returned by Verify in VerifyResult.Exit. The CLI maps
// these to OS exit codes via pkg/errors error codes.
const (
	ExitValidPassed        = 0
	ExitValidPhaseFailures = 1
	ExitInvalid            = 2

	// ExitIncomplete reports that verification never reached a verdict: the
	// bundle was not readable (dead NFS/FUSE mount, registry timeout), the
	// results recount did not finish before the deadline, or the operator
	// aborted the run. Distinct from a bundle that was read and found
	// invalid — a CI gate that rejects a contribution on ExitInvalid must not
	// fire on this, because nothing was proven about the bundle either way.
	// FailureCause.Class separates the two reasons (transient vs canceled).
	ExitIncomplete = 3
)

// VerifyOptions configures one Verify run.
type VerifyOptions struct {
	// Input is the user-supplied positional argument: pointer path,
	// OCI reference (with or without oci:// prefix), or unpacked
	// bundle directory. Required.
	Input string

	// BundleRef overrides the OCI reference when the input does not
	// embed one — e.g., a pointer file whose bundle.oci is empty.
	BundleRef string

	// ExpectedIssuer pins the OIDC issuer URL recorded on the signing
	// certificate. Empty allows any issuer. Keyless only: rejected with Key.
	ExpectedIssuer string

	// ExpectedIdentityRegexp pins the signer's SubjectAlternativeName
	// via regex. Empty allows any identity. Keyless only: rejected with Key.
	ExpectedIdentityRegexp string

	// Key verifies a bundle signed with a KMS key (`--signing-key`) instead
	// of a keyless Fulcio certificate: a KMS key URI (awskms:// | gcpkms:// |
	// azurekms:// | hashivault://) or a local PEM public-key file. The key is
	// the signer pin, so a bundle signed by any other key, or keylessly,
	// fails, and the verified signer is the key's fingerprint under issuer
	// attestation.KeySignerIssuer. A KMS URI makes a live GetPublicKey call.
	Key string

	// TrustRoot is a path to a sigstore-go trusted_root.json for bundles
	// signed against a private Fulcio/Rekor. ADDITIVE: unioned with AICR's
	// public-good root, so publicly and privately signed bundles both
	// verify. Composable with Key.
	TrustRoot string

	// IgnoreTLog skips the transparency-log and observer-timestamp
	// requirement, so a bundle signed with `--tlog-upload=false` verifies
	// with no transparency-log network calls. Only valid with Key: a keyless
	// certificate cannot be verified without a trusted timestamp. INSECURE
	// relative to the default: without a tlog entry there is no trusted
	// proof of when the signature was made.
	IgnoreTLog bool

	// PlainHTTP forces HTTP for registry traffic (local-registry tests
	// only).
	PlainHTTP bool

	// InsecureTLS disables TLS verification for the registry
	// (self-signed certificates).
	InsecureTLS bool

	// AllowUnpinnedTag opts into accepting OCI references that resolve
	// to a tag rather than a digest. By default the verifier refuses
	// unpinned refs because tags can be rewritten by the registry, so
	// "verify this artifact at this tag" is not content-addressable.
	// Pointer-driven flows ignore this flag when the pointer carries a
	// non-empty bundle.digest (the pointer's digest claim becomes the
	// pin and is cross-checked against the actual pulled digest).
	AllowUnpinnedTag bool

	// Policy decides which signers are trusted. It names them itself, so it
	// excludes ExpectedIssuer, ExpectedIdentityRegexp, Key and IgnoreTLog.
	// It must come from trustpolicy.Load or trustpolicy.Read: the verifier
	// relies on their validation, such as anchored identities and registry
	// prefixes ending in "/".
	Policy *trustpolicy.Policy

	// CatalogRule is the rule whose evidence block names the trusted
	// signers, in place of the embedded NVIDIA rule Policy selects
	// otherwise. It must point into Policy.Spec.Catalogs, as the rules
	// CatalogRuleForDigest and CatalogRuleForRepository return do. A rule
	// without an evidence block refuses every bundle.
	CatalogRule *trustpolicy.CatalogRule

	// StrictResults turns a valid bundle whose results fail strict results
	// (outcome.StrictFindings) from ExitValidPassed into
	// ExitValidPhaseFailures. It changes no other verdict. The findings are
	// reported either way.
	StrictResults bool

	// trustedRoot, when set, replaces the trust root TrustRoot or the
	// public-good default would supply. Tests only.
	trustedRoot bundleattest.TrustedRootSource
}

// SignerClaims records the verified signer: the OIDC identity and issuer
// from a keyless signing certificate, or for a key signature the key
// fingerprint under issuer attestation.KeySignerIssuer. nil on unsigned
// bundles.
type SignerClaims struct {
	Identity      string `json:"identity" yaml:"identity"`
	Issuer        string `json:"issuer" yaml:"issuer"`
	RekorLogIndex *int64 `json:"rekorLogIndex,omitempty" yaml:"rekorLogIndex,omitempty"`
}

// StepResult is the recorded outcome of one verification step.
type StepResult struct {
	Step    int        `json:"step" yaml:"step"`
	Name    string     `json:"name" yaml:"name"`
	Status  StepStatus `json:"status" yaml:"status"`
	Detail  string     `json:"detail,omitempty" yaml:"detail,omitempty"`
	SubRows []KV       `json:"subRows,omitempty" yaml:"subRows,omitempty"`
}

// KV is a flat key-value pair for StepResult.SubRows.
type KV struct {
	Key   string `json:"key" yaml:"key"`
	Value string `json:"value" yaml:"value"`
}

// Failure-cause classes recorded in FailureCause.Class. Stable strings so
// the gate script (and future tooling) can branch on them without parsing
// human prose. They classify *why* a verification failed, complementing the
// coarse Exit code.
const (
	CauseRegistryForbidden = "registry-forbidden" // 401/403 pulling the bundle
	CauseNotFound          = "not-found"          // 404 — bundle/referrer absent at ref
	CauseRegistry          = "registry"           // other registry/transport failure
	CauseSignature         = "signature"          // signature/cert/identity verification failed
	CauseIntegrity         = "integrity"          // manifest hash-chain mismatch
	CauseSchema            = "schema"             // predicate parse / schema / type error
	CauseTransient         = "transient"          // bundle not readable or recount past its deadline, NOT invalid
	CauseCanceled          = "canceled"           // operator aborted the run — no verdict reached
	CauseUnknown           = "unknown"            // unclassified
	CausePolicy            = "policy"             // the signer or bundle is outside the --policy trust policy
)

// FailureCause is the structured, machine-readable reason a verification
// produced a non-zero Exit. The gate renders Class/Hint into the PR comment
// so a contributor can self-serve the fix (e.g. a 403 → "make the fork's
// aicr-evidence package public") instead of seeing a bare "invalid".
type FailureCause struct {
	// Class is one of the Cause* constants — a stable identifier.
	Class string `json:"class" yaml:"class"`
	// Detail is the underlying error message (sanitized).
	Detail string `json:"detail" yaml:"detail"`
	// HTTPStatus is the registry HTTP status when the failure was a
	// registry response (0 otherwise).
	HTTPStatus int `json:"httpStatus,omitempty" yaml:"httpStatus,omitempty"`
	// Hint is an actionable, human-facing remediation when one is known.
	Hint string `json:"hint,omitempty" yaml:"hint,omitempty"`
}

// VerifyResult is what Verify returns to its caller.
type VerifyResult struct {
	Input     InputForm              `json:"input" yaml:"input"`
	Pointer   *attestation.Pointer   `json:"pointer,omitempty" yaml:"pointer,omitempty"`
	Predicate *attestation.Predicate `json:"predicate,omitempty" yaml:"predicate,omitempty"`
	// PredicateType is the predicateType recorded alongside Predicate, one
	// of PredicateTypeV1, V2, V3, or V4. It determines which subject-digest
	// canonicalization algorithm was used to bind Predicate.Recipe.Digest.
	PredicateType string        `json:"predicateType,omitempty" yaml:"predicateType,omitempty"`
	Signer        *SignerClaims `json:"signer,omitempty" yaml:"signer,omitempty"`
	Trust         *TrustResult  `json:"trust,omitempty" yaml:"trust,omitempty"`
	RecipeName    string        `json:"recipeName,omitempty" yaml:"recipeName,omitempty"`
	BundleDigest  string        `json:"bundleDigest,omitempty" yaml:"bundleDigest,omitempty"`
	Steps         []StepResult  `json:"steps" yaml:"steps"`
	Exit          int           `json:"exit" yaml:"exit"`

	// Pending is true when the bundle is unsigned — a "pending signature"
	// state, not a failure. An in-flight PR that committed an unsigned
	// pointer (via `--no-sign`) verifies with Exit 0 and Pending true, so
	// the gate can render "pending signature" instead of a misleading
	// "all checks passed" or a false "invalid".
	Pending bool `json:"pending,omitempty" yaml:"pending,omitempty"`

	// FailureCause classifies why verification did not pass. Set when Exit is
	// ExitInvalid (2) or ExitIncomplete (3); nil for Exit 0 (valid, possibly
	// pending) and Exit 1 (valid bundle with recorded phase failures), neither
	// of which is a failure. For Exit 3 the Class distinguishes an
	// environmental fault (transient) from an operator abort (canceled).
	FailureCause *FailureCause `json:"failureCause,omitempty" yaml:"failureCause,omitempty"`

	// Outcome is the run's classified outcome, recomputed by the results
	// recount from the bundled recipe and phase reports, for evidence of any
	// predicate schema version. Nil when the recount did not run or did not
	// complete, or the recipe or a report could not be decoded.
	Outcome *ctrf.Outcome `json:"outcome,omitempty" yaml:"outcome,omitempty"`

	// StrictFindings lists what fails strict results in Outcome: one entry
	// per failing requested phase, "run: skipped (no phases requested)" when
	// the run requested none, or "outcome could not be recomputed" when there
	// is no outcome to judge. Empty when the results pass, or the recount did
	// not run or did not complete.
	StrictFindings []string `json:"strictFindings,omitempty" yaml:"strictFindings,omitempty"`

	// StrictResults records that VerifyOptions.StrictResults was set.
	StrictResults bool `json:"strictResults,omitempty" yaml:"strictResults,omitempty"`

	// CatalogDigest is the metadata.catalog.digest of the bundled recipe, and
	// ValidationPhases are the phases it declares (validator.DeclaredPhases).
	// Both are read from the manifest-verified recipe.yaml, never from the
	// predicate, and are empty when the manifest hash check did not pass or
	// the recipe records none. Neither is rendered.
	CatalogDigest    string   `json:"-" yaml:"-"`
	ValidationPhases []string `json:"-" yaml:"-"`
}
