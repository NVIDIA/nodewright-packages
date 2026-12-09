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

func TestParseVersion(t *testing.T) {
	const required = "configMap key driver-version is required, for example 595.91.07"
	tests := []struct {
		name string
		raw  string
		want Version
		err  string
	}{
		{name: "three parts", raw: "595.91.07", want: "595.91.07"},
		{name: "two parts", raw: "580.65", want: "580.65"},
		{name: "trailing newline of a configMap file", raw: "595.91.07\n", want: "595.91.07"},
		{name: "trailing CRLF", raw: "595.91.07\r\n", want: "595.91.07"},
		{name: "empty", raw: "", err: required},
		{name: "only a newline", raw: "\n", err: required},
		{name: "word", raw: "latest", err: "configMap key driver-version 'latest' is not a driver version such as 595.91.07"},
		{name: "branch", raw: "595", err: "'595' is not a driver version"},
		{name: "package version", raw: "595.91.07-1", err: "'595.91.07-1' is not a driver version"},
		{name: "shell", raw: "595.91.07; reboot", err: "is not a driver version"},
		{name: "two words", raw: "595.91.07 595.112.07", err: "is not a driver version"},
		{name: "two lines", raw: "595.91.07\n595.112.07\n", err: "is not a driver version"},
		{name: "leading space", raw: " 595.91.07", err: "is not a driver version"},
		{name: "four parts", raw: "595.91.07.1", err: "is not a driver version"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseVersion(tt.raw)
			assertError(t, err, tt.err)
			if got != tt.want {
				t.Errorf("ParseVersion(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}

func TestVersionPackages(t *testing.T) {
	unversioned := []string{"nvidia-headless-open", "nvidia-headless-no-dkms-open", "nvidia-dkms-open"}
	tests := []struct {
		version Version
		want    []string
	}{
		{"595.91.07", unversioned},
		{"590.44.01", unversioned},
		{"580.126.20", []string{"nvidia-headless-580-open", "nvidia-headless-no-dkms-580-open", "nvidia-dkms-580-open"}},
		{"570.211.01", []string{"nvidia-headless-570-open", "nvidia-headless-no-dkms-570-open", "nvidia-dkms-570-open"}},
	}
	for _, tt := range tests {
		t.Run(string(tt.version), func(t *testing.T) {
			if got := tt.version.Packages(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Packages() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestVersionSource(t *testing.T) {
	tests := map[Version]string{
		"595.91.07":  "nvidia-graphics-drivers",
		"590.44.01":  "nvidia-graphics-drivers",
		"580.126.20": "nvidia-graphics-drivers-580",
		"570.211.01": "nvidia-graphics-drivers-570",
	}
	for version, want := range tests {
		if got := version.Source(); got != want {
			t.Errorf("%s.Source() = %q, want %q", version, got, want)
		}
	}
}

func TestVersionPinning(t *testing.T) {
	if got := Version("595.91.07").Pinning(); got != "nvidia-driver-pinning-595.91.07" {
		t.Errorf("Pinning() = %q", got)
	}
}

func TestConfigValue(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "driver-version"), []byte("595.91.07\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := configValue(dir, "driver-version")
	if err != nil || got != "595.91.07\n" {
		t.Errorf("configValue(driver-version) = %q, %v", got, err)
	}
	got, err = configValue(dir, "repo-url")
	if err != nil || got != "" {
		t.Errorf("configValue of a missing key = %q, %v; want empty and no error", got, err)
	}
}
