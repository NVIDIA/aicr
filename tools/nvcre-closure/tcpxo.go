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

package main

import (
	"bytes"
	stderrors "errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/manifest"
)

// NVCRE renders the gcp x h100 workload and tcpxo-daemon images from Go code
// rather than from the catalog: the entries carry template fields that
// TCPXOPluginProfileFor fills for the TCPXO NCCL plugin release detected on
// the nodes. The closure covers the release AICR's installer pins, read from
// the upstream profile table at the same commit as the catalog.
const (
	tcpxoPlatform    = "gcp"
	tcpxoArch        = "h100"
	tcpxoSourceFile  = "tcpxo.go"
	tcpxoProfilesVar = "tcpxoPluginProfiles"

	tcpxoInstallerPath  = "recipes/components/gke-nccl-tcpxo/manifests/nccl-tcpxo-installer.yaml"
	tcpxoPluginName     = "nccl-plugin-gpudirecttcpx-dev"
	tcpxoPluginRepo     = "us-docker.pkg.dev/gce-ai-infra/gpudirect-tcpxo/" + tcpxoPluginName
	gatedRegistryPrefix = "us-docker.pkg.dev/gce-ai-infra/"

	maxSourceBytes = 1 << 20
	maxImageRefLen = 1024
)

// gatedManifest is an AICR manifest whose digest pin stands in for a registry
// lookup on the auth-gated gce-ai-infra registry, and the template shape it was
// reviewed at (see reviewedShape).
type gatedManifest struct {
	path  string
	shape []string
}

// gatedPinFiles are the gated manifests derive reads. A legitimate template
// edit to one needs its shape updated here, after checking the edit cannot
// change which image a container runs.
var gatedPinFiles = []gatedManifest{{
	path: "recipes/components/kubeflow-trainer/manifests/torch-distributed-tcpxo-cluster-training-runtime.yaml",
	shape: []string{
		`{{$kft := index .Values "kubeflow-trainer"}}`,
		"range $kft.tcpxoInterfaces", "{{.interfaceName}}", "{{.network}}", manifest.ShapeEnd,
		"with $kft.acceleratedNodeSelector", "{{toYaml . | nindent 20}}", manifest.ShapeEnd,
		"with $kft.acceleratedTolerations", "{{toYaml . | nindent 20}}", manifest.ShapeEnd,
	},
}}

// tcpxoTemplateFields maps each catalog template field to the
// TCPXOPluginProfile field upstream fills it from (pkg/catalog/loader.go).
var tcpxoTemplateFields = map[string]string{
	"GCPH100NCCLImage":     "NCCLImage",
	"GCPH100TrainingImage": "TrainingImage",
	"TCPXODaemonImage":     "DaemonImage",
}

var (
	// tcpxoPluginImagePattern is the whole image a deployed plugin container may
	// run: Google's repository, a release tag and an optional sha256 digest.
	tcpxoPluginImagePattern = regexp.MustCompile(`^` + regexp.QuoteMeta(tcpxoPluginRepo) +
		`:(v\d+\.\d+\.\d+)(?:@sha256:[0-9a-f]{64})?$`)
	gatedPinPattern = regexp.MustCompile(`^(` + regexp.QuoteMeta(gatedRegistryPrefix) +
		`[^"'\s@]+:[^"'\s@]+)@(sha256:[0-9a-f]{64})$`)
	// A Go template comment renders to nothing, so text inside one is not
	// what the manifest deploys.
	goTemplateCommentPattern = regexp.MustCompile(`(?s)\{\{-?\s*/\*.*?\*/\s*-?\}\}`)
	gatedRefPattern          = regexp.MustCompile(regexp.QuoteMeta(gatedRegistryPrefix) + `[^"'\s@]+`)
)

// readSource reads path, rejecting a file larger than maxSourceBytes, and
// normalizes CRLF line endings. A missing file is ErrCodeNotFound.
func readSource(path string) ([]byte, error) {
	fields := map[string]interface{}{pathContextKey: path}
	f, err := os.Open(path) //nolint:gosec // fixed repo path or one derived from the canonical catalog
	if err != nil {
		code := errors.ErrCodeInternal
		if stderrors.Is(err, fs.ErrNotExist) {
			code = errors.ErrCodeNotFound
		}
		return nil, errors.WrapWithContext(code, "open source file", err, fields)
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxSourceBytes+1))
	if err != nil {
		return nil, errors.WrapWithContext(errors.ErrCodeInternal, "read source file", err, fields)
	}
	if len(data) > maxSourceBytes {
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest, "source file exceeds size limit", nil, fields)
	}
	return bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")), nil
}

// pinnedTCPXOPlugin returns the TCPXO NCCL plugin release the installer
// manifest at path pins: the vMAJOR.MINOR.PATCH tag of the plugin image the
// containers of the rendered manifest run. A reference anywhere else (a
// comment, an annotation) is not read. Every deployed plugin container must
// run exactly Google's repository at a release tag, optionally digest-pinned,
// and all of them the same release.
func pinnedTCPXOPlugin(path string) (string, error) {
	data, err := readSource(path)
	if err != nil {
		return "", err
	}
	fields := map[string]interface{}{pathContextKey: path}
	// The installer must hold no template action, even inside a YAML comment,
	// and its containers are read from the render the bundler produces, where
	// a template comment's trim markers apply too.
	shape, err := manifest.TemplateShape(path, data)
	if err != nil {
		return "", err
	}
	if len(shape.Nodes) > 0 {
		fields["actions"] = shape.Nodes
		return "", errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"installer manifest "+path+" has template actions ("+strings.Join(shape.Nodes, ", ")+
				"), so the plugin container it deploys is not what the file says", nil, fields)
	}
	rendered, err := manifest.Render(data, manifest.RenderInput{
		ComponentName: "gke-nccl-tcpxo", Namespace: "kube-system", ChartName: "gke-nccl-tcpxo", ChartVersion: "0.0.0",
		Values: map[string]any{},
	})
	if err != nil {
		return "", withPath(err, "render installer manifest", path)
	}
	images, err := manifest.ContainerImages(rendered)
	if err != nil {
		return "", withPath(err, "read installer manifest", path)
	}
	liveTags := map[string]struct{}{}
	for _, img := range images {
		if !strings.Contains(img, tcpxoPluginName) {
			continue
		}
		fields[imageContextKey] = img
		m := tcpxoPluginImagePattern.FindStringSubmatch(img)
		if m == nil {
			return "", errors.WrapWithContext(errors.ErrCodeInvalidRequest,
				"deployed TCPXO plugin image "+img+" is not "+tcpxoPluginRepo+
					":vMAJOR.MINOR.PATCH, optionally @sha256:<64 hex>", nil, fields)
		}
		liveTags[m[1]] = struct{}{}
	}
	delete(fields, imageContextKey)
	switch len(liveTags) {
	case 0:
		return "", errors.WrapWithContext(errors.ErrCodeNotFound,
			"installer manifest has no container running nccl-plugin-gpudirecttcpx-dev", nil, fields)
	case 1:
		for tag := range liveTags {
			return tag, nil
		}
	}
	fields["tags"] = sortedKeys(liveTags)
	return "", errors.WrapWithContext(errors.ErrCodeConflict,
		"installer manifest "+path+" deploys more than one TCPXO plugin release: "+
			strings.Join(sortedKeys(liveTags), ", "), nil, fields)
}

// gatedPins returns the digest each manifest in files pins for its one
// gce-ai-infra image, keyed by repo:tag. A manifest's template must have the
// shape it was reviewed at and must not choose an image (see reviewedShape),
// and exactly one line outside comments may name the gated registry: a
// root-level `image: repo:tag@sha256:<64 hex>` line.
func gatedPins(files []gatedManifest) (map[string]string, error) {
	pins := map[string]string{}
	for _, file := range files {
		path := file.path
		data, err := readSource(path)
		if err != nil {
			return nil, err
		}
		fields := map[string]interface{}{pathContextKey: path}
		rootText, err := reviewedShape(path, data, file.shape)
		if err != nil {
			return nil, err
		}
		var found [][2]string
		for _, line := range strings.Split(string(goTemplateCommentPattern.ReplaceAll(data, nil)), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") || !gatedRefPattern.MatchString(line) {
				continue
			}
			// A gated reference the pin pattern rejects (no digest, a short
			// digest) would otherwise go unnoticed.
			var m []string
			if k := imageKeyPattern.FindStringSubmatch(line); k != nil && slices.Contains(rootText, line) {
				if v, ok := unquoteImageValue(k[1]); ok {
					m = gatedPinPattern.FindStringSubmatch(v)
				}
			}
			if m == nil {
				fields[lineContextKey] = strings.TrimSpace(line)
				return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
					"runtime manifest "+path+": auth-gated image line is not a whole line of root-level template "+
						"text that is exactly an image key whose value, quoted or not, is "+
						"repo:tag@sha256:<64 lowercase hex>: "+strconv.Quote(strings.TrimSpace(line)), nil, fields)
			}
			found = append(found, [2]string{m[1], m[2]})
		}
		if len(found) != 1 {
			return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
				"runtime manifest "+path+": expected exactly one line naming "+gatedRegistryPrefix+
					", a digest-pinned image, found "+strconv.Itoa(len(found)), nil, fields)
		}
		ref, digest := found[0][0], found[0][1]
		if err := requireContainerRuns(path, data, ref+"@"+digest); err != nil {
			return nil, err
		}
		if prev, ok := pins[ref]; ok && prev != digest {
			fields[imageContextKey] = ref
			return nil, errors.WrapWithContext(errors.ErrCodeConflict,
				"auth-gated image is pinned at two digests", nil, fields)
		}
		pins[ref] = digest
	}
	return pins, nil
}

// reviewedShape returns the root-level lines of the template data read from
// path. It returns an error when the template could choose an image (text
// inside a control node, or an action or pipeline, that mentions "image") or
// its shape differs from want. Comparing the whole shape also catches an
// action spliced into a key or a value, which the first rule cannot see.
func reviewedShape(path string, data []byte, want []string) ([]string, error) {
	shape, err := manifest.TemplateShape(path, data)
	if err != nil {
		return nil, err
	}
	fields := map[string]interface{}{pathContextKey: path}
	mentionsImage := func(s string) bool { return strings.Contains(strings.ToLower(s), "image") }
	for _, text := range shape.ControlText {
		if mentionsImage(text) {
			return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
				"runtime manifest "+path+": text inside a template control node mentions image: "+
					strconv.Quote(text), nil, fields)
		}
	}
	for _, node := range shape.Nodes {
		if mentionsImage(node) {
			return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
				"runtime manifest "+path+": template action mentions image: "+node, nil, fields)
		}
	}
	if !slices.Equal(shape.Nodes, want) {
		quoted := make([]string, 0, len(shape.Nodes))
		for _, n := range shape.Nodes {
			quoted = append(quoted, strconv.Quote(n))
		}
		fields["shape"] = shape.Nodes
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"runtime manifest "+path+": template shape changed; check the change cannot alter which image "+
				"a container runs, then set its shape in gatedPinFiles to: "+strings.Join(quoted, ", "), nil, fields)
	}
	return shape.RootLines, nil
}

// parseTCPXOProfile returns the images upstream's profile table maps release
// to, keyed by profile field, from the source data read from path. The source
// is parsed, never executed, and only string literals, string constants,
// concatenation and parentheses are evaluated; any other shape in the
// selected release's image fields, or in the table's structure, means the
// table changed and fails the run. Other releases' values and other fields are
// not evaluated.
func parseTCPXOProfile(path string, data []byte, release string) (map[string]string, error) {
	fields := map[string]interface{}{pathContextKey: path, "release": release}
	shapeErr := func(detail string) error {
		fields["detail"] = detail
		return errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"upstream TCPXO profile table in "+path+" changed shape: "+detail, nil, fields)
	}

	file, err := parser.ParseFile(token.NewFileSet(), path, data, parser.SkipObjectResolution)
	if err != nil {
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest, "parse upstream TCPXO source", err, fields)
	}

	consts := map[string]ast.Expr{}
	var table ast.Expr
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok || len(vs.Names) != len(vs.Values) {
				continue
			}
			for i, n := range vs.Names {
				switch {
				case gen.Tok == token.CONST:
					consts[n.Name] = vs.Values[i]
				case gen.Tok == token.VAR && n.Name == tcpxoProfilesVar:
					if table != nil {
						return nil, shapeErr("var " + tcpxoProfilesVar + " declared twice")
					}
					table = vs.Values[i]
				}
			}
		}
	}
	if table == nil {
		return nil, shapeErr("var " + tcpxoProfilesVar + " not found")
	}
	lit, ok := table.(*ast.CompositeLit)
	if !ok {
		return nil, shapeErr("var " + tcpxoProfilesVar + " is not a composite literal")
	}
	if _, ok := lit.Type.(*ast.MapType); !ok {
		return nil, shapeErr("var " + tcpxoProfilesVar + " is not a map literal")
	}

	var entry *ast.CompositeLit
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			return nil, shapeErr("map element is not key: value")
		}
		keyLit, ok := kv.Key.(*ast.BasicLit)
		if !ok {
			return nil, shapeErr("map key is not a string literal")
		}
		key, err := newConstEval(nil).eval(keyLit)
		if err != nil {
			return nil, shapeErr("map key is not a string literal")
		}
		if key != release {
			continue
		}
		if entry != nil {
			return nil, shapeErr("release appears twice")
		}
		if entry, ok = kv.Value.(*ast.CompositeLit); !ok {
			return nil, shapeErr("profile is not a composite literal")
		}
	}
	if entry == nil {
		return nil, errors.WrapWithContext(errors.ErrCodeNotFound,
			"upstream TCPXO profile table in "+path+" has no entry for the installer's plugin release "+release,
			nil, fields)
	}

	return profileImages(entry, newConstEval(consts), shapeErr)
}

// profileImages returns the NCCLImage, TrainingImage and DaemonImage values of
// one profile literal. Each must be set exactly once and evaluate to a
// non-empty string; other fields are ignored.
func profileImages(entry *ast.CompositeLit, ev *constEval, shapeErr func(string) error) (map[string]string, error) {
	wanted := map[string]struct{}{}
	for _, f := range tcpxoTemplateFields {
		wanted[f] = struct{}{}
	}
	profile := map[string]string{}
	for _, elt := range entry.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			return nil, shapeErr("profile field is not key: value")
		}
		name, ok := kv.Key.(*ast.Ident)
		if !ok {
			return nil, shapeErr("profile field key is not an identifier")
		}
		if _, ok := wanted[name.Name]; !ok {
			continue
		}
		if _, dup := profile[name.Name]; dup {
			return nil, shapeErr("profile field " + name.Name + " set twice")
		}
		v, err := ev.eval(kv.Value)
		if err != nil {
			return nil, shapeErr("profile field " + name.Name + ": " + err.Error())
		}
		profile[name.Name] = v
	}
	for f := range wanted {
		if profile[f] == "" {
			return nil, shapeErr("profile field " + f + " missing or empty")
		}
	}
	return profile, nil
}

// constEval evaluates constant string expressions. Each constant is evaluated
// once, so repeated references cost nothing, and a constant that refers back
// to itself is an error rather than unbounded recursion.
type constEval struct {
	consts map[string]ast.Expr
	memo   map[string]string
	active map[string]bool
}

func newConstEval(consts map[string]ast.Expr) *constEval {
	return &constEval{consts: consts, memo: map[string]string{}, active: map[string]bool{}}
}

// eval evaluates a string literal, a constant, a + concatenation or a
// parenthesized expression, and rejects anything longer than an image
// reference.
func (c *constEval) eval(expr ast.Expr) (string, error) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", errors.New(errors.ErrCodeInvalidRequest, "literal is not a string")
		}
		s, err := strconv.Unquote(e.Value)
		if err != nil {
			return "", errors.Wrap(errors.ErrCodeInvalidRequest, "invalid string literal", err)
		}
		return capped(s)
	case *ast.Ident:
		if v, ok := c.memo[e.Name]; ok {
			return v, nil
		}
		v, ok := c.consts[e.Name]
		if !ok {
			return "", errors.New(errors.ErrCodeInvalidRequest, "identifier "+e.Name+" is not a top-level constant")
		}
		if c.active[e.Name] {
			return "", errors.New(errors.ErrCodeInvalidRequest, "constant "+e.Name+" refers to itself")
		}
		c.active[e.Name] = true
		s, err := c.eval(v)
		delete(c.active, e.Name)
		if err != nil {
			return "", err
		}
		c.memo[e.Name] = s
		return s, nil
	case *ast.ParenExpr:
		return c.eval(e.X)
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", errors.New(errors.ErrCodeInvalidRequest, "operator "+e.Op.String()+" is not concatenation")
		}
		x, err := c.eval(e.X)
		if err != nil {
			return "", err
		}
		y, err := c.eval(e.Y)
		if err != nil {
			return "", err
		}
		return capped(x + y)
	}
	return "", errors.New(errors.ErrCodeInvalidRequest, "unsupported expression")
}

func capped(s string) (string, error) {
	if len(s) > maxImageRefLen {
		return "", errors.New(errors.ErrCodeInvalidRequest, "constant expression longer than an image reference")
	}
	return s, nil
}

// requireContainerRuns renders manifest as the bundler would, with no values,
// and returns an error unless some container runs want and every container on
// the auth-gated registry runs exactly want. A pin elsewhere in the manifest,
// such as an annotation, does not count.
func requireContainerRuns(path string, manifestData []byte, want string) error {
	rendered, err := manifest.Render(manifestData, manifest.RenderInput{
		ComponentName: "kubeflow-trainer", Namespace: "kubeflow", ChartName: "kubeflow-trainer", ChartVersion: "0.0.0",
		Values: map[string]any{},
	})
	if err != nil {
		return withPath(err, "render runtime manifest", path)
	}
	images, err := manifest.ContainerImages(rendered)
	if err != nil {
		return withPath(err, "read rendered runtime manifest", path)
	}
	fields := map[string]interface{}{pathContextKey: path, imageContextKey: want}
	runs := false
	for _, img := range images {
		if !strings.HasPrefix(img, gatedRegistryPrefix) {
			continue
		}
		if img != want {
			fields["runs"] = img
			return errors.WrapWithContext(errors.ErrCodeInvalidRequest,
				"runtime manifest "+path+": the pinned auth-gated image "+want+
					" is not what a container runs: "+img, nil, fields)
		}
		runs = true
	}
	if !runs {
		return errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"runtime manifest "+path+": no container runs the pinned auth-gated image "+want, nil, fields)
	}
	return nil
}

// withPath wraps err, keeping its code, with what was being done to the file
// at path, which err itself does not name.
func withPath(err error, what, path string) error {
	code := errors.ErrCodeInternal
	var se *errors.StructuredError
	if stderrors.As(err, &se) {
		code = se.Code
	}
	return errors.WrapWithContext(code, what+" "+path, err, map[string]interface{}{pathContextKey: path})
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
