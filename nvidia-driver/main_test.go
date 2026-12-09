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

package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunRejectsAnUnknownStep(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"apply"}, &stdout, &stderr); code != 2 {
		t.Errorf("run(apply) = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), `unknown step "apply"`) || !strings.Contains(stderr.String(), "config-check") {
		t.Errorf("stderr does not name the step and list the steps:\n%s", stderr.String())
	}
}

func TestRunNeedsOneStep(t *testing.T) {
	for _, args := range [][]string{nil, {"config", "uninstall"}} {
		var stdout, stderr bytes.Buffer
		if code := run(context.Background(), args, &stdout, &stderr); code != 2 {
			t.Errorf("run(%v) = %d, want 2", args, code)
		}
	}
}

func TestRunReportsAFailedStep(t *testing.T) {
	t.Setenv("SKYHOOK_DIR", t.TempDir()) // no configmaps, so no driver-version
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"config-check"}, &stdout, &stderr); code != 1 {
		t.Errorf("run(config-check) = %d, want 1", code)
	}
	want := "nvidia-driver: configMap key driver-version is required"
	if !strings.Contains(stderr.String(), want) {
		t.Errorf("stderr = %q, want it to contain %q", stderr.String(), want)
	}
}

func TestRunReadsConfigMapsFromSkyhookDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "configmaps"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "configmaps", "driver-version"), []byte("latest\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SKYHOOK_DIR", dir)
	var stdout, stderr bytes.Buffer
	run(context.Background(), []string{"post-interrupt-check"}, &stdout, &stderr)
	if !strings.Contains(stderr.String(), "'latest' is not a driver version") {
		t.Errorf("stderr = %q, want the configured value rejected", stderr.String())
	}
}
