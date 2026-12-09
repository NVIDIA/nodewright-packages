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
	"regexp"
	"strconv"
	"strings"
)

// Version is an NVIDIA driver version, such as 595.91.07.
type Version string

// unversionedFrom is the first branch whose CUDA repository packages do not
// carry the branch in their names: nvidia-headless-open rather than
// nvidia-headless-580-open.
const unversionedFrom = 590

var versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+(\.[0-9]+)?$`)

// ParseVersion reads the driver-version configMap value. The agent writes a
// value to a file with the trailing newline a YAML block scalar gives it.
func ParseVersion(raw string) (Version, error) {
	value := strings.TrimRight(raw, "\r\n")
	if value == "" {
		return "", errors.New("configMap key driver-version is required, for example 595.91.07")
	}
	if !versionPattern.MatchString(value) {
		return "", fmt.Errorf("configMap key driver-version '%s' is not a driver version such as 595.91.07", value)
	}
	return Version(value), nil
}

// Packages returns the open headless driver as the CUDA repository names it
// for this version: the metapackage, its userspace and its DKMS module source.
func (v Version) Packages() []string {
	suffix := v.suffix()
	return []string{
		"nvidia-headless" + suffix + "-open",
		"nvidia-headless-no-dkms" + suffix + "-open",
		"nvidia-dkms" + suffix + "-open",
	}
}

// Source returns the source package the driver's packages are built from,
// which carries the branch as their names do: nvidia-graphics-drivers-580 for
// 580.126.20, nvidia-graphics-drivers for 595.91.07.
func (v Version) Source() string {
	return "nvidia-graphics-drivers" + v.suffix()
}

// branch returns the version's branch: 595 for 595.91.07.
func (v Version) branch() string {
	branch, _, _ := strings.Cut(string(v), ".")
	return branch
}

// suffix returns "-<branch>" for a branch whose package names carry it, or "".
func (v Version) suffix() string {
	if n, err := strconv.Atoi(v.branch()); err != nil || n < unversionedFrom {
		return "-" + v.branch()
	}
	return ""
}

// Pinning returns the package that pins every driver package to this version.
func (v Version) Pinning() string {
	return "nvidia-driver-pinning-" + string(v)
}

// configValue returns a configMap key as the agent wrote it, or "" when the
// key is not set.
func configValue(dir, key string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, key))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading configMap key %s: %w", key, err)
	}
	return string(data), nil
}
