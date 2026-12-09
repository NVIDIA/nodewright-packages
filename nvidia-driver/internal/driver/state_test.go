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

func TestStateRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "state")
	want := State{
		Status:  StatusInstalled,
		Version: "595.91.07",
		Owned:   []string{"nvidia-dkms-open", "libnvidia-compute"},
		Removed: []string{"nvidia-dkms-580-open"},
		Boot:    "1b9c3c2e-5f0d-4a52-9d1e-7f4f3f0c9a61",
		Modules: []Version{"580.126.20", "595.91.07"},
	}
	if err := saveState(dir, want); err != nil {
		t.Fatal(err)
	}
	got, err := loadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("loadState() = %+v, want %+v", got, want)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("state directory holds %d files, want only the state file", len(entries))
	}
}

func TestStateAtBoot(t *testing.T) {
	tests := []struct {
		name   string
		state  State
		loaded string
		want   []Version
	}{
		{
			name:   "the same boot keeps every version installed during it",
			state:  State{Status: StatusInstalled, Version: "580.126.20", Boot: "b1", Modules: []Version{"595.91.07", "580.126.20"}},
			loaded: "595.91.07",
			want:   []Version{"595.91.07", "580.126.20"},
		},
		{
			name:   "a new boot loaded the installed version",
			state:  State{Status: StatusInstalled, Version: "595.91.07", Boot: "b0", Modules: []Version{"580.126.20", "595.91.07"}},
			loaded: "595.91.07",
			want:   []Version{"595.91.07"},
		},
		{
			name:   "a new boot loaded a version an unfinished install built",
			state:  State{Status: StatusIncomplete, Version: "580.126.20", Boot: "b0", Modules: []Version{"580.126.20", "595.91.07"}},
			loaded: "595.91.07",
			want:   []Version{"595.91.07"},
		},
		{
			name:   "a new boot loaded a module of another driver",
			state:  State{Status: StatusInstalled, Version: "595.91.07", Boot: "b0", Modules: []Version{"595.91.07"}},
			loaded: "580.105.08",
		},
		{
			name:   "a new boot after uninstall",
			state:  State{Status: StatusUninstalled, Version: "595.91.07", Boot: "b0", Modules: []Version{"595.91.07"}},
			loaded: "595.91.07",
		},
		{
			name:  "a new boot with no module loaded",
			state: State{Status: StatusInstalled, Version: "595.91.07", Boot: "b0", Modules: []Version{"595.91.07"}},
		},
		{
			name:   "a host this package never touched",
			loaded: "580.105.08",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.state.atBoot("b1", tt.loaded)
			if got.Boot != "b1" || !reflect.DeepEqual(got.Modules, tt.want) {
				t.Errorf("atBoot() = boot %q, modules %v; want boot b1, modules %v", got.Boot, got.Modules, tt.want)
			}
			if got.Status != tt.state.Status || got.Version != tt.state.Version {
				t.Errorf("atBoot() changed the status or version: %+v", got)
			}
		})
	}
}

func TestStateAtBootForgetsTheModulesToLoadAgain(t *testing.T) {
	s := State{Status: StatusInstalled, Version: "595.58.03", Boot: "b0", Modules: []Version{"595.58.03"}, Reload: []string{"nvidia_uvm"}}

	if got := s.atBoot("b0", "595.58.03").Reload; len(got) != 1 {
		t.Errorf("the same boot lost the modules to load again: %q", got)
	}
	if got := s.atBoot("b1", "595.58.03").Reload; len(got) != 0 {
		t.Errorf("a new boot keeps %q to load again; the boot loaded what it needs", got)
	}
}

func TestLoadStateWithoutAFile(t *testing.T) {
	got, err := loadState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, State{}) {
		t.Errorf("loadState() with no file = %+v, want the zero State", got)
	}
}

func TestLoadStateRejectsACorruptFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, stateFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := loadState(dir)
	assertError(t, err, "reading "+filepath.Join(dir, stateFile))
}
