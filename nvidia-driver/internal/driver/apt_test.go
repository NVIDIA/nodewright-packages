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
	"reflect"
	"strings"
	"testing"
)

func TestParsePackages(t *testing.T) {
	// dpkg-query -W -f='${db:Status-Status}\t${Package}\t${source:Package}\t${Version}\n'
	output := "installed\tnvidia-dkms-open\tnvidia-graphics-drivers\t595.91.07-1ubuntu1\n" +
		"config-files\tnvidia-driver-pinning-580.126.20\tnvidia-graphics-drivers-580\t580.126.20-1ubuntu1\n" +
		"not-installed\tnvidia-headless-open\tnvidia-headless-open\t\n" +
		"half-configured\tlibnvidia-compute\tnvidia-graphics-drivers\t595.91.07-1ubuntu1\n" +
		"installed\tnvidia-persistenced\tnvidia-persistenced\t595.91.07-1ubuntu1\n" +
		"\n"
	pkgs := parsePackages(output)

	if got, want := presentNames(pkgs), []string{"libnvidia-compute", "nvidia-dkms-open", "nvidia-persistenced"}; !reflect.DeepEqual(got, want) {
		t.Errorf("presentNames() = %v, want %v: a package counts until it is purged", got, want)
	}
	for name, want := range map[string]string{
		"nvidia-dkms-open":                 "595.91.07-1ubuntu1",
		"libnvidia-compute":                "", // half-configured is not installed
		"nvidia-driver-pinning-580.126.20": "",
		"nvidia-headless-open":             "",
		"unknown":                          "",
	} {
		if got := installedVersion(pkgs, name); got != want {
			t.Errorf("installedVersion(%s) = %q, want %q", name, got, want)
		}
	}
	for name, want := range map[string]string{
		"nvidia-persistenced":              "nvidia-persistenced",
		"nvidia-driver-pinning-580.126.20": "nvidia-graphics-drivers-580",
		"unknown":                          "",
	} {
		if got := sourceOf(pkgs, name); got != want {
			t.Errorf("sourceOf(%s) = %q, want %q", name, got, want)
		}
	}
}

func TestPinnedSources(t *testing.T) {
	// The apt preferences nvidia-driver-pinning-580.126.20 installs.
	prefs := `# Basic driver packages, includes foreign architectures
Package: src:nvidia-graphics-drivers-580:any src:nvidia-kmod-open:any
Pin: version 580.126.20-*
Pin-Priority: 1000

# Basic driver packages, only in the native architectures
Package: src:nvidia-modprobe src:nvidia-persistenced src:nvidia-settings src:nvidia-xconfig
Pin: version 580.126.20-*
Pin-Priority: 1000

Package: src:libnvidia-nscq src:nvidia-fabricmanager src:nvidia-imex
Pin: version 580.126.20-*
Pin-Priority: 1000
`
	want := []string{
		"libnvidia-nscq", "nvidia-fabricmanager", "nvidia-graphics-drivers-580", "nvidia-imex",
		"nvidia-kmod-open", "nvidia-modprobe", "nvidia-persistenced", "nvidia-settings", "nvidia-xconfig",
	}
	if got := pinnedSources(prefs); !reflect.DeepEqual(got, want) {
		t.Errorf("pinnedSources() = %v, want %v", got, want)
	}
}

func TestParsePlan(t *testing.T) {
	// apt-get -s install --no-install-recommends --allow-downgrades nvidia-headless-580-open ...
	simulation := `NOTE: This is only a simulation!
Reading package lists...
The following packages will be REMOVED:
  libnvidia-compute
The following NEW packages will be installed:
  dkms libnvidia-compute-580 nvidia-headless-580-open
Remv libnvidia-compute [595.91.07-1ubuntu1]
Purg fake-consumer [1.0]
Inst dkms (3.1.8-1 file:/fake-repo ./ [all])
Inst libnvidia-compute-580 (580.126.20-1ubuntu1 file:/fake-repo ./ [all])
Inst nvidia-persistenced [595.91.07-1ubuntu1] (580.126.20-1ubuntu1 file:/fake-repo ./ [all])
Inst nvidia-headless-580-open:amd64 (580.126.20-1ubuntu1 file:/fake-repo ./ [amd64])
Conf dkms (3.1.8-1 file:/fake-repo ./ [all])
`
	got := parsePlan(simulation)
	want := plan{
		Fresh:   []string{"dkms", "libnvidia-compute-580", "nvidia-headless-580-open"},
		Removed: []string{"fake-consumer", "libnvidia-compute"},
		Versions: map[string]string{
			"dkms":                     "3.1.8-1",
			"libnvidia-compute-580":    "580.126.20-1ubuntu1",
			"nvidia-persistenced":      "580.126.20-1ubuntu1",
			"nvidia-headless-580-open": "580.126.20-1ubuntu1",
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parsePlan() = %+v, want %+v", got, want)
	}
}

func TestParseSources(t *testing.T) {
	// apt-cache show --no-all-versions nvidia-headless-open nvidia-persistenced nvidia-fabricmanager
	show := `Package: nvidia-headless-open
Version: 595.91.07-1ubuntu1
Architecture: amd64
Source: nvidia-graphics-drivers
Depends: nvidia-headless-no-dkms-open

Package: nvidia-persistenced
Version: 595.91.07-1ubuntu1
Description: daemon
 Source: a description line, not a field

Package: nvidia-fabricmanager
Source: fabricmanager-snnvl (2.0.0.rel106-1)
`
	want := map[string]string{
		"nvidia-headless-open": "nvidia-graphics-drivers",
		"nvidia-persistenced":  "nvidia-persistenced",
		"nvidia-fabricmanager": "fabricmanager-snnvl",
	}
	if got := parseSources(show); !reflect.DeepEqual(got, want) {
		t.Errorf("parseSources() = %v, want %v", got, want)
	}
}

func TestStrays(t *testing.T) {
	after := map[string]string{
		"nvidia-headless-580-open": "580.126.20-1ubuntu1",
		"nvidia-persistenced":      "595.112.07-1ubuntu1",
		"nvidia-modprobe":          "580.126.20-1ubuntu1",
		"nvidia-imex":              "580.126.20-1",
		"libnvidia-imex1":          "620.70.10-1ubuntu1",
		"nvidia-firmware-580":      "",
	}
	got := strays(after, "580.126.20")
	want := []string{
		"libnvidia-imex1 has no 580.126.20 build, so it would be at 620.70.10-1ubuntu1",
		"nvidia-persistenced has no 580.126.20 build, so it would be at 595.112.07-1ubuntu1",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("strays() = %v, want %v: every package the pin moves must end at the driver's version", got, want)
	}
}

func TestPinnedBy(t *testing.T) {
	pkgs := []Package{
		{Name: "nvidia-imex", Status: "installed", Source: "imex"},
		{Name: "nvidia-persistenced", Status: "installed", Source: "nvidia-persistenced"},
		{Name: "libnvidia-cfg1-580", Status: "installed", Source: "nvidia-graphics-drivers-580"},
		{Name: "dkms", Status: "installed", Source: "dkms"},
		{Name: "cuda-compat-13-2", Status: "installed", Source: "nvidia-graphics-drivers"},
	}
	// The 595 pin: IMEX moved source at 590, so only its candidate's source is
	// pinned. cuda-compat is built from the driver's source but, as the pin
	// says, installs whatever the pin.
	candidates := map[string]string{
		"nvidia-imex":         "nvidia-imex",
		"nvidia-persistenced": "nvidia-persistenced",
		"libnvidia-cfg1-580":  "nvidia-graphics-drivers-580",
		"dkms":                "dkms",
		"libnvidia-cfg1":      "nvidia-graphics-drivers",
		"cuda-compat-13-2":    "nvidia-graphics-drivers",
	}
	pinned := []string{"nvidia-graphics-drivers", "nvidia-imex", "nvidia-persistenced"}
	names := []string{"cuda-compat-13-2", "dkms", "libnvidia-cfg1", "libnvidia-cfg1-580", "nvidia-imex", "nvidia-persistenced"}
	want := []string{"libnvidia-cfg1", "nvidia-imex", "nvidia-persistenced"}
	if got := pinnedBy(pkgs, candidates, pinned, names); !reflect.DeepEqual(got, want) {
		t.Errorf("pinnedBy() = %v, want %v: the installed source or the candidate's counts", got, want)
	}
}

func TestIsDriverSource(t *testing.T) {
	for source, want := range map[string]bool{
		"nvidia-graphics-drivers":     true,
		"nvidia-graphics-drivers-580": true,
		"nvidia-modprobe":             false,
		"nvidia-persistenced":         false,
		"fabricmanager":               false,
		"nvidia-graphics-drivers-foo": false,
	} {
		if got := isDriverSource(source); got != want {
			t.Errorf("isDriverSource(%q) = %v, want %v", source, got, want)
		}
	}
}

func TestOtherBranch(t *testing.T) {
	pkgs := []Package{
		{Name: "nvidia-headless-580-open", Status: "installed", Source: "nvidia-graphics-drivers-580"},
		{Name: "libnvidia-compute-580", Status: "installed", Source: "nvidia-graphics-drivers-580"},
		{Name: "nvidia-modprobe", Status: "installed", Source: "nvidia-modprobe"},
		{Name: "nvidia-headless-open", Status: "installed", Source: "nvidia-graphics-drivers"},
		{Name: "nvidia-utils-580", Status: "installed", Source: "nvidia-graphics-drivers-580"},
		{Name: "nvidia-kernel-common-580", Status: "config-files", Source: "nvidia-graphics-drivers-580"},
	}
	owned := []string{"nvidia-headless-580-open", "libnvidia-compute-580", "nvidia-modprobe", "nvidia-headless-open", "nvidia-kernel-common-580"}
	tests := []struct {
		version Version
		want    []string
	}{
		{"595.91.07", []string{"libnvidia-compute-580", "nvidia-headless-580-open"}},
		{"580.159.03", []string{"nvidia-headless-open"}},
	}
	for _, tt := range tests {
		t.Run(string(tt.version), func(t *testing.T) {
			if got := otherBranch(pkgs, owned, tt.version); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("otherBranch() = %v, want %v: only owned driver packages of another branch go", got, tt.want)
			}
		})
	}
}

func TestPendingNames(t *testing.T) {
	pkgs := []Package{
		{Name: "linux-headers-6.8.0-149-generic", Status: "half-configured"},
		{Name: "nvidia-driver-pinning-595.91.07", Status: "unpacked"},
		{Name: "libc-bin", Status: "triggers-pending"},
		{Name: "man-db", Status: "triggers-awaited"},
		{Name: "gcc", Status: "installed"},
		{Name: "nvidia-firmware", Status: "half-installed"},
		{Name: "nvidia-driver-pinning-580.126.20", Status: "config-files"},
	}
	want := []string{"libc-bin", "linux-headers-6.8.0-149-generic", "man-db", "nvidia-driver-pinning-595.91.07"}
	if got := pendingNames(pkgs); !reflect.DeepEqual(got, want) {
		t.Errorf("pendingNames() = %v, want %v: the packages dpkg --configure would configure", got, want)
	}
}

func TestBroken(t *testing.T) {
	pkgs := []Package{
		{Name: "nvidia-dkms-open", Status: "half-configured"},
		{Name: "nvidia-headless-open", Status: "unpacked"},
		{Name: "libnvidia-compute", Status: "half-installed"},
		{Name: "nvidia-modprobe", Status: "installed"},
		{Name: "nvidia-firmware", Status: "config-files"},
		{Name: "fake-consumer", Status: "half-configured"},
	}
	owned := []string{"nvidia-dkms-open", "nvidia-headless-open", "libnvidia-compute", "nvidia-modprobe", "nvidia-firmware"}
	want := []string{"libnvidia-compute", "nvidia-dkms-open", "nvidia-headless-open"}
	if got := broken(pkgs, owned); !reflect.DeepEqual(got, want) {
		t.Errorf("broken() = %v, want %v", got, want)
	}
}

func TestClaim(t *testing.T) {
	p := plan{Fresh: []string{"dkms", "gcc", "libnvidia-compute", "nvidia-dkms-open", "nvidia-headless-open"}}
	got := claim([]string{"nvidia-driver-pinning-595.91.07"}, p)
	want := []string{"nvidia-driver-pinning-595.91.07", "libnvidia-compute", "nvidia-dkms-open", "nvidia-headless-open"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("claim() = %v, want %v: only driver packages apt newly installs become this package's", got, want)
	}
}

func TestUnexpected(t *testing.T) {
	got := unexpected([]string{"fake-consumer", "libnvidia-compute", "nvidia-dkms-open"}, []string{"nvidia-dkms-open", "libnvidia-compute"})
	if want := []string{"fake-consumer"}; !reflect.DeepEqual(got, want) {
		t.Errorf("unexpected() = %v, want %v", got, want)
	}
	if got := unexpected(nil, []string{"x"}); got != nil {
		t.Errorf("unexpected(nil) = %v, want nil", got)
	}
}

func TestPurgeExtras(t *testing.T) {
	// apt-get -s purge nvidia-dkms-open libnvidia-compute
	simulation := `NOTE: This is only a simulation!
      apt-get needs root privileges for real execution.
Reading package lists...
The following packages will be REMOVED:
  fake-consumer* libnvidia-compute* nvidia-dkms-open*
Purg fake-consumer [1.0]
Remv libnvidia-compute:amd64 [595.91.07-1ubuntu1]
Purg nvidia-dkms-open [595.91.07-1ubuntu1]
`
	tests := []struct {
		name      string
		requested []string
		want      []string
	}{
		{name: "a dependent package", requested: []string{"nvidia-dkms-open", "libnvidia-compute"}, want: []string{"fake-consumer"}},
		{name: "everything requested", requested: []string{"nvidia-dkms-open", "libnvidia-compute", "fake-consumer"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := purgeExtras(simulation, tt.requested); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("purgeExtras() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDependents(t *testing.T) {
	// dpkg-query -W relationQuery
	output := strings.Join([]string{
		"installed\tlibnvidia-compute\t\t, nvidia-persistenced (= 595.91.07-1ubuntu1)",
		"installed\tnvidia-dkms-open\tnvidia-dkms-kernel\t, dkms (>= 3.1.8), nvidia-kernel-common (= 595.91.07-1ubuntu1)",
		"installed\tfake-consumer\t\t, libnvidia-compute",
		"installed\tnvidia-fs-dkms\t\tdkms, nvidia-dkms-kernel:any | nvidia-dkms-580-open",
		"installed\tnvidia-imex\t\t, nvidia-modprobe",
		"installed\tnvidia-headless-open\t\t, nvidia-dkms-open",
		"config-files\tleftover\t\t, libnvidia-compute",
		"",
	}, "\n")
	removing := []string{"libnvidia-compute", "nvidia-dkms-open", "nvidia-headless-open"}
	want := []string{"fake-consumer", "nvidia-fs-dkms"}
	if got := dependents(output, removing); !reflect.DeepEqual(got, want) {
		t.Errorf("dependents() = %v, want %v: the installed packages outside the removal that need it, also through what it provides", got, want)
	}
}

func TestDKMSInstalled(t *testing.T) {
	tests := []struct {
		output string
		want   bool
	}{
		{"nvidia/595.91.07, 6.8.0-49-generic, x86_64: installed\n", true},
		{"nvidia/595.91.07, 6.8.0-49-generic, x86_64: installed (WARNING! Diff between built and installed module!)\n", true},
		{"nvidia/595.91.07, 6.8.0-49-generic, x86_64: built\n", false},
		{"nvidia/595.91.07: added\n", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := dkmsInstalled(tt.output); got != tt.want {
			t.Errorf("dkmsInstalled(%q) = %v, want %v", tt.output, got, tt.want)
		}
	}
}

func TestDriverPackageNames(t *testing.T) {
	foreign := []string{
		"nvidia-driver-580-open", "nvidia-headless-open", "nvidia-headless-570-open", "nvidia-dkms-open",
		"nvidia-kernel-common-580", "nvidia-kernel-source-580-open", "nvidia-kernel-open-580", "nvidia-utils-580",
		"nvidia-open", "libnvidia-compute-580", "linux-modules-nvidia-580-generic", "linux-objects-nvidia-580-open-6.8.0-49-generic",
		"cuda-drivers", "cuda-drivers-580",
		// A pin someone else installed belongs to their driver.
		"nvidia-driver-pinning-595.91.07",
	}
	for _, name := range foreign {
		if !isDriverPackage(name) {
			t.Errorf("isDriverPackage(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"nvidia-container-toolkit", "nvidia-fabricmanager-580", "libnvidia-container1", "cuda-keyring", "dkms"} {
		if isDriverPackage(name) {
			t.Errorf("isDriverPackage(%q) = true, want false", name)
		}
	}
}

func TestOwnablePackageNames(t *testing.T) {
	for _, name := range []string{"nvidia-dkms-open", "nvidia-driver-pinning-595.91.07", "libnvidia-compute", "libxnvctrl0", "xserver-xorg-video-nvidia-580"} {
		if !isOwnable(name) {
			t.Errorf("isOwnable(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"dkms", "linux-headers-6.8.0-49-generic", "cuda-keyring", "gcc"} {
		if isOwnable(name) {
			t.Errorf("isOwnable(%q) = true, want false", name)
		}
	}
}

func TestStatusWithout(t *testing.T) {
	status := "Package: dkms\nStatus: install ok installed\nVersion: 3.1.8-1\n\n" +
		"Package: nvidia-persistenced\nStatus: install ok installed\nVersion: 595.91.07-1ubuntu1\nDepends: libnvidia-cfg1\n\n" +
		"Package: libnvidia-cfg1\nStatus: install ok installed\nVersion: 595.91.07-1ubuntu1\n"
	want := "Package: dkms\nStatus: install ok installed\nVersion: 3.1.8-1\n"
	if got := statusWithout(status, []string{"nvidia-persistenced", "libnvidia-cfg1"}); got != want {
		t.Errorf("statusWithout() = %q, want %q: the status as dpkg would leave it once they are purged", got, want)
	}
	if got := statusWithout(status, nil); got != status {
		t.Errorf("statusWithout(nil) = %q, want the status unchanged", got)
	}
}

func TestLeftBehind(t *testing.T) {
	pkgs := []Package{
		{Name: "nvidia-imex", Status: "installed", Version: "595.112.07-1ubuntu1"},
		{Name: "nvidia-fabricmanager", Status: "installed", Version: "620.70.10-1"},
		{Name: "nvidia-fabricmanager-direct", Status: "installed", Version: "2.0.0-1"},
		{Name: "nvidia-imex-direct", Status: "config-files", Version: "2.0.0-1"},
		{Name: "nvidia-dkms-open", Status: "installed", Version: "595.112.07-1ubuntu1"},
	}
	want := []string{"nvidia-imex 595.112.07-1ubuntu1"}
	if got := leftBehind(pkgs, "620.70.10"); !reflect.DeepEqual(got, want) {
		t.Errorf("leftBehind() = %v, want %v: Fabric Manager or IMEX at another version than the driver, the -direct builds aside", got, want)
	}
	// From 620, nvidia-imex and nvidia-fabricmanager are versioned by branch:
	// transitional packages for their -direct builds.
	transitional := []Package{
		{Name: "nvidia-imex", Status: "installed", Version: "620-1"},
		{Name: "nvidia-fabricmanager", Status: "installed", Version: "620-1"},
	}
	if got := leftBehind(transitional, "620.70.10"); got != nil {
		t.Errorf("leftBehind() = %v, want nil: the 620 transitional packages match a 620 driver", got)
	}
	want = []string{"nvidia-fabricmanager 620-1", "nvidia-imex 620-1"}
	if got := leftBehind(transitional, "595.112.07"); !reflect.DeepEqual(got, want) {
		t.Errorf("leftBehind() = %v, want %v: 620's packages do not match a 595 driver", got, want)
	}
}

func TestMadisonBuilds(t *testing.T) {
	nvidia := "https://developer.download.nvidia.com/compute/cuda/repos/ubuntu2204/sbsa  Packages"
	mirror := "https://mirror.example.com/debian"
	tests := []struct {
		name, output       string
		version            Version
		wantOurs, wantElse []string
	}{
		{
			// apt-cache madison nvidia-headless-570-open on Ubuntu 22.04 with NVIDIA's repository.
			name: "Ubuntu outranks NVIDIA",
			output: " nvidia-headless-570-open | 570.211.01-0ubuntu1.22.04.1 | http://ports.ubuntu.com/ubuntu-ports jammy-updates/restricted arm64 Packages\n" +
				" nvidia-headless-570-open | 570.211.01-0ubuntu1 | " + nvidia + "\n" +
				" nvidia-headless-570-open | 570.195.03-0ubuntu1 | " + nvidia + "\n",
			version:  "570.211.01",
			wantOurs: []string{"570.211.01-0ubuntu1"},
			wantElse: []string{"570.211.01-0ubuntu1.22.04.1"},
		},
		{
			// NVIDIA publishes 535.309.01's pin, but only Ubuntu builds its open driver.
			name: "only another source builds it",
			output: " nvidia-headless-535-open | 535.309.01-0ubuntu0.22.04.2 | http://ports.ubuntu.com/ubuntu-ports jammy-updates/restricted arm64 Packages\n" +
				" nvidia-headless-535-open | 535.309.01-0ubuntu0.22.04.2 | http://ports.ubuntu.com/ubuntu-ports jammy-security/restricted arm64 Packages\n",
			version:  "535.309.01",
			wantElse: []string{"535.309.01-0ubuntu0.22.04.2", "535.309.01-0ubuntu0.22.04.2"},
		},
		{
			// A mirror that indexes the architecture-independent pin apart from
			// the driver, and serves Ubuntu's archive as another suite.
			name: "mirror",
			output: " nvidia-headless-535-open | 535.309.01-0ubuntu0.22.04.2 | " + mirror + " jammy-updates/restricted arm64 Packages\n" +
				" nvidia-headless-535-open | 535.309.01-1ubuntu1 | " + mirror + " cuda/main arm64 Packages\n",
			version:  "535.309.01",
			wantOurs: []string{"535.309.01-1ubuntu1"},
			wantElse: []string{"535.309.01-0ubuntu0.22.04.2"},
		},
	}
	sources := []string{"https://developer.download.nvidia.com/compute/cuda/repos/ubuntu2204/sbsa", mirror + " cuda/main"}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ours, others := madisonBuilds(tt.output, sources, tt.version)
			if !reflect.DeepEqual(ours, tt.wantOurs) {
				t.Errorf("ours = %v, want %v", ours, tt.wantOurs)
			}
			if !reflect.DeepEqual(others, tt.wantElse) {
				t.Errorf("others = %v, want %v", others, tt.wantElse)
			}
		})
	}
}

func TestMadisonSources(t *testing.T) {
	// apt-cache madison nvidia-driver-pinning-595.91.07, with the fake repository
	// and a mirror too. A source is its URI and suite, whatever the index's
	// architecture.
	output := " nvidia-driver-pinning-595.91.07 | 595.91.07-1ubuntu1 | https://developer.download.nvidia.com/compute/cuda/repos/ubuntu2204/sbsa  Packages\n" +
		" nvidia-driver-pinning-595.91.07 | 595.91.07-1ubuntu1 | file:/fake-repo ./ Packages\n" +
		" nvidia-driver-pinning-595.91.07 | 595.91.07-1ubuntu1 | file:/fake-repo ./ Packages\n" +
		" nvidia-driver-pinning-595.91.07 | 595.91.07-1ubuntu1 | https://mirror.example.com/debian cuda/main all Packages\n" +
		" nvidia-driver-pinning-595.91.07 | 595.91.07-1ubuntu1 | https://mirror.example.com/debian cuda/main arm64 Packages\n"
	want := []string{"file:/fake-repo ./", "https://developer.download.nvidia.com/compute/cuda/repos/ubuntu2204/sbsa", "https://mirror.example.com/debian cuda/main"}
	if got := madisonSources(output, "595.91.07"); !reflect.DeepEqual(got, want) {
		t.Errorf("madisonSources() = %v, want %v", got, want)
	}
	if got := madisonSources(output, "595.91"); got != nil {
		t.Errorf("madisonSources() = %v, want nil for a version with no build", got)
	}
}

func TestKernelCompiler(t *testing.T) {
	tests := []struct {
		name, config, want string
	}{
		{name: "22.04 HWE kernel", config: "CONFIG_CC_IS_GCC=y\nCONFIG_CC_VERSION_TEXT=\"aarch64-linux-gnu-gcc-12 (Ubuntu 12.3.0-1ubuntu1~22.04.3) 12.3.0\"\n", want: "gcc-12"},
		{name: "24.04 kernel", config: "CONFIG_CC_VERSION_TEXT=\"x86_64-linux-gnu-gcc-13 (Ubuntu 13.2.0-23ubuntu4) 13.2.0\"\n", want: "gcc-13"},
		{name: "plain gcc", config: "CONFIG_CC_VERSION_TEXT=\"gcc (Ubuntu 11.4.0-1ubuntu1~22.04) 11.4.0\"\n", want: "gcc"},
		{name: "clang", config: "CONFIG_CC_VERSION_TEXT=\"Ubuntu clang version 18.1.3\"\n", want: ""},
		{name: "no compiler named", config: "CONFIG_CC_IS_GCC=y\n", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := kernelCompiler(tt.config); got != tt.want {
				t.Errorf("kernelCompiler() = %q, want %q", got, tt.want)
			}
		})
	}
}
