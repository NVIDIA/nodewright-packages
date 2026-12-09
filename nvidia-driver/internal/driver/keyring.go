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
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// keyringDeb is the cuda-keyring package, which installs NVIDIA's signing key
// and the repository as an apt source. Its keys do not expire.
const keyringDeb = "cuda-keyring_1.1-1_all.deb"

// keyringSHA256 pins keyringDeb per repository directory, as the repository's
// own index lists it.
var keyringSHA256 = map[Platform]string{
	{Distro: "ubuntu2204", RepoArch: "x86_64"}: "d93190d50b98ad4699ff40f4f7af50f16a76dac3bb8da1eaaf366d47898ff8df",
	{Distro: "ubuntu2204", RepoArch: "sbsa"}:   "36d1aed84dfcf93ee9a0212d149f1c4187db92e03ab96a759ec0689aa438fd9e",
	{Distro: "ubuntu2404", RepoArch: "x86_64"}: "d2a6b11c096396d868758b86dab1823b25e14d70333f1dfa74da5ddaf6a06dba",
	{Distro: "ubuntu2404", RepoArch: "sbsa"}:   "6ea7d2737648936820e85677177957a0f6521b840d98eb0bbae0a4f003fa7249",
	{Distro: "ubuntu2604", RepoArch: "x86_64"}: "f7f474b5f6a4adf987aa587920df00e713285958ef6a913dda1945a544a3099e",
	{Distro: "ubuntu2604", RepoArch: "sbsa"}:   "bf74da243be6737d338a8e6f03469eb983825bba7b6dbd0b6d6a6f60229cbb6e",
}

// maxKeyringSize bounds the download; the package is a few kilobytes.
const maxKeyringSize = 1 << 20

func keyringURL(p Platform) string {
	return nvidiaRepos + "/" + p.Distro + "/" + p.RepoArch + "/" + keyringDeb
}

// installKeyring downloads the cuda-keyring package from url and installs it
// only if its SHA-256 is want. apt-get installs it, rather than dpkg -i, so
// the install waits for the dpkg lock like every other.
func installKeyring(ctx context.Context, client *http.Client, url, want string, run Runner) error {
	body, err := download(ctx, client, url)
	if err != nil {
		return fmt.Errorf("could not download %s: %w", url, err)
	}
	sum := sha256.Sum256(body)
	if got := hex.EncodeToString(sum[:]); got != want {
		return fmt.Errorf("%s has checksum %s, expected %s; refusing to install it", url, got, want)
	}
	dir, err := os.MkdirTemp("", "nvidia-driver-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, keyringDeb)
	if err := os.WriteFile(path, body, 0o644); err != nil {
		return err
	}
	return run.Run(ctx, "apt-get", append(slices.Clone(apt), "install", path)...)
}

// download fetches url, retrying a failed connection or a server error.
func download(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	const attempts = 3
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		body, retry, err := get(ctx, client, url)
		if err == nil {
			return body, nil
		}
		lastErr = err
		if !retry || attempt == attempts {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt) * 2 * time.Second):
		}
	}
	return nil, lastErr
}

func get(ctx context.Context, client *http.Client, url string) (body []byte, retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, true, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		retry := resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests
		return nil, retry, fmt.Errorf("%s", resp.Status)
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxKeyringSize))
	return body, true, err
}
