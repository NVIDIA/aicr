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
	"crypto"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"unicode"

	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature"
	"gopkg.in/yaml.v3"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/fileformat"
	"aicr.run/pkg/header"
	"aicr.run/pkg/internal/boundedio"
)

// Load reads the policy file at path, as Read does. A relative key.publicKey
// resolves against the directory of path. A file that cannot be opened is
// ErrCodeInvalidRequest. A file read that outlasts ctx, or
// defaults.FileReadTimeout, is ErrCodeTimeout, or ErrCodeCanceled when ctx was
// canceled.
func Load(ctx context.Context, path string) (*Policy, error) {
	if ctx.Err() != nil {
		return nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "load evidence trust policy "+path)
	}
	var data []byte
	// Not boundedio.ReadFile, which refuses symlinks: a mounted ConfigMap is one.
	if err := boundedio.Do(ctx, "evidence trust policy "+path, func() error {
		f, err := os.Open(path)
		if err != nil {
			return errors.Wrap(errors.ErrCodeInvalidRequest, "open evidence trust policy "+path, err)
		}
		defer func() { _ = f.Close() }()
		data, err = readDocument(path, f)
		return err
	}); err != nil {
		return nil, err
	}
	return parse(ctx, path, data, filepath.Dir(path))
}

// Read reads one EvidenceTrustPolicy document, JSON or YAML. name labels it in
// errors. It reads at most defaults.MaxTrustPolicyBytes and checks the
// document's kind and apiVersion before decoding the rest (ADR-022 §8). Keys
// must be spelled exactly and appear once per object, in JSON as in YAML. It
// then validates the policy, reads each key.publicKey file (relative to
// baseDir unless absolute) and fills in the defaults, so callers read
// effective values. Every refusal of the policy or its keys is
// ErrCodeInvalidRequest; a key read that ctx cuts short is coded as in Load.
func Read(ctx context.Context, name string, r io.Reader, baseDir string) (*Policy, error) {
	if ctx.Err() != nil {
		return nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "read evidence trust policy "+name)
	}
	data, err := readDocument(name, r)
	if err != nil {
		return nil, err
	}
	return parse(ctx, name, data, baseDir)
}

// readDocument reads at most one byte past defaults.MaxTrustPolicyBytes, so
// parse can tell an oversized policy from one at the cap.
func readDocument(name string, r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, defaults.MaxTrustPolicyBytes+1))
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "read evidence trust policy "+name, err)
	}
	return data, nil
}

func parse(ctx context.Context, name string, data []byte, baseDir string) (*Policy, error) {
	if int64(len(data)) > defaults.MaxTrustPolicyBytes {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"evidence trust policy %s exceeds %d bytes", name, defaults.MaxTrustPolicyBytes))
	}
	isJSON := isJSONDocument(data)

	var err error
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

// isJSONDocument reports whether data opens with a JSON object. A YAML flow
// mapping also starts with "{", and is read as YAML.
func isJSONDocument(data []byte) bool {
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) {
		return false
	}
	return json.NewDecoder(bytes.NewReader(data)).Decode(&json.RawMessage{}) == nil
}

// decodeDocument decodes data, which must hold exactly one document, into v.
// strict refuses a field v does not define, and in JSON also a repeated key or
// one spelled in another case.
func decodeDocument(data []byte, isJSON, strict bool, v any) error {
	var found fileformat.Documents
	var err error
	if isJSON {
		dec := json.NewDecoder(bytes.NewReader(data))
		if strict {
			dec.DisallowUnknownFields()
		}
		found, err = fileformat.DecodeOne(dec, v, &json.RawMessage{})
	} else {
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(strict)
		found, err = fileformat.DecodeOne(dec, v, &yaml.Node{})
	}
	switch found {
	case fileformat.NoDocument, fileformat.BadDocument:
		return err
	case fileformat.ExtraDocument, fileformat.BadExtraDocument:
		return errNotOneDocument
	case fileformat.OneDocument:
	}
	if isJSON && strict {
		return checkJSONKeys(data, reflect.TypeOf(v))
	}
	return nil
}

// checkJSONKeys refuses a key of the JSON object in data that repeats a
// sibling, equals one under case folding, or names a field of t in another
// case. encoding/json accepts all three, letting the last repeat win and
// matching fields in any case, so a document could set a value other than the
// one a reader sees; yaml.v3 refuses them, but it also refuses valid JSON such
// as a "\/" escape. data has already decoded, so it is valid JSON within the
// decoder's nesting limit.
func checkJSONKeys(data []byte, t reflect.Type) error {
	return walkJSONKeys(json.NewDecoder(bytes.NewReader(data)), t, "")
}

// walkJSONKeys checks the next value of dec, which decodes into t, at path. A
// nil t is a value with no fields to match, whose objects are checked only for
// keys that collide.
func walkJSONKeys(dec *json.Decoder, t reflect.Type, path string) error {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch tok {
	case json.Delim('{'):
		fields := jsonFields(t)
		seen := make(map[string]string)
		for dec.More() {
			if tok, err = dec.Token(); err != nil {
				return err
			}
			key, _ := tok.(string)
			field := key
			if path != "" {
				field = path + "." + key
			}
			folded := foldKey(key)
			if prev, ok := seen[folded]; ok {
				if prev == key {
					return refuse(field, "is repeated")
				}
				return refuse(field, "differs from %q only in case", prev)
			}
			seen[folded] = key
			var next reflect.Type
			if fields != nil {
				ft, ok := fields[key]
				if !ok {
					for _, name := range slices.Sorted(maps.Keys(fields)) {
						if strings.EqualFold(name, key) {
							return refuse(field, "is not a field; use %q", name)
						}
					}
					return refuse(field, "is not a field")
				}
				next = ft
			}
			if err = walkJSONKeys(dec, next, field); err != nil {
				return err
			}
		}
		_, err = dec.Token()
		return err
	case json.Delim('['):
		var elem reflect.Type
		if t != nil && (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) {
			elem = t.Elem()
		}
		for i := 0; dec.More(); i++ {
			if err = walkJSONKeys(dec, elem, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
		_, err = dec.Token()
		return err
	}
	return nil
}

// jsonFields maps the JSON name of each field of struct t, promoted fields of
// an embedded struct included, to its type. It is nil when t is not a struct.
func jsonFields(t reflect.Type) map[string]reflect.Type {
	if t == nil || t.Kind() != reflect.Struct {
		return nil
	}
	fields := make(map[string]reflect.Type)
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		name, _, _ := strings.Cut(tag, ",")
		switch {
		case tag == "-" || !f.IsExported() && !f.Anonymous:
			continue
		case f.Anonymous && name == "" && f.Type.Kind() == reflect.Struct:
			maps.Copy(fields, jsonFields(f.Type))
			continue
		case name == "":
			name = f.Name
		}
		fields[name] = f.Type
	}
	return fields
}

// foldKey maps s to a form that is identical for exactly the strings equal
// under strings.EqualFold: each rune becomes the smallest of its case-folding
// orbit.
func foldKey(s string) string {
	return strings.Map(func(r rune) rune {
		lowest := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			lowest = min(lowest, next)
		}
		return lowest
	}, s)
}

// readKeys parses the public key of every key signer.
func (p *Policy) readKeys(ctx context.Context, name, baseDir string) error {
	for i, rule := range p.Spec.Catalogs {
		block, signers := rule.signers()
		for j, signer := range signers {
			if signer.Key == nil {
				continue
			}
			field := fmt.Sprintf("spec.catalogs[%d].%s.signers[%d].key.publicKey", i, block, j)
			if ctx.Err() != nil {
				return errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "read "+field)
			}
			path := signer.Key.PublicKey
			if !filepath.IsAbs(path) {
				path = filepath.Join(baseDir, path)
			}
			if err := signer.Key.read(ctx, field, path); err != nil {
				// A boundary error keeps its own code.
				var boundary *errors.StructuredError
				if stderrors.As(err, &boundary) {
					return err
				}
				return errors.Wrap(errors.ErrCodeInvalidRequest, "evidence trust policy "+name, err)
			}
		}
	}
	return nil
}

// read parses the PEM public key at path, reading at most
// defaults.MaxPublicKeyPEMBytes. It refuses a key that parses but that no
// signature verifier accepts, such as X25519, which verification would
// otherwise reject only once a bundle reaches this signer. field names
// PublicKey in errors. A read that outlasts ctx returns a
// *errors.StructuredError; every other error is plain.
func (k *KeyRule) read(ctx context.Context, field, path string) error {
	var data []byte
	if err := boundedio.Do(ctx, "public key "+path, func() error {
		f, err := os.Open(path)
		if err != nil {
			return refuse(field, "%v", err)
		}
		defer func() { _ = f.Close() }()
		data, err = io.ReadAll(io.LimitReader(f, defaults.MaxPublicKeyPEMBytes+1))
		if err != nil {
			return refuse(field, "read %s: %v", path, err)
		}
		return nil
	}); err != nil {
		return err
	}
	if int64(len(data)) > defaults.MaxPublicKeyPEMBytes {
		return refuse(field, "%s exceeds %d bytes", path, defaults.MaxPublicKeyPEMBytes)
	}
	pub, err := cryptoutils.UnmarshalPEMToPublicKey(data)
	if err != nil {
		return refuse(field, "%s is not a PEM public key: %v", path, err)
	}
	// The hash matches the one verification loads the key with.
	if _, err = signature.LoadVerifier(pub, crypto.SHA256); err != nil {
		return refuse(field, "%s cannot verify signatures: %v", path, err)
	}
	k.pub = pub
	return nil
}
