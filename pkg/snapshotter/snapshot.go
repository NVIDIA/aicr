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

package snapshotter

import (
	"context"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"aicr.run/pkg/collector"
	"aicr.run/pkg/collector/k8s"
	"aicr.run/pkg/collector/topology"
	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/fingerprint"
	"aicr.run/pkg/header"
	"aicr.run/pkg/measurement"
	"aicr.run/pkg/recipe/oskind"
	"aicr.run/pkg/serializer"
)

// NodeSnapshotter collects system configuration measurements from the current node.
// It coordinates multiple collectors in parallel to gather data about Kubernetes,
// GPU hardware, OS configuration, and systemd services, then serializes the results.
// If AgentConfig is provided with Enabled=true, it deploys a Kubernetes Job instead.
type NodeSnapshotter struct {
	// Version is the snapshotter version.
	Version string

	// Factory is the collector factory to use. If nil, the default factory is used.
	Factory collector.Factory

	// Serializer is the serializer to use for output. If nil, a default stdout JSON serializer is used.
	Serializer serializer.Serializer

	// AgentConfig contains configuration for agent deployment mode. If nil or Enabled=false, runs locally.
	AgentConfig *AgentConfig

	// RequireGPU when true causes the snapshot to fail if no GPU is detected.
	RequireGPU bool

	// AKSGPUPoolsPath, when set, points at an operator-supplied
	// `az aks nodepool list -o json` dump. Local mode projects it into
	// the K8s measurement's aks-gpu-pools subtype up front (fail-loud —
	// explicit operator input never rides the collectSafe degrade-to-
	// warning policy). Agent Job mode carries the equivalent field on
	// AgentConfig and merges controller-side after retrieval.
	AKSGPUPoolsPath string

	// OKEAddonsPath, when set, points at an operator-supplied
	// `oci ce cluster list-addons --cluster-id <cluster-ocid> --all --output json` dump. Same
	// contract as AKSGPUPoolsPath: projected fail-loud into the K8s
	// measurement's oke-addons subtype before any collector runs.
	OKEAddonsPath string

	// GKEGPUPoolsPath, when set, points at an operator-supplied
	// `gcloud container node-pools list --cluster <cluster>
	// --format=json` dump, projected fail-loud into the K8s measurement's
	// gke-gpu-pools subtype before any collector runs.
	GKEGPUPoolsPath string
}

// Measure collects configuration measurements and serializes the snapshot.
// When AgentConfig is set, it deploys a Kubernetes Job to capture the snapshot
// on a GPU node. Otherwise, it runs collectors locally in parallel.
// Individual collector failures are logged and skipped — the snapshot
// contains all measurements that could be successfully collected. The network
// collector, by failing or by reporting no topology, fails the snapshot only
// when AICR_REQUIRE_NETWORK_TOPOLOGY is set.
func (n *NodeSnapshotter) Measure(ctx context.Context) error {
	if n.AgentConfig != nil {
		return n.measureWithAgent(ctx)
	}

	// Local measurement mode (used in tests and in-cluster execution)
	return n.measure(ctx)
}

// parseMaxNodesPerEntryEnv reads the AICR_MAX_NODES_PER_ENTRY env var set by the agent Job.
// Returns 0 (no limit) when unset or invalid.
func parseMaxNodesPerEntryEnv() int {
	val := os.Getenv("AICR_MAX_NODES_PER_ENTRY")
	if val == "" {
		return 0
	}
	n, err := strconv.Atoi(val)
	if err != nil {
		slog.Warn("invalid AICR_MAX_NODES_PER_ENTRY value, using 0", slog.String("value", val))
		return 0
	}
	return n
}

// parseOSEnv reads the AICR_OS env var set by the agent Job, normalizes
// it (lowercase, trimmed), and validates it against the supported OS
// values in pkg/recipe/oskind. Returns the empty string when unset OR
// when set to an unrecognized value (with a warning logged in the latter
// case). Defense-in-depth — the controller-side CLI already validates,
// but a silent fallback to the systemd default would be hard to debug if
// AICR_OS ever leaked in via another path.
func parseOSEnv() string {
	val := strings.ToLower(strings.TrimSpace(os.Getenv("AICR_OS")))
	if val == "" {
		return ""
	}
	if !oskind.IsKnown(val) {
		slog.Warn("invalid AICR_OS value, ignoring (preserving default backend)",
			slog.String("value", val))
		return ""
	}
	return val
}

// parseClusterConfigPathEnv reads AICR_CLUSTER_CONFIG_PATH, set by the
// agent Job when --cluster-config was supplied at the CLI. Empty when
// unset; the network collector treats an empty path as "file mode
// disabled."
func parseClusterConfigPathEnv() string {
	return strings.TrimSpace(os.Getenv("AICR_CLUSTER_CONFIG_PATH"))
}

// parseDiscoverNetworkEnv reads AICR_DISCOVER_NETWORK. Returns true only
// when the env var parses cleanly as a positive boolean — silent fallback
// to false on garbage to avoid accidentally turning on live discovery from
// a malformed config.
func parseDiscoverNetworkEnv() bool {
	val := strings.TrimSpace(os.Getenv("AICR_DISCOVER_NETWORK"))
	if val == "" {
		return false
	}
	b, err := strconv.ParseBool(val)
	if err != nil {
		slog.Warn("invalid AICR_DISCOVER_NETWORK value, ignoring",
			slog.String("value", val))
		return false
	}
	return b
}

// requireNetworkTopologyEnv is set on the agent Job of a run that asked for
// the nic-configuration-daemon bootstrap, whether or not it installed one. It
// makes a network collector failure fail the snapshot.
const requireNetworkTopologyEnv = "AICR_REQUIRE_NETWORK_TOPOLOGY"

func parseRequireNetworkTopologyEnv() bool {
	val := strings.TrimSpace(os.Getenv(requireNetworkTopologyEnv))
	if val == "" {
		return false
	}
	b, err := strconv.ParseBool(val)
	if err != nil {
		slog.Warn("invalid "+requireNetworkTopologyEnv+" value, ignoring",
			slog.String("value", val))
		return false
	}
	return b
}

// networkTopologySkipNotice announces that a failed network collector will
// fail the snapshot. Until then the snapshot is written without the
// NetworkTopology measurement.
var networkTopologySkipNotice = deprecation.Notice{
	Subject:     "writing a snapshot without NetworkTopology when --discover-network or --cluster-config fails",
	RemovedIn:   "v2.0.0",
	Replacement: "a Ready nic-configuration-daemon (--bootstrap-nic-daemon installs one) or a readable --cluster-config file, or neither flag when the nodes have no east-west NIC group",
	Anchor:      "snapshots-written-without-networktopology-when-network-discovery-fails",
}

// warnDeprecated is a seam for tests, which the process-wide recorder's
// once-per-subject rule would otherwise make order dependent.
var warnDeprecated = deprecation.Warn

// measure collects configuration measurements from the current node.
func (n *NodeSnapshotter) measure(ctx context.Context) error {
	// The pool projection is explicit operator input: project it before
	// any collector runs so a bad file fails the snapshot immediately —
	// it must never ride the collectSafe degrade-to-warning policy below
	// and masquerade as a snapshot whose reading is merely unavailable.
	var projections []measurement.Subtype
	if n.AKSGPUPoolsPath != "" {
		subtype, err := k8s.ProjectAKSGPUPools(ctx, n.AKSGPUPoolsPath)
		if err != nil {
			return err
		}
		projections = append(projections, subtype)
	}
	if n.OKEAddonsPath != "" {
		subtype, err := k8s.ProjectOKEAddons(ctx, n.OKEAddonsPath)
		if err != nil {
			return err
		}
		projections = append(projections, subtype)
	}
	if n.GKEGPUPoolsPath != "" {
		subtype, err := k8s.ProjectGKEGPUPools(ctx, n.GKEGPUPoolsPath)
		if err != nil {
			return err
		}
		projections = append(projections, subtype)
	}

	if n.Factory == nil {
		var opts []collector.Option
		if maxNodes := parseMaxNodesPerEntryEnv(); maxNodes > 0 {
			opts = append(opts, collector.WithMaxNodesPerEntry(maxNodes))
		}
		if osVal := parseOSEnv(); osVal != "" {
			opts = append(opts, collector.WithOS(osVal))
		}
		if ccPath := parseClusterConfigPathEnv(); ccPath != "" {
			opts = append(opts, collector.WithClusterConfigPath(ccPath))
		}
		if parseDiscoverNetworkEnv() {
			opts = append(opts, collector.WithDiscoverNetwork(true))
		}
		// In agent mode the in-cluster config is auto-resolved by l8k's
		// kubeclient.New (kubeconfigPath == "" → InClusterConfig). In
		// local mode (AICR_AGENT_MODE=false) we honor KUBECONFIG from
		// the environment, which l8k.kubeclient.New also picks up. No
		// explicit WithKubeconfigPath in this path.
		n.Factory = collector.NewDefaultFactory(opts...)
	}

	slog.Debug("starting node snapshot")

	// Track overall snapshot collection duration
	start := time.Now()
	defer func() {
		snapshotCollectionDuration.Observe(time.Since(start).Seconds())
	}()

	// Initialize snapshot structure
	snap := NewSnapshot()
	snap.Measurements = make([]*measurement.Measurement, 0, 6)

	// Collect metadata (synchronous — needed before parallel collectors)
	metadataStart := time.Now()
	nodeName := k8s.GetNodeName()
	snap.Init(header.KindSnapshot, FullAPIVersion, n.Version)
	snap.Metadata["source-node"] = nodeName
	snapshotCollectorDuration.WithLabelValues("metadata").Observe(time.Since(metadataStart).Seconds())
	slog.Debug("obtained node metadata", slog.String("name", nodeName), slog.String("version", n.Version))

	if err := n.runCollectors(ctx, snap); err != nil {
		return err
	}

	for _, projection := range projections {
		attachProviderProjection(snap, projection)
	}

	// Enforce GPU requirement if requested
	if n.RequireGPU {
		if err := verifyGPUCollected(snap); err != nil {
			return err
		}
	}

	// Derive cluster fingerprint from the assembled measurements.
	// Populated after all collectors finish so missing signals
	// surface as zero-value dimensions rather than partial state.
	snap.Fingerprint = fingerprint.FromMeasurements(snap.Measurements)

	snapshotCollectionTotal.WithLabelValues("success").Inc()
	snapshotMeasurementCount.Set(float64(len(snap.Measurements)))

	slog.Debug("snapshot collection complete", slog.Int("total_configs", len(snap.Measurements)))

	// Serialize output
	if n.Serializer == nil {
		n.Serializer = serializer.NewStdoutWriter(serializer.FormatJSON)
	}

	if err := n.Serializer.Serialize(ctx, snap); err != nil {
		slog.Error("failed to serialize", slog.String("error", err.Error()))
		return errors.Wrap(errors.ErrCodeInternal, "failed to serialize snapshot", err)
	}

	return nil
}

// runCollectors runs every collector in parallel and appends their
// measurements to snap.
func (n *NodeSnapshotter) runCollectors(ctx context.Context, snap *Snapshot) error {
	var mu sync.Mutex

	// collect runs a named collector and appends its measurement. A nil
	// measurement means the collector is inactive (e.g. the network collector
	// when neither --cluster-config nor --discover-network was supplied) and
	// is not appended: a nil entry would fail the nil-guards in fingerprint
	// and validator code.
	collect := func(ctx context.Context, name string, c collector.Collector) error {
		collectorStart := time.Now()
		defer func() {
			snapshotCollectorDuration.WithLabelValues(name).Observe(time.Since(collectorStart).Seconds())
		}()

		m, err := c.Collect(ctx)
		if err != nil {
			return err
		}
		slog.Info("collector completed",
			slog.String("collector", name),
			slog.Duration("duration", time.Since(collectorStart)))
		if m == nil {
			slog.Debug("collector returned nil measurement - inactive, skipping",
				slog.String("collector", name))
			return nil
		}

		mu.Lock()
		defer mu.Unlock()
		snap.Measurements = append(snap.Measurements, m)
		return nil
	}

	// collectSafe logs a collector failure and carries on without its
	// measurement. It takes ctx as a parameter so the errgroup-derived
	// context is honored when a required collector cancels the group.
	collectSafe := func(ctx context.Context, name string, c collector.Collector) func() error {
		return func() error {
			if err := collect(ctx, name, c); err != nil {
				slog.Warn("failed to collect "+name+" - skipping",
					slog.String("collector", name),
					slog.String("error", err.Error()))
			}
			return nil
		}
	}

	// collectNetwork runs the network collector, which is inactive unless
	// --cluster-config or --discover-network asked for it. Its failure, or
	// its reporting no topology, fails the snapshot only when
	// requireNetworkTopologyEnv is set; otherwise either one warns.
	collectNetwork := func(ctx context.Context, c collector.Collector) func() error {
		const name = "network"
		if parseRequireNetworkTopologyEnv() {
			return func() error { return collect(ctx, name, requiredTopology{c}) }
		}
		return func() error {
			observed := &observedTopology{Collector: c}
			err := collect(ctx, name, observed)
			switch {
			case err != nil:
				slog.Warn("failed to collect "+name+" - skipping",
					slog.String("collector", name),
					slog.String("error", err.Error()))
				warnDeprecated(networkTopologySkipNotice)
			case observed.none && isActive(c):
				slog.Warn("network collector found no east-west NIC group - skipping",
					slog.String("collector", name))
				warnDeprecated(networkTopologySkipNotice)
			}
			return nil
		}
	}

	g, gctx := errgroup.WithContext(ctx)
	g.Go(collectSafe(gctx, "k8s", n.Factory.CreateKubernetesCollector()))
	g.Go(collectSafe(gctx, "systemd", n.Factory.CreateSystemDCollector()))
	g.Go(collectSafe(gctx, "os", n.Factory.CreateOSCollector()))
	g.Go(collectSafe(gctx, "gpu", n.Factory.CreateGPUCollector()))
	g.Go(collectSafe(gctx, "topology", n.Factory.CreateNodeTopologyCollector()))
	g.Go(collectNetwork(gctx, n.Factory.CreateNetworkCollector()))

	return g.Wait()
}

// requiredTopology turns the network collector's "nothing to emit" into an
// error, for a run that set requireNetworkTopologyEnv.
type requiredTopology struct{ collector.Collector }

func (r requiredTopology) Collect(ctx context.Context) (*measurement.Measurement, error) {
	m, err := r.Collector.Collect(ctx)
	if err == nil && m == nil {
		return nil, errors.New(errors.ErrCodeNotFound,
			"network topology is required ("+requireNetworkTopologyEnv+") but the network collector reported none: "+
				"discovery found no east-west NIC group on the selected nodes")
	}
	return m, err
}

// observedTopology records whether the network collector returned nothing.
type observedTopology struct {
	collector.Collector
	none bool
}

func (o *observedTopology) Collect(ctx context.Context) (*measurement.Measurement, error) {
	m, err := o.Collector.Collect(ctx)
	o.none = err == nil && m == nil
	return m, err
}

// isActive reports whether c was configured to collect. A collector with no
// Active method cannot be configured off.
func isActive(c collector.Collector) bool {
	a, ok := c.(interface{ Active() bool })
	return !ok || a.Active()
}

// hasGPUData returns true when snap contains a GPU measurement with gpu-count > 0.
// Uses st.GetInt64 which handles int, int64, and float64 (YAML/JSON round-trips
// deliver integers as float64).
func hasGPUData(snap *Snapshot) bool {
	for _, m := range snap.Measurements {
		if m == nil || m.Type != measurement.TypeGPU {
			continue
		}
		for i := range m.Subtypes {
			count, err := m.Subtypes[i].GetInt64(measurement.KeyGPUCount)
			if err == nil && count > 0 {
				return true
			}
		}
	}
	return false
}

// verifyGPUCollected checks that the snapshot contains a GPU measurement with
// gpu-count > 0. Returns an error if no GPU was detected.
func verifyGPUCollected(snap *Snapshot) error {
	if hasGPUData(snap) {
		return nil
	}
	return errors.New(errors.ErrCodeNotFound,
		"--require-gpu was set but no GPU was detected (NFD PCI enumeration found no NVIDIA GPU or failed)")
}

// hasGPUNodesInTopology returns true when any topology label key starts with
// gpuNodeLabelPrefix (covers both gpu.present and gpu.product NFD labels).
//
// The test is against the label's true key: the folded encoding synthesizes
// "nvidia.com/gpu.true" from a multi-valued label named exactly
// "nvidia.com/gpu", which satisfies the prefix with no NFD label present.
func hasGPUNodesInTopology(snap *Snapshot) bool {
	for _, m := range snap.Measurements {
		if m == nil || m.Type != measurement.TypeNodeTopology {
			continue
		}
		readings, err := topology.LabelReadings(m.GetSubtype("label"))
		if err != nil {
			// Advisory hint only — degrade quietly rather than fail an
			// otherwise complete snapshot.
			slog.Debug("skipping GPU placement detection: topology label readings could not be decoded",
				slog.String("error", err.Error()))
			continue
		}
		for _, r := range readings {
			if strings.HasPrefix(r.Key, gpuNodeLabelPrefix) {
				return true
			}
		}
	}
	return false
}

// detectGPUPlacementMismatch returns true when the snapshot has no GPU data
// but the cluster topology shows GPU-capable nodes via NFD labels.
// This indicates the agent Job likely ran on a non-GPU node.
func detectGPUPlacementMismatch(snap *Snapshot) bool {
	return !hasGPUData(snap) && hasGPUNodesInTopology(snap)
}

// warnOnGPUPlacementMismatch emits a slog.Warn when detectGPUPlacementMismatch
// returns true, providing actionable remediation steps.
func warnOnGPUPlacementMismatch(snap *Snapshot) {
	if !detectGPUPlacementMismatch(snap) {
		return
	}
	slog.Warn("snapshot has no GPU data but cluster topology shows GPU-capable nodes — agent likely ran on a non-GPU node",
		slog.String("detection_note", "relies on nvidia.com/gpu.present/product labels (NFD); clusters without these labels are not detected"),
		slog.String("fix_1", "--node-selector nvidia.com/gpu.present=true (after GPU Operator/NFD)"),
		slog.String("fix_2", "--node-selector kubernetes.io/hostname=<gpu-node> (before GPU Operator)"),
		slog.String("fix_3", "--require-gpu (requests nvidia.com/gpu resource; needs Device Plugin)"),
		slog.String("fix_4", "--runtime-class nvidia plus --node-selector (the runtime class disables auto-targeting)"),
	)
}

// checkNetworkTopology handles, in the process that deployed the agent, a
// snapshot without the NetworkTopology measurement the run asked for. It
// repeats networkTopologySkipNotice, which is otherwise only in the agent's
// streamed logs. A run that asked for the nic-configuration-daemon bootstrap
// fails instead: a current agent fails the snapshot itself, so only an agent
// image that predates requireNetworkTopologyEnv returns one without it.
func checkNetworkTopology(config *AgentConfig, snap *Snapshot) error {
	if !config.DiscoverNetwork {
		return nil
	}
	for _, m := range snap.Measurements {
		if m != nil && m.Type == measurement.TypeNetworkTopology {
			return nil
		}
	}
	if config.BootstrapNICDaemon {
		return errors.New(errors.ErrCodeInternal,
			"the agent returned a snapshot with no NetworkTopology measurement on a --bootstrap-nic-daemon run: "+
				"network discovery failed or found no east-west NIC group, and the agent did not fail the snapshot, "+
				"which an agent image older than this CLI does because it ignores "+requireNetworkTopologyEnv)
	}
	slog.Warn("snapshot has no NetworkTopology measurement: network discovery failed in the agent or found no east-west NIC group")
	warnDeprecated(networkTopologySkipNotice)
	return nil
}

// attachProviderProjection merges an operator-supplied provider projection
// (aks-gpu-pools, oke-addons, gke-gpu-pools) into the snapshot's K8s measurement. The
// projection is explicit input, not cluster state, so a degraded
// collection (no K8s measurement at all) still carries it — a minimal K8s
// measurement is created if needed.
func attachProviderProjection(snap *Snapshot, subtype measurement.Subtype) {
	for _, m := range snap.Measurements {
		if m != nil && m.Type == measurement.TypeK8s {
			m.Subtypes = append(m.Subtypes, subtype)
			return
		}
	}
	snap.Measurements = append(snap.Measurements,
		measurement.NewMeasurement(measurement.TypeK8s).WithSubtype(subtype).Build())
}
