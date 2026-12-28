// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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

package config

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/fileformat"
	"aicr.run/pkg/netutil"
)

// configMapURIScheme matches the prefix used by the snapshot/recipe loaders
// for ConfigMap-backed inputs. AICRConfig deliberately does not support
// ConfigMap sources; this constant exists so we can reject those URIs with
// a tailored error pointing users at `kubectl`.
const configMapURIScheme = "cm://"

// fileURIScheme is rejected explicitly because os.ReadFile would otherwise
// produce a confusing "file not found: 'file:///abs/path'" error. Users
// should pass the bare path.
const fileURIScheme = "file://"

// Load reads and parses an AICRConfig from a local file path or
// HTTP(S) URL. ConfigMap (cm://) URIs are rejected.
//
// Decoding is strict: unknown fields cause an error, so typos like
// `spec.bundel.deployment.deployer` fail at load time rather than silently
// producing zero values.
//
// The returned AICRConfig is fully validated: kind/apiVersion match the
// expected constants, criteria enums parse against pkg/recipe parsers,
// and the deployer string parses against pkg/bundler/config.
func Load(ctx context.Context, source string) (*AICRConfig, error) {
	if source == "" {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "config source is empty")
	}
	if strings.HasPrefix(source, configMapURIScheme) {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"ConfigMap (cm://) sources are not supported by --config; "+
				"export the ConfigMap data with `kubectl get cm <name> -o yaml` and pass the resulting file")
	}
	if strings.HasPrefix(source, fileURIScheme) {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"file:// URIs are not supported by --config; pass the path directly (e.g. /etc/aicr/config.yaml)")
	}

	data, format, err := readSource(ctx, source)
	if err != nil {
		return nil, err
	}

	// Every later use of source is in a message.
	source = netutil.UnlessCredential(source)
	cfg := &AICRConfig{}
	if err := decodeStrict(data, format, cfg); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("failed to parse config from %q", source), err)
	}

	// Validate is a method on the struct and cannot name the file; Load holds
	// source. Wrapping here is what keeps "which config?" answerable, and it is
	// where the retired WarnDeprecatedAPIVersion used to supply it. Same code,
	// so the wrap adds context without reclassifying the failure.
	if err := cfg.Validate(); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("failed to validate config %q", source), err)
	}
	return cfg, nil
}

// sourceFormat is the on-the-wire format detected from the source path or URL.
type sourceFormat int

const (
	formatYAML sourceFormat = iota
	formatJSON
)

// readSource fetches the raw bytes from a file path or HTTP(S) URL and
// returns them along with the detected format. HTTP responses are bounded
// by defaults.HTTPResponseBodyLimit; oversized bodies are rejected.
func readSource(ctx context.Context, source string) ([]byte, sourceFormat, error) {
	format := detectFormat(source)
	switch {
	case strings.HasPrefix(source, "http://"), strings.HasPrefix(source, "https://"):
		data, err := readHTTP(ctx, source)
		return data, format, err
	default:
		data, err := readFile(ctx, source)
		return data, format, err
	}
}

func detectFormat(source string) sourceFormat {
	lower := strings.ToLower(source)
	// Strip query/fragment for URL extension matching.
	if i := strings.IndexAny(lower, "?#"); i >= 0 {
		lower = lower[:i]
	}
	if fileformat.IsJSON(lower) {
		return formatJSON
	}
	return formatYAML
}

// readFile reads a local config file. The open and the read run on their own
// goroutine, so a canceled context returns at once even while the kernel holds
// them, as it does for a FIFO with no writer or a hung network mount. Such a
// read stays blocked until the kernel releases it (for a FIFO, until a writer
// opens it or the process exits), and its result is then dropped. Pipes stay
// supported, so `--config <(...)` and `--config /dev/stdin` work.
func readFile(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, errors.WrapCtxErr(err, errors.ErrCodeTimeout, "context canceled before file read")
	}
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := readFileBounded(path)
		done <- result{data: data, err: err}
	}()
	select {
	case r := <-done:
		return r.data, r.err
	case <-ctx.Done():
		return nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout,
			fmt.Sprintf("stopped reading config file %q", netutil.UnlessCredential(path)))
	}
}

func readFileBounded(path string) ([]byte, error) {
	shown := netutil.UnlessCredential(path)
	// Stream the read through io.LimitReader rather than os.ReadFile so a
	// hostile path (/proc symlink, FUSE mount, NFS) cannot force the
	// process to allocate an unbounded buffer before we react to the size.
	f, err := os.Open(path) //nolint:gosec // path is user-supplied --config target
	if err != nil {
		err = netutil.CauseUnlessCredential(path, err)
		if os.IsNotExist(err) {
			return nil, errors.Wrap(errors.ErrCodeNotFound, fmt.Sprintf("config file not found: %q", shown), err)
		}
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf("failed to open config file %q", shown), err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, defaults.MaxConfigBytes+1))
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf("failed to read config file %q", shown),
			netutil.CauseUnlessCredential(path, err))
	}
	if int64(len(data)) > defaults.MaxConfigBytes {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("config file %q exceeds %d-byte limit", shown, defaults.MaxConfigBytes))
	}
	return data, nil
}

func readHTTP(ctx context.Context, url string) ([]byte, error) {
	shown := netutil.UnlessCredential(url)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf("invalid config URL %q", shown),
			netutil.CauseUnlessCredential(url, err))
	}
	client := &http.Client{Timeout: defaults.HTTPClientTimeout}
	resp, err := client.Do(req) //nolint:gosec // G107: --config URL is the user's explicit choice; scheme is gated to http(s) by readSource and body is bounded by HTTPResponseBodyLimit

	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeUnavailable, fmt.Sprintf("failed to fetch config from %q", shown), netutil.CauseWithoutURL(err))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, errors.New(errors.ErrCodeUnavailable,
			fmt.Sprintf("config fetch %q returned HTTP %d", shown, resp.StatusCode))
	}

	limited := io.LimitReader(resp.Body, defaults.HTTPResponseBodyLimit+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("failed to read config body from %q", shown), err)
	}
	if int64(len(data)) > defaults.HTTPResponseBodyLimit {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("config body from %q exceeds %d-byte limit", shown, defaults.HTTPResponseBodyLimit))
	}
	return data, nil
}

// decodeStrict parses raw bytes into target using strict semantics: unknown
// fields cause an error and only a single document is accepted. Both YAML
// and JSON inputs are supported.
func decodeStrict(data []byte, format sourceFormat, target any) error {
	switch format {
	case formatJSON:
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		switch found, err := fileformat.DecodeOne(dec, target, new(any)); found {
		case fileformat.NoDocument, fileformat.BadDocument:
			return err
		case fileformat.ExtraDocument:
			return errors.New(errors.ErrCodeInvalidRequest, "unexpected trailing data after JSON document")
		case fileformat.BadExtraDocument:
			return errors.Wrap(errors.ErrCodeInvalidRequest, "trailing JSON data is not valid", err)
		case fileformat.OneDocument:
		}
		return nil
	case formatYAML:
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		switch found, err := fileformat.DecodeOne(dec, target, new(any)); found {
		case fileformat.NoDocument, fileformat.BadDocument:
			return err
		case fileformat.ExtraDocument:
			return errors.New(errors.ErrCodeInvalidRequest, "unexpected trailing YAML document; AICRConfig accepts a single document")
		case fileformat.BadExtraDocument:
			return errors.Wrap(errors.ErrCodeInvalidRequest, "trailing YAML data is not valid", err)
		case fileformat.OneDocument:
		}
		return nil
	default:
		return errors.New(errors.ErrCodeInternal, "unsupported config format")
	}
}
