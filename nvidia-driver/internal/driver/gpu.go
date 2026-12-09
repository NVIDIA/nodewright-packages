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
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// nvidiaVendor is NVIDIA's PCI vendor ID.
const nvidiaVendor = "0x10de"

// gpuClasses are the PCI classes of a GPU: VGA and 3D controllers. An NVSwitch
// is a bridge, and its GPU audio function a multimedia device; neither counts.
var gpuClasses = []string{"0x0300", "0x0302"}

// loadedVersion returns the version of the NVIDIA kernel module the host is running.
func loadedVersion(fsRoot string) (string, error) {
	data, err := os.ReadFile(filepath.Join(fsRoot, "/sys/module/nvidia/version"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", errors.New("the NVIDIA module is not loaded; the node has not rebooted since the install, or the module failed to load (see dmesg)")
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(data)), nil
}

// countGPUs counts the NVIDIA GPUs on the PCI bus, other than those bound to
// vfio-pci for a virtual machine.
func countGPUs(fsRoot string) (int, error) {
	devices := filepath.Join(fsRoot, "/sys/bus/pci/devices")
	entries, err := os.ReadDir(devices)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	count := 0
	for _, entry := range entries {
		vendor, err := readTrimmed(filepath.Join(devices, entry.Name(), "vendor"))
		if err != nil || vendor != nvidiaVendor {
			continue
		}
		class, err := readTrimmed(filepath.Join(devices, entry.Name(), "class"))
		if err != nil {
			continue
		}
		// A GPU passed through to a virtual machine is not this host's to drive.
		if bound, err := os.Readlink(filepath.Join(devices, entry.Name(), "driver")); err == nil && filepath.Base(bound) == "vfio-pci" {
			continue
		}
		for _, prefix := range gpuClasses {
			if strings.HasPrefix(class, prefix) {
				count++
				break
			}
		}
	}
	return count, nil
}

// checkSMI reads `nvidia-smi --query-gpu=driver_version --format=csv,noheader`
// and checks that it sees every GPU on the PCI bus running version v.
func checkSMI(output string, v Version, expected int) error {
	seen := 0
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if line != string(v) {
			return fmt.Errorf("nvidia-smi reports driver %s, expected %s", line, v)
		}
		seen++
	}
	if seen != expected {
		return fmt.Errorf("nvidia-smi sees %d of %d NVIDIA GPUs on the PCI bus", seen, expected)
	}
	return nil
}

func readTrimmed(path string) (string, error) {
	data, err := os.ReadFile(path)
	return strings.TrimSpace(string(data)), err
}

// foreignModule reports whether a loaded NVIDIA module belongs to a driver this
// package did not install: it is none of the versions this package may have
// loaded during this boot (State.Modules). Packages this package installed
// say nothing about the module: a first install that failed leaves the pin.
func foreignModule(loaded string, modules []Version) bool {
	return loaded != "" && !slices.Contains(modules, Version(loaded))
}

// bootID returns the ID the kernel gives the current boot.
func bootID(fsRoot string) (string, error) {
	id, err := readTrimmed(filepath.Join(fsRoot, "/proc/sys/kernel/random/boot_id"))
	if err != nil {
		return "", fmt.Errorf("reading the boot ID: %w", err)
	}
	return id, nil
}
