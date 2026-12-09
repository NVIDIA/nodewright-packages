// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
//
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package driver

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCountGPUs(t *testing.T) {
	root := t.TempDir()
	devices := filepath.Join(root, "sys", "bus", "pci", "devices")
	for name, d := range map[string]struct{ vendor, class string }{
		"0000:01:00.0": {"0x10de", "0x030200"}, // 3D controller
		"0000:02:00.0": {"0x10de", "0x030000"}, // VGA controller
		"0000:03:00.0": {"0x10de", "0x068000"}, // NVSwitch
		"0000:04:00.0": {"0x15b3", "0x020000"}, // NIC
		"0000:05:00.0": {"0x10de", "0x040300"}, // GPU audio function
	} {
		writeFile(t, filepath.Join(devices, name, "vendor"), d.vendor+"\n")
		writeFile(t, filepath.Join(devices, name, "class"), d.class+"\n")
	}
	writeFile(t, filepath.Join(devices, "0000:06:00.0", "vendor"), "0x10de\n") // no class
	// A GPU passed through to a VM: vfio-pci holds it, so the NVIDIA driver cannot.
	writeFile(t, filepath.Join(devices, "0000:07:00.0", "vendor"), "0x10de\n")
	writeFile(t, filepath.Join(devices, "0000:07:00.0", "class"), "0x030200\n")
	vfio := filepath.Join(root, "sys", "bus", "pci", "drivers", "vfio-pci")
	if err := os.MkdirAll(vfio, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(vfio, filepath.Join(devices, "0000:07:00.0", "driver")); err != nil {
		t.Fatal(err)
	}
	// A GPU the NVIDIA driver holds still counts.
	nvidia := filepath.Join(root, "sys", "bus", "pci", "drivers", "nvidia")
	if err := os.MkdirAll(nvidia, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(nvidia, filepath.Join(devices, "0000:01:00.0", "driver")); err != nil {
		t.Fatal(err)
	}
	got, err := countGPUs(root)
	if err != nil {
		t.Fatal(err)
	}
	if got != 2 {
		t.Errorf("countGPUs() = %d, want 2", got)
	}
}

func TestCountGPUsWithoutAPCIBus(t *testing.T) {
	got, err := countGPUs(t.TempDir())
	if err != nil || got != 0 {
		t.Errorf("countGPUs() = %d, %v; want 0 and no error", got, err)
	}
}

func TestLoadedVersion(t *testing.T) {
	root := t.TempDir()
	_, err := loadedVersion(root)
	assertError(t, err, "the NVIDIA module is not loaded")

	writeFile(t, filepath.Join(root, "sys", "module", "nvidia", "version"), "595.91.07\n")
	got, err := loadedVersion(root)
	if err != nil || got != "595.91.07" {
		t.Errorf("loadedVersion() = %q, %v", got, err)
	}
}

func TestCheckSMI(t *testing.T) {
	tests := []struct {
		name     string
		output   string
		expected int
		err      string
	}{
		{name: "every GPU", output: "595.91.07\n595.91.07\n", expected: 2},
		{name: "padded lines", output: "595.91.07 \r\n\n 595.91.07\n", expected: 2},
		{name: "a GPU missing", output: "595.91.07\n", expected: 2, err: "nvidia-smi sees 1 of 2 NVIDIA GPUs on the PCI bus"},
		{name: "another driver", output: "595.91.07\n580.126.20\n", expected: 2, err: "nvidia-smi reports driver 580.126.20, expected 595.91.07"},
		{name: "nothing", output: "", expected: 1, err: "nvidia-smi sees 0 of 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertError(t, checkSMI(tt.output, "595.91.07", tt.expected), tt.err)
		})
	}
}

func TestForeignModule(t *testing.T) {
	tests := []struct {
		name    string
		loaded  string
		modules []Version
		owned   []string
		want    bool
	}{
		{name: "nothing loaded", want: false},
		{name: "loaded on a host this package never touched", loaded: "580.105.08", want: true},
		{name: "this package's module", loaded: "595.91.07", modules: []Version{"595.91.07"}, want: false},
		{name: "this package's module, two versions ago", loaded: "595.91.07", modules: []Version{"595.91.07", "580.126.20", "595.112.07"}, want: false},
		{name: "another module after this package uninstalled", loaded: "580.105.08", modules: []Version{"595.91.07"}, want: true},
		// A failed first install leaves the pin and helpers; a module loaded since is not this package's.
		{name: "another module beside this package's packages", loaded: "580.105.08", owned: []string{"nvidia-driver-pinning-595.91.07"}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := foreignModule(tt.loaded, tt.modules); got != tt.want {
				t.Errorf("foreignModule(%q, %v) = %v, want %v", tt.loaded, tt.modules, got, tt.want)
			}
		})
	}
}

func TestBootID(t *testing.T) {
	root := t.TempDir()
	_, err := bootID(root)
	assertError(t, err, "boot ID")
	writeFile(t, filepath.Join(root, "proc", "sys", "kernel", "random", "boot_id"), "1b9c3c2e-5f0d-4a52-9d1e-7f4f3f0c9a61\n")
	got, err := bootID(root)
	if err != nil {
		t.Fatal(err)
	}
	if got != "1b9c3c2e-5f0d-4a52-9d1e-7f4f3f0c9a61" {
		t.Errorf("bootID() = %q", got)
	}
}

func TestJournalPending(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "updates")
	tests := []struct {
		name  string
		files []string
		want  bool
	}{
		{name: "no journal directory"},
		{name: "an empty journal", files: []string{}},
		{name: "only dpkg's temporary file", files: []string{"tmp.i"}},
		{name: "an entry", files: []string{"tmp.i", "0003"}, want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
			if tt.files != nil {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range tt.files {
				writeFile(t, filepath.Join(dir, name), "")
			}
			got, err := journalPending(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("journalPending() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBootKernels(t *testing.T) {
	tests := []struct {
		name    string
		running string
		boot    []string
		want    []string
	}{
		{name: "no /boot", running: "6.8.0-49-generic", want: []string{"6.8.0-49-generic"}},
		{
			name:    "a newer kernel boots next",
			running: "6.8.0-49-generic",
			boot:    []string{"vmlinuz", "vmlinuz.old", "vmlinuz-6.8.0-49-generic", "vmlinuz-6.8.0-51-generic", "vmlinuz-6.8.0-9-generic", "config-6.8.0-60-generic"},
			want:    []string{"6.8.0-49-generic", "6.8.0-51-generic"},
		},
		{name: "running the newest", running: "6.8.0-51-generic", boot: []string{"vmlinuz-6.8.0-49-generic", "vmlinuz-6.8.0-51-generic"}, want: []string{"6.8.0-51-generic"}},
		{name: "vmlinux", running: "6.8.0-49-generic", boot: []string{"vmlinux-6.11.0-1-generic"}, want: []string{"6.8.0-49-generic", "6.11.0-1-generic"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := bootKernels(tt.running, tt.boot); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("bootKernels() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCompareVersions(t *testing.T) {
	tests := []struct {
		a, b string
		want int
	}{
		{"6.8.0-51-generic", "6.8.0-49-generic", 1},
		{"6.8.0-9-generic", "6.8.0-49-generic", -1},
		{"6.11.0-1-generic", "6.8.0-49-generic", 1},
		{"6.8.0-49-generic", "6.8.0-49-generic", 0},
		{"6.8.0-49-lowlatency", "6.8.0-49-generic", 1},
	}
	for _, tt := range tests {
		if got := compareVersions(tt.a, tt.b); got != tt.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}
