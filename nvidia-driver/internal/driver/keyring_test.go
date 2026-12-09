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
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestKeyringChecksumsCoverEverySupportedPlatform(t *testing.T) {
	for _, distro := range supportedDistros {
		for _, arch := range repoArches {
			p := Platform{Distro: distro, RepoArch: arch}
			if got := keyringSHA256[p]; len(got) != 64 {
				t.Errorf("no pinned cuda-keyring checksum for %+v", p)
			}
		}
	}
}

func TestInstallKeyringInstallsAVerifiedDownload(t *testing.T) {
	body := []byte("a cuda-keyring package")
	sum := sha256.Sum256(body)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	}))
	defer server.Close()

	var installed []byte
	runner := &recordingRunner{}
	run := func(ctx context.Context, name string, args ...string) error {
		if name == "apt-get" {
			installed, _ = os.ReadFile(args[len(args)-1])
		}
		return runner.Run(ctx, name, args...)
	}
	err := installKeyring(context.Background(), server.Client(), server.URL+"/cuda-keyring_1.1-1_all.deb", hex.EncodeToString(sum[:]), runFunc(run))
	if err != nil {
		t.Fatal(err)
	}
	// apt-get waits for the dpkg lock, which dpkg -i does not.
	want := []string{"apt-get", "-y", "-q", "-o", "DPkg::Lock::Timeout=600", "install"}
	if len(runner.commands) != 1 || !reflect.DeepEqual(runner.commands[0][:len(want)], want) {
		t.Fatalf("ran %v, want one %v <package>", runner.commands, want)
	}
	path := runner.commands[0][len(runner.commands[0])-1]
	if !strings.HasPrefix(path, "/") {
		t.Errorf("apt-get install %s: apt installs a local package only by its path", path)
	}
	if string(installed) != string(body) {
		t.Errorf("apt-get install got %q, want the downloaded package", installed)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the downloaded package %s is left behind", path)
	}
}

func TestInstallKeyringRefusesAnUnexpectedChecksum(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("not the keyring"))
	}))
	defer server.Close()

	runner := &recordingRunner{}
	want := "d93190d50b98ad4699ff40f4f7af50f16a76dac3bb8da1eaaf366d47898ff8df"
	err := installKeyring(context.Background(), server.Client(), server.URL+"/k.deb", want, runner)
	assertError(t, err, "has checksum ")
	assertError(t, err, "expected "+want+"; refusing to install it")
	if len(runner.commands) != 0 {
		t.Errorf("ran %v after a checksum mismatch, want nothing", runner.commands)
	}
}

func TestInstallKeyringReportsAFailedDownload(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	runner := &recordingRunner{}
	url := server.URL + "/k.deb"
	err := installKeyring(context.Background(), server.Client(), url, "00", runner)
	assertError(t, err, "could not download "+url)
	assertError(t, err, "404")
	if len(runner.commands) != 0 {
		t.Errorf("ran %v after a failed download, want nothing", runner.commands)
	}
}

// runFunc adapts a function to a Runner whose Output is unused.
type runFunc func(ctx context.Context, name string, args ...string) error

func (f runFunc) Run(ctx context.Context, name string, args ...string) error {
	return f(ctx, name, args...)
}

func (f runFunc) Output(ctx context.Context, name string, args ...string) (string, error) {
	return "", f(ctx, name, args...)
}
