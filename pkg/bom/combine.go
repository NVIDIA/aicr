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

package bom

import (
	"cmp"
	stderrors "errors"
	"fmt"
	"path"
	"slices"

	"k8s.io/apimachinery/pkg/util/sets"

	"aicr.run/pkg/errors"
)

// OperatorState says how an operator block compares with the operator a render
// deploys. Its values are:
//   - OperatorDeclared. The block names the build the container runs, so its
//     launched images are what that operator launches.
//   - OperatorOtherBuild. The container runs a build that no block of the
//     entries that apply names, so what that operator launches is not known.
//     Any launched images are those of the build the block names.
//   - OperatorNotRendered. The render has no image for the container, or there
//     is no render. The launched images are kept, so the list may name extras.
//     A user's block still replaces AICR's block of the same build.
type OperatorState string

const (
	OperatorDeclared    OperatorState = "declared"
	OperatorOtherBuild  OperatorState = "other-build"
	OperatorNotRendered OperatorState = "not-rendered"
)

// CombinedOperator is an operator block that CombineDeclaredImages returns,
// with the operator the render deploys. Image is empty and Launched is nil for
// a container that only entries of AICR's file that do not apply name.
type CombinedOperator struct {
	DeclaredOperator
	// Deployed holds the images of Container in the render that the block
	// applies to or, for OperatorOtherBuild, that no block names. They are
	// sorted and as the render writes them.
	Deployed []string
	// FromUser reports whether the block is from the user's file.
	FromUser bool
	State    OperatorState
}

// CombinedImages holds the declared images of one deployed component.
type CombinedImages struct {
	// Launched holds the launched images that are listed under no operator.
	Launched []DeclaredImage
	// Operators holds the operator blocks that apply, those whose container is
	// not in the render, and those that name no image of a container that runs
	// one no block names. Of the last kind, a user's block is left out when
	// AICR has a block for the container.
	Operators []CombinedOperator
	// Rendered holds the images the chart renders by tag.
	Rendered []PinnableImage
}

// CombineDeclaredImages returns the images that base, AICR's images.yaml of a
// component, and user, the user's own, declare for c. Either may be nil. Both
// must come from ParseDeclaredImages and are not checked again. rc indexes the
// render of c's chart, made before any digest pin is written, and is nil when
// there is none.
//
// For a TypeHelm component, the charts entries that ChartFor selects in the
// two files combine as follows:
//   - A user file with a launched list on any entry replaces AICR's launched
//     images whole, operators included.
//   - Otherwise AICR's launched list applies, and operator blocks are chosen by
//     container. For each image the render runs in it, the user's blocks for
//     that build apply, and AICR's only when the user has none.
//     NormalizedImageRef.SameBuild compares the builds.
//   - When the user's entry has operators and ChartFor selects none of AICR's,
//     the result also has an OperatorOtherBuild for each container of the
//     render that another of AICR's entries for the chart names and the user's
//     does not. Without a render it has none.
//   - A rendered item of the user replaces AICR's item with the same image and
//     enabledBy, whichever form the user's file has. AICR has no items when
//     ChartFor selects none of its entries.
//
// For any other component it returns what LaunchedFor returns for user, or for
// base when user is nil.
//
// It returns an ErrCodeInvalidRequest error when:
//   - ChartFor finds no entry of user, or returns an error for base, and that
//     file decides the launched images, with the combined Rendered. The file is
//     user when it has a launched list or base is nil, and base when user lists
//     no operators for c.
//   - user lists operators for c, and ChartFor selects no entry of base while
//     one for the chart has a launched list, with the full result
//   - several entries of user match c, or user has entries but none for charts,
//     with an empty result
//   - the render runs an invalid image reference in a container a block names,
//     with the combined Rendered
//   - LaunchedFor returns an error, with the images that come with it
func CombineDeclaredImages(base, user *DeclaredImages, c DeployedComponent,
	rc *RenderedContainers) (CombinedImages, error) {

	d := cmp.Or(user, base)
	if d == nil {
		return CombinedImages{}, nil
	}
	if c.Type != TypeHelm {
		launched, err := d.LaunchedFor(c)
		return CombinedImages{Launched: launched}, err
	}
	if rc == nil {
		rc = &RenderedContainers{}
	}
	baseEntry, baseErr := chartEntry(base, c)
	userEntry, userErr := chartEntry(user, c)
	if _, missing := stderrors.AsType[noChartEntryError](userErr); userErr != nil && !missing {
		return CombinedImages{}, userErr
	}
	out := CombinedImages{Rendered: combineRendered(baseEntry.Rendered, userEntry.Rendered)}
	isFlat := func(e DeclaredChart) bool { return e.Launched != nil }
	switch {
	case user != nil && slices.ContainsFunc(user.Charts, isFlat):
		out.Launched = userEntry.Launched
		return out, userErr
	case len(userEntry.Operators) > 0:
		// What a missing AICR entry leaves unknown is reported below.
	case base == nil:
		return out, userErr
	case baseErr != nil:
		return out, baseErr
	}
	operators, err := combineOperators(d.Component, baseEntry.Operators, userEntry.Operators, rc)
	if err != nil {
		return out, err
	}
	if baseErr == nil {
		out.Launched, out.Operators = baseEntry.Launched, operators
		return out, nil
	}
	ofChart := slices.DeleteFunc(slices.Clone(base.Charts), func(e DeclaredChart) bool {
		return path.Base(e.Chart) != path.Base(c.Chart)
	})
	unlisted, err := unlistedOperators(d.Component, ofChart, userEntry.Operators, rc)
	if err != nil {
		return out, err
	}
	out.Operators = slices.Concat(operators, unlisted)
	// A launched list names no container to report.
	if slices.ContainsFunc(ofChart, isFlat) {
		return out, errors.Wrap(errors.ErrCodeInvalidRequest,
			"AICR's launched list does not apply, and only a user's launched list replaces it", baseErr)
	}
	return out, nil
}

// noChartEntryError reports a deployed chart that no charts entry is for.
type noChartEntryError string

func (e noChartEntryError) Error() string { return string(e) }

// chartEntry returns the charts entry ChartFor selects in d for c, or an empty
// entry when d is nil.
func chartEntry(d *DeclaredImages, c DeployedComponent) (DeclaredChart, error) {
	if d == nil {
		return DeclaredChart{}, nil
	}
	entry, err := d.ChartFor(c.Repository, c.Chart, c.Version)
	if err != nil {
		return DeclaredChart{}, err
	}
	return *entry, nil
}

// combineOperators returns the results for the blocks of base and user, by
// container in file order, those of base first. component is for errors.
func combineOperators(component string, base, user []DeclaredOperator,
	rc *RenderedContainers) ([]CombinedOperator, error) {

	var out []CombinedOperator
	seen := sets.New[string]()
	for _, op := range slices.Concat(base, user) {
		if seen.Has(op.Container) {
			continue
		}
		seen.Insert(op.Container)
		deployed, err := deployedImages(component, op.Container, rc)
		if err != nil {
			return nil, err
		}
		other := func(o DeclaredOperator) bool { return o.Container != op.Container }
		out = append(out, pickBlocks(slices.DeleteFunc(slices.Clone(base), other),
			slices.DeleteFunc(slices.Clone(user), other), deployed)...)
	}
	return out, nil
}

// deployedImages returns the images rc has for container, or an
// ErrCodeInvalidRequest error when one is not a valid reference. component is
// for errors.
func deployedImages(component, container string, rc *RenderedContainers) ([]string, error) {
	images := rc.Images(container)
	for _, image := range images {
		if _, err := ParseNormalizedImageRef(image); err != nil {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("declared images of component %q: operator container %q runs image %q",
					component, container, image), stderrors.Unwrap(err))
		}
	}
	return images, nil
}

// pickBlocks returns the results for base and user, the blocks of one
// container, which runs the images in deployed.
func pickBlocks(base, user []DeclaredOperator, deployed []string) []CombinedOperator {
	blocks := slices.Concat(base, user)
	byUser, unnamed := sets.New[string](), sets.New(deployed...)
	for _, b := range user {
		byUser.Insert(imagesOfBuild(b, deployed)...)
	}
	for _, b := range blocks {
		unnamed.Delete(imagesOfBuild(b, deployed)...)
	}
	out := make([]CombinedOperator, 0, len(blocks))
	for n, b := range blocks {
		fromUser := n >= len(base)
		named := imagesOfBuild(b, deployed)
		applies := named
		if !fromUser {
			applies = slices.DeleteFunc(slices.Clone(named), byUser.Has)
		}
		op := CombinedOperator{DeclaredOperator: b, Deployed: applies, FromUser: fromUser, State: OperatorDeclared}
		switch {
		case len(applies) > 0:
		case len(deployed) == 0:
			// With no deployed build to choose by, a user's block still
			// stands for AICR's block of the same build.
			if !fromUser && slices.ContainsFunc(user, func(u DeclaredOperator) bool { return sameBuild(u.Image, b.Image) }) {
				continue
			}
			op.State = OperatorNotRendered
		case len(named) == 0 && len(unnamed) > 0 && (!fromUser || len(base) == 0):
			op.State, op.Deployed = OperatorOtherBuild, sets.List(unnamed)
		default:
			continue
		}
		out = append(out, op)
	}
	return out
}

// imagesOfBuild returns the images in deployed that are the build b names.
func imagesOfBuild(b DeclaredOperator, deployed []string) []string {
	return slices.DeleteFunc(slices.Clone(deployed), func(image string) bool { return !sameBuild(b.Image, image) })
}

// sameBuild is NormalizedImageRef.SameBuild for two valid references.
func sameBuild(a, b string) bool {
	refA, _ := ParseNormalizedImageRef(a)
	refB, _ := ParseNormalizedImageRef(b)
	return refA.SameBuild(refB)
}

// unlistedOperators returns an OperatorOtherBuild for each container rc has an
// image for that an entry of base names and no block of user does. component
// is for errors.
func unlistedOperators(component string, base []DeclaredChart, user []DeclaredOperator,
	rc *RenderedContainers) ([]CombinedOperator, error) {

	seen := sets.New[string]()
	for _, op := range user {
		seen.Insert(op.Container)
	}
	var out []CombinedOperator
	for _, entry := range base {
		for _, op := range entry.Operators {
			deployed, err := deployedImages(component, op.Container, rc)
			if err != nil {
				return nil, err
			}
			if len(deployed) == 0 || seen.Has(op.Container) {
				continue
			}
			seen.Insert(op.Container)
			out = append(out, CombinedOperator{DeclaredOperator: DeclaredOperator{Container: op.Container},
				Deployed: deployed, State: OperatorOtherBuild})
		}
	}
	return out, nil
}

// combineRendered returns the items of base that user has none for, by image
// and enabledBy, followed by those of user.
func combineRendered(base, user []RenderedImage) []PinnableImage {
	key := func(i RenderedImage) itemKey {
		image, _ := validRenderedRef(i.Image) // the parser accepted it
		return newItemKey(image, i.EnabledBy)
	}
	replaced := sets.New[itemKey]()
	for _, i := range user {
		replaced.Insert(key(i))
	}
	kept := slices.DeleteFunc(slices.Clone(base), func(i RenderedImage) bool { return replaced.Has(key(i)) })
	out := make([]PinnableImage, 0, len(kept)+len(user))
	for _, i := range slices.Concat(kept, user) {
		out = append(out, i.PinnableImage())
	}
	return out
}
