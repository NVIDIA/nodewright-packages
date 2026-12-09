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
	"strconv"
	"strings"
	"unicode"
)

// bootKernels returns the kernels the driver's module must be built for: the
// running kernel, and the newest kernel in /boot when that is newer, since the
// reboot that loads the driver boots it. DKMS builds for both, but skips a
// kernel without headers and still succeeds. boot lists the names in /boot.
func bootKernels(running string, boot []string) []string {
	newest := running
	for _, name := range boot {
		release, ok := strings.CutPrefix(name, "vmlinuz-")
		if !ok {
			release, ok = strings.CutPrefix(name, "vmlinux-")
		}
		if ok && compareVersions(release, newest) > 0 {
			newest = release
		}
	}
	if newest == running {
		return []string{running}
	}
	return []string{running, newest}
}

// compareVersions orders kernel releases as `sort -V` does: runs of digits by
// value, everything else byte by byte.
func compareVersions(a, b string) int {
	for a != "" && b != "" {
		var x, y string
		x, a = leadingRun(a)
		y, b = leadingRun(b)
		if c := compareRun(x, y); c != 0 {
			return c
		}
	}
	return strings.Compare(a, b)
}

func leadingRun(s string) (run, rest string) {
	digit := unicode.IsDigit(rune(s[0]))
	i := 1
	for i < len(s) && unicode.IsDigit(rune(s[i])) == digit {
		i++
	}
	return s[:i], s[i:]
}

func compareRun(x, y string) int {
	nx, errX := strconv.ParseUint(x, 10, 64)
	ny, errY := strconv.ParseUint(y, 10, 64)
	if errX == nil && errY == nil {
		switch {
		case nx < ny:
			return -1
		case nx > ny:
			return 1
		}
		return 0
	}
	return strings.Compare(x, y)
}
