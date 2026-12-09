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

// Package driver installs a pinned NVIDIA open GPU driver from NVIDIA's CUDA
// apt repository, checks it, and removes it again.
package driver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// apt is apt-get as every install and removal runs it: unattended, and
// waiting up to ten minutes for another apt or dpkg to finish installing.
// apt-get update does not wait for another update, such as Ubuntu's daily
// one: it fails, and so does the step, which NodeWright runs again.
var apt = []string{"-y", "-q", "-o", "DPkg::Lock::Timeout=600"}

// Driver installs, checks and removes the driver on one host.
type Driver struct {
	Runner Runner
	HTTP   *http.Client
	// Out is the step's log.
	Out io.Writer
	// ConfigDir is where the agent writes the configMap keys: $SKYHOOK_DIR/configmaps.
	ConfigDir string
	// StateDir holds the state, which outlives the package.
	StateDir string
	// AptDir is /etc/apt.
	AptDir string
	// OSRelease is /etc/os-release.
	OSRelease string
	// BootDir is /boot, where the kernels the host can boot are.
	BootDir string
	// ModulesDir is /lib/modules, where each kernel's headers link in as build.
	ModulesDir string
	// DpkgDir is /var/lib/dpkg, where dpkg journals what it is doing.
	DpkgDir string
	// FSRoot prefixes the /proc and /sys paths that show the loaded module and
	// the PCI bus. It is empty on a host.
	FSRoot string
}

// Config installs the version the driver-version configMap key names, then
// loads its module. It is the package's only install step: the config stage
// runs on a first install, on every package upgrade, and on every edit of the
// key, so it is how the driver is installed, upgraded and downgraded.
func (d *Driver) Config(ctx context.Context) error {
	version, err := d.version()
	if err != nil {
		return err
	}
	if err := d.install(ctx, version); err != nil {
		return err
	}
	// The install is recorded before the module loads, so a module that fails
	// to load leaves the driver recorded as installed.
	return d.configModule(ctx, version)
}

// install installs version v, unless it is installed and built already.
func (d *Driver) install(ctx context.Context, version Version) (err error) {
	platform, err := d.platform(ctx)
	if err != nil {
		return err
	}
	configured, err := configValue(d.ConfigDir, "repo-url")
	if err != nil {
		return err
	}
	repo, repoSet, err := repoURL(configured, platform)
	if err != nil {
		return err
	}
	state, err := d.state()
	if err != nil {
		return err
	}
	if err := d.recover(ctx); err != nil {
		return err
	}
	pkgs, err := d.packages(ctx)
	if err != nil {
		return err
	}
	present := presentNames(pkgs)
	owned := intersect(state.Owned, present)

	if state.Status == StatusInstalled && state.Version == version && d.checkDriver(ctx, version) == nil {
		d.say("%s is already installed", version)
		return nil
	}

	// Leave a driver this package did not install to whatever installed it.
	var foreign []string
	for _, name := range present {
		if isDriverPackage(name) && !slices.Contains(owned, name) {
			foreign = append(foreign, name)
		}
	}
	if len(foreign) > 0 {
		return fmt.Errorf("another NVIDIA driver is installed: %s. This package replaces only a driver it installed; remove that one first",
			strings.Join(foreign, " "))
	}
	if loaded, _ := loadedVersion(d.FSRoot); foreignModule(loaded, state.Modules) {
		return foreignModuleError(loaded)
	}

	sources, err := readAptSources(d.AptDir)
	if err != nil {
		return err
	}
	if repoSet && !sourcesMention(sources, repo) {
		return fmt.Errorf("%s is not an apt source; configure it, with its signing key, first, "+
			"or remove the repo-url key to use NVIDIA's repository", repo)
	}

	if !sourcesMention(sources, repo) {
		if err := installKeyring(ctx, d.HTTP, keyringURL(platform), keyringSHA256[platform], d.Runner); err != nil {
			return err
		}
	}
	if err := d.apt(ctx, "update"); err != nil {
		return err
	}
	packages := version.Packages()
	if err := d.available(ctx, version, repo); err != nil {
		return err
	}

	// From here on the host's packages change. The state records each change
	// before it is made, so a run that fails, or is killed, leaves recorded
	// what it may have installed, for a retry or an uninstall.
	run := &installRun{d: d, version: version, state: State{
		Status:  StatusIncomplete,
		Version: state.Version,
		Owned:   owned,
		Boot:    state.Boot,
		Modules: union(state.Modules, []Version{version}),
		Reload:  state.Reload,
	}}
	defer func() {
		if !run.started {
			return
		}
		if err == nil {
			run.state.Status, run.state.Version = StatusInstalled, version
		}
		err = errors.Join(err, run.finish(ctx))
	}()

	// A run that failed can leave packages half configured, as a module build
	// that failed leaves its DKMS package. apt configures them again before it
	// installs anything else, and fails the same way, so they go first. The
	// driver they belong to is lost already: its module did not build.
	if names := broken(pkgs, owned); len(names) > 0 {
		d.say("removing %s, which an earlier run left half installed", strings.Join(names, " "))
		if err := run.purge(ctx, names); err != nil {
			return err
		}
	}

	if err := d.buildTools(ctx, pkgs); err != nil {
		return err
	}

	// The pin goes first: apt resolves the driver to the pinned version only
	// once the pin is in place.
	if err := run.installAside(ctx, version.Pinning()); err != nil {
		return err
	}
	// Every package the pin moves goes to the pinned version together. apt
	// moves only what it is asked to, so ask for those already installed too:
	// a downgrade within a branch otherwise leaves nvidia-persistenced and
	// nvidia-modprobe, which the driver needs only at some version or later,
	// at the newer version.
	names, err := d.targets(ctx, packages)
	if err != nil {
		return err
	}

	// The package names carry the branch before 590 and not after, so apt
	// would install a driver of one side beside the other's. Nor can one
	// transaction swap them: the two sides ship the same library under
	// different package names, and dpkg refuses to unpack it over the other.
	// So the old driver goes first, as an uninstall removes it, once apt shows
	// it can install the new one on the host as the removal leaves it. A
	// helper the removal takes, such as nvidia-persistenced, comes back as a
	// dependency of the new driver, at whatever version apt then picks.
	if pkgs, err = d.packages(ctx); err != nil {
		return err
	}
	if old := otherBranch(pkgs, run.state.Owned, version); len(old) > 0 {
		remove, keep, err := d.removable(ctx, pkgs, unexpected(intersect(run.state.Owned, presentNames(pkgs)), []string{version.Pinning()}))
		if err != nil {
			return err
		}
		if err := d.checkPurge(ctx, remove, run.state.Owned); err != nil {
			return err
		}
		dir, err := d.statusWithout(remove)
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		status := filepath.Join(dir, "status")
		after := union(packages, unexpected(names, remove))
		if _, err := run.plan(ctx, after, remove, status); err != nil {
			return err
		}
		// Download what the install needs first, so a mirror that lacks a file
		// fails the switch while the old driver is still in place. apt takes
		// its locks beside the status it reads, so this does not wait for
		// another apt, as installs do: one downloading fails it, and NodeWright
		// runs the step again.
		if err := d.apt(ctx, append([]string{"-o", "Dir::State::status=" + status, "--download-only", "install",
			"--no-install-recommends", "--allow-downgrades"}, after...)...); err != nil {
			return err
		}
		d.say("removing %s: %s cannot replace another branch's driver in place", strings.Join(remove, " "), version)
		if len(keep) > 0 {
			d.say("keeping %s, which a package this package did not install needs", strings.Join(keep, " "))
		}
		if err := run.purge(ctx, remove); err != nil {
			return err
		}
		if names, err = d.targets(ctx, packages); err != nil {
			return err
		}
	}
	if err := run.install(ctx, names...); err != nil {
		return err
	}
	// The headers installAside left, and any another install left half
	// configured, now build the new driver.
	if err := d.Runner.Run(ctx, "dpkg", "--configure", "--pending"); err != nil {
		return err
	}
	if err := d.buildModule(ctx, version); err != nil {
		return err
	}
	if err := d.checkDriver(ctx, version); err != nil {
		return fmt.Errorf("NVIDIA driver %s did not install cleanly: %w", version, err)
	}
	d.say("installed %s", version)
	if pkgs, err = d.packages(ctx); err != nil {
		return err
	}
	if stale := leftBehind(pkgs, version); len(stale) > 0 {
		d.say("note: %s stays at its version, since the %s pin does not move it; match it to the driver if the node needs it",
			strings.Join(stale, ", "), version)
	}
	return nil
}

// installRun is one run of Config's changes, and the state it records.
type installRun struct {
	d       *Driver
	version Version
	state   State
	started bool
}

// save records the state before a change.
func (r *installRun) save() error {
	r.started = true
	return saveState(r.d.StateDir, r.state)
}

// install installs packages, first recording as this package's the driver
// packages apt plans to install that are not installed yet.
func (r *installRun) install(ctx context.Context, names ...string) error {
	if err := r.prepare(ctx, names); err != nil {
		return err
	}
	return r.d.apt(ctx, append([]string{"install", "--no-install-recommends", "--allow-downgrades"}, names...)...)
}

// installAside is install for a package that goes in before the driver
// changes: see Driver.installAside.
func (r *installRun) installAside(ctx context.Context, names ...string) error {
	if err := r.prepare(ctx, names); err != nil {
		return err
	}
	return r.d.installAside(ctx, append([]string{"--allow-downgrades"}, names...)...)
}

// prepare checks apt's plan to install names, and records as this package's
// the driver packages it would install that are not installed yet.
func (r *installRun) prepare(ctx context.Context, names []string) error {
	p, err := r.plan(ctx, names, nil, "")
	if err != nil {
		return err
	}
	r.state.Owned = claim(r.state.Owned, p)
	return r.save()
}

// plan asks apt what installing names would do, on the host as it would be
// with gone purged, as status, from statusWithout, records it. It refuses a
// plan that removes a package this package did not install, or that leaves a
// package the pin moves at another version than the driver's: the repository
// lacks that build, and apt would keep the package where it is or take its
// newest.
func (r *installRun) plan(ctx context.Context, names, gone []string, status string) (plan, error) {
	pkgs, err := r.d.packages(ctx)
	if err != nil {
		return plan{}, err
	}
	args := []string{"-s", "install", "--no-install-recommends", "--allow-downgrades"}
	if status != "" {
		args = append(args, "-o", "Dir::State::status="+status)
		pkgs = slices.DeleteFunc(pkgs, func(p Package) bool { return slices.Contains(gone, p.Name) })
	}
	simulation, err := r.d.Runner.Output(ctx, "apt-get", append(args, names...)...)
	if err != nil {
		return plan{}, err
	}
	p := parsePlan(simulation)
	if extra := unexpected(p.Removed, r.state.Owned); len(extra) > 0 {
		return plan{}, fmt.Errorf("installing the driver would remove %s, which this package did not install; remove them first",
			strings.Join(extra, " "))
	}
	moved, err := r.d.family(ctx, pkgs, unexpected(union(names, slices.Sorted(maps.Keys(p.Versions))), p.Removed))
	if err != nil {
		return plan{}, err
	}
	after := map[string]string{}
	for _, name := range moved {
		after[name] = cmp.Or(p.Versions[name], installedVersion(pkgs, name))
	}
	if problems := strays(after, r.version); len(problems) > 0 {
		return plan{}, fmt.Errorf("NVIDIA driver %s cannot move every package it pins: %s. The driver is unchanged",
			r.version, strings.Join(problems, "; "))
	}
	return p, nil
}

// purge removes packages this package owns, and any other package of its
// that needs them.
func (r *installRun) purge(ctx context.Context, names []string) error {
	if err := r.save(); err != nil {
		return err
	}
	if err := r.d.purge(ctx, names, r.state.Owned); err != nil {
		return err
	}
	return r.refresh(ctx)
}

// refresh drops from the state the owned packages no longer on the host.
func (r *installRun) refresh(ctx context.Context) error {
	pkgs, err := r.d.packages(ctx)
	if err != nil {
		return err
	}
	r.state.Owned = intersect(r.state.Owned, presentNames(pkgs))
	return nil
}

// finish records the outcome: of the packages this package owns, those still
// on the host.
func (r *installRun) finish(ctx context.Context) error {
	if err := r.refresh(ctx); err != nil {
		return err
	}
	return saveState(r.d.StateDir, r.state)
}

// ConfigCheck checks that the configured version is installed and its module built.
func (d *Driver) ConfigCheck(ctx context.Context) error {
	version, err := d.version()
	if err != nil {
		return err
	}
	state, err := loadState(d.StateDir)
	if err != nil {
		return err
	}
	if state.Status != StatusInstalled || state.Version != version {
		return fmt.Errorf("NVIDIA driver %s is not installed; this package last recorded %s", version, describe(state))
	}
	if err := d.checkDriver(ctx, version); err != nil {
		return err
	}
	d.say("%s is installed", version)
	return nil
}

// PostInterrupt loads the configured version's module once the interrupt has
// drained the node, as config does, for the module config could not load.
// Unlike config, it fails while anything still holds the GPUs, so the package
// does not finish on the old module. After a reboot the module is loaded
// already, and it does nothing.
func (d *Driver) PostInterrupt(ctx context.Context) error {
	version, err := d.version()
	if err != nil {
		return err
	}
	state, err := d.state()
	if err != nil {
		return err
	}
	if state.Status != StatusInstalled || state.Version != version {
		return fmt.Errorf("NVIDIA driver %s is not installed; this package last recorded %s", version, describe(state))
	}
	if err := d.loadModule(ctx, version); err != nil {
		return err
	}
	d.say("the nvidia %s module is loaded", version)
	return nil
}

// PostInterruptCheck checks, after post-interrupt, that the host runs the
// configured version on every GPU.
func (d *Driver) PostInterruptCheck(ctx context.Context) error {
	version, err := d.version()
	if err != nil {
		return err
	}
	expected, err := countGPUs(d.FSRoot)
	if err != nil {
		return err
	}
	if expected == 0 {
		return errNoGPU
	}
	running, err := loadedVersion(d.FSRoot)
	if err != nil {
		return err
	}
	if running != string(version) {
		return fmt.Errorf("the loaded NVIDIA module is %s, expected %s; post-interrupt replaces it once nothing holds the GPUs, "+
			"and so does a reboot", running, version)
	}
	output, err := d.Runner.Output(ctx, "nvidia-smi", "--query-gpu=driver_version", "--format=csv,noheader")
	if err != nil {
		return fmt.Errorf("nvidia-smi failed: %w", err)
	}
	if err := checkSMI(output, version, expected); err != nil {
		return err
	}
	d.say("%s is running on %d GPUs", version, expected)
	return nil
}

// Uninstall removes the packages this package installed. It needs no
// configMap: the state says what to remove. cuda-keyring stays, with the
// repository it configures, since Fabric Manager, IMEX and the container
// toolkit may come from that repository too.
func (d *Driver) Uninstall(ctx context.Context) error {
	state, err := d.state()
	if err != nil {
		return err
	}
	if err := d.recover(ctx); err != nil {
		return err
	}
	pkgs, err := d.packages(ctx)
	if err != nil {
		return err
	}
	owned := intersect(state.Owned, presentNames(pkgs))
	done := state
	done.Status, done.Owned, done.Removed = StatusUninstalled, nil, union(state.Removed, state.Owned)

	if state.Status == "" || len(owned) == 0 {
		d.say("nothing to uninstall; this package has no driver installed on this node")
		if state.Status == "" {
			return nil
		}
		return saveState(d.StateDir, done)
	}
	remove, keep, err := d.removable(ctx, pkgs, owned)
	if err != nil {
		return err
	}
	if err := d.purge(ctx, remove, remove); err != nil {
		return err
	}
	done.Removed = unexpected(done.Removed, keep)
	if err := saveState(d.StateDir, done); err != nil {
		return err
	}
	d.say("removed the NVIDIA driver")
	if len(keep) > 0 {
		d.say("kept %s, which a package this package did not install needs", strings.Join(keep, " "))
	}
	d.uninstallModule(ctx, state.Modules)
	return nil
}

// removable splits the owned packages into those removing the driver
// removes and those it keeps: the helpers, not the driver's own, that a
// package this package did not install needs, such as nvidia-modprobe, which
// nvidia-imex depends on. An uninstall gives up its claim to those it keeps;
// a switch of branch moves them with the driver.
func (d *Driver) removable(ctx context.Context, pkgs []Package, owned []string) (remove, keep []string, err error) {
	// A purge needs a helper when apt would remove, or install over, a package
	// this package does not own. apt repairs what a purge breaks by moving
	// packages to their candidates, which during a switch are the new pin's,
	// so it may plan to install over owned packages too; those do not count.
	needed := func(names ...string) (bool, error) {
		simulation, err := d.Runner.Output(ctx, "apt-get", append([]string{"-s", "purge"}, names...)...)
		if err != nil {
			return false, err
		}
		p := parsePlan(simulation)
		return len(unexpected(p.Removed, owned)) > 0 || len(unexpected(slices.Sorted(maps.Keys(p.Versions)), owned)) > 0, nil
	}
	if some, err := needed(owned...); err != nil || !some {
		return owned, nil, err
	}
	for _, name := range owned {
		if isDriverSource(sourceOf(pkgs, name)) {
			continue
		}
		if ok, err := needed(name); err != nil {
			return nil, nil, err
		} else if ok {
			keep = append(keep, name)
		}
	}
	return unexpected(owned, keep), keep, nil
}

// UninstallCheck checks that no package this package installed remains.
func (d *Driver) UninstallCheck(ctx context.Context) error {
	state, err := loadState(d.StateDir)
	if err != nil {
		return err
	}
	if state.Status == "" {
		d.say("this package has not installed a driver on this node")
		return nil
	}
	if state.Status != StatusUninstalled {
		return fmt.Errorf("the NVIDIA driver is still installed (state %s); run uninstall", state.Status)
	}
	pkgs, err := d.packages(ctx)
	if err != nil {
		return err
	}
	if remaining := intersect(state.Removed, presentNames(pkgs)); len(remaining) > 0 {
		return fmt.Errorf("still installed: %s", strings.Join(remaining, " "))
	}
	d.say("uninstalled")
	return nil
}

func (d *Driver) say(format string, args ...any) {
	fmt.Fprintf(d.Out, "nvidia-driver: "+format+"\n", args...)
}

func (d *Driver) version() (Version, error) {
	if d.ConfigDir == "" {
		return "", errors.New("SKYHOOK_DIR is not set; the agent sets it to the package's directory")
	}
	raw, err := configValue(d.ConfigDir, "driver-version")
	if err != nil {
		return "", err
	}
	return ParseVersion(raw)
}

// state loads the state as of the current boot.
func (d *Driver) state() (State, error) {
	s, err := loadState(d.StateDir)
	if err != nil {
		return State{}, err
	}
	boot, err := bootID(d.FSRoot)
	if err != nil {
		return State{}, err
	}
	loaded, _ := loadedVersion(d.FSRoot)
	return s.atBoot(boot, loaded), nil
}

// recover finishes what an interrupted dpkg left half done, such as a removal
// killed partway: apt refuses to run until it is finished. It goes on when
// that fails, as a module build that failed does again: Config removes what
// it leaves half installed, and a purge can remove it too.
func (d *Driver) recover(ctx context.Context) error {
	pending, err := journalPending(filepath.Join(d.DpkgDir, "updates"))
	if err != nil || !pending {
		return err
	}
	if err := d.Runner.Run(ctx, "dpkg", "--configure", "-a"); err != nil {
		d.say("dpkg could not finish what it was interrupted doing (%v); going on", err)
	}
	return nil
}

// journalPending reports whether dpkg's journal holds an entry, as it does
// when dpkg was interrupted. apt checks the same: a file named by a number.
func journalPending(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if strings.Trim(entry.Name(), "0123456789") == "" {
			return true, nil
		}
	}
	return false, nil
}

func (d *Driver) platform(ctx context.Context) (Platform, error) {
	osRelease, err := os.ReadFile(d.OSRelease)
	if err != nil {
		return Platform{}, err
	}
	arch, err := d.Runner.Output(ctx, "dpkg", "--print-architecture")
	if err != nil {
		return Platform{}, err
	}
	return detectPlatform(string(osRelease), arch)
}

// kernels returns the kernels the module must be built for: see bootKernels.
func (d *Driver) kernels(ctx context.Context) ([]string, error) {
	release, err := d.Runner.Output(ctx, "uname", "-r")
	if err != nil {
		return nil, err
	}
	var boot []string
	entries, err := os.ReadDir(d.BootDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		boot = append(boot, entry.Name())
	}
	return bootKernels(strings.TrimSpace(release), boot), nil
}

// packages lists every package dpkg knows.
func (d *Driver) packages(ctx context.Context) ([]Package, error) {
	output, err := d.Runner.Output(ctx, "dpkg-query", "-W", packageQuery)
	if err != nil {
		return nil, err
	}
	return parsePackages(output), nil
}

// statusWithout writes dpkg's status as it would be with gone purged, as the
// file status in a new temporary directory, and returns the directory. apt
// creates its lock files there too.
func (d *Driver) statusWithout(gone []string) (string, error) {
	status, err := os.ReadFile(filepath.Join(d.DpkgDir, "status"))
	if err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "nvidia-driver-status-")
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "status"), []byte(statusWithout(string(status), gone)), 0o644); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// pinned returns the sources the installed pin names, or nil without a pin.
func (d *Driver) pinned() ([]string, error) {
	prefs, err := os.ReadFile(filepath.Join(d.AptDir, "preferences.d", "nvidia-driver-pin"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return pinnedSources(string(prefs)), nil
}

// family returns, sorted, those of names the installed pin moves with the
// driver: see pinnedBy.
func (d *Driver) family(ctx context.Context, pkgs []Package, names []string) ([]string, error) {
	pinned, err := d.pinned()
	if err != nil || len(pinned) == 0 || len(names) == 0 {
		return nil, err
	}
	show, err := d.Runner.Output(ctx, "apt-cache", append([]string{"show", "--no-all-versions"}, names...)...)
	if err != nil {
		return nil, err
	}
	return pinnedBy(pkgs, parseSources(show), pinned, names), nil
}

// moving returns, sorted, the packages on the host the installed pin moves
// with the driver.
func (d *Driver) moving(ctx context.Context, pkgs []Package) ([]string, error) {
	pinned, err := d.pinned()
	if err != nil || len(pinned) == 0 {
		return nil, err
	}
	var names []string
	for _, p := range pkgs {
		if p.present() && (isOwnable(p.Name) || slices.Contains(pinned, p.Source)) {
			names = append(names, p.Name)
		}
	}
	return d.family(ctx, pkgs, names)
}

// targets returns what Config asks apt to install: the driver's packages, and
// the packages on the host the installed pin moves with them.
func (d *Driver) targets(ctx context.Context, packages []string) ([]string, error) {
	pkgs, err := d.packages(ctx)
	if err != nil {
		return nil, err
	}
	moved, err := d.moving(ctx, pkgs)
	if err != nil {
		return nil, err
	}
	return union(packages, moved), nil
}

// buildTools installs what DKMS needs to build the module for the kernel the
// reboot boots, and for the running kernel when that is another: its headers,
// and a C compiler, which NVIDIA's dkms only recommends, along with the GCC
// that built each kernel. The compilers go first: installing a kernel's
// headers has DKMS build every module it has for that kernel, which fails
// without them. The running kernel's headers may be gone from the archive
// once a newer kernel replaces it; the module it would get is never loaded,
// so DKMS skips it.
func (d *Driver) buildTools(ctx context.Context, pkgs []Package) error {
	kernels, err := d.kernels(ctx)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	compilers := func() error {
		var missing []string
		for _, name := range d.compilers(kernels) {
			if !have[name] && installedVersion(pkgs, name) == "" {
				missing = append(missing, name)
			}
		}
		if len(missing) == 0 {
			return nil
		}
		if err := d.installAside(ctx, missing...); err != nil {
			return err
		}
		for _, name := range missing {
			have[name] = true
		}
		return nil
	}
	if err := compilers(); err != nil {
		return err
	}
	var headers []string
	for i, kernel := range kernels {
		if d.hasHeaders(kernel) {
			continue
		}
		name := "linux-headers-" + kernel
		if i < len(kernels)-1 {
			// apt knows the name from the kernel's image, which suggests it,
			// after the archive drops the package: then it shows nothing.
			if show, err := d.Runner.Output(ctx, "apt-cache", "show", "--no-all-versions", name); err != nil || strings.TrimSpace(show) == "" {
				d.say("%s is not in the archive, so the module is built only for %s, which the reboot boots", name, kernels[len(kernels)-1])
				continue
			}
		}
		headers = append(headers, name)
	}
	if len(headers) == 0 {
		return nil
	}
	if err := d.installAside(ctx, headers...); err != nil {
		return err
	}
	// The headers may name a compiler that a kernel without /boot/config did not.
	return compilers()
}

// compilers returns gcc and the GCC that built each kernel, as the kernel's
// headers name it, or else its config in /boot.
func (d *Driver) compilers(kernels []string) []string {
	out := []string{"gcc"}
	for _, kernel := range kernels {
		config, err := os.ReadFile(filepath.Join(d.ModulesDir, kernel, "build", ".config"))
		if err != nil {
			config, err = os.ReadFile(filepath.Join(d.BootDir, "config-"+kernel))
		}
		if err != nil {
			continue
		}
		if compiler := kernelCompiler(string(config)); compiler != "" {
			out = union(out, []string{compiler})
		}
	}
	return out
}

// installAside installs packages before the driver changes. apt ends every
// install by configuring each package waiting to be configured, and a
// kernel's headers wait, half configured, when DKMS's hook failed to build
// the installed driver for that kernel, as when the driver does not build for
// it: configuring them fails again, and with it the install, so config could
// not move to a driver that builds. So installAside configures only what it
// installed, and not the kernel headers among those, whose hook would build
// the installed driver too. The headers build from where they are unpacked;
// Config configures them once the driver install has replaced that driver.
func (d *Driver) installAside(ctx context.Context, args ...string) error {
	before, err := d.packages(ctx)
	if err != nil {
		return err
	}
	if err := d.apt(ctx, append([]string{"-o", "DPkg::ConfigurePending=false", "install", "--no-install-recommends"}, args...)...); err != nil {
		return err
	}
	after, err := d.packages(ctx)
	if err != nil {
		return err
	}
	var configure []string
	for _, name := range unexpected(pendingNames(after), pendingNames(before)) {
		if !strings.HasPrefix(name, "linux-headers-") {
			configure = append(configure, name)
		}
	}
	if len(configure) == 0 {
		return nil
	}
	return d.Runner.Run(ctx, "dpkg", append([]string{"--configure"}, configure...)...)
}

// moduleKernels returns the kernels the module must be built for: the kernel
// the reboot boots, and the running kernel when its headers are installed.
func (d *Driver) moduleKernels(ctx context.Context) ([]string, error) {
	kernels, err := d.kernels(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for i, kernel := range kernels {
		if i == len(kernels)-1 || d.hasHeaders(kernel) {
			out = append(out, kernel)
		}
	}
	return out, nil
}

// buildModule builds the module of version v for each kernel it is missing
// from. The DKMS package builds it when it installs, so this builds only for
// a kernel whose headers or compiler arrived after the driver did, such as a
// kernel installed since.
func (d *Driver) buildModule(ctx context.Context, v Version) error {
	kernels, err := d.moduleKernels(ctx)
	if err != nil {
		return err
	}
	for _, kernel := range kernels {
		if status, _ := d.Runner.Output(ctx, "dkms", "status", "-m", "nvidia", "-v", string(v), "-k", kernel); dkmsInstalled(status) {
			continue
		}
		d.say("building the nvidia %s module for kernel %s", v, kernel)
		if err := d.Runner.Run(ctx, "dkms", "install", "-m", "nvidia", "-v", string(v), "-k", kernel); err != nil {
			return err
		}
	}
	return nil
}

// hasHeaders reports whether a kernel's headers are installed, as the build
// link DKMS builds against.
func (d *Driver) hasHeaders(kernel string) bool {
	_, err := os.Stat(filepath.Join(d.ModulesDir, kernel, "build"))
	return err == nil
}

// available refuses a version NVIDIA's repository does not build: it needs
// the version's pin, and its driver from a source that publishes the pin,
// which only NVIDIA's repository, or a mirror of it, does. Ubuntu's restricted
// pocket builds some of the same versions, such as 535.309.01, as transitional
// packages for a later branch. It refuses too a version another source builds
// at a higher revision, such as Ubuntu's 570.211.01-0ubuntu1.24.04.1 over
// NVIDIA's 570.211.01-0ubuntu1: NVIDIA's pin matches both, so apt would
// install that source's build, not NVIDIA's.
func (d *Driver) available(ctx context.Context, v Version, repo string) error {
	name := v.Packages()[0]
	pins, _ := d.Runner.Output(ctx, "apt-cache", "madison", v.Pinning())
	builds, _ := d.Runner.Output(ctx, "apt-cache", "madison", name)
	ours, others := madisonBuilds(builds, madisonSources(pins, v), v)
	if len(ours) == 0 {
		return fmt.Errorf("NVIDIA driver %s is not available from %s: it needs %s and %s %s from the same source",
			v, repo, v.Pinning(), name, v)
	}
	for _, other := range others {
		higher := true
		for _, own := range ours {
			if err := d.Runner.Run(ctx, "dpkg", "--compare-versions", other, "gt", own); err != nil {
				higher = false
			}
		}
		if higher {
			return fmt.Errorf("NVIDIA driver %s is also built by another apt source (%s %s), which NVIDIA's pin prefers to the build from %s; "+
				"this package installs NVIDIA's builds only, so choose another version", v, name, other, repo)
		}
	}
	return nil
}

// checkDriver checks that the pin, the driver, and every other package the
// pin moves are installed at version v, and that DKMS built the module for
// each kernel in moduleKernels.
func (d *Driver) checkDriver(ctx context.Context, v Version) error {
	pkgs, err := d.packages(ctx)
	if err != nil {
		return err
	}
	moved, err := d.moving(ctx, pkgs)
	if err != nil {
		return err
	}
	var problems []string
	for _, name := range union(append([]string{v.Pinning()}, v.Packages()...), moved) {
		if have := installedVersion(pkgs, name); !strings.HasPrefix(have, string(v)+"-") {
			problems = append(problems, fmt.Sprintf("%s is %s, expected %s", name, cmp.Or(have, "not installed"), v))
		}
	}
	kernels, err := d.moduleKernels(ctx)
	if err != nil {
		return err
	}
	for _, kernel := range kernels {
		status, _ := d.Runner.Output(ctx, "dkms", "status", "-m", "nvidia", "-v", string(v), "-k", kernel)
		if !dkmsInstalled(status) {
			problems = append(problems, fmt.Sprintf("DKMS has not installed nvidia %s for kernel %s", v, kernel))
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// purge removes packages, refusing if apt would also remove one that allowed
// does not name, or would install anything.
func (d *Driver) purge(ctx context.Context, names, allowed []string) error {
	if err := d.checkPurge(ctx, names, allowed); err != nil {
		return err
	}
	// A dpkg killed while it unpacked a package leaves it needing a reinstall,
	// and dpkg refuses to remove such a package unless told to.
	return d.apt(ctx, append([]string{"-o", "DPkg::Options::=--force-remove-reinstreq", "purge"}, names...)...)
}

// checkPurge refuses a purge of names that would also remove a package that
// allowed does not name, or would install anything.
func (d *Driver) checkPurge(ctx context.Context, names, allowed []string) error {
	simulation, err := d.Runner.Output(ctx, "apt-get", append([]string{"-s", "purge"}, names...)...)
	if err != nil {
		return err
	}
	extras := purgeExtras(simulation, allowed)
	// apt 3 keeps a package that needs one of these by installing another that
	// provides it, such as another branch's driver library, where apt 2 would
	// remove it. Name what needs the driver either way.
	if installs := parsePlan(simulation).Versions; len(installs) > 0 {
		relations, err := d.Runner.Output(ctx, "dpkg-query", "-W", relationQuery)
		if err != nil {
			return err
		}
		extras = union(extras, unexpected(dependents(relations, names), allowed))
		if len(extras) == 0 {
			return fmt.Errorf("removing the driver would make apt install %s; remove what needs the driver first",
				strings.Join(slices.Sorted(maps.Keys(installs)), " "))
		}
	}
	if len(extras) > 0 {
		return fmt.Errorf("removing the driver would also remove %s, which this package did not install or keeps for a package "+
			"it did not install; remove what needs the driver first", strings.Join(extras, " "))
	}
	return nil
}

func (d *Driver) apt(ctx context.Context, args ...string) error {
	return d.Runner.Run(ctx, "apt-get", append(slices.Clone(apt), args...)...)
}

// union returns a followed by the items in b it lacks.
func union[T comparable](a, b []T) []T {
	out := slices.Clone(a)
	for _, name := range b {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// intersect returns the names in want that are in have, in want's order, once each.
func intersect(want, have []string) []string {
	var out []string
	for _, name := range want {
		if slices.Contains(have, name) && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

func describe(s State) string {
	if s.Status == "" {
		return "nothing"
	}
	if s.Version == "" {
		return string(s.Status)
	}
	return fmt.Sprintf("%s for %s", s.Status, s.Version)
}
