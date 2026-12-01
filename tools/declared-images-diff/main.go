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

// Command declared-images-diff prints each image a cluster's pods run that
// `aicr mirror list` does not cover, so a mirror built from the list would
// lack it. It reads every regular, init and ephemeral container of every
// exported pod, injected ones included. Each image prints once per normalized
// reference its pods request, and with -require-digest a pinned container
// whose status reports another digest also prints its requested reference
// with that digest. The digests it ran, its requested digest or else the
// runtime digest the kubelet reports, are logged with it, and so is a
// container pulled by tag with no usable runtime digest.
//
// Zarf, and Hauler before v2.1.0, mirror an image listed with both a tag and
// a digest under its digest only. Hauler v2.1.0 and later also publish its
// tag, so pass -mirror-tool hauler when mirroring with it. A container that
// pulled by digest is covered by a listed image with its repository and
// digest, or by its digest listed in another repository. Any container is
// covered by a tag listed without a digest, and a pull by tag also by a tag
// Hauler publishes for an image listed with a digest. A tag match is the only
// match for a pull by tag. Every match but the first is logged, and with
// -require-digest it is reported as not covered.
// -require-digest also reports a running container pinned by digest whose
// status reports another digest, unless the list has its repository with that
// digest too.
//
// It runs offline on exported files. It exits 1 when an image is not
// covered, and 2 on invalid arguments, an input it cannot read within
// defaults.FileReadTimeout, parse or compare, no container in any input, or a
// failed write to stdout. `go run` exits 1 for both, so build the binary to
// tell them apart.
//
// Usage:
//
//	OUT="$(mktemp -d)"
//	aicr mirror list --recipe recipe.yaml --format json > "$OUT/mirror.json"
//	kubectl get pods -A -o json > "$OUT/pods.json"
//	go build -o "$OUT/declared-images-diff" ./tools/declared-images-diff
//	"$OUT/declared-images-diff" -mirror-list "$OUT/mirror.json" -pods "$OUT/pods.json"
//
// Add -mirror-tool hauler or -require-digest to the last command as described
// above.
//
// Each -pods file is a `kubectl get pods -o json` list. Each input is capped
// at defaults.MaxClusterExportBytes. Split a larger export by namespace, then
// by node with --field-selector spec.nodeName=<node> plus spec.nodeName= for
// unscheduled pods, then by pod with --field-selector metadata.name=<pod>, and
// pass each file with its own -pods.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	stderrors "errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/distribution/reference"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/sets"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/mirror"
)

// runtimeIDSchemes are the imageID prefixes container runtimes report before
// a repository digest.
var runtimeIDSchemes = []string{"containerd", "cri-o", "docker", "docker-pullable"}

// Exit codes of the command.
const (
	exitCovered   = 0
	exitUncovered = 1
	exitError     = 2
)

func main() {
	// Unless SIGPIPE is ignored, a write to a stdout pipe with no reader
	// kills the process instead of returning the error realMain reports.
	signal.Ignore(syscall.SIGPIPE)
	os.Exit(realMain(os.Args[1:], os.Stdout))
}

// realMain runs the command with args, writes each uncovered image to stdout,
// and returns the exit code: exitUncovered when an image is uncovered,
// exitError on invalid arguments, an input error or a failed write, and
// exitCovered otherwise, including for -h.
func realMain(args []string, stdout io.Writer) int {
	opts, err := parseFlags(args)
	if stderrors.Is(err, flag.ErrHelp) {
		return exitCovered
	}
	if err != nil {
		slog.Error("parse arguments", "error", err)
		return exitError
	}
	res, err := run(context.Background(), opts)
	if err != nil {
		slog.Error("compare running images", "error", err)
		return exitError
	}
	for _, c := range res.listWarnings {
		for _, w := range c.Warnings {
			slog.Warn("mirror list discovery warned, so the component's images may print as uncovered",
				"component", c.Component, "warning", w)
		}
	}
	for _, p := range res.emptyInputs {
		slog.Warn("input holds no container, so it adds nothing to the comparison", "pods", p)
	}
	for _, c := range res.noRuntimeDigest {
		slog.Warn("container has no usable runtime digest, so the digest it ran is not logged",
			"container", c.container, "image", c.ref, "reason", c.reason)
	}
	for _, c := range res.statusMismatch {
		slog.Warn("running container's status reports another image, which may be a replaced container's. "+
			"Export again once it stops",
			"container", c.container, "image", c.ref, "statusImage", c.statusImage, "imageID", c.imageID)
	}
	for _, i := range res.tagOnly {
		slog.Warn("covered by a listed tag, digest not verified", "image", i, "digests", res.digests[i])
	}
	for _, i := range res.otherRepository {
		slog.Warn("covered only by its digest in another repository, repository not verified",
			"image", i, "digests", res.digests[i])
	}
	for _, i := range res.digestNotTag {
		slog.Warn("pulled by a tag the mirror does not serve, from a repository listed with a digest",
			"image", i, "digests", res.digests[i], "mirrorTool", opts.mirrorTool)
	}
	for _, i := range res.uncovered {
		slog.Warn("not covered by the mirror list", "image", i, "digests", res.digests[i])
		if _, err := fmt.Fprintln(stdout, i); err != nil {
			slog.Error("write uncovered images", "error", err)
			return exitError
		}
	}
	if len(res.uncovered) > 0 {
		slog.Error("running images not covered by the mirror list", "count", len(res.uncovered))
		return exitUncovered
	}
	slog.Info("every running container image is covered by the mirror list",
		"digestUnverified", len(res.tagOnly), "repositoryUnverified", len(res.otherRepository),
		"noRuntimeDigest", len(res.noRuntimeDigest), "statusImageMismatch", len(res.statusMismatch))
	return exitCovered
}

type options struct {
	mirrorList    string
	pods          []string
	requireDigest bool
	mirrorTool    string // mirrorToolZarf or mirrorToolHauler
}

// Mirror tools the list can feed. Hauler v2.1.0 and later also serve the tag
// of an image listed with both a tag and a digest. Zarf, and Hauler before
// v2.1.0, serve it under its digest only.
const (
	mirrorToolZarf   = "zarf"
	mirrorToolHauler = "hauler"
)

// parseFlags returns the options args sets. It returns an
// ErrCodeInvalidRequest error for an invalid flag or a positional argument,
// and one that wraps flag.ErrHelp for -h.
func parseFlags(args []string) (options, error) {
	fs := flag.NewFlagSet("declared-images-diff", flag.ContinueOnError)
	opts := options{mirrorTool: mirrorToolZarf}
	fs.Func("mirror-list", "`file` written by aicr mirror list in its yaml or json format", func(v string) error {
		if v == "" {
			return errors.New(errors.ErrCodeInvalidRequest, "-mirror-list is empty")
		}
		if opts.mirrorList != "" {
			return errors.New(errors.ErrCodeInvalidRequest, "-mirror-list is set more than once")
		}
		opts.mirrorList = v
		return nil
	})
	fs.Func("pods", "`file` holding a kubectl get pods -o json list, repeatable", func(v string) error {
		if v == "" {
			return errors.New(errors.ErrCodeInvalidRequest, "-pods is empty")
		}
		opts.pods = append(opts.pods, v)
		return nil
	})
	fs.BoolVar(&opts.requireDigest, "require-digest", false,
		"report a running image as not covered unless its container pulled it by digest and a listed "+
			"image has its repository and digest, and also the digest a pinned container's status reports")
	fs.Func("mirror-tool", "`tool` the list feeds, zarf (default) or hauler. Hauler v2.1.0 and later "+
		"also serve the tag of an image listed with a digest", func(v string) error {
		if v != mirrorToolZarf && v != mirrorToolHauler {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("-mirror-tool %q is not %s or %s", v, mirrorToolZarf, mirrorToolHauler))
		}
		opts.mirrorTool = v
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return options{}, errors.Wrap(errors.ErrCodeInvalidRequest, "parse flags", err)
	}
	// Flag parsing stops at the first positional argument, such as the second
	// file of a shell glob passed to one -pods, and ignores every flag after it.
	if fs.NArg() > 0 {
		return options{}, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("unexpected argument %q. Pass each file with its own -pods", fs.Arg(0)))
	}
	return opts, nil
}

// result is the outcome of a comparison. Its image lists are sorted and
// normalized.
type result struct {
	uncovered       []string                 // images the list does not cover
	tagOnly         []string                 // covered only by a listed tag
	otherRepository []string                 // covered only by their digest in another repository
	digestNotTag    []string                 // uncovered pulls by tag of a repository listed with a digest
	noRuntimeDigest []runningImage           // containers pulled by tag with no usable runtime digest
	statusMismatch  []runningImage           // running containers whose status reports another image
	emptyInputs     []string                 // pods files that hold no container, in argument order
	listWarnings    []mirror.ComponentImages // components whose mirror list discovery warned
	digests         map[string][]string      // sorted digests each image ran, by normalized image
}

// run compares the images in the pods files of opts with its mirror list.
// With opts.requireDigest, only an exact match covers an image, including the
// digest a running pinned container's status reports. It returns an
// error when a required path is missing, an input cannot be read, parsed or
// compared, or no pods file holds a container.
func run(ctx context.Context, opts options) (result, error) {
	if opts.mirrorList == "" || len(opts.pods) == 0 {
		return result{}, errors.New(errors.ErrCodeInvalidRequest, "-mirror-list and at least one -pods are required")
	}
	data, err := readBounded(ctx, opts.mirrorList)
	if err != nil {
		return result{}, err
	}
	covered, warned, err := mirrorKeys(data, opts.mirrorTool == mirrorToolHauler)
	if err != nil {
		return result{}, err
	}

	uncovered, tagOnly, otherRepository, digestNotTag := sets.New[string](), sets.New[string](), sets.New[string](), sets.New[string]()
	var noDigest, mismatch []runningImage
	// Overlapping exports, such as a namespace and one of its nodes, can hold
	// the same container. Keying on the whole observation logs it once, and
	// still logs another instance of the pod that reports something else.
	loggedNoDigest, loggedMismatch := sets.New[runningImage](), sets.New[runningImage]()
	ran := map[string]sets.Set[string]{}
	compared := 0
	var empty []string
	for _, p := range opts.pods {
		data, err := readBounded(ctx, p)
		if err != nil {
			return result{}, err
		}
		running, err := runningImages(data)
		if err != nil {
			return result{}, errors.Wrap(errors.ErrCodeInvalidRequest, "read "+p, err)
		}
		if len(running) == 0 {
			empty = append(empty, p)
		}
		compared += len(running)
		for _, r := range running {
			m, ref, err := covered.covers(r.ref, r.byDigest)
			if err != nil {
				return result{}, errors.Wrap(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("running image %q in container %s of %s", r.ref, r.container, p), err)
			}
			if r.digest != "" {
				if ran[ref] == nil {
					ran[ref] = sets.New[string]()
				}
				ran[ref].Insert(r.digest)
			}
			if r.reason != "" && !loggedNoDigest.Has(r) {
				loggedNoDigest.Insert(r)
				noDigest = append(noDigest, r)
			}
			if r.imageID != "" && !loggedMismatch.Has(r) {
				loggedMismatch.Insert(r)
				mismatch = append(mismatch, r)
			}
			switch {
			case m == matchDigestNotTag:
				uncovered.Insert(ref)
				digestNotTag.Insert(ref)
			case m == matchNone, opts.requireDigest && m != matchExact:
				uncovered.Insert(ref)
			case m == matchTag:
				tagOnly.Insert(ref)
			case m == matchOtherRepository:
				otherRepository.Insert(ref)
			}
			// The digest a pinned container's status reports may be a replaced
			// container's, so strict mode requires it listed too.
			if o := observedPin(r); opts.requireDigest && o != "" {
				om, oref, err := covered.covers(o, true)
				if err != nil {
					return result{}, errors.Wrap(errors.ErrCodeInvalidRequest,
						fmt.Sprintf("observed image %q in container %s of %s", o, r.container, p), err)
				}
				if ran[oref] == nil {
					ran[oref] = sets.New[string]()
				}
				ran[oref].Insert(refDigest(o))
				if om != matchExact {
					uncovered.Insert(oref)
				}
			}
		}
	}
	if compared == 0 {
		return result{}, errors.New(errors.ErrCodeInvalidRequest,
			"no -pods input holds a container, so there is nothing to compare")
	}
	byContainer := func(a, b runningImage) int {
		return cmp.Or(strings.Compare(a.container, b.container), strings.Compare(a.ref, b.ref),
			strings.Compare(a.reason, b.reason), strings.Compare(a.statusImage, b.statusImage),
			strings.Compare(a.imageID, b.imageID))
	}
	slices.SortFunc(noDigest, byContainer)
	slices.SortFunc(mismatch, byContainer)
	digests := make(map[string][]string, len(ran))
	for ref, d := range ran {
		digests[ref] = sets.List(d)
	}
	return result{
		digests:         digests,
		uncovered:       sets.List(uncovered),
		tagOnly:         sets.List(tagOnly),
		otherRepository: sets.List(otherRepository),
		digestNotTag:    sets.List(digestNotTag),
		noRuntimeDigest: noDigest,
		statusMismatch:  mismatch,
		emptyInputs:     empty,
		listWarnings:    warned,
	}, nil
}

// readBounded returns the contents of path. It returns an
// ErrCodeInvalidRequest error when path is not a regular file, such as a
// FIFO, or is larger than defaults.MaxClusterExportBytes, and an
// ErrCodeTimeout error when reading it takes longer than
// defaults.FileReadTimeout, such as on a stalled network mount.
func readBounded(ctx context.Context, path string) ([]byte, error) {
	return readWithin(ctx, defaults.FileReadTimeout, path, func() ([]byte, error) { return readFile(path) })
}

// readWithin returns the result of read, or an ErrCodeTimeout error naming
// path when read does not return within timeout, and an ErrCodeCanceled error
// when ctx is canceled first. A read still blocked in the kernel is abandoned,
// since the command exits soon after.
func readWithin(ctx context.Context, timeout time.Duration, path string,
	read func() ([]byte, error)) ([]byte, error) {

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1) // buffered so an abandoned read never blocks
	go func() {
		data, err := read()
		done <- result{data, err}
	}()
	expired := func() error {
		return errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, fmt.Sprintf("read %s within %s", path, timeout))
	}
	select {
	case r := <-done:
		// select picks at random when the read and the deadline are both
		// ready, so recheck to let an ended context win every time.
		if ctx.Err() != nil {
			return nil, expired()
		}
		return r.data, r.err
	case <-ctx.Done():
		return nil, expired()
	}
}

// readFile returns the contents of path under the checks readBounded
// documents.
func readFile(path string) ([]byte, error) {
	// O_NONBLOCK keeps the open from blocking on a FIFO, and the regular-file
	// check runs on the opened handle, so the file cannot be swapped after it.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // operator-supplied path, opened as given so symlinks resolve as the shell does
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "open "+path, err)
	}
	defer f.Close() // read-only handle
	info, err := f.Stat()
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "stat "+path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New(errors.ErrCodeInvalidRequest, path+" is not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, defaults.MaxClusterExportBytes+1))
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "read "+path, err)
	}
	if int64(len(data)) > defaults.MaxClusterExportBytes {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("%s exceeds %d bytes", path, defaults.MaxClusterExportBytes))
	}
	return data, nil
}

// imageKeys indexes the images of a mirror list. An image listed with both a
// tag and a digest is indexed by its tag only for a mirror tool that serves
// that tag, and only a pull by tag matches it there, since the mirror holds
// the tag at the listed digest.
type imageKeys struct {
	tags        sets.Set[string] // repository:tag of each image listed without a digest
	digestTags  sets.Set[string] // repository:tag of each image listed with a digest, when the mirror serves it
	repoDigests sets.Set[string] // repository@digest of each image listed with one
	digests     sets.Set[string] // digest of each image listed with one
	digestRepos sets.Set[string] // repository of each image listed with a digest
}

// match is how the listed images cover a running image:
//   - matchExact: it was pulled by digest, and a listed image has its
//     repository and digest.
//   - matchOtherRepository: it was pulled by digest, and only listed images in
//     other repositories have its digest.
//   - matchTag: the mirror serves its repository and tag, listed without a
//     digest or, for a pull by tag, with one.
//   - matchDigestNotTag: it was pulled by a tag the mirror does not serve,
//     from a repository the list names with a digest. It is not covered.
//   - matchNone: no listed image covers it.
type match int

const (
	matchNone match = iota
	matchDigestNotTag
	matchTag
	matchOtherRepository
	matchExact
)

// covers returns how the listed images cover ref, a running image its
// container pulled by digest when byDigest is set, and ref normalized. It
// returns an ErrCodeInvalidRequest error when ref is not an image reference.
func (k imageKeys) covers(ref string, byDigest bool) (match, string, error) {
	normalized, name, tag, digest, err := refKeys(ref)
	if err != nil {
		return matchNone, "", err
	}
	switch {
	case byDigest && k.repoDigests.Has(name+"@"+digest):
		return matchExact, normalized, nil
	case byDigest && k.digests.Has(digest):
		return matchOtherRepository, normalized, nil
	case tag != "" && (k.tags.Has(tag) || !byDigest && k.digestTags.Has(tag)):
		return matchTag, normalized, nil
	case !byDigest && k.digestRepos.Has(name):
		return matchDigestNotTag, normalized, nil
	}
	return matchNone, normalized, nil
}

// mirrorKeys returns the keys of the images in data, an `aicr mirror list`
// document, and its components whose discovery warned. servesTaggedDigests
// reports whether the mirror tool also serves the tag of an image listed with
// a digest. It returns an ErrCodeInvalidRequest error when data does not
// parse, holds more than one document, lists no images, or lists an invalid
// image reference.
func mirrorKeys(data []byte, servesTaggedDigests bool) (imageKeys, []mirror.ComponentImages, error) {
	var list mirror.MirrorList
	keys := imageKeys{tags: sets.New[string](), digestTags: sets.New[string](), repoDigests: sets.New[string](),
		digests: sets.New[string](), digestRepos: sets.New[string]()}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&list); err != nil {
		return keys, nil, errors.Wrap(errors.ErrCodeInvalidRequest, "parse mirror list", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !stderrors.Is(err, io.EOF) {
		return keys, nil, errors.New(errors.ErrCodeInvalidRequest,
			"mirror list holds more than one document. Export it with --format yaml or json")
	}
	if len(list.Images) == 0 {
		return keys, nil, errors.New(errors.ErrCodeInvalidRequest, "mirror list has no images")
	}
	var warned []mirror.ComponentImages
	for _, c := range list.Components {
		if len(c.Warnings) > 0 {
			warned = append(warned, c)
		}
	}
	for _, ref := range list.Images {
		_, name, tag, digest, err := refKeys(ref)
		if err != nil {
			return keys, nil, errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf("mirror list image %q", ref), err)
		}
		if digest == "" {
			keys.tags.Insert(tag)
		} else {
			if servesTaggedDigests && tag != "" {
				keys.digestTags.Insert(tag)
			}
			keys.repoDigests.Insert(name + "@" + digest)
			keys.digests.Insert(digest)
			keys.digestRepos.Insert(name)
		}
	}
	return keys, warned, nil
}

// refKeys returns ref normalized, its repository, its repository:tag and its
// digest. tag is "" when ref has only a digest, and digest is "" when ref has
// none. A reference with neither gets the latest tag, as a container runtime
// does. It returns an ErrCodeInvalidRequest error when ref is not an image
// reference.
func refKeys(ref string) (normalized, name, tag, digest string, err error) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", "", "", "", errors.Wrap(errors.ErrCodeInvalidRequest, "parse image reference", err)
	}
	named = reference.TagNameOnly(named)
	if t, ok := named.(reference.Tagged); ok {
		tag = named.Name() + ":" + t.Tag()
	}
	if d, ok := named.(reference.Digested); ok {
		digest = d.Digest().String()
	}
	return named.String(), named.Name(), tag, digest, nil
}

// runningImage is the image one pod container runs.
type runningImage struct {
	ref         string // requested reference
	digest      string // the requested digest, or else the runtime digest when one is usable
	container   string // namespace/pod/name
	byDigest    bool   // the requested reference has a digest
	reason      string // why the digest a container pulled by tag ran is unknown, or ""
	statusImage string // a running container's status image, when its status reports another image
	imageID     string // that status's imageID
}

// runningImages returns the image of every regular, init and ephemeral
// container in data, a `kubectl get pods -o json` list. It returns an
// ErrCodeInvalidRequest error when data is not a list of pods.
func runningImages(data []byte) ([]runningImage, error) {
	var list struct {
		Items []corev1.Pod `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "parse JSON", err)
	}
	if list.Items == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"not a list of pods. Export one with kubectl get pods -o json")
	}
	var images []runningImage
	for i := range list.Items {
		p := &list.Items[i]
		if p.Kind != "Pod" {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("item %d is a %q, not a Pod", i, p.Kind))
		}
		prefix := p.Namespace + "/" + p.Name + "/"
		images = appendContainers(images, prefix, p.Spec.Containers, p.Status.ContainerStatuses)
		images = appendContainers(images, prefix, p.Spec.InitContainers, p.Status.InitContainerStatuses)
		ephemeral := make([]corev1.Container, 0, len(p.Spec.EphemeralContainers))
		for _, c := range p.Spec.EphemeralContainers {
			ephemeral = append(ephemeral, corev1.Container{Name: c.Name, Image: c.Image})
		}
		images = appendContainers(images, prefix, ephemeral, p.Status.EphemeralContainerStatuses)
	}
	return images, nil
}

// appendContainers appends to images the running image of each container in
// cs, matched by name to its status in statuses.
func appendContainers(images []runningImage, prefix string, cs []corev1.Container,
	statuses []corev1.ContainerStatus) []runningImage {

	byName := make(map[string][]corev1.ContainerStatus, len(statuses))
	for _, s := range statuses {
		byName[s.Name] = append(byName[s.Name], s)
	}
	for _, c := range cs {
		r := runningImage{ref: c.Image, container: prefix + c.Name, byDigest: pinned(c.Image)}
		digest := ""
		switch s := byName[c.Name]; {
		case len(s) == 0:
			r.reason = "no container status"
		case len(s) > 1:
			r.reason = "more than one container status"
		case s[0].ImageID == "":
			r.reason = "no imageID in its status"
		// A status naming another image describes either the container
		// before an in-place image change or, with containerd, another tag
		// of the same image. A stopped container's digest is dropped, and a
		// running one's is kept and logged. A running container pinned by
		// digest whose status reports another digest is logged too, and its
		// pinned digest is compared.
		case s[0].State.Running == nil && !describes(s[0].Image, c.Image):
			r.reason = fmt.Sprintf("the container is not running and its status describes image %q, "+
				"which may be an earlier container's", s[0].Image)
		default:
			if digest = runtimeDigest(s[0].ImageID); digest == "" {
				r.reason = fmt.Sprintf("imageID %q is not a repository digest", s[0].ImageID)
			}
			if s[0].State.Running != nil &&
				(!describes(s[0].Image, c.Image) || r.byDigest && digest != "" && digest != refDigest(c.Image)) {

				r.statusImage, r.imageID = s[0].Image, s[0].ImageID
			}
		}
		// A container pinned by digest ran that digest, so no runtime digest
		// is missing.
		if r.byDigest {
			r.reason = ""
		}
		r.digest = cmp.Or(refDigest(c.Image), digest)
		images = append(images, r)
	}
	return images
}

// observedPin returns the requested reference of r with the digest its
// running status reports, when r is pinned by digest and that digest is
// another one, and "" otherwise. appendContainers sets imageID on a pinned
// container only for a usable runtime digest other than its pin.
func observedPin(r runningImage) string {
	if !r.byDigest || r.imageID == "" {
		return ""
	}
	requested, _, _ := strings.Cut(r.ref, "@")
	return requested + "@" + runtimeDigest(r.imageID)
}

// pinned reports whether requested is an image reference with a digest.
func pinned(requested string) bool {
	return refDigest(requested) != ""
}

// refDigest returns the digest of ref, or "" when ref has none or is not an
// image reference.
func refDigest(ref string) string {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return ""
	}
	if d, ok := named.(reference.Digested); ok {
		return d.Digest().String()
	}
	return ""
}

// describes reports whether a status naming statusImage can describe a
// container started from requested. It always can when requested has a
// digest, since that digest wins over the runtime one.
func describes(statusImage, requested string) bool {
	if pinned(requested) {
		return true
	}
	spec, err := reference.ParseNormalizedNamed(requested)
	if err != nil {
		return false
	}
	status, err := reference.ParseNormalizedNamed(statusImage)
	if err != nil {
		return false
	}
	return reference.TagNameOnly(status).String() == reference.TagNameOnly(spec).String()
}

// runtimeDigest returns the digest of imageID when it is a repository@digest,
// optionally behind a runtime scheme, and "" otherwise, such as for a bare
// image ID.
func runtimeDigest(imageID string) string {
	value := imageID
	if scheme, rest, ok := strings.Cut(imageID, "://"); ok {
		if !slices.Contains(runtimeIDSchemes, scheme) {
			return ""
		}
		value = rest
	}
	return refDigest(value)
}
