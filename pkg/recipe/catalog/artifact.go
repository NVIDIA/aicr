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

package catalog

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/root"

	"aicr.run/pkg/artifact"
	bundleattest "aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/bundler/verifier"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	evattest "aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/trustpolicy"
	"aicr.run/pkg/trustpolicy/sigverify"
)

// BuiltInNVIDIAIdentity is the certificate identity the built-in nvidia
// catalog rule admits: AICR's catalog release workflow run from a release tag.
const BuiltInNVIDIAIdentity = `^https://github\.com/NVIDIA/aicr/\.github/workflows/catalog-release\.yaml@refs/tags/v.+$`

// The context sigverify messages name a catalog rule's signers by. The
// built-in rule belongs to no policy document, so it is named for its origin.
const (
	builtInRule    = "built-in nvidia"
	builtInPolicy  = "built-in"
	signersField   = "catalog.signers"
	signersSubject = "catalog"
)

const inTotoPayloadType = "application/vnd.in-toto+json"

const (
	notSignedNotice = " is not signed by AICR's release workflow; v2.0.0 refuses it."
	uncheckedNotice = "; v2.0.0 refuses an unverified catalog."
	policyRemedy    = " Pass aicr.WithTrustPolicy with a catalog rule that admits its signer."
)

// StagedArtifact is the part of *oci.StagedRecipeArtifact VerifyArtifact uses.
type StagedArtifact interface {
	Descriptor() ociv1.Descriptor
	ReferrerLayers(ctx context.Context, artifactType string, maxBytes int64) ([][]byte, error)
	AuthorizeDigestMaterialization(ctx context.Context) error
	Materialize(ctx context.Context) (string, error)
}

// ArtifactOptions configures VerifyArtifact.
type ArtifactOptions struct {
	// Reference is the artifact reference as given, for messages and the record.
	Reference string
	// Repository is the canonical "registry/repository" of the artifact, with
	// no scheme, tag or digest. It selects the policy's oci catalog rule.
	Repository string
	// Policy is the caller's trust policy. Nil admits on the built-in nvidia
	// rule only. A policy is never read from the catalog itself.
	Policy *trustpolicy.Policy
	// Enforce refuses an artifact that is not admitted. A non-nil Policy
	// always enforces.
	Enforce bool
	// NVIDIAIdentity overrides BuiltInNVIDIAIdentity. It must pass
	// verifier.ValidateIdentityPattern, which pins it to NVIDIA/aicr.
	NVIDIAIdentity string
	// TrustedRoot is the Sigstore trust root. Nil means the public-good root.
	TrustedRoot bundleattest.TrustedRootSource
	// BeforeMaterialize, when set, runs once the trust decision is made and
	// before extraction. Its error is returned as-is and nothing is extracted.
	BeforeMaterialize func(context.Context) error
}

// ArtifactVerification records what VerifyArtifact checked: the manifest
// digest the signature covers, the content digest of what was extracted, and
// the rule and signer that admitted it.
type ArtifactVerification struct {
	Reference      string `json:"reference,omitempty"`
	ManifestDigest string `json:"manifestDigest,omitempty"`
	ContentDigest  string `json:"contentDigest,omitempty"`
	CatalogName    string `json:"catalogName,omitempty"`
	Admitted       bool   `json:"admitted"`
	// Rule is "built-in nvidia" or the policy rule's CatalogRule.String().
	Rule string `json:"rule,omitempty"`
	// Signer is the admitting signer rule, "signers[<j>] <Describe()>".
	Signer string `json:"signer,omitempty"`
	// SignerIdentity is the certificate's SAN, or the key fingerprint.
	SignerIdentity string `json:"signerIdentity,omitempty"`
	// SignerIssuer is the certificate's issuer, or sigverify.KeySignerIssuer.
	SignerIssuer  string   `json:"signerIssuer,omitempty"`
	Class         string   `json:"class,omitempty"`
	RekorLogIndex *int64   `json:"rekorLogIndex,omitempty"`
	Warnings      []string `json:"warnings,omitempty"`
}

// candidate is a catalog rule an artifact can be admitted under.
type candidate struct {
	signers sigverify.Signers
	// name is the one metadata.name the rule admits.
	name string
	// builtIn marks the built-in nvidia rule, which no policy can change, so
	// a refusal under it names no field to edit.
	builtIn bool
	// identity is the certificate identity pattern the built-in rule admits.
	identity string
}

// VerifyArtifact checks who signed a staged OCI catalog before extracting it,
// extracts it, and checks the name it declares. It returns the extracted
// directory, which staged owns, and the record; both are empty when err is not.
//
// A Sigstore bundle attached to the artifact as an OCI referrer counts only
// when it is a DSSE in-toto statement of SLSA provenance whose buildType is
// the catalog build type and whose subject is the manifest digest. Such a
// bundle admits the artifact when it verifies against the built-in nvidia rule
// or, given a Policy, the oci rule whose repository prefix opts.Repository
// starts with. The rules are tried in that order and the first that admits
// wins. The admitting rule must then allow the metadata.name of the extracted
// registry.yaml: the built-in rule only "nvidia", a policy rule only its own.
//
// When enforcing, an artifact nothing admits, or whose name its rule does not
// allow, is ErrCodeUnauthorized, and one that could not be checked, because
// its referrers could not be read, the trust root did not load, a bundle did
// not parse or the extracted catalog could not be read, keeps that failure's
// code. Otherwise the artifact is extracted anyway, and the record says it is
// not admitted and why. Enforced or not, an extracted catalog that holds
// artifacts/inventory.yaml is ErrCodeInvalidRequest with the reason
// artifact-source-unsupported.
func VerifyArtifact(ctx context.Context, staged StagedArtifact, opts ArtifactOptions) (string, *ArtifactVerification, error) {
	if staged == nil {
		return "", nil, errors.New(errors.ErrCodeInvalidRequest, "a staged catalog artifact is required")
	}
	if opts.Reference == "" {
		return "", nil, errors.New(errors.ErrCodeInvalidRequest, "a catalog reference is required")
	}
	if err := checkRepository(opts.Repository); err != nil {
		return "", nil, err
	}
	candidates, policyRule, err := selectCandidates(opts)
	if err != nil {
		return "", nil, err
	}
	if ctx.Err() != nil {
		return "", nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "verify catalog "+opts.Reference)
	}
	if err = staged.AuthorizeDigestMaterialization(ctx); err != nil {
		return "", nil, errors.PropagateOrWrap(err, errors.ErrCodeUnauthorized, "authorize "+opts.Reference)
	}
	manifest := staged.Descriptor().Digest
	if manifest.Validate() != nil || manifest.Algorithm() != digest.SHA256 {
		return "", nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("catalog %s has manifest digest %q, not sha256:<hex>", opts.Reference, manifest))
	}

	enforce := opts.Enforce || opts.Policy != nil
	v := &ArtifactVerification{Reference: opts.Reference, ManifestDigest: manifest.String()}
	check, err := checkSignatures(ctx, staged, manifest, candidates, opts.TrustedRoot)
	if err != nil {
		return "", nil, err
	}
	switch {
	case check.match != nil:
		v.Admitted = true
		v.Rule = check.admitted.signers.Rule
		v.Signer = check.match.Label
		v.SignerIdentity = check.match.Identity
		v.SignerIssuer = check.match.Issuer
		v.Class = string(check.match.Class)
		v.RekorLogIndex = check.match.RekorLogIndex
		slog.Debug("catalog artifact admitted", "reference", opts.Reference, "rule", v.Rule, "signer", v.SignerIdentity)
	case enforce && check.unchecked != nil:
		return "", nil, uncheckedError(opts.Reference, check.unchecked)
	case enforce:
		return "", nil, notAdmittedError(opts, candidates, policyRule, check)
	case check.unchecked != nil:
		v.Warnings = append(v.Warnings, uncheckedWarning(opts.Reference, check.unchecked))
	default:
		v.Warnings = append(v.Warnings, "catalog "+opts.Reference+notSignedNotice+policyRemedy)
	}
	if check.match == nil {
		v.Warnings = append(v.Warnings, check.skipped...)
	}
	v.Warnings = append(v.Warnings, check.warnings...)

	if opts.BeforeMaterialize != nil {
		if err = opts.BeforeMaterialize(ctx); err != nil {
			return "", nil, err
		}
	}
	dir, err := staged.Materialize(ctx)
	if err != nil {
		return "", nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "extract "+opts.Reference)
	}
	if err = checkExtracted(ctx, dir, v, check.admitted, enforce); err != nil {
		return "", nil, err
	}
	return dir, v, nil
}

// checkRepository refuses a repository CatalogRuleForRepository cannot match
// by prefix: one with a scheme, tag or digest, or not in canonical form.
func checkRepository(repository string) error {
	named, err := reference.ParseNamed(repository)
	if err != nil || !reference.IsNameOnly(named) {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"catalog repository %q must be a canonical registry/repository with no scheme, tag or digest", repository))
	}
	return nil
}

// selectCandidates returns the rules an artifact can be admitted under, the
// built-in rule first, and the policy rule among them, if any.
func selectCandidates(opts ArtifactOptions) ([]candidate, *trustpolicy.CatalogRule, error) {
	identity := BuiltInNVIDIAIdentity
	if opts.NVIDIAIdentity != "" {
		if err := verifier.ValidateIdentityPattern(opts.NVIDIAIdentity); err != nil {
			return nil, nil, errors.Wrap(errors.ErrCodeInvalidRequest, "invalid NVIDIAIdentity override", err)
		}
		identity = opts.NVIDIAIdentity
	}
	candidates := make([]candidate, 0, 2)
	candidates = append(candidates, candidate{
		name:     recipe.NvidiaCatalogName,
		builtIn:  true,
		identity: identity,
		signers: sigverify.Signers{
			List: []trustpolicy.EvidenceSigner{{
				Class: trustpolicy.ClassFirstParty,
				SignerRule: trustpolicy.SignerRule{Keyless: &trustpolicy.KeylessRule{
					Issuer:           trustpolicy.FirstPartyIssuer,
					Identity:         identity,
					SourceRepository: trustpolicy.FirstPartySourceRepository,
				}},
			}},
			TransparencyLog: trustpolicy.TransparencyLogRequired,
			Field:           signersField,
			Subject:         signersSubject,
			Rule:            builtInRule,
			Policy:          builtInPolicy,
		},
	})
	if opts.Policy == nil {
		return candidates, nil, nil
	}

	rule, err := opts.Policy.CatalogRuleForRepository(opts.Repository)
	if stderrors.Is(err, errors.New(errors.ErrCodeNotFound, "")) {
		return candidates, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	policyName := cmp.Or(opts.Policy.Metadata.Name, "(unnamed)")
	if rule.Catalog == nil {
		return nil, nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"evidence trust policy %s: catalog rule %s has no catalog block", policyName, rule))
	}
	return append(candidates, candidate{
		name: rule.Match.Name,
		signers: sigverify.Signers{
			List:            rule.Catalog.Signers,
			TransparencyLog: rule.Catalog.TransparencyLog,
			Field:           signersField,
			Subject:         signersSubject,
			Rule:            rule.String(),
			Policy:          policyName,
		},
	}), rule, nil
}

// signatureCheck is what checking the attached bundles found.
type signatureCheck struct {
	admitted *candidate
	match    *sigverify.Match
	// warnings names the key signers that could not be resolved.
	warnings []string
	// skipped says why each bundle that is not a catalog statement was skipped.
	skipped []string
	// refusals says why a rule did not admit a catalog statement.
	refusals []string
	// unchecked is the first failure that left a signature unchecked.
	unchecked error
}

type catalogStatement struct {
	index  int
	bundle *bundle.Bundle
}

// checkSignatures verifies the catalog statements attached to staged against
// each candidate in order. Only a context that ends is an error; every other
// failure is recorded in the result.
func checkSignatures(
	ctx context.Context,
	staged StagedArtifact,
	manifest digest.Digest,
	candidates []candidate,
	src bundleattest.TrustedRootSource,
) (*signatureCheck, error) {

	check := &signatureCheck{}
	layers, err := staged.ReferrerLayers(ctx, evattest.SigstoreBundleMediaType, defaults.MaxSigstoreBundleSize)
	if ctx.Err() != nil {
		return nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "read the catalog's signatures")
	}
	if err != nil {
		check.unchecked = errors.PropagateOrWrap(err, errors.ErrCodeUnavailable, "read the catalog's signatures")
		return check, nil
	}

	var statements []catalogStatement
	for i, data := range layers {
		if ctx.Err() != nil {
			return nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "read the catalog's signatures")
		}
		b, parseErr := sigverify.ParseBundle(data)
		if parseErr != nil {
			check.unchecked = cmp.Or(check.unchecked, errors.PropagateOrWrap(parseErr, errors.ErrCodeInvalidRequest,
				fmt.Sprintf("bundles[%d]", i)))
			continue
		}
		if reason := notCatalogStatement(b, manifest); reason != "" {
			check.skipped = append(check.skipped, fmt.Sprintf("bundles[%d] is not a catalog statement: %s", i, reason))
			continue
		}
		statements = append(statements, catalogStatement{index: i, bundle: b})
	}
	if len(statements) == 0 {
		return check, nil
	}

	sum, err := hex.DecodeString(manifest.Encoded())
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "decode the manifest digest", err)
	}
	if src == nil {
		src = bundleattest.PublicGoodTrustedRoot
	}
	trust := &trustRoot{src: src}
	for k := range candidates {
		c := &candidates[k]
		for _, s := range statements {
			if ctx.Err() != nil {
				return nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "verify the catalog's signatures")
			}
			match, warnings, verifyErr := sigverify.Verify(ctx, s.bundle, sum, c.signers, trust.load)
			for _, w := range warnings {
				if !slices.Contains(check.warnings, w) {
					check.warnings = append(check.warnings, w)
				}
			}
			if verifyErr == nil {
				check.admitted, check.match = c, match
				return check, nil
			}
			if ctx.Err() != nil {
				return nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "verify the catalog's signatures")
			}
			check.record(fmt.Sprintf("bundles[%d] under %s", s.index, c.signers.Rule), c, verifyErr, trust.err)
		}
	}
	return check, nil
}

// record files a failed verification of one bundle under one rule: a refusal
// or a signature that does not verify is a verdict on the bundle, and anything
// else, such as a trust root that did not load, left it unchecked. A refusal
// under the built-in rule is recorded without the policy field its hint
// names, which no policy can change.
func (c *signatureCheck) record(attempt string, cand *candidate, err, rootErr error) {
	if refusal, ok := stderrors.AsType[*sigverify.Refusal](err); ok {
		if cand.builtIn {
			c.refusals = append(c.refusals, attempt+": "+builtInRefusal(cand.identity, refusal.Signer))
			return
		}
		c.refusals = append(c.refusals, attempt+": "+refusal.Msg+" ("+refusal.Hint+")")
		return
	}
	if rootErr != nil {
		c.unchecked = cmp.Or(c.unchecked, errors.PropagateOrWrap(rootErr, errors.ErrCodeUnavailable,
			"load the Sigstore trust root"))
		return
	}
	if se, ok := stderrors.AsType[*errors.StructuredError](err); ok && se.Code == errors.ErrCodeUnauthorized {
		c.refusals = append(c.refusals, attempt+": "+err.Error())
		return
	}
	c.unchecked = cmp.Or(c.unchecked, errors.PropagateOrWrap(err, errors.ErrCodeInternal, attempt))
}

// builtInRefusal says why the built-in rule refused a bundle: what signed it,
// when the bundle is keyless, and every requirement of the rule, so that the
// one that failed is visible without naming a field to edit.
func builtInRefusal(identity, signer string) string {
	required := "the built-in nvidia rule admits only a keyless signature by an identity matching " + identity +
		", issuer " + trustpolicy.FirstPartyIssuer + " and source repository " + trustpolicy.FirstPartySourceRepository
	if signer == "" {
		return "signed with a key, and " + required
	}
	return "signed by " + signer + ", and " + required
}

// trustRoot loads the trust root once, on first use, so a root that does not
// load is reported as such rather than as a signature that does not verify.
type trustRoot struct {
	src      bundleattest.TrustedRootSource
	loaded   bool
	material root.TrustedMaterial
	err      error
}

func (r *trustRoot) load(ctx context.Context) (root.TrustedMaterial, error) {
	if !r.loaded {
		r.material, r.err = r.src(ctx)
		r.loaded = true
	}
	return r.material, r.err
}

// notCatalogStatement says why b is not a catalog statement over manifest, or
// returns "" when it is one.
func notCatalogStatement(b *bundle.Bundle, manifest digest.Digest) string {
	env := b.GetDsseEnvelope()
	if env == nil {
		return "it carries no DSSE envelope"
	}
	if env.GetPayloadType() != inTotoPayloadType {
		return fmt.Sprintf("payload type %q is not %q", env.GetPayloadType(), inTotoPayloadType)
	}
	var stmt struct {
		Subject       []statementSubject `json:"subject"`
		PredicateType string             `json:"predicateType"`
		Predicate     struct {
			BuildDefinition struct {
				BuildType string `json:"buildType"`
			} `json:"buildDefinition"`
		} `json:"predicate"`
	}
	if err := json.Unmarshal(env.GetPayload(), &stmt); err != nil {
		return "its payload is not an in-toto statement"
	}
	coversManifest := func(s statementSubject) bool { return s.Digest[string(digest.SHA256)] == manifest.Encoded() }
	switch {
	case stmt.PredicateType != bundleattest.SLSAProvenanceType:
		return fmt.Sprintf("predicate type %q is not %q", stmt.PredicateType, bundleattest.SLSAProvenanceType)
	case stmt.Predicate.BuildDefinition.BuildType != bundleattest.CatalogBuildType:
		return fmt.Sprintf("build type %q is not %q", stmt.Predicate.BuildDefinition.BuildType, bundleattest.CatalogBuildType)
	case !slices.ContainsFunc(stmt.Subject, coversManifest):
		return "no subject digest is the manifest digest " + manifest.String()
	}
	return ""
}

type statementSubject struct {
	Digest map[string]string `json:"digest"`
}

// checkExtracted reads the name and content digest of the catalog extracted
// to dir into v, and checks the name against the admitting rule. A catalog
// that holds an artifact inventory is refused whether or not the check is
// enforced, as the SDK refuses such an OCI catalog after loading it.
func checkExtracted(ctx context.Context, dir string, v *ArtifactVerification, admitted *candidate, enforce bool) error {
	layered, err := openExternalOnly(ctx, dir)
	if err != nil {
		return unchecked(ctx, v, enforce, err)
	}
	hasInventory, err := holdsInventory(ctx, layered)
	if err != nil {
		return unchecked(ctx, v, enforce, err)
	}
	if hasInventory {
		return artifact.Invalid("artifact-source-unsupported",
			"OCI catalogs cannot supply an artifact inventory: catalog "+v.Reference+" holds "+artifactInventoryFile)
	}
	name, err := recipe.ReadCatalogName(ctx, layered)
	if err != nil {
		return unchecked(ctx, v, enforce, err)
	}
	v.CatalogName = name
	if admitted != nil && name != admitted.name {
		declared := "no metadata.name"
		if name != "" {
			declared = fmt.Sprintf("metadata.name %q", name)
		}
		problem := fmt.Sprintf("catalog %s declares %s in %s, and catalog rule %s admits only %q",
			v.Reference, declared, recipe.RegistryFileName, admitted.signers.Rule, admitted.name)
		if enforce {
			return errors.New(errors.ErrCodeUnauthorized, fmt.Sprintf(
				"%s. To fix: publish the catalog with metadata.name %q, or check that it came from the expected publisher",
				problem, admitted.name))
		}
		v.Admitted = false
		v.Warnings = append(v.Warnings, problem+"; v2.0.0 refuses it.")
	}

	content, err := contentDigest(ctx, layered)
	switch {
	case err == nil:
		v.ContentDigest = content
	case ctx.Err() == nil && recipe.IsCatalogCaseInsensitive(err):
		// The signature covers the manifest digest, which does not depend on
		// the host filesystem; only the record loses the content digest.
		v.Warnings = append(v.Warnings, "catalog "+v.Reference+": content digest not recorded: "+err.Error())
	default:
		return unchecked(ctx, v, enforce, err)
	}
	return nil
}

// unchecked handles a check that could not run after extraction: an error
// when enforcing or when ctx has ended, and otherwise a warning on v, which is
// then not admitted.
func unchecked(ctx context.Context, v *ArtifactVerification, enforce bool, err error) error {
	switch {
	case ctx.Err() != nil:
		return errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "check catalog "+v.Reference)
	case enforce:
		return uncheckedError(v.Reference, err)
	}
	v.Admitted = false
	v.Warnings = append(v.Warnings, uncheckedWarning(v.Reference, err))
	return nil
}

// uncheckedError reports a check that could not run under cause's code.
func uncheckedError(ref string, cause error) error {
	code := errors.ErrCodeInternal
	if se, ok := stderrors.AsType[*errors.StructuredError](cause); ok {
		code = se.Code
	}
	return errors.Wrap(code, "catalog "+ref+" could not be checked", cause)
}

func uncheckedWarning(ref string, cause error) string {
	return "catalog " + ref + " could not be checked: " + cause.Error() + uncheckedNotice + policyRemedy
}

// notAdmittedError names what was tried and what was attached when no rule
// admits an artifact, and the policy field that would admit it.
func notAdmittedError(opts ArtifactOptions, candidates []candidate, policyRule *trustpolicy.CatalogRule,
	check *signatureCheck) error {

	tried := make([]string, 0, len(candidates))
	for i := range candidates {
		tried = append(tried, candidates[i].signers.Rule)
	}
	attached := slices.Concat(check.skipped, check.refusals)
	if len(attached) == 0 {
		attached = []string{"no Sigstore bundle"}
	}
	aicrCatalog := "for an AICR catalog, use one published from an AICR release tag"
	if opts.NVIDIAIdentity != "" {
		aicrCatalog = "for an AICR catalog, check that it was signed by an identity matching " + opts.NVIDIAIdentity
	}
	var hint string
	switch {
	case policyRule != nil:
		hint = "add a signer that admits its signature to " + signersField + " of catalog rule " + policyRule.String()
	case opts.Policy != nil:
		hint = aicrCatalog + "; for a catalog published by someone else, add to evidence trust policy " +
			cmp.Or(opts.Policy.Metadata.Name, "(unnamed)") + " " + ociRuleFor(opts.Repository)
	default:
		hint = aicrCatalog + "; for a catalog published by someone else, pass a trust policy " +
			"(verify-catalog --policy, aicr.WithTrustPolicy) with " + ociRuleFor(opts.Repository)
	}
	return errors.New(errors.ErrCodeUnauthorized, fmt.Sprintf(
		"no catalog rule admits catalog %s from repository %s: tried %s; attached: %s. To fix: %s",
		opts.Reference, opts.Repository, strings.Join(tried, ", "), strings.Join(attached, "; "), hint))
}

// ociRuleFor describes the oci catalog rule that would select repository, with
// its parent path as the example prefix.
func ociRuleFor(repository string) string {
	return `an oci catalog rule whose match.repository is a "/"-terminated prefix of ` + repository +
		", such as " + repository[:strings.LastIndex(repository, "/")+1]
}
