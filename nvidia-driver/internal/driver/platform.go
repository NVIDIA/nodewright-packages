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
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
)

// nvidiaRepos is NVIDIA's CUDA apt repository, one directory per Platform.
const nvidiaRepos = "https://developer.download.nvidia.com/compute/cuda/repos"

// Platform names a directory of NVIDIA's CUDA repository: <Distro>/<RepoArch>.
type Platform struct {
	Distro   string
	RepoArch string
}

// supportedDistros are the CUDA repository directories this package installs from.
var supportedDistros = []string{"ubuntu2204", "ubuntu2404", "ubuntu2604"}

// repoArches maps a Debian architecture to its CUDA repository directory.
var repoArches = map[string]string{"amd64": "x86_64", "arm64": "sbsa"}

// detectPlatform maps /etc/os-release and `dpkg --print-architecture` to a
// directory of NVIDIA's repository, refusing a host this package does not support.
func detectPlatform(osRelease, dpkgArch string) (Platform, error) {
	fields := parseOSRelease(osRelease)
	id, versionID := fields["ID"], fields["VERSION_ID"]
	distro := "ubuntu" + strings.ReplaceAll(versionID, ".", "")
	if id != "ubuntu" || !slices.Contains(supportedDistros, distro) {
		name := cmp.Or(fields["NAME"], id, "unknown")
		return Platform{}, fmt.Errorf("%s is not supported; this package supports Ubuntu 22.04, 24.04 and 26.04",
			strings.TrimSpace(name+" "+versionID))
	}
	arch := strings.TrimSpace(dpkgArch)
	repoArch, ok := repoArches[arch]
	if !ok {
		return Platform{}, fmt.Errorf("architecture %s is not supported; this package supports amd64 and arm64", arch)
	}
	return Platform{Distro: distro, RepoArch: repoArch}, nil
}

// parseOSRelease reads the KEY=value lines of os-release(5).
func parseOSRelease(content string) map[string]string {
	fields := map[string]string{}
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
			value = value[1 : len(value)-1]
		}
		fields[key] = value
	}
	return fields
}

// repoURL returns the repository to install from: the repo-url configMap
// value, or NVIDIA's repository for the platform when it is not set. set
// reports whether it came from the configMap.
func repoURL(configured string, p Platform) (url string, set bool, err error) {
	url = strings.TrimRight(configured, "\r\n")
	if url == "" {
		return nvidiaRepos + "/" + p.Distro + "/" + p.RepoArch, false, nil
	}
	if strings.ContainsFunc(url, unicode.IsSpace) {
		return "", false, fmt.Errorf("configMap key repo-url '%s' must be one URL", url)
	}
	return strings.TrimSuffix(url, "/"), true, nil
}

// readAptSources returns the apt source files under dir (/etc/apt), path to
// content: sources.list and the .list and .sources files apt reads from
// sources.list.d.
func readAptSources(dir string) (map[string]string, error) {
	paths := []string{filepath.Join(dir, "sources.list")}
	for _, pattern := range []string{"*.list", "*.sources"} {
		matches, err := filepath.Glob(filepath.Join(dir, "sources.list.d", pattern))
		if err != nil {
			return nil, err
		}
		paths = append(paths, matches...)
	}
	sources := map[string]string{}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading apt sources: %w", err)
		}
		sources[path] = string(data)
	}
	return sources, nil
}

// sourcesMention reports whether any apt source names url.
func sourcesMention(sources map[string]string, url string) bool {
	for _, content := range sources {
		if strings.Contains(content, url) {
			return true
		}
	}
	return false
}
