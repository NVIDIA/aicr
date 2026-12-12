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
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"aicr.run/pkg/defaults"
)

// procBanner is the NVRM line procfs exposes, abbreviated after the date.
const procBanner = "NVRM version: NVIDIA UNIX x86_64 Kernel Module  580.173.02  Tue Oct 14 00:00:00 UTC 2025\n" +
	"GCC version:  gcc version 13.3.0 (Ubuntu 13.3.0-6ubuntu2~24.04)\n"

func TestReadDriverVersion(t *testing.T) {
	tests := []struct {
		name  string
		sysfs string // file content; "" means the file is absent
		proc  string
		want  string
	}{
		{"sysfs only", "580.173.02\n", "", "580.173.02"},
		{"sysfs wins over proc", "620.70.10\n", procBanner, "620.70.10"},
		{"proc fallback", "", procBanner, "580.173.02"},
		{"two-part version", "615.23\n", "", "615.23"},
		{"neither present", "", "", ""},
		{"sysfs blank falls through to proc", "\n", procBanner, "580.173.02"},
		{"sysfs garbage falls through to proc", "not-a-version\n", procBanner, "580.173.02"},
		{"both unusable", "not-a-version\n", "no version here\n", ""},
		// A bare integer is not a version. Relaxing the pattern's required dot
		// to an optional one would resolve both rows to "580" — the sysfs value
		// wins before procfs is read — rather than the banner's version and "".
		{"bare integer in sysfs falls through to proc", "580\n", procBanner, "580.173.02"},
		{"bare integer with no proc yields nothing", "580\n", "", ""},
		// The cap bounds the read: a version beyond it is never seen. Without
		// the io.LimitReader this case would resolve to "620.70.10".
		{"version past the cap is not read", strings.Repeat("x", int(defaults.GPUDriverVersionMaxBytes)+1) + " 620.70.10\n", "", ""},
		// A long file whose version precedes the cap still resolves.
		{"version before the cap still parses", "615.23\n" + strings.Repeat("x", int(defaults.GPUDriverVersionMaxBytes)*2), "", "615.23"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			sysfsPath := filepath.Join(dir, "sysfs-version")
			procPath := filepath.Join(dir, "proc-version")
			if tt.sysfs != "" {
				writeFile(t, sysfsPath, tt.sysfs)
			}
			if tt.proc != "" {
				writeFile(t, procPath, tt.proc)
			}
			if got := readDriverVersion(t.Context(), sysfsPath, procPath); got != tt.want {
				t.Errorf("readDriverVersion() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestReadDriverVersionUnreadable covers a path that exists but cannot be
// opened: the reading is optional, so it degrades to "" rather than erroring.
func TestReadDriverVersionUnreadable(t *testing.T) {
	dir := t.TempDir()
	if got := readDriverVersion(t.Context(), dir, filepath.Join(dir, "absent")); got != "" {
		t.Errorf("readDriverVersion(directory) = %q, want %q", got, "")
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// TestReadDriverVersionStalledRead covers the hazard the timeout exists for:
// a procfs handler that never returns. The reading is optional, so a stalled
// read reports no version instead of holding the snapshot open.
func TestReadDriverVersionStalledRead(t *testing.T) {
	// A FIFO with no writer blocks in open(2) until one appears.
	dir := t.TempDir()
	fifo := filepath.Join(dir, "proc-version")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo unsupported here: %v", err)
	}
	// Release the parked reader before unlinking: the abandoned goroutine is
	// still blocked in open(2), and unlinking does not wake it. O_RDWR never
	// blocks and counts as the writer, so the close gives the reader EOF.
	// Same pattern as releaseFIFOs in pkg/collector/os/sysctl_fifo_test.go.
	t.Cleanup(func() {
		if f, err := os.OpenFile(fifo, os.O_RDWR, 0); err == nil {
			_ = f.Close()
		}
		_ = os.Remove(fifo)
	})

	restore := driverVersionTimeout
	driverVersionTimeout = 50 * time.Millisecond
	t.Cleanup(func() { driverVersionTimeout = restore })

	start := time.Now()
	if got := readDriverVersion(t.Context(), filepath.Join(dir, "absent"), fifo); got != "" {
		t.Errorf("readDriverVersion() = %q, want %q", got, "")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("stalled read was joined, not abandoned: took %v", elapsed)
	}
}

// TestDriverVersionPathsAreHostPaths pins the two source paths. They are not
// exercised by any other test, so a typo would otherwise be invisible.
func TestDriverVersionPathsAreHostPaths(t *testing.T) {
	if sysfsDriverVersionPath != "/sys/module/nvidia/version" {
		t.Errorf("sysfsDriverVersionPath = %q", sysfsDriverVersionPath)
	}
	if procDriverVersionPath != "/proc/driver/nvidia/version" {
		t.Errorf("procDriverVersionPath = %q", procDriverVersionPath)
	}
}

// TestReadDriverVersionContextCancelled covers the ctx.Done() arm: the caller's
// deadline ends the wait even while driverVersionTimeout has far to run.
func TestReadDriverVersionContextCancelled(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "proc-version")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo unsupported here: %v", err)
	}
	t.Cleanup(func() {
		if f, err := os.OpenFile(fifo, os.O_RDWR, 0); err == nil {
			_ = f.Close()
		}
		_ = os.Remove(fifo)
	})

	// Far above both the cancellation below and the test's own deadline, so a
	// return through the timer would mean the ctx arm never fired.
	restore := driverVersionTimeout
	driverVersionTimeout = time.Hour
	t.Cleanup(func() { driverVersionTimeout = restore })

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	if got := readDriverVersion(ctx, filepath.Join(dir, "absent"), fifo); got != "" {
		t.Errorf("readDriverVersion() = %q, want %q", got, "")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("read outlived its context: took %v", elapsed)
	}
}

// TestWithDriverVersion covers the production path Detect takes, including the
// guard: an unloaded module reports no version even when the files are there.
func TestWithDriverVersion(t *testing.T) {
	tests := []struct {
		name         string
		driverLoaded bool
		sysfs        string // file content; "" means the file is absent
		proc         string
		want         string
	}{
		{"loaded, sysfs present", true, "620.70.10\n", "", "620.70.10"},
		{"loaded, proc fallback", true, "", procBanner, "580.173.02"},
		{"loaded, neither file present", true, "", "", ""},
		{"not loaded, files present", false, "620.70.10\n", procBanner, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			sysfsPath := filepath.Join(dir, "sysfs-version")
			procPath := filepath.Join(dir, "proc-version")
			if tt.sysfs != "" {
				writeFile(t, sysfsPath, tt.sysfs)
			}
			if tt.proc != "" {
				writeFile(t, procPath, tt.proc)
			}

			got := withDriverVersion(t.Context(), &HardwareInfo{DriverLoaded: tt.driverLoaded}, sysfsPath, procPath)
			if got.DriverVersion != tt.want {
				t.Errorf("DriverVersion = %q, want %q", got.DriverVersion, tt.want)
			}
			if got.DriverLoaded != tt.driverLoaded {
				t.Errorf("DriverLoaded = %v, want %v", got.DriverLoaded, tt.driverLoaded)
			}
		})
	}
}
