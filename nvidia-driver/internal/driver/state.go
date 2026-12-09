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
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// Status is where this package left the driver on a host.
type Status string

const (
	// StatusIncomplete records an install that started and did not finish.
	StatusIncomplete Status = "incomplete"
	// StatusInstalled records an install that finished and passed its check.
	StatusInstalled Status = "installed"
	// StatusUninstalled records that uninstall removed what this package installed,
	// and gave up its claim to it.
	StatusUninstalled Status = "uninstalled"
)

// stateFile is the state's name in the state directory.
const stateFile = "state.json"

// State is what this package installed on a host. It survives the package's
// own removal, so a later version can tell its predecessor's driver from a
// driver something else installed.
type State struct {
	Status  Status  `json:"status,omitempty"`
	Version Version `json:"version,omitempty"`
	// Owned lists the packages this package installed and has not removed.
	Owned []string `json:"owned,omitempty"`
	// Removed lists the packages uninstall removed, for uninstall-check. They
	// are no longer this package's: the same packages installed again by other
	// means are another driver.
	Removed []string `json:"removed,omitempty"`
	// Boot is the ID of the boot Modules describes.
	Boot string `json:"boot,omitempty"`
	// Modules lists the versions whose module this package may have loaded
	// during that boot: the one it had installed when the boot began, and each
	// one config has installed since. A module stays loaded after its packages
	// go, until the next reboot.
	Modules []Version `json:"modules,omitempty"`
	// Reload lists the driver's modules, other than nvidia, that a module swap
	// during that boot unloaded and has not loaded again, because the kernel
	// refused to unload nvidia or the swap was killed. The next swap loads them.
	Reload []string `json:"reload,omitempty"`
}

// atBoot returns the state as of boot, the ID of the boot the host is in,
// where loaded is the version of the module it runs, or "".
func (s State) atBoot(boot, loaded string) State {
	if s.Boot == boot {
		return s
	}
	// The boot loaded the module of the driver installed when it began. That is
	// this package's if the package had installed it, or begun to, before.
	ours := loaded != "" && s.Status != StatusUninstalled &&
		(Version(loaded) == s.Version || slices.Contains(s.Modules, Version(loaded)))
	s.Boot, s.Modules, s.Reload = boot, nil, nil
	if ours {
		s.Modules = []Version{Version(loaded)}
	}
	return s
}

// loadState reads the state, or returns the zero State when this package has
// never run on the host.
func loadState(dir string) (State, error) {
	path := filepath.Join(dir, stateFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return State{}, nil
	}
	var s State
	if err == nil {
		err = json.Unmarshal(data, &s)
	}
	if err != nil {
		return State{}, fmt.Errorf("reading %s: %w", path, err)
	}
	return s, nil
}

// saveState replaces the state atomically, so a crash leaves the old state or
// the new one and never half of either.
func saveState(dir string, s State) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, stateFile+".*")
	if err != nil {
		return fmt.Errorf("writing state: %w", err)
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(append(data, '\n'))
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(dir, stateFile))
	}
	if err != nil {
		return fmt.Errorf("writing state: %w", err)
	}
	return nil
}
