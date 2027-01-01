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

package derive

import (
	"context"
	"fmt"
	"path"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/bundler/bundleinfo"
	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/errors"
)

// Deployment is how a bundle deployed its recipe, read from the bundle's own
// files by ReadDeployment. Secondary-network derivation renders a manifest
// with it as the bundle's deployer rendered it, instead of comparing
// renderings under guessed values.
type Deployment struct {
	// Deployer is the deployer that built the bundle (bundle-info's
	// build.deployer).
	Deployer string
	// Components are the components the bundle deploys, from its releases.
	// The bundler leaves some recipe components out, such as
	// dra-node-labeler without DRA eviction, and their networks are not
	// deployed.
	Components map[string]bool
	// FluxCharts maps each local chart a Flux bundle builds from a
	// component's manifests (fluxdeployer.ManifestChartName) to the context
	// Flux renders it in. It is empty for every other deployer.
	FluxCharts map[string]FluxChart
}

// FluxChart is the context Flux renders one local manifest chart in: the
// chart's version, which its templates read as .Chart.Version, and the
// release namespace its objects default to. OCI reports a chart Flux pulls
// from an OCI artifact (the HelmRelease's chartRef names an
// ExternalArtifact), whose version helm-controller gives the artifact digest
// as build metadata.
type FluxChart struct {
	Version   string
	Namespace string
	OCI       bool
}

// externalArtifactKind is the chartRef kind of a HelmRelease whose chart
// Flux pulls from an OCI artifact.
const externalArtifactKind = "ExternalArtifact"

// deploys reports whether d deploys component; a nil d deploys every one.
func (d *Deployment) deploys(component string) bool {
	return d == nil || d.Components[component]
}

// isFlux reports whether d records a Flux bundle.
func (d *Deployment) isFlux() bool {
	return d != nil && d.Deployer == string(config.DeployerFlux)
}

const (
	fluxChartFile       = "Chart.yaml"
	fluxHelmReleaseFile = "helmrelease.yaml"
)

// fluxChartFields are the fields of a generated Chart.yaml ReadDeployment
// reads.
type fluxChartFields struct {
	Name    string `yaml:"name"`
	Version string `yaml:"version"`
}

// fluxHelmReleaseFields are the fields of a generated HelmRelease
// ReadDeployment reads. Flux installs into spec.targetNamespace, or into the
// HelmRelease's own namespace when that is empty.
type fluxHelmReleaseFields struct {
	Metadata struct {
		Namespace string `yaml:"namespace"`
	} `yaml:"metadata"`
	Spec struct {
		TargetNamespace string `yaml:"targetNamespace"`
		ChartRef        struct {
			Kind string `yaml:"kind"`
		} `yaml:"chartRef"`
	} `yaml:"spec"`
}

// ReadDeployment reads how the bundle at dir deployed its recipe. For a Flux
// bundle it reads, for every release built from a local chart, the chart's
// name and version from its Chart.yaml and its install namespace from its
// HelmRelease. A release with no Chart.yaml installs an upstream chart and
// is skipped.
//
// Errors:
//   - ErrCodeNotFound when dir has no bundle-info.yaml.
//   - ErrCodeInvalidRequest when a file is malformed, unsafe, over its size
//     limit, or names a chart other than its release.
//   - ErrCodeCanceled or ErrCodeTimeout when ctx ends.
func ReadDeployment(ctx context.Context, dir string) (*Deployment, error) {
	info, err := bundleinfo.Read(ctx, dir)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest,
			"failed to read the bundle's build record from "+dir)
	}
	d := &Deployment{Deployer: info.Build.Deployer, Components: map[string]bool{}}
	for _, release := range info.Layout.Releases {
		d.Components[release.Component] = true
	}
	if !d.isFlux() {
		return d, nil
	}
	d.FluxCharts = map[string]FluxChart{}
	for _, release := range info.Layout.Releases {
		if err := ctx.Err(); err != nil {
			return nil, errors.WrapCtxErr(err, errors.ErrCodeTimeout, "reading the bundle's Flux releases")
		}
		chart, built, err := ReadFluxChart(dir, release)
		if err != nil {
			return nil, err
		}
		if built {
			d.FluxCharts[release.Name] = chart
		}
	}
	return d, nil
}

// ReadFluxChart reads the context Flux renders release's chart in from the
// Flux bundle at dir, with ReadDeployment's errors. built is false for a
// release with no Chart.yaml, which installs an upstream chart.
func ReadFluxChart(dir string, release bundleinfo.Release) (chart FluxChart, built bool, err error) {
	chartPath := path.Join(release.Path, fluxChartFile)
	content, exists, err := bundleinfo.ReadFile(dir, chartPath)
	if err != nil {
		return FluxChart{}, false, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest, "failed to read "+chartPath)
	}
	if !exists {
		return FluxChart{}, false, nil
	}
	var fields fluxChartFields
	if err = yaml.Unmarshal(content, &fields); err != nil {
		return FluxChart{}, false, errors.Wrap(errors.ErrCodeInvalidRequest, "failed to parse "+chartPath, err)
	}
	if fields.Name != release.Name || fields.Version == "" {
		return FluxChart{}, false, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s names chart %q at version %q, want chart %q with a version: the bundle was not built by aicr bundle --deployer flux, or was edited",
			chartPath, fields.Name, fields.Version, release.Name))
	}
	manifestPath := release.Manifest
	if manifestPath == "" {
		manifestPath = path.Join(release.Path, fluxHelmReleaseFile)
	}
	content, exists, err = bundleinfo.ReadFile(dir, manifestPath)
	if err != nil {
		return FluxChart{}, false, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest, "failed to read "+manifestPath)
	}
	if !exists {
		return FluxChart{}, false, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("release %s has a chart but no %s", release.Name, manifestPath))
	}
	var hr fluxHelmReleaseFields
	if err = yaml.Unmarshal(content, &hr); err != nil {
		return FluxChart{}, false, errors.Wrap(errors.ErrCodeInvalidRequest, "failed to parse "+manifestPath, err)
	}
	namespace := hr.Spec.TargetNamespace
	if namespace == "" {
		namespace = hr.Metadata.Namespace
	}
	if namespace == "" {
		return FluxChart{}, false, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("%s names no namespace for release %s", manifestPath, release.Name))
	}
	return FluxChart{Version: fields.Version, Namespace: namespace,
		OCI: hr.Spec.ChartRef.Kind == externalArtifactKind}, true, nil
}
