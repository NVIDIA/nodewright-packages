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
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// scriptedRunner answers Output with the output scripted for the command line.
type scriptedRunner struct {
	outputs map[string]string
}

func (r *scriptedRunner) Run(context.Context, string, ...string) error { return nil }

func (r *scriptedRunner) Output(_ context.Context, name string, args ...string) (string, error) {
	command := strings.Join(append([]string{name}, args...), " ")
	if output, ok := r.outputs[command]; ok {
		return output, nil
	}
	return "", fmt.Errorf("unscripted command: %s", command)
}

func TestRemovableKeepsOnlyTheHelpersAnotherPackageNeeds(t *testing.T) {
	// A 595.91.07 driver this package installed, nvidia-imex installed by an
	// administrator, and the 580.126.20 pin a switch has just installed. apt's
	// purge simulations are those NVIDIA's repository gives on Ubuntu 24.04:
	// with the other pin in place, apt repairs what a purge breaks by moving
	// packages to their new candidates.
	owned := []string{
		"libnvidia-cfg1", "libnvidia-compute", "libnvidia-gpucomp", "nvidia-dkms-open", "nvidia-firmware",
		"nvidia-headless-no-dkms-open", "nvidia-headless-open", "nvidia-kernel-common", "nvidia-kernel-source-open",
		"nvidia-modprobe", "nvidia-persistenced",
	}
	var pkgs []Package
	for _, name := range owned {
		source := "nvidia-graphics-drivers"
		if name == "nvidia-modprobe" || name == "nvidia-persistenced" {
			source = name
		}
		pkgs = append(pkgs, Package{Name: name, Status: "installed", Source: source, Version: "595.91.07-1ubuntu1"})
	}
	pkgs = append(pkgs, Package{Name: "nvidia-imex", Status: "installed", Source: "nvidia-imex", Version: "595.91.07-1ubuntu1"})
	purge := func(names ...string) string { return "apt-get -s purge " + strings.Join(names, " ") }
	var all strings.Builder
	for _, name := range owned {
		fmt.Fprintf(&all, "Purg %s [595.91.07-1ubuntu1]\n", name)
	}
	all.WriteString("Inst nvidia-imex [595.91.07-1ubuntu1] (580.126.20-1 NVIDIA CUDA:developer.download.nvidia.com [arm64])\n")
	runner := &scriptedRunner{outputs: map[string]string{
		purge(owned...): all.String(),
		purge("nvidia-modprobe"): "Purg nvidia-headless-open [595.91.07-1ubuntu1]\n" +
			"Purg nvidia-dkms-open [595.91.07-1ubuntu1]\n" +
			"Inst nvidia-imex [595.91.07-1ubuntu1] (580.126.20-1 NVIDIA CUDA:developer.download.nvidia.com [arm64])\n" +
			"Purg nvidia-modprobe [595.91.07-1ubuntu1]\n" +
			"Inst nvidia-firmware [595.91.07-1ubuntu1] (620.70.10-1ubuntu1 NVIDIA CUDA:developer.download.nvidia.com [arm64])\n",
		purge("nvidia-persistenced"): "Purg nvidia-headless-open [595.91.07-1ubuntu1]\n" +
			"Purg libnvidia-compute [595.91.07-1ubuntu1]\n" +
			"Purg nvidia-persistenced [595.91.07-1ubuntu1]\n" +
			"Inst libnvidia-cfg1 [595.91.07-1ubuntu1] (620.70.10-1ubuntu1 NVIDIA CUDA:developer.download.nvidia.com [arm64])\n" +
			"Inst libnvidia-gpucomp [595.91.07-1ubuntu1] (620.70.10-1ubuntu1 NVIDIA CUDA:developer.download.nvidia.com [arm64])\n",
	}}
	d := &Driver{Runner: runner}
	remove, keep, err := d.removable(context.Background(), pkgs, owned)
	assertError(t, err, "")
	if want := []string{"nvidia-modprobe"}; !reflect.DeepEqual(keep, want) {
		t.Errorf("keep = %v, want %v: only a change to a package this package does not own makes a helper needed", keep, want)
	}
	if want := unexpected(owned, []string{"nvidia-modprobe"}); !reflect.DeepEqual(remove, want) {
		t.Errorf("remove = %v, want %v", remove, want)
	}
}
