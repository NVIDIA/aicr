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

package gpu

import (
	"context"
	"io"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"time"

	"aicr.run/pkg/defaults"
)

// Driver-version sources, in preference order. Both are kernel-owned and exist
// only while the nvidia module is loaded; neither needs NVML, libnvidia or
// nvidia-smi, which keeps the collector driver-free in the sense that matters —
// it links nothing and executes nothing.
const (
	// sysfsDriverVersionPath holds the bare version and nothing else.
	sysfsDriverVersionPath = "/sys/module/nvidia/version"
	// procDriverVersionPath holds the NVRM banner the version is parsed out of.
	// Kernel modules that omit the sysfs attribute still write this.
	procDriverVersionPath = "/proc/driver/nvidia/version"
)

// driverVersionTimeout bounds one read. A variable so tests can shorten it.
var driverVersionTimeout = defaults.HostReadTimeout

// driverVersionPattern matches a dotted numeric driver version such as
// "580.173.02" or "615.23". Used to validate the sysfs read as well as to
// extract the version from the procfs banner. At least one dot is required, so
// neither a banner word nor a bare integer is mistaken for a version.
var driverVersionPattern = regexp.MustCompile(`\b\d+(?:\.\d+)+\b`)

// withDriverVersion returns info with DriverVersion filled from the given
// paths, and is a no-op when the module is not loaded: the files exist only
// while it is, so reading them otherwise could only report a stale version.
func withDriverVersion(ctx context.Context, info *HardwareInfo, sysfsPath, procPath string) *HardwareInfo {
	if !info.DriverLoaded {
		return info
	}
	info.DriverVersion = readDriverVersion(ctx, sysfsPath, procPath)
	if info.DriverVersion == "" {
		// A loaded module whose version will not resolve is an anomaly, and the
		// snapshot records only its absence. Name the paths so the gap is
		// diagnosable.
		slog.Warn("nvidia module is loaded but its version could not be read",
			slog.String("sysfsPath", sysfsPath),
			slog.String("procPath", procPath))
	}
	return info
}

// readDriverVersion returns the running NVIDIA kernel-module version, or ""
// when neither source yields a usable value.
//
// Absence is ordinary — an undriven node has neither file — so every failure
// degrades to "": the caller records the key only when it resolved, and a
// snapshot must not fail over an optional reading.
func readDriverVersion(ctx context.Context, sysfsPath, procPath string) string {
	if v := firstVersion(readHostVersionFile(ctx, sysfsPath)); v != "" {
		return v
	}
	return firstVersion(readHostVersionFile(ctx, procPath))
}

// readHostVersionFile reads at most defaults.GPUDriverVersionMaxBytes from
// path, giving up if the read does not return within driverVersionTimeout or
// before ctx ends.
//
// The read runs on its own goroutine and is abandoned rather than joined,
// mirroring pkg/collector/os.readHostFile. The procfs handler itself only
// prints two static strings, but it is bound to nv_system_pm_lock, which the
// module holds across suspend and resume; a procfs handler blocked on a kernel
// lock sleeps uninterruptibly, out of reach of ctx and signals. A size cap
// bounds how much is read, not how long it takes.
func readHostVersionFile(ctx context.Context, path string) string {
	// Buffered so an abandoned read that eventually returns can still exit.
	done := make(chan string, 1)
	go func() { done <- readBoundedFile(path) }()

	timer := time.NewTimer(driverVersionTimeout)
	defer timer.Stop()

	select {
	case s := <-done:
		return s
	case <-ctx.Done():
		return ""
	case <-timer.C:
		slog.Warn("driver-version read did not return, reporting no version; the node may need attention",
			slog.String("path", path),
			slog.Duration("timeout", driverVersionTimeout))
		return ""
	}
}

// readBoundedFile returns at most defaults.GPUDriverVersionMaxBytes of path,
// or "" if it cannot be read. procfs reports a size of 0, so the cap — not the
// file's stat — is what bounds the read.
func readBoundedFile(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close() //nolint:errcheck // read-only handle
	data, err := io.ReadAll(io.LimitReader(f, defaults.GPUDriverVersionMaxBytes))
	if err != nil {
		return ""
	}
	return string(data)
}

// firstVersion returns the first dotted numeric version in s, or "".
func firstVersion(s string) string {
	return driverVersionPattern.FindString(strings.TrimSpace(s))
}
