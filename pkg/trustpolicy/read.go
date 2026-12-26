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

package trustpolicy

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"gopkg.in/yaml.v3"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/header"
)

// Load reads the policy file at path, as Read does. A relative key.publicKey
// resolves against the directory of path. A file that cannot be opened is
// ErrCodeInvalidRequest.
func Load(ctx context.Context, path string) (*Policy, error) {
	if ctx.Err() != nil {
		return nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "load evidence trust policy "+path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "open evidence trust policy "+path, err)
	}
	defer func() { _ = f.Close() }()
	return Read(ctx, path, f, filepath.Dir(path))
}

// Read reads one EvidenceTrustPolicy document, JSON or YAML. name labels it in
// errors. It reads at most defaults.MaxTrustPolicyBytes and checks the
// document's kind and apiVersion before decoding the rest (ADR-022 §8). It
// then validates the policy, reads each key.publicKey file (relative to
// baseDir unless absolute) and fills in the defaults, so callers read
// effective values. Every refusal of the policy or its keys is
// ErrCodeInvalidRequest.
func Read(ctx context.Context, name string, r io.Reader, baseDir string) (*Policy, error) {
	if ctx.Err() != nil {
		return nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "read evidence trust policy "+name)
	}
	data, err := io.ReadAll(io.LimitReader(r, defaults.MaxTrustPolicyBytes+1))
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "read evidence trust policy "+name, err)
	}
	if int64(len(data)) > defaults.MaxTrustPolicyBytes {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"evidence trust policy %s exceeds %d bytes", name, defaults.MaxTrustPolicyBytes))
	}
	isJSON := bytes.HasPrefix(bytes.TrimSpace(data), []byte("{"))

	var head struct {
		APIVersion string `json:"apiVersion" yaml:"apiVersion"`
		Kind       string `json:"kind" yaml:"kind"`
	}
	if err = decodeDocument(data, isJSON, false, &head); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "decode evidence trust policy "+name, err)
	}
	if !header.IsSupportedEvidenceTrustPolicy(head.Kind, head.APIVersion) {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"unsupported evidence trust policy %s: kind %q (want %q), apiVersion %q (want %q)%s",
			name, head.Kind, Kind, head.APIVersion, APIVersion, header.RetirementNote(head.APIVersion)))
	}

	var p Policy
	if err = decodeDocument(data, isJSON, true, &p); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "decode evidence trust policy "+name, err)
	}
	if err = p.validate(name); err != nil {
		return nil, err
	}
	if err = p.readKeys(ctx, name, baseDir); err != nil {
		return nil, err
	}
	p.applyDefaults()
	return &p, nil
}

// errNotOneDocument refuses input that carries more than one document.
var errNotOneDocument = stderrors.New("a policy must be one document")

// decodeDocument decodes data, which must hold exactly one document, into v.
// strict refuses a field v does not define.
func decodeDocument(data []byte, isJSON, strict bool, v any) error {
	if isJSON {
		dec := json.NewDecoder(bytes.NewReader(data))
		if strict {
			dec.DisallowUnknownFields()
		}
		if err := dec.Decode(v); err != nil {
			return err
		}
		if err := dec.Decode(&json.RawMessage{}); !stderrors.Is(err, io.EOF) {
			return errNotOneDocument
		}
		return nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(strict)
	if err := dec.Decode(v); err != nil {
		return err
	}
	if err := dec.Decode(&yaml.Node{}); !stderrors.Is(err, io.EOF) {
		return errNotOneDocument
	}
	return nil
}

// readKeys parses the public key of every key signer.
func (p *Policy) readKeys(ctx context.Context, name, baseDir string) error {
	for i, rule := range p.Spec.Catalogs {
		for j, signer := range rule.Evidence.Signers {
			if signer.Key == nil {
				continue
			}
			field := fmt.Sprintf("spec.catalogs[%d].evidence.signers[%d].key.publicKey", i, j)
			if ctx.Err() != nil {
				return errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "read "+field)
			}
			path := signer.Key.PublicKey
			if !filepath.IsAbs(path) {
				path = filepath.Join(baseDir, path)
			}
			if err := signer.Key.read(path); err != nil {
				return errors.Wrap(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("evidence trust policy %s: %s", name, field), err)
			}
		}
	}
	return nil
}

// read parses the PEM public key at path, reading at most
// defaults.MaxPublicKeyPEMBytes.
func (k *KeyRule) read(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "open public key file", err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, defaults.MaxPublicKeyPEMBytes+1))
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "read public key file "+path, err)
	}
	if int64(len(data)) > defaults.MaxPublicKeyPEMBytes {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"public key file %s exceeds %d bytes", path, defaults.MaxPublicKeyPEMBytes))
	}
	k.pub, err = cryptoutils.UnmarshalPEMToPublicKey(data)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "parse PEM public key "+path, err)
	}
	return nil
}
