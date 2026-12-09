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
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeKernel is a Runner that acts on a fake /proc and /sys under root the way
// modinfo, modprobe, rmmod and systemctl act on a host's kernel.
type fakeKernel struct {
	t    *testing.T
	root string
	// built is the version modinfo reports for the running kernel; empty when
	// no nvidia module is built for it.
	built string
	// refuse makes rmmod of these modules fail, as the kernel does for a
	// module in use.
	refuse map[string]bool
	// reject makes modprobe nvidia fail, as Secure Boot does for an unsigned
	// module.
	reject bool
	// missing makes modprobe of these modules fail, as for a module whose
	// dependencies are gone.
	missing map[string]bool
	// foreignPersistenced makes the nvidia-persistenced process one the host's
	// unit did not start, as one in a container, so the unit is not active.
	foreignPersistenced bool
	enabled             bool
	commands            [][]string
	stateDir            string
}

// fakeBoot is the boot ID of every fake kernel.
const fakeBoot = "6d0c5a52-boot"

// newFakeKernel is a host with one NVIDIA GPU and no driver module loaded.
func newFakeKernel(t *testing.T) *fakeKernel {
	k := &fakeKernel{t: t, root: t.TempDir(), refuse: map[string]bool{}, missing: map[string]bool{}, stateDir: t.TempDir()}
	k.write("proc/sys/kernel/random/boot_id", fakeBoot)
	k.write("sys/bus/pci/devices/0000:01:00.0/vendor", "0x10de")
	k.write("sys/bus/pci/devices/0000:01:00.0/class", "0x030200")
	return k
}

// write writes a file under the fake root.
func (k *fakeKernel) write(path, content string) {
	k.t.Helper()
	full := filepath.Join(k.root, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		k.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content+"\n"), 0o644); err != nil {
		k.t.Fatal(err)
	}
}

// own records versions as this package's, installed and loaded during this
// boot, the last one the installed version.
func (k *fakeKernel) own(versions ...Version) {
	k.t.Helper()
	s := State{Status: StatusInstalled, Version: versions[len(versions)-1], Boot: fakeBoot, Modules: versions}
	if err := saveState(k.stateDir, s); err != nil {
		k.t.Fatal(err)
	}
}

// state is what the package recorded.
func (k *fakeKernel) state() State {
	k.t.Helper()
	s, err := loadState(k.stateDir)
	if err != nil {
		k.t.Fatal(err)
	}
	return s
}

// removeGPU takes the GPU off the PCI bus.
func (k *fakeKernel) removeGPU() {
	if err := os.RemoveAll(filepath.Join(k.root, "sys/bus/pci/devices")); err != nil {
		k.t.Fatal(err)
	}
}

// hold makes a module a holder of another, as loading it does.
func (k *fakeKernel) holdModule(name, holder string) {
	k.t.Helper()
	if err := os.MkdirAll(filepath.Join(k.modulePath(name), "holders", holder), 0o755); err != nil {
		k.t.Fatal(err)
	}
}

func (k *fakeKernel) modulePath(name string) string {
	return filepath.Join(k.root, "sys/module", name)
}

// load loads a module, nvidia at the given version.
func (k *fakeKernel) load(name, version string) {
	k.t.Helper()
	if err := os.MkdirAll(filepath.Join(k.modulePath(name), "holders"), 0o755); err != nil {
		k.t.Fatal(err)
	}
	if name == "nvidia" {
		if err := os.WriteFile(filepath.Join(k.modulePath(name), "version"), []byte(version+"\n"), 0o644); err != nil {
			k.t.Fatal(err)
		}
	}
}

func (k *fakeKernel) loaded(name string) bool {
	_, err := os.Stat(k.modulePath(name))
	return err == nil
}

func (k *fakeKernel) version() string {
	data, _ := os.ReadFile(filepath.Join(k.modulePath("nvidia"), "version"))
	return strings.TrimSpace(string(data))
}

// hold makes a process named comm hold an NVIDIA device open.
func (k *fakeKernel) hold(pid int, comm string) {
	k.t.Helper()
	dir := filepath.Join(k.root, "proc", fmt.Sprint(pid))
	if err := os.MkdirAll(filepath.Join(dir, "fd"), 0o755); err != nil {
		k.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o644); err != nil {
		k.t.Fatal(err)
	}
	if err := os.Symlink("/dev/nvidia0", filepath.Join(dir, "fd", "3")); err != nil {
		k.t.Fatal(err)
	}
}

// running reports whether a process named comm runs.
func (k *fakeKernel) running(comm string) bool {
	entries, _ := os.ReadDir(filepath.Join(k.root, "proc"))
	for _, entry := range entries {
		data, _ := os.ReadFile(filepath.Join(k.root, "proc", entry.Name(), "comm"))
		if strings.TrimSpace(string(data)) == comm {
			return true
		}
	}
	return false
}

// release ends every process named comm.
func (k *fakeKernel) release(comm string) {
	entries, _ := os.ReadDir(filepath.Join(k.root, "proc"))
	for _, entry := range entries {
		data, _ := os.ReadFile(filepath.Join(k.root, "proc", entry.Name(), "comm"))
		if strings.TrimSpace(string(data)) == comm {
			os.RemoveAll(filepath.Join(k.root, "proc", entry.Name()))
		}
	}
}

func (k *fakeKernel) Run(_ context.Context, name string, args ...string) error {
	k.commands = append(k.commands, append([]string{name}, args...))
	switch {
	case name == "modprobe" && len(args) == 1:
		if k.built == "" {
			return fmt.Errorf("modprobe: FATAL: Module %s not found", args[0])
		}
		if args[0] == "nvidia" && k.loaded("nvidia") {
			return nil
		}
		if k.reject {
			return errors.New("modprobe: ERROR: could not insert 'nvidia': Key was rejected by service")
		}
		if k.missing[args[0]] {
			return fmt.Errorf("modprobe: ERROR: could not insert '%s': Unknown symbol in module", args[0])
		}
		if args[0] != "nvidia" && !k.loaded("nvidia") {
			k.load("nvidia", k.built)
		}
		k.load(args[0], k.built)
		return nil
	case name == "rmmod" && len(args) == 1:
		if k.refuse[args[0]] {
			return fmt.Errorf("rmmod: ERROR: Module %s is in use", args[0])
		}
		if !k.loaded(args[0]) {
			return fmt.Errorf("rmmod: ERROR: Module %s is not currently loaded", args[0])
		}
		return os.RemoveAll(k.modulePath(args[0]))
	case name == "systemctl" && slices.Equal(args, []string{"is-enabled", "--quiet", "nvidia-persistenced"}):
		if !k.enabled {
			return errors.New("disabled")
		}
		return nil
	case name == "systemctl" && slices.Equal(args, []string{"is-active", "--quiet", "nvidia-persistenced"}):
		if k.foreignPersistenced || !k.running("nvidia-persiste") {
			return errors.New("inactive")
		}
		return nil
	case name == "systemctl" && slices.Equal(args, []string{"stop", "nvidia-persistenced"}):
		k.release("nvidia-persiste")
		return nil
	case name == "systemctl" && slices.Equal(args, []string{"start", "nvidia-persistenced"}):
		return nil
	}
	return fmt.Errorf("unexpected command %s %s", name, strings.Join(args, " "))
}

func (k *fakeKernel) Output(_ context.Context, name string, args ...string) (string, error) {
	k.commands = append(k.commands, append([]string{name}, args...))
	if name == "modinfo" && slices.Equal(args, []string{"-F", "version", "nvidia"}) {
		if k.built == "" {
			return "", errors.New("modinfo: ERROR: Module nvidia not found.")
		}
		return k.built + "\n", nil
	}
	if name == "uname" && slices.Equal(args, []string{"-r"}) {
		return "6.8.0-1-generic\n", nil
	}
	return "", fmt.Errorf("unexpected command %s %s", name, strings.Join(args, " "))
}

// changes lists the commands that change the kernel's modules or services.
func (k *fakeKernel) changes() []string {
	var out []string
	for _, c := range k.commands {
		if c[0] == "rmmod" || c[0] == "modprobe" || (c[0] == "systemctl" && c[1] != "is-enabled" && c[1] != "is-active") {
			out = append(out, strings.Join(c, " "))
		}
	}
	return out
}

func (k *fakeKernel) driver() *Driver {
	return &Driver{Runner: k, Out: io.Discard, FSRoot: k.root, StateDir: k.stateDir}
}

// driverTo is driver, saying what it does to out.
func (k *fakeKernel) driverTo(out io.Writer) *Driver {
	d := k.driver()
	d.Out = out
	return d
}

func TestLoadModuleLoadsTheModuleWhenNoneIsLoaded(t *testing.T) {
	k := newFakeKernel(t)
	k.built = "595.58.03"

	if err := k.driver().loadModule(context.Background(), "595.58.03"); err != nil {
		t.Fatal(err)
	}
	if got := k.version(); got != "595.58.03" {
		t.Fatalf("loaded %q, want 595.58.03", got)
	}
	if got := k.changes(); !slices.Equal(got, []string{"modprobe nvidia"}) {
		t.Fatalf("changes %q", got)
	}
}

func TestLoadModuleChangesNothingWhenTheVersionIsLoaded(t *testing.T) {
	k := newFakeKernel(t)
	k.built = "595.58.03"
	k.load("nvidia", "595.58.03")

	if err := k.driver().loadModule(context.Background(), "595.58.03"); err != nil {
		t.Fatal(err)
	}
	if got := k.changes(); len(got) != 0 {
		t.Fatalf("changes %q, want none", got)
	}
}

func TestLoadModuleReplacesAModuleNothingHolds(t *testing.T) {
	k := newFakeKernel(t)
	k.own("580.105.08", "595.58.03")
	k.built = "595.58.03"
	k.load("nvidia", "580.105.08")
	k.load("nvidia_uvm", "")
	k.load("nvidia_modeset", "")

	if err := k.driver().loadModule(context.Background(), "595.58.03"); err != nil {
		t.Fatal(err)
	}
	if got := k.version(); got != "595.58.03" {
		t.Fatalf("loaded %q, want 595.58.03", got)
	}
	want := []string{
		"rmmod nvidia_modeset", "rmmod nvidia_uvm", "rmmod nvidia",
		"modprobe nvidia", "modprobe nvidia_uvm", "modprobe nvidia_modeset",
	}
	if got := k.changes(); !slices.Equal(got, want) {
		t.Fatalf("changes %q, want %q", got, want)
	}
}

func TestLoadModuleLeavesAModuleAProcessHolds(t *testing.T) {
	k := newFakeKernel(t)
	k.own("580.105.08", "595.58.03")
	k.built = "595.58.03"
	k.load("nvidia", "580.105.08")
	k.hold(4242, "dcgm-exporter")

	err := k.driver().loadModule(context.Background(), "595.58.03")
	var held *HeldError
	if !errors.As(err, &held) {
		t.Fatalf("error %v, want a HeldError", err)
	}
	assertError(t, err, "dcgm-exporter (pid 4242)")
	assertError(t, err, "580.105.08")
	if got := k.changes(); len(got) != 0 {
		t.Fatalf("changes %q, want none", got)
	}
	if got := k.version(); got != "580.105.08" {
		t.Fatalf("loaded %q, want 580.105.08 to stay", got)
	}
}

func TestLoadModuleLeavesAModuleAnotherModuleNeeds(t *testing.T) {
	k := newFakeKernel(t)
	k.own("580.105.08", "595.58.03")
	k.built = "595.58.03"
	k.load("nvidia", "580.105.08")
	k.load("nvidia_uvm", "")
	// nvidia_uvm is the driver's own and goes with it; gdrdrv is not.
	for _, holder := range []string{"nvidia_uvm", "gdrdrv"} {
		if err := os.MkdirAll(filepath.Join(k.modulePath("nvidia"), "holders", holder), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	err := k.driver().loadModule(context.Background(), "595.58.03")
	var held *HeldError
	if !errors.As(err, &held) {
		t.Fatalf("error %v, want a HeldError", err)
	}
	assertError(t, err, "the gdrdrv module")
	if strings.Contains(err.Error(), "nvidia_uvm") {
		t.Fatalf("error %q names the driver's own module", err)
	}
	if got := k.changes(); len(got) != 0 {
		t.Fatalf("changes %q, want none", got)
	}
}

func TestLoadModuleStopsPersistencedAndStartsItAgain(t *testing.T) {
	k := newFakeKernel(t)
	k.own("580.105.08", "595.58.03")
	k.built = "595.58.03"
	k.load("nvidia", "580.105.08")
	k.hold(77, "nvidia-persiste") // the kernel's 15-byte comm

	if err := k.driver().loadModule(context.Background(), "595.58.03"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"systemctl stop nvidia-persistenced", "rmmod nvidia", "modprobe nvidia", "systemctl start nvidia-persistenced",
	}
	if got := k.changes(); !slices.Equal(got, want) {
		t.Fatalf("changes %q, want %q", got, want)
	}
}

func TestLoadModuleStartsAnEnabledPersistenced(t *testing.T) {
	k := newFakeKernel(t)
	k.built = "595.58.03"
	k.enabled = true

	if err := k.driver().loadModule(context.Background(), "595.58.03"); err != nil {
		t.Fatal(err)
	}
	want := []string{"modprobe nvidia", "systemctl start nvidia-persistenced"}
	if got := k.changes(); !slices.Equal(got, want) {
		t.Fatalf("changes %q, want %q", got, want)
	}
}

func TestLoadModuleKeepsTheModuleWhenTheRunningKernelLacksTheNewOne(t *testing.T) {
	for name, built := range map[string]string{"none built": "", "another version built": "580.105.08"} {
		t.Run(name, func(t *testing.T) {
			k := newFakeKernel(t)
			k.own("580.105.08", "595.58.03")
			k.built = built
			k.load("nvidia", "580.105.08")

			err := k.driver().loadModule(context.Background(), "595.58.03")
			var notBuilt *NotBuiltError
			if !errors.As(err, &notBuilt) {
				t.Fatalf("error %v, want a NotBuiltError", err)
			}
			assertError(t, err, "6.8.0-1-generic")
			if got := k.changes(); len(got) != 0 {
				t.Fatalf("changes %q, want none", got)
			}
		})
	}
}

func TestLoadModuleReportsAModuleTheKernelWillNotUnload(t *testing.T) {
	k := newFakeKernel(t)
	k.own("580.105.08", "595.58.03")
	k.built = "595.58.03"
	k.load("nvidia", "580.105.08")
	k.refuse["nvidia"] = true

	err := k.driver().loadModule(context.Background(), "595.58.03")
	var held *HeldError
	if !errors.As(err, &held) {
		t.Fatalf("error %v, want a HeldError", err)
	}
	assertError(t, err, "Module nvidia is in use")
}

func TestUnloadModuleUnloadsEveryNVIDIAModule(t *testing.T) {
	k := newFakeKernel(t)
	k.load("nvidia", "595.58.03")
	k.load("nvidia_uvm", "")

	unloaded, err := k.driver().unloadModule(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if unloaded != "595.58.03" {
		t.Fatalf("unloaded %q, want 595.58.03", unloaded)
	}
	if k.loaded("nvidia") || k.loaded("nvidia_uvm") {
		t.Fatal("an NVIDIA module is still loaded")
	}
}

func TestUnloadModuleDoesNothingWhenNoneIsLoaded(t *testing.T) {
	k := newFakeKernel(t)

	unloaded, err := k.driver().unloadModule(context.Background())
	if err != nil || unloaded != "" {
		t.Fatalf("unloaded %q, err %v; want nothing", unloaded, err)
	}
	if got := k.changes(); len(got) != 0 {
		t.Fatalf("changes %q, want none", got)
	}
}

func TestUnloadModuleLeavesAModuleAProcessHolds(t *testing.T) {
	k := newFakeKernel(t)
	k.load("nvidia", "595.58.03")
	k.hold(9, "nv-hostengine")

	_, err := k.driver().unloadModule(context.Background())
	var held *HeldError
	if !errors.As(err, &held) {
		t.Fatalf("error %v, want a HeldError", err)
	}
	assertError(t, err, "nv-hostengine (pid 9)")
	if !k.loaded("nvidia") {
		t.Fatal("the module was unloaded")
	}
}

func TestConfigModuleWarnsAboutAModuleAProcessHolds(t *testing.T) {
	k := newFakeKernel(t)
	k.own("580.105.08", "595.58.03")
	k.built = "595.58.03"
	k.load("nvidia", "580.105.08")
	k.hold(9, "nv-hostengine")
	var out strings.Builder

	if err := k.driverTo(&out).configModule(context.Background(), "595.58.03"); err != nil {
		t.Fatalf("config failed: %v", err)
	}
	if !strings.Contains(out.String(), "warning:") || !strings.Contains(out.String(), "nv-hostengine (pid 9)") {
		t.Fatalf("output %q does not warn about nv-hostengine", out.String())
	}
	if got := k.version(); got != "580.105.08" {
		t.Fatalf("loaded %q, want the held 580.105.08", got)
	}
}

func TestConfigModuleNotesAModuleTheRunningKernelLacks(t *testing.T) {
	k := newFakeKernel(t)
	var out strings.Builder

	if err := k.driverTo(&out).configModule(context.Background(), "595.58.03"); err != nil {
		t.Fatalf("config failed: %v", err)
	}
	if !strings.Contains(out.String(), "not built for the running kernel 6.8.0-1-generic") {
		t.Fatalf("output %q does not name the running kernel", out.String())
	}
}

func TestConfigModuleFailsWhenTheModuleWillNotLoad(t *testing.T) {
	k := newFakeKernel(t)
	k.built = "595.58.03"
	k.reject = true

	err := k.driver().configModule(context.Background(), "595.58.03")
	assertError(t, err, "Key was rejected by service")
}

func TestUninstallModuleUnloadsItsOwnModule(t *testing.T) {
	k := newFakeKernel(t)
	k.load("nvidia", "595.58.03")
	var out strings.Builder

	k.driverTo(&out).uninstallModule(context.Background(), []Version{"595.58.03"})
	if k.loaded("nvidia") {
		t.Fatal("the module is still loaded")
	}
	if !strings.Contains(out.String(), "unloaded the nvidia 595.58.03 module") {
		t.Fatalf("output %q", out.String())
	}
}

func TestUninstallModuleLeavesAnotherDriversModule(t *testing.T) {
	k := newFakeKernel(t)
	k.load("nvidia", "580.105.08")

	k.driver().uninstallModule(context.Background(), []Version{"595.58.03"})
	if got := k.changes(); len(got) != 0 {
		t.Fatalf("changes %q, want none", got)
	}
}

func TestUninstallModuleWarnsAboutAModuleAProcessHolds(t *testing.T) {
	k := newFakeKernel(t)
	k.load("nvidia", "595.58.03")
	k.hold(9, "nv-hostengine")
	var out strings.Builder

	k.driverTo(&out).uninstallModule(context.Background(), []Version{"595.58.03"})
	if !k.loaded("nvidia") {
		t.Fatal("the module was unloaded")
	}
	if !strings.Contains(out.String(), "warning:") || !strings.Contains(out.String(), "nv-hostengine (pid 9)") {
		t.Fatalf("output %q does not warn about nv-hostengine", out.String())
	}
}

func TestLoadModuleLeavesPersistencedRunningWhileAnotherProcessHolds(t *testing.T) {
	k := newFakeKernel(t)
	k.own("580.105.08", "595.58.03")
	k.built = "595.58.03"
	k.load("nvidia", "580.105.08")
	k.hold(77, "nvidia-persiste")
	k.hold(4242, "python3")

	err := k.driver().loadModule(context.Background(), "595.58.03")
	assertError(t, err, "python3 (pid 4242)")
	if got := k.changes(); len(got) != 0 {
		t.Fatalf("changes %q, want none", got)
	}
}

func TestLoadModuleStartsPersistencedAgainWhenTheKernelRefuses(t *testing.T) {
	k := newFakeKernel(t)
	k.own("580.105.08", "595.58.03")
	k.built = "595.58.03"
	k.load("nvidia", "580.105.08")
	k.hold(77, "nvidia-persiste")
	k.refuse["nvidia"] = true

	err := k.driver().loadModule(context.Background(), "595.58.03")
	assertError(t, err, "Module nvidia is in use")
	want := []string{"systemctl stop nvidia-persistenced", "rmmod nvidia", "systemctl start nvidia-persistenced"}
	if got := k.changes(); !slices.Equal(got, want) {
		t.Fatalf("changes %q, want %q", got, want)
	}
}

func TestLoadModuleLeavesAModuleWithUsersNoProcessShows(t *testing.T) {
	k := newFakeKernel(t)
	k.own("580.105.08", "595.58.03")
	k.built = "595.58.03"
	k.load("nvidia", "580.105.08")
	k.load("nvidia_uvm", "")
	k.holdModule("nvidia", "nvidia_uvm")
	// nvidia_uvm's reference, and one no open device file accounts for, as
	// memory a process mapped and then closed holds.
	k.write("sys/module/nvidia/refcnt", "2")
	k.write("sys/module/nvidia_uvm/refcnt", "0")

	err := k.driver().loadModule(context.Background(), "595.58.03")
	var held *HeldError
	if !errors.As(err, &held) {
		t.Fatalf("error %v, want a HeldError", err)
	}
	assertError(t, err, "a reference to nvidia")
	if got := k.changes(); len(got) != 0 {
		t.Fatalf("changes %q, want none", got)
	}
}

func TestLoadModuleCountsTheDriversOwnModulesAsReferences(t *testing.T) {
	k := newFakeKernel(t)
	k.own("580.105.08", "595.58.03")
	k.built = "595.58.03"
	k.load("nvidia", "580.105.08")
	k.load("nvidia_uvm", "")
	k.holdModule("nvidia", "nvidia_uvm")
	k.write("sys/module/nvidia/refcnt", "1")
	k.write("sys/module/nvidia_uvm/refcnt", "0")

	if err := k.driver().loadModule(context.Background(), "595.58.03"); err != nil {
		t.Fatal(err)
	}
	if got := k.version(); got != "595.58.03" {
		t.Fatalf("loaded %q, want 595.58.03", got)
	}
}

func TestLoadModuleLoadsAgainWhatASwapTheKernelStoppedUnloaded(t *testing.T) {
	k := newFakeKernel(t)
	k.own("580.105.08", "595.58.03")
	k.built = "595.58.03"
	k.load("nvidia", "580.105.08")
	k.load("nvidia_uvm", "")
	k.load("nvidia_peermem", "")
	k.refuse["nvidia"] = true

	if err := k.driver().loadModule(context.Background(), "595.58.03"); err == nil {
		t.Fatal("the swap succeeded while the kernel refused to unload nvidia")
	}
	if k.loaded("nvidia_uvm") || k.loaded("nvidia_peermem") {
		t.Fatal("the swap did not get as far as unloading nvidia's dependents")
	}

	delete(k.refuse, "nvidia")
	k.commands = nil
	if err := k.driver().loadModule(context.Background(), "595.58.03"); err != nil {
		t.Fatal(err)
	}
	want := []string{"rmmod nvidia", "modprobe nvidia", "modprobe nvidia_peermem", "modprobe nvidia_uvm"}
	if got := k.changes(); !slices.Equal(got, want) {
		t.Fatalf("changes %q, want %q", got, want)
	}
	if reload := k.state().Reload; len(reload) != 0 {
		t.Fatalf("the state still lists %q to load again", reload)
	}
}

func TestLoadModuleLoadsAgainWhatAKilledSwapUnloaded(t *testing.T) {
	k := newFakeKernel(t)
	k.own("580.105.08", "595.58.03")
	s := k.state()
	s.Reload = []string{"nvidia_uvm"}
	if err := saveState(k.stateDir, s); err != nil {
		t.Fatal(err)
	}
	k.built = "595.58.03"

	if err := k.driver().loadModule(context.Background(), "595.58.03"); err != nil {
		t.Fatal(err)
	}
	want := []string{"modprobe nvidia", "modprobe nvidia_uvm"}
	if got := k.changes(); !slices.Equal(got, want) {
		t.Fatalf("changes %q, want %q", got, want)
	}
}

func TestLoadModuleRefusesAnotherDriversModule(t *testing.T) {
	k := newFakeKernel(t)
	k.own("595.58.03")
	k.built = "595.58.03"
	k.load("nvidia", "580.105.08")

	err := k.driver().loadModule(context.Background(), "595.58.03")
	assertError(t, err, "already loaded (580.105.08)")
	if got := k.changes(); len(got) != 0 {
		t.Fatalf("changes %q, want none", got)
	}
}

func TestLoadModuleNeedsAGPU(t *testing.T) {
	k := newFakeKernel(t)
	k.built = "595.58.03"
	k.removeGPU()

	err := k.driver().loadModule(context.Background(), "595.58.03")
	assertError(t, err, "found no NVIDIA GPU")
	if got := k.changes(); len(got) != 0 {
		t.Fatalf("changes %q, want none", got)
	}
}

func TestConfigModuleNotesANodeWithoutAGPU(t *testing.T) {
	k := newFakeKernel(t)
	k.built = "595.58.03"
	k.removeGPU()
	var out strings.Builder

	if err := k.driverTo(&out).configModule(context.Background(), "595.58.03"); err != nil {
		t.Fatalf("config failed: %v", err)
	}
	if !strings.Contains(out.String(), "note: found no NVIDIA GPU") {
		t.Fatalf("output %q", out.String())
	}
}

func TestLoadModuleWarnsAboutAModuleThatWillNotLoadAgain(t *testing.T) {
	k := newFakeKernel(t)
	k.own("580.105.08", "595.58.03")
	k.built = "595.58.03"
	k.load("nvidia", "580.105.08")
	k.load("nvidia_peermem", "")
	k.missing["nvidia_peermem"] = true
	var out strings.Builder

	if err := k.driverTo(&out).loadModule(context.Background(), "595.58.03"); err != nil {
		t.Fatalf("a module that will not load again failed the swap: %v", err)
	}
	if !strings.Contains(out.String(), "warning: could not load nvidia_peermem again") {
		t.Fatalf("output %q does not warn about nvidia_peermem", out.String())
	}
	if reload := k.state().Reload; len(reload) != 0 {
		t.Fatalf("the state still lists %q to load again, which would fail every later run", reload)
	}
}

func TestUnloadModuleStartsPersistencedAgainWhenTheKernelRefuses(t *testing.T) {
	k := newFakeKernel(t)
	k.load("nvidia", "595.58.03")
	k.hold(77, "nvidia-persiste")
	k.refuse["nvidia"] = true

	if _, err := k.driver().unloadModule(context.Background()); err == nil {
		t.Fatal("the unload succeeded while the kernel refused it")
	}
	want := []string{"systemctl stop nvidia-persistenced", "rmmod nvidia", "systemctl start nvidia-persistenced"}
	if got := k.changes(); !slices.Equal(got, want) {
		t.Fatalf("changes %q, want %q", got, want)
	}
}

func TestLoadModuleTreatsAPersistencedTheUnitDidNotStartAsAHolder(t *testing.T) {
	k := newFakeKernel(t)
	k.own("580.105.08", "595.58.03")
	k.built = "595.58.03"
	k.load("nvidia", "580.105.08")
	k.hold(77, "nvidia-persiste")
	k.foreignPersistenced = true

	err := k.driver().loadModule(context.Background(), "595.58.03")
	var held *HeldError
	if !errors.As(err, &held) {
		t.Fatalf("error %v, want a HeldError", err)
	}
	assertError(t, err, "nvidia-persiste (pid 77)")
	if got := k.changes(); len(got) != 0 {
		t.Fatalf("changes %q, want none", got)
	}
}
