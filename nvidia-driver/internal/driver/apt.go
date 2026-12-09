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
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// driverPattern matches the packages that make up an NVIDIA driver, however it
// was installed: from the CUDA repository, from Ubuntu's archive, or as a pin.
var driverPattern = regexp.MustCompile(
	`^(nvidia-(driver-|headless|dkms-|kernel-common|kernel-source|kernel-open|utils-|open)|libnvidia-compute|` +
		`linux-modules-nvidia-|linux-objects-nvidia-|cuda-drivers)`)

// ownablePattern matches the packages a driver install brings in, which this
// package records as its own when it installs them.
var ownablePattern = regexp.MustCompile(`^(nvidia-|libnvidia-|libxnvctrl|xserver-xorg-video-nvidia)`)

// driverSourcePattern matches the source a driver's own packages are built
// from: nvidia-graphics-drivers, or nvidia-graphics-drivers-580 before 590.
// nvidia-modprobe, nvidia-persistenced, Fabric Manager and IMEX have sources
// of their own, which the pin moves with the driver.
var driverSourcePattern = regexp.MustCompile(`^nvidia-graphics-drivers(-[0-9]+)?$`)

func isDriverPackage(name string) bool { return driverPattern.MatchString(name) }

func isOwnable(name string) bool { return ownablePattern.MatchString(name) }

func isDriverSource(source string) bool { return driverSourcePattern.MatchString(source) }

// packageQuery is the dpkg-query format parsePackages reads.
const packageQuery = "-f=${db:Status-Status}\t${Package}\t${source:Package}\t${Version}\n"

// Package is a package dpkg knows, as `dpkg-query -W` lists it.
type Package struct {
	Name, Status, Source, Version string
}

// present reports whether the package has files on the host: everything
// short of purged, a half-installed package included.
func (p Package) present() bool {
	return p.Status != "not-installed" && p.Status != "config-files"
}

// parsePackages reads `dpkg-query -W` in the packageQuery format.
func parsePackages(output string) []Package {
	var pkgs []Package
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != 4 || fields[1] == "" {
			continue
		}
		pkgs = append(pkgs, Package{Status: fields[0], Name: fields[1], Source: fields[2], Version: fields[3]})
	}
	return pkgs
}

// presentNames returns, sorted, the packages with files on the host.
func presentNames(pkgs []Package) []string {
	var names []string
	for _, p := range pkgs {
		if p.present() {
			names = append(names, p.Name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// installedVersion returns a package's version when it is fully installed.
func installedVersion(pkgs []Package, name string) string {
	for _, p := range pkgs {
		if p.Name == name && p.Status == "installed" {
			return p.Version
		}
	}
	return ""
}

// sourceOf returns the source a package on the host was built from, or "".
func sourceOf(pkgs []Package, name string) string {
	for _, p := range pkgs {
		if p.Name == name {
			return p.Source
		}
	}
	return ""
}

// broken returns, sorted, the owned packages dpkg left part-way installed or
// configured, as a module build that failed leaves its DKMS package.
func broken(pkgs []Package, owned []string) []string {
	var names []string
	for _, p := range pkgs {
		switch p.Status {
		case "half-installed", "unpacked", "half-configured":
			if slices.Contains(owned, p.Name) {
				names = append(names, p.Name)
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// pendingNames returns, sorted, the packages waiting to be configured, as
// `dpkg --configure --pending` would configure them: unpacked, half
// configured, or with triggers to process.
func pendingNames(pkgs []Package) []string {
	var names []string
	for _, p := range pkgs {
		switch p.Status {
		case "unpacked", "half-configured", "triggers-awaited", "triggers-pending":
			names = append(names, p.Name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// otherBranch returns, sorted, the owned packages on the host built from
// another branch's driver source than v's. Before 590 each branch names its
// packages apart, so apt would install v beside them.
func otherBranch(pkgs []Package, owned []string, v Version) []string {
	var names []string
	for _, p := range pkgs {
		if p.present() && slices.Contains(owned, p.Name) && isDriverSource(p.Source) && p.Source != v.Source() {
			names = append(names, p.Name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// pinnedSources reads the apt preferences of a pinning package and returns,
// sorted, the source packages it pins: every package built from them moves to
// the pinned version together.
func pinnedSources(prefs string) []string {
	var sources []string
	for _, line := range strings.Split(prefs, "\n") {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), "Package:")
		if !ok {
			continue
		}
		for _, field := range strings.Fields(value) {
			if name, ok := strings.CutPrefix(field, "src:"); ok {
				name, _, _ = strings.Cut(name, ":")
				sources = append(sources, name)
			}
		}
	}
	slices.Sort(sources)
	return slices.Compact(sources)
}

// plan is what `apt-get -s` says apt would do.
type plan struct {
	// Fresh lists the packages apt would install that are not installed now.
	Fresh []string
	// Removed lists the packages apt would remove or purge.
	Removed []string
	// Versions maps each package apt would install, fresh or in place of
	// another version, to the version it would install.
	Versions map[string]string
}

// parsePlan reads the output of `apt-get -s install` or `apt-get -s purge`.
func parsePlan(simulation string) plan {
	var p plan
	for _, line := range strings.Split(simulation, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name, _, _ := strings.Cut(fields[1], ":")
		switch fields[0] {
		case "Inst":
			// "Inst name [installed version] (new version ...)" replaces a package.
			if len(fields) < 3 || !strings.HasPrefix(fields[2], "[") {
				p.Fresh = append(p.Fresh, name)
			}
			for _, field := range fields[2:] {
				if version, ok := strings.CutPrefix(field, "("); ok {
					if p.Versions == nil {
						p.Versions = map[string]string{}
					}
					p.Versions[name] = version
					break
				}
			}
		case "Remv", "Purg":
			p.Removed = append(p.Removed, name)
		}
	}
	slices.Sort(p.Fresh)
	slices.Sort(p.Removed)
	return plan{Fresh: slices.Compact(p.Fresh), Removed: slices.Compact(p.Removed), Versions: p.Versions}
}

// parseSources reads `apt-cache show` and maps each package to its source,
// which is the package itself when the index names none.
func parseSources(show string) map[string]string {
	sources := map[string]string{}
	for _, record := range strings.Split(show, "\n\n") {
		var name, source string
		for _, line := range strings.Split(record, "\n") {
			if value, ok := strings.CutPrefix(line, "Package: "); ok {
				name = strings.TrimSpace(value)
			}
			if value, ok := strings.CutPrefix(line, "Source: "); ok {
				// "Source: fabricmanager-snnvl (2.0.0.rel106-1)" names a version too.
				source, _, _ = strings.Cut(strings.TrimSpace(value), " ")
			}
		}
		if _, seen := sources[name]; name != "" && !seen {
			sources[name] = cmp.Or(source, name)
		}
	}
	return sources
}

// pinnedBy returns, sorted, those of names the pin moves with the driver:
// built from a source it pins, as the package is installed or as apt would
// install it now. Fabric Manager and IMEX change source at 590, so either
// counts. candidates maps a package to its candidate's source. cuda-compat is
// built from the driver's source, but each name exists for one branch only,
// and NVIDIA's pin lets apt install it whatever the pin, so it does not count.
func pinnedBy(pkgs []Package, candidates map[string]string, pinned, names []string) []string {
	var out []string
	for _, name := range names {
		if strings.HasPrefix(name, "cuda-compat") {
			continue
		}
		if installed := sourceOf(pkgs, name); slices.Contains(pinned, installed) || slices.Contains(pinned, candidates[name]) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// strays says, for each package the pin moves that would end at another
// version than v, why: the repository has no build of it at v, so apt keeps
// it where it is or takes its newest. after maps each such package to the
// version it would be at, or "" when it would not be installed.
func strays(after map[string]string, v Version) []string {
	var out []string
	for _, name := range slices.Sorted(maps.Keys(after)) {
		if version := after[name]; version != "" && !strings.HasPrefix(version, string(v)+"-") {
			out = append(out, fmt.Sprintf("%s has no %s build, so it would be at %s", name, v, version))
		}
	}
	return out
}

// statusWithout returns dpkg's status file without the records of names, as
// it would be once they are purged.
func statusWithout(status string, names []string) string {
	if len(names) == 0 {
		return status
	}
	var kept []string
	for _, record := range strings.Split(strings.TrimRight(status, "\n"), "\n\n") {
		name := ""
		for _, line := range strings.Split(record, "\n") {
			if value, ok := strings.CutPrefix(line, "Package: "); ok {
				name = strings.TrimSpace(value)
				break
			}
		}
		if !slices.Contains(names, name) {
			kept = append(kept, record)
		}
	}
	return strings.Join(kept, "\n\n") + "\n"
}

// claim adds to owned the driver packages a plan installs fresh: the packages
// this run installs become this package's before apt installs them, so a run
// killed partway leaves them recorded.
func claim(owned []string, p plan) []string {
	out := slices.Clone(owned)
	for _, name := range p.Fresh {
		if isOwnable(name) && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// unexpected returns the names in got that are not in allowed, or nil.
func unexpected(got, allowed []string) []string {
	var out []string
	for _, name := range got {
		if !slices.Contains(allowed, name) {
			out = append(out, name)
		}
	}
	return out
}

// madisonBuild is one line of `apt-cache madison`: a package version and the
// apt source that offers it, as its URI and suite. madison names the index
// too, by architecture, which a repository may split an architecture-
// independent package such as the pin into: the source leaves it out.
type madisonBuild struct {
	version, source string
}

// madisonSource returns the source of madison's third column: "URI suite
// arch Packages", or "URI suite Packages" for a flat repository, which may
// have no suite. It returns "" for a source package's line.
func madisonSource(column string) string {
	fields := strings.Fields(column)
	if len(fields) < 2 || fields[len(fields)-1] != "Packages" {
		return ""
	}
	fields = fields[:len(fields)-1]
	if len(fields) == 3 {
		fields = fields[:2]
	}
	return strings.Join(fields, " ")
}

// madisonLines reads `apt-cache madison` and returns the builds it lists for
// driver version v: 595.91.07-1ubuntu1 for 595.91.07.
func madisonLines(output string, v Version) []madisonBuild {
	var builds []madisonBuild
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Split(line, "|")
		if len(fields) < 3 {
			continue
		}
		source := madisonSource(fields[2])
		if version := strings.TrimSpace(fields[1]); strings.HasPrefix(version, string(v)+"-") && source != "" {
			builds = append(builds, madisonBuild{version: version, source: source})
		}
	}
	return builds
}

// madisonSources returns, sorted, the apt sources `apt-cache madison` lists a
// build of driver version v from, or nil.
func madisonSources(output string, v Version) []string {
	var sources []string
	for _, b := range madisonLines(output, v) {
		sources = append(sources, b.source)
	}
	slices.Sort(sources)
	return slices.Compact(sources)
}

// madisonBuilds returns the package versions `apt-cache madison` lists for
// driver version v: ours from one of sources, others from any other source,
// such as Ubuntu's restricted pocket.
func madisonBuilds(output string, sources []string, v Version) (ours, others []string) {
	for _, b := range madisonLines(output, v) {
		if slices.Contains(sources, b.source) {
			ours = append(ours, b.version)
		} else {
			others = append(others, b.version)
		}
	}
	return ours, others
}

// leftBehind returns, sorted, the installed Fabric Manager and IMEX packages,
// as "name version", at another version than v. From 620 the pin names them
// apart from the driver, as their -direct builds at their own version, so
// config does not move them. 620's nvidia-imex and nvidia-fabricmanager are
// transitional packages for those, versioned by branch, as 620-1: they match
// a driver of that branch.
func leftBehind(pkgs []Package, v Version) []string {
	var out []string
	for _, p := range pkgs {
		if p.Status != "installed" || strings.Contains(p.Name, "-direct") ||
			!(strings.HasPrefix(p.Name, "nvidia-fabricmanager") || strings.HasPrefix(p.Name, "nvidia-imex") || strings.HasPrefix(p.Name, "libnvidia-imex")) {
			continue
		}
		if !strings.HasPrefix(p.Version, string(v)+"-") && !strings.HasPrefix(p.Version, v.branch()+"-") {
			out = append(out, p.Name+" "+p.Version)
		}
	}
	slices.Sort(out)
	return out
}

// compilerPattern matches the compiler a kernel's CONFIG_CC_VERSION_TEXT
// names, with or without its target prefix: aarch64-linux-gnu-gcc-12, gcc.
var compilerPattern = regexp.MustCompile(`^(?:[a-z0-9_]+-linux-gnu-)?(gcc(?:-[0-9]+)?)$`)

// kernelCompiler reads a kernel's .config and returns the package of the GCC
// that built it, such as gcc-12, or "" when it names none or another compiler.
// The module builds with that compiler when it is installed, and may not
// build with another: 22.04's HWE kernels are built with GCC 12, and its gcc
// is GCC 11.
func kernelCompiler(config string) string {
	for _, line := range strings.Split(config, "\n") {
		text, ok := strings.CutPrefix(line, "CONFIG_CC_VERSION_TEXT=")
		if !ok {
			continue
		}
		fields := strings.Fields(strings.Trim(text, `"`))
		if len(fields) == 0 {
			return ""
		}
		if m := compilerPattern.FindStringSubmatch(fields[0]); m != nil {
			return m[1]
		}
		return ""
	}
	return ""
}

// purgeExtras reads `apt-get -s purge <requested>` and returns, sorted, the
// packages apt would remove beyond those requested.
func purgeExtras(simulation string, requested []string) []string {
	return unexpected(parsePlan(simulation).Removed, requested)
}

// relationQuery is the dpkg-query format dependents reads.
const relationQuery = "-f=${db:Status-Status}\t${Package}\t${Provides}\t${Pre-Depends}, ${Depends}\n"

// dependents reads `dpkg-query -W` in the relationQuery format and returns,
// sorted, the packages on the host outside names that depend on one of names,
// or on a virtual package one of them provides.
func dependents(output string, names []string) []string {
	var records [][]string
	for _, line := range strings.Split(output, "\n") {
		if fields := strings.Split(line, "\t"); len(fields) == 4 && (Package{Status: fields[0]}).present() {
			records = append(records, fields)
		}
	}
	targets := slices.Clone(names)
	for _, r := range records {
		if slices.Contains(names, r[1]) {
			targets = append(targets, relationNames(r[2])...)
		}
	}
	var out []string
	for _, r := range records {
		if slices.Contains(names, r[1]) {
			continue
		}
		for _, name := range relationNames(r[3]) {
			if slices.Contains(targets, name) {
				out = append(out, r[1])
				break
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// relationNames returns the package names a relation field such as Depends or
// Provides names, alternatives included, without versions or architectures.
func relationNames(field string) []string {
	var names []string
	for _, entry := range strings.FieldsFunc(field, func(r rune) bool { return r == ',' || r == '|' }) {
		name, _, _ := strings.Cut(strings.TrimSpace(entry), " ")
		name, _, _ = strings.Cut(name, "(")
		name, _, _ = strings.Cut(name, ":")
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}

// dkmsInstalled reads `dkms status -m nvidia -v <version> -k <kernel>` and
// reports whether DKMS built and installed the module for that kernel.
func dkmsInstalled(output string) bool {
	return strings.Contains(output, ": installed")
}
