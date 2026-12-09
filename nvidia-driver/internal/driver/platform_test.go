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

func TestParseOSRelease(t *testing.T) {
	content := `# a comment
NAME="Ubuntu"
VERSION_ID="24.04"
ID=ubuntu
PRETTY_NAME='Ubuntu 24.04.1 LTS'

not a pair
`
	want := map[string]string{
		"NAME":        "Ubuntu",
		"VERSION_ID":  "24.04",
		"ID":          "ubuntu",
		"PRETTY_NAME": "Ubuntu 24.04.1 LTS",
	}
	if got := parseOSRelease(content); !reflect.DeepEqual(got, want) {
		t.Errorf("parseOSRelease() = %v, want %v", got, want)
	}
}

func TestDetectPlatform(t *testing.T) {
	const supported = "this package supports Ubuntu 22.04, 24.04 and 26.04"
	ubuntu := func(v string) string { return "NAME=\"Ubuntu\"\nID=ubuntu\nVERSION_ID=\"" + v + "\"\n" }
	tests := []struct {
		name      string
		osRelease string
		dpkgArch  string
		want      Platform
		err       string
	}{
		{name: "jammy amd64", osRelease: ubuntu("22.04"), dpkgArch: "amd64", want: Platform{Distro: "ubuntu2204", RepoArch: "x86_64"}},
		{name: "noble arm64", osRelease: ubuntu("24.04"), dpkgArch: "arm64", want: Platform{Distro: "ubuntu2404", RepoArch: "sbsa"}},
		{name: "resolute amd64", osRelease: ubuntu("26.04"), dpkgArch: "amd64\n", want: Platform{Distro: "ubuntu2604", RepoArch: "x86_64"}},
		{name: "focal", osRelease: ubuntu("20.04"), dpkgArch: "amd64", err: "Ubuntu 20.04 is not supported; " + supported},
		{
			name:      "debian",
			osRelease: "NAME=\"Debian GNU/Linux\"\nID=debian\nVERSION_ID=\"12\"\n",
			dpkgArch:  "amd64",
			err:       "Debian GNU/Linux 12 is not supported",
		},
		{name: "no name", osRelease: "ID=plan9\n", dpkgArch: "amd64", err: "plan9 is not supported"},
		{name: "ppc64el", osRelease: ubuntu("24.04"), dpkgArch: "ppc64el", err: "architecture ppc64el is not supported"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := detectPlatform(tt.osRelease, tt.dpkgArch)
			assertError(t, err, tt.err)
			if got != tt.want {
				t.Errorf("detectPlatform() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestRepoURL(t *testing.T) {
	noble := Platform{Distro: "ubuntu2404", RepoArch: "sbsa"}
	tests := []struct {
		name       string
		configured string
		want       string
		set        bool
		err        string
	}{
		{name: "NVIDIA's repository by default", want: "https://developer.download.nvidia.com/compute/cuda/repos/ubuntu2404/sbsa"},
		{name: "mirror", configured: "https://mirror.example.com/cuda\n", want: "https://mirror.example.com/cuda", set: true},
		{name: "trailing slash", configured: "https://mirror.example.com/cuda/", want: "https://mirror.example.com/cuda", set: true},
		{name: "two URLs", configured: "https://a.example.com https://b.example.com", err: "configMap key repo-url 'https://a.example.com https://b.example.com' must be one URL"},
		{name: "two lines", configured: "https://a.example.com\nhttps://b.example.com\n", err: "must be one URL"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, set, err := repoURL(tt.configured, noble)
			assertError(t, err, tt.err)
			if got != tt.want || set != tt.set {
				t.Errorf("repoURL(%q) = %q, %v; want %q, %v", tt.configured, got, set, tt.want, tt.set)
			}
		})
	}
}

func TestSourcesMention(t *testing.T) {
	sources := map[string]string{
		"/etc/apt/sources.list":                  "deb http://archive.ubuntu.com/ubuntu noble main\n",
		"/etc/apt/sources.list.d/cuda.sources":   "Types: deb\nURIs: https://mirror.example.com/cuda/\n",
		"/etc/apt/sources.list.d/fake-repo.list": "deb [trusted=yes] file:/fake-repo ./\n",
	}
	tests := []struct {
		url  string
		want bool
	}{
		{"https://mirror.example.com/cuda", true},
		{"file:/fake-repo", true},
		{"https://elsewhere.example.com/cuda", false},
	}
	for _, tt := range tests {
		if got := sourcesMention(sources, tt.url); got != tt.want {
			t.Errorf("sourcesMention(%q) = %v, want %v", tt.url, got, tt.want)
		}
	}
}

func TestReadAptSources(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"sources.list":                 "deb http://archive.ubuntu.com/ubuntu noble main\n",
		"sources.list.d/cuda.sources":  "URIs: https://mirror.example.com/cuda\n",
		"sources.list.d/fake.list":     "deb file:/fake-repo ./\n",
		"sources.list.d/old.list.save": "deb https://disabled.example.com ./\n",
		"sources.list.d/notes.txt":     "deb https://ignored.example.com ./\n",
	}
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := readAptSources(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for path := range got {
		rel, _ := filepath.Rel(dir, path)
		names = append(names, rel)
	}
	want := []string{"sources.list", "sources.list.d/cuda.sources", "sources.list.d/fake.list"}
	if !sameSet(names, want) {
		t.Errorf("readAptSources() read %v, want %v: apt reads only .list and .sources files", names, want)
	}
}

func TestReadAptSourcesWithoutSourcesList(t *testing.T) {
	got, err := readAptSources(t.TempDir())
	if err != nil || len(got) != 0 {
		t.Errorf("readAptSources() of an empty directory = %v, %v; want nothing and no error", got, err)
	}
}
