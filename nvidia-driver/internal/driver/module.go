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
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// driverModules are the NVIDIA driver's kernel modules, each before the
// modules it depends on, so unloading them in this order unloads nvidia last.
var driverModules = []string{"nvidia_drm", "nvidia_modeset", "nvidia_uvm", "nvidia_peermem", "nvidia"}

// persistenced is the driver's daemon that keeps the GPUs initialized. The
// driver package installs it, so this package may stop it to unload the module.
const persistenced = "nvidia-persistenced"

// HeldError says the loaded module stays: processes, or modules that are not
// the driver's own, hold it, or the kernel refused to unload it.
type HeldError struct {
	Loaded  string
	Holders []string
}

func (e *HeldError) Error() string {
	return fmt.Sprintf("the loaded NVIDIA module %s is in use by %s", e.Loaded, strings.Join(e.Holders, ", "))
}

// NotBuiltError says the module of the version is not built for the running
// kernel, so it can load only once the host boots a kernel it is built for.
type NotBuiltError struct {
	Version Version
	Kernel  string
}

func (e *NotBuiltError) Error() string {
	return fmt.Sprintf("the nvidia %s module is not built for the running kernel %s", e.Version, e.Kernel)
}

// errNoGPU says the PCI bus has no NVIDIA GPU for the host to drive, so the
// nvidia module would refuse to load.
var errNoGPU = errors.New("found no NVIDIA GPU on the PCI bus")

// commLen is how much of a process's name the kernel keeps in
// /proc/<pid>/comm.
const commLen = 15

// loadModule makes the host run the module of version v without a reboot: it
// loads the module when none is loaded, and otherwise replaces the loaded one
// when nothing holds it. It changes nothing unless the module modprobe would
// load is v's, so a module missing for the running kernel never leaves the
// host without a driver, and it never unloads a module this package did not
// load.
func (d *Driver) loadModule(ctx context.Context, v Version) (err error) {
	state, err := d.state()
	if err != nil {
		return err
	}
	loaded, _ := loadedVersion(d.FSRoot)
	if loaded == string(v) && len(state.Reload) == 0 {
		return nil
	}
	if foreignModule(loaded, state.Modules) {
		return foreignModuleError(loaded)
	}
	// The driver's other modules to load after nvidia: those loaded now, as
	// nvidia_uvm is once a CUDA program has run, since whatever loaded them
	// expects them, and those an earlier swap unloaded and did not load again.
	reload := d.companions(state.Reload)

	var stopped bool
	defer func() {
		if err != nil && stopped {
			d.startPersistenced(ctx, true)
		}
	}()
	if loaded != string(v) {
		if built, err := d.Runner.Output(ctx, "modinfo", "-F", "version", "nvidia"); err != nil || strings.TrimSpace(built) != string(v) {
			kernel, _ := d.Runner.Output(ctx, "uname", "-r")
			return &NotBuiltError{Version: v, Kernel: strings.TrimSpace(kernel)}
		}
		if gpus, err := countGPUs(d.FSRoot); err != nil {
			return err
		} else if gpus == 0 {
			return errNoGPU
		}
		if loaded != "" {
			if stopped, err = d.release(ctx, loaded); err != nil {
				return err
			}
			// Record the modules to load again before any is unloaded: if the
			// kernel then refuses to unload nvidia, or the step is killed, the
			// next swap still loads them.
			if len(reload) > 0 {
				state.Reload = reload
				if err := saveState(d.StateDir, state); err != nil {
					return err
				}
			}
			if err := d.unload(ctx, loaded, d.loadedModules()); err != nil {
				return err
			}
		}
		if err := d.Runner.Run(ctx, "modprobe", "nvidia"); err != nil {
			return err
		}
	}
	// A module that will not load again, as one whose dependencies are gone,
	// is only a warning: the driver runs without it, and a record of it would
	// fail every later run until the next reboot.
	for i := len(reload) - 1; i >= 0; i-- {
		if err := d.Runner.Run(ctx, "modprobe", reload[i]); err != nil {
			d.say("warning: could not load %s again: %v", reload[i], err)
		}
	}
	if now, err := loadedVersion(d.FSRoot); err != nil || now != string(v) {
		return fmt.Errorf("modprobe nvidia loaded %q, expected %s", now, v)
	}
	if len(state.Reload) > 0 {
		state.Reload = nil
		if err := saveState(d.StateDir, state); err != nil {
			return err
		}
	}
	switch loaded {
	case string(v):
		d.say("loaded %s again", strings.Join(reload, ", "))
	case "":
		d.say("loaded the nvidia %s module", v)
	default:
		d.say("replaced the loaded nvidia %s module with %s", loaded, v)
	}
	d.startPersistenced(ctx, stopped)
	return nil
}

// configModule is config's attempt to load the module of version v. A module
// it cannot load yet is only a warning: the driver is installed, and the
// post-interrupt step, or a reboot, loads the module.
func (d *Driver) configModule(ctx context.Context, v Version) error {
	err := d.loadModule(ctx, v)
	var held *HeldError
	var notBuilt *NotBuiltError
	switch {
	case errors.As(err, &held):
		d.say("warning: %v; %s loads once post-interrupt replaces it, when nothing holds the GPUs, or at the next reboot", err, v)
	case errors.As(err, &notBuilt):
		d.say("note: %v; it loads when the node boots a kernel it is built for", err)
	case errors.Is(err, errNoGPU):
		d.say("note: %v, so no module loads", err)
	default:
		return err
	}
	return nil
}

// uninstallModule unloads the module uninstall leaves, when it is this
// package's: one of the versions it loaded during this boot. Anything that
// stops it is only a warning, since the packages are gone and the next reboot
// unloads the module.
func (d *Driver) uninstallModule(ctx context.Context, modules []Version) {
	if loaded, _ := loadedVersion(d.FSRoot); foreignModule(loaded, modules) {
		return
	}
	unloaded, err := d.unloadModule(ctx)
	switch {
	case err != nil:
		d.say("warning: %v; the module stays loaded until the next reboot", err)
	case unloaded != "":
		d.say("unloaded the nvidia %s module", unloaded)
	}
}

// foreignModuleError refuses a loaded module this package did not load.
func foreignModuleError(loaded string) error {
	return fmt.Errorf("an NVIDIA driver is already loaded (%s) and no package provides it, "+
		"as with the GPU Operator's driver container; remove that driver first", loaded)
}

// unloadModule unloads the driver's modules, as uninstall leaves them, and
// returns the version it unloaded; nothing when no module is loaded.
func (d *Driver) unloadModule(ctx context.Context) (unloaded string, err error) {
	loaded, _ := loadedVersion(d.FSRoot)
	if loaded == "" {
		return "", nil
	}
	stopped, err := d.release(ctx, loaded)
	defer func() {
		if err != nil && stopped {
			d.startPersistenced(ctx, true)
		}
	}()
	if err != nil {
		return "", err
	}
	if err := d.unload(ctx, loaded, d.loadedModules()); err != nil {
		return "", err
	}
	return loaded, nil
}

// release makes sure that only the driver's own modules hold the loaded
// module, stopping nvidia-persistenced when it is the one process that holds
// the GPUs. Otherwise it returns a HeldError naming what holds them, before it
// changes anything. It reports whether it stopped nvidia-persistenced, which
// then needs starting again.
func (d *Driver) release(ctx context.Context, loaded string) (stopped bool, err error) {
	processes, err := gpuProcesses(d.FSRoot)
	if err != nil {
		return false, err
	}
	others := slices.DeleteFunc(slices.Clone(processes), isPersistenced)
	// Only the host's own nvidia-persistenced unit is the package's to stop:
	// another, as one in a container, holds the GPUs like any process.
	if len(others) < len(processes) && d.Runner.Run(ctx, "systemctl", "is-active", "--quiet", persistenced) != nil {
		others = processes
	}
	if holders := append(others, d.moduleHolders()...); len(holders) > 0 {
		return false, &HeldError{Loaded: loaded, Holders: holders}
	}
	if len(others) < len(processes) {
		if err := d.Runner.Run(ctx, "systemctl", "stop", persistenced); err != nil {
			return false, &HeldError{Loaded: loaded, Holders: append(processes, fmt.Sprintf("%s, which did not stop: %v", persistenced, err))}
		}
		stopped = true
		if processes, err = gpuProcesses(d.FSRoot); err != nil {
			return stopped, err
		}
	}
	// The kernel refuses to unload a module anything else references, and
	// counts references no open device file shows, such as memory a process
	// mapped before it closed the device. Check them all before unloading any
	// module, so a refusal leaves every module loaded.
	if holders := append(processes, d.moduleReferences()...); len(holders) > 0 {
		return stopped, &HeldError{Loaded: loaded, Holders: holders}
	}
	return stopped, nil
}

// isPersistenced reports whether a process gpuProcesses names is
// nvidia-persistenced, whose name the kernel cuts to its first commLen bytes.
func isPersistenced(process string) bool {
	return strings.HasPrefix(process, persistenced[:commLen]+" (pid ")
}

// moduleReferences names the references the kernel counts to the loaded
// driver modules beyond the driver's own modules that hold them.
func (d *Driver) moduleReferences() []string {
	var out []string
	for _, name := range d.loadedModules() {
		dir := filepath.Join(d.FSRoot, "/sys/module", name)
		count, err := readTrimmed(filepath.Join(dir, "refcnt"))
		if err != nil {
			continue
		}
		references, err := strconv.Atoi(count)
		if err != nil {
			continue
		}
		holders, _ := os.ReadDir(filepath.Join(dir, "holders"))
		switch extra := references - len(holders); {
		case extra == 1:
			out = append(out, "a reference to "+name+" that no open device file accounts for")
		case extra > 1:
			out = append(out, fmt.Sprintf("%d references to %s that no open device file accounts for", extra, name))
		}
	}
	return out
}

// unload removes the given loaded driver modules, in dependency order.
func (d *Driver) unload(ctx context.Context, loaded string, modules []string) error {
	for _, name := range modules {
		if err := d.Runner.Run(ctx, "rmmod", name); err != nil {
			return &HeldError{Loaded: loaded, Holders: []string{"the kernel: " + err.Error()}}
		}
	}
	return nil
}

// companions returns, in unload order, the driver's modules other than nvidia
// that are loaded or that an earlier swap left to load again.
func (d *Driver) companions(pending []string) []string {
	var out []string
	for _, name := range driverModules {
		if name == "nvidia" {
			continue
		}
		if _, err := os.Stat(filepath.Join(d.FSRoot, "/sys/module", name)); err == nil || slices.Contains(pending, name) {
			out = append(out, name)
		}
	}
	return out
}

// loadedModules returns the driver's modules that are loaded, in unload order.
func (d *Driver) loadedModules() []string {
	var out []string
	for _, name := range driverModules {
		if _, err := os.Stat(filepath.Join(d.FSRoot, "/sys/module", name)); err == nil {
			out = append(out, name)
		}
	}
	return out
}

// moduleHolders names the loaded modules, other than the driver's own, that
// depend on one of the driver's modules, such as GDRCopy's gdrdrv.
func (d *Driver) moduleHolders() []string {
	var out []string
	for _, name := range driverModules {
		entries, _ := os.ReadDir(filepath.Join(d.FSRoot, "/sys/module", name, "holders"))
		for _, entry := range entries {
			if holder := "the " + entry.Name() + " module"; !slices.Contains(driverModules, entry.Name()) && !slices.Contains(out, holder) {
				out = append(out, holder)
			}
		}
	}
	return out
}

// gpuProcesses names the processes that hold an NVIDIA device open, as
// "comm (pid N)". The step runs in the host's PID namespace, so they include
// the processes of every pod on the node.
func gpuProcesses(fsRoot string) ([]string, error) {
	proc := filepath.Join(fsRoot, "/proc")
	entries, err := os.ReadDir(proc)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	self := strconv.Itoa(os.Getpid())
	var out []string
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil || entry.Name() == self {
			continue
		}
		fds, err := os.ReadDir(filepath.Join(proc, entry.Name(), "fd"))
		if err != nil {
			// The process ended, or hides its descriptors.
			continue
		}
		for _, fd := range fds {
			target, err := os.Readlink(filepath.Join(proc, entry.Name(), "fd", fd.Name()))
			if err != nil || !strings.HasPrefix(target, "/dev/nvidia") {
				continue
			}
			comm, _ := readTrimmed(filepath.Join(proc, entry.Name(), "comm"))
			out = append(out, fmt.Sprintf("%s (pid %s)", comm, entry.Name()))
			break
		}
	}
	return out, nil
}

// startPersistenced starts nvidia-persistenced again after a module swap
// stopped it, and starts it too when it is enabled, as a boot would: it fails
// at install, before any module is loaded. A failure is only a warning: the
// GPUs work without it.
func (d *Driver) startPersistenced(ctx context.Context, stopped bool) {
	if !stopped && d.Runner.Run(ctx, "systemctl", "is-enabled", "--quiet", persistenced) != nil {
		return
	}
	if err := d.Runner.Run(ctx, "systemctl", "start", persistenced); err != nil {
		d.say("warning: could not start %s: %v", persistenced, err)
	}
}
