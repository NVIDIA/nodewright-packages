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

// Command nvidia-driver is every step of the nvidia-driver package. NodeWright
// runs it on the host with the lifecycle step as its argument, as config.json
// names it:
//
//	nvidia-driver config | config-check | post-interrupt | post-interrupt-check | uninstall | uninstall-check
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/NVIDIA/nodewright-packages/nvidia-driver/internal/driver"
)

// stateDir holds what this package installed. It is outside the package's
// own directory, which the agent replaces with each version.
const stateDir = "/var/lib/nodewright-packages/nvidia-driver"

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("nvidia-driver", flag.ContinueOnError)
	flags.SetOutput(stderr)
	fsRoot := flags.String("fs-root", "", "prefix for the /proc and /sys paths that show the loaded module and the GPUs; for tests")

	d := &driver.Driver{
		Runner:     driver.ExecRunner{Stdout: stdout, Stderr: stderr},
		HTTP:       &http.Client{Timeout: time.Minute},
		Out:        stdout,
		StateDir:   stateDir,
		AptDir:     "/etc/apt",
		OSRelease:  "/etc/os-release",
		BootDir:    "/boot",
		ModulesDir: "/lib/modules",
		DpkgDir:    "/var/lib/dpkg",
	}
	steps := map[string]func(context.Context) error{
		"config":               d.Config,
		"config-check":         d.ConfigCheck,
		"post-interrupt":       d.PostInterrupt,
		"post-interrupt-check": d.PostInterruptCheck,
		"uninstall":            d.Uninstall,
		"uninstall-check":      d.UninstallCheck,
	}
	names := make([]string, 0, len(steps))
	for name := range steps {
		names = append(names, name)
	}
	slices.Sort(names)
	flags.Usage = func() {
		fmt.Fprintf(stderr, "usage: nvidia-driver [-fs-root DIR] %s\n", strings.Join(names, " | "))
		flags.PrintDefaults()
	}

	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 1 {
		flags.Usage()
		return 2
	}
	step, ok := steps[flags.Arg(0)]
	if !ok {
		fmt.Fprintf(stderr, "nvidia-driver: unknown step %q\n", flags.Arg(0))
		flags.Usage()
		return 2
	}
	d.FSRoot = *fsRoot
	if dir := os.Getenv("SKYHOOK_DIR"); dir != "" {
		d.ConfigDir = filepath.Join(dir, "configmaps")
	}
	if err := step(ctx); err != nil {
		fmt.Fprintf(stderr, "nvidia-driver: %v\n", err)
		return 1
	}
	return 0
}
