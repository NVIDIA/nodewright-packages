# NVIDIA Driver Package

The `nvidia-driver` package installs the NVIDIA open GPU driver at the version you name, from NVIDIA's CUDA apt repository, and keeps it there. It upgrades or downgrades a driver it installed when you name another version, and removes it on uninstall. Use it in place of the GPU Operator's driver container, with the GPU Operator's driver turned off (`driver.enabled=false`).

DKMS builds the kernel module on the node against the kernel's headers, so the package does not depend on a prebuilt module for that kernel. Config then loads the module, in place of the old one when nothing holds the GPUs, so the driver changes without a reboot. See [Loading the module](#loading-the-module).

The package's steps are one Go program, `nvidia-driver`, which `config.json` runs with the step as its argument. There are no shell scripts: see [How the package is built](#how-the-package-is-built).

## Configuration

```yaml
apiVersion: nodewright.nvidia.com/v1alpha1
kind: NodeWright
metadata:
  name: gpu-driver
spec:
  runtimeRequired: true
  interruptionBudget:
    count: 1
  packages:
    nvidia-driver:
      version: 0.1.0
      image: ghcr.io/nvidia/nodewright-packages/nvidia-driver
      gracefulShutdown: 15m
      resources:
        cpuRequest: "4"
        cpuLimit: "32"
        memoryRequest: 4Gi
        memoryLimit: 64Gi
      interrupt:
        type: reboot
      configMap:
        driver-version: "595.91.07"
      configInterrupts:
        driver-version:
          type: reboot
      uninstall:
        enabled: true
```

| ConfigMap key | Required | Meaning |
| --- | --- | --- |
| `driver-version` | Yes | The driver version, such as `595.91.07`. |
| `repo-url` | No | A mirror of NVIDIA's CUDA repository for this release and architecture. It must already be an apt source on the node, with its signing key: the package does not configure a mirror. Without it, the package uses `https://developer.download.nvidia.com/compute/cuda/repos/<release>/<arch>`. |

`interrupt` applies to the first install, a package version change and uninstall; `configInterrupts` applies to an edit to `driver-version`. A reboot always frees the GPUs; `noop` frees them only when nothing that outlasts a drain holds them, which is not the case alongside the GPU Operator. Leave both out when something else cordons and drains the node. See [Loading the module](#loading-the-module) for which to choose.

Set `resources` for the DKMS build. NodeWright's defaults, a 500m CPU and 512Mi memory limit, are too small: the build runs a compiler for each CPU on the node, and on a 192-CPU node the kernel killed the compiler again and again for lack of memory, and the build had not finished after 15 minutes. With the limits above it took about a minute.

Set `gracefulShutdown` longer than the module build takes on your nodes, which is several minutes. NodeWright ends a package's pod when you edit the package, and Kubernetes kills it after the grace period, 30 seconds by default. A config step killed mid-build leaves dpkg interrupted; the next run finishes what dpkg started, but a build that is allowed to finish is faster and leaves nothing to repair.

`uninstall.enabled: true` declares that the package can be removed. Without it NodeWright never runs the uninstall step, so removing the package from the resource leaves the driver on the node.

## Supported platforms and versions

The package supports Ubuntu 22.04, 24.04 and 26.04 on amd64 and arm64 (NVIDIA's `x86_64` and `sbsa` repositories).

A version is supported when NVIDIA's repository publishes both `nvidia-driver-pinning-<version>` and the open headless driver for it, and no other apt source builds that driver at a higher revision. Config counts a driver build as NVIDIA's when it comes from the apt source, a repository URI and suite, that publishes the pinning package, which only NVIDIA's repository and its mirrors do. Config fails before it changes anything when either is missing, or when another source would win. As of December 2026 that is 580.105.08 and later 580 releases, and every 590 and later release on 22.04 and 24.04, and 595.58.03 and later on 26.04. 535 has a pinning package but no open headless driver of NVIDIA's; Ubuntu's restricted pocket has one, `535.309.01-0ubuntu0.22.04.2` on 22.04, a transitional package for the 580 driver, which config does not count. 570.211.01 has both, but Ubuntu's restricted pocket builds it too, as `570.211.01-0ubuntu1.22.04.1` and `570.211.01-0ubuntu1.24.04.1`, which sort above NVIDIA's `570.211.01-0ubuntu1`. NVIDIA's pin matches both, so apt would install Ubuntu's, a transitional package for the 580 driver. NVIDIA's 580 and later builds (`-0ubuntu1`, `-1ubuntu1` and later revisions) sort above Ubuntu's (`-0ubuntu0.*`).

## What each step does

The package declares no `apply` or `upgrade` step. NodeWright runs `config` on a first install, on every package version change and on every edit of a configMap key, so `config` is the one step that installs, upgrades and downgrades the driver.

| Step | What it does |
| --- | --- |
| `config` | Adds NVIDIA's repository if no apt source names it, installs the kernel headers and compilers DKMS needs, installs `nvidia-driver-pinning-<version>`, then the open headless driver. Upgrades or downgrades a driver this package installed. Builds the module for a kernel that lacks it, such as one installed since. Then loads the version's module, replacing the loaded one, and only warns, naming what holds the GPUs, when it cannot. Installs nothing when the version is already installed and built. |
| `config-check` | The pin, the driver, and every other installed package the pin moves are at the version, and DKMS has built the module for the kernel the next boot starts, and for the running kernel when its headers are installed. |
| `post-interrupt` | Loads the version's module as config does, for the module config could not load, and fails, naming what holds the GPUs, while anything does. After a reboot the module is loaded already. |
| `post-interrupt-check` | The loaded module is the version, and `nvidia-smi` lists every NVIDIA GPU on the PCI bus at that version. A GPU bound to `vfio-pci` for a virtual machine is not counted. |
| `uninstall` | Purges the packages this package installed, except a helper that a package it did not install needs, such as `nvidia-modprobe` under IMEX. It gives up its claim to both. Then unloads the module, and only warns, naming what holds the GPUs, when it cannot. |
| `uninstall-check` | None of the packages uninstall removed remain. |

NVIDIA's pinning package sets the version through apt preferences for a set of source packages: the driver, `nvidia-modprobe`, `nvidia-persistenced`, Fabric Manager, IMEX and a few others. The pin moves a package when the build installed, or the build apt would install now, comes from one of those sources: Fabric Manager and IMEX change source at 590. apt moves only the packages it is asked to install, so config also asks for every installed package the pin moves. Without that, a downgrade within a branch before 590 leaves `nvidia-persistenced` and `nvidia-modprobe` at the newer version, since the driver needs them only at its version or later. Before 620, a Fabric Manager or IMEX you installed from NVIDIA's repository moves with the driver for the same reason, though it stays yours: uninstall leaves it. From 620 the pin names them as `nvidia-fabricmanager-direct` and `nvidia-imex-direct` at their own version, 2.0.0, rather than by source, so config neither moves nor checks them. It prints a note naming a Fabric Manager or IMEX left at another version than the driver, such as a 595 IMEX after a change to 620: on an NVSwitch system match it to the driver yourself. 620's own `nvidia-imex` and `nvidia-fabricmanager`, at version `620-1`, are transitional packages for the `-direct` builds, and match a 620 driver. `cuda-compat` packages are built from the driver's source too, but each exists for one CUDA version and branch, and NVIDIA's pin lets apt install them whatever the pin, so config leaves them alone.

When the repository has no build of one of those packages at the version, apt would leave it where it is or install its newest instead. Config checks the version apt's plan would leave each of them at and stops, naming the package, before it changes the driver.

From 590 the driver packages have no branch in their names (`nvidia-headless-open`); before 590 they do (`nvidia-headless-580-open`). apt cannot swap one naming for the other in place. It would install the new driver beside the old, and the two ship the same library, `libnvidia-cfg.so.1`, under different package names, so dpkg refuses to unpack one over the other even in a single transaction. So when a version change crosses that naming, config first removes every package it installed except the new pin, as uninstall would, then installs the new driver. It removes them only after the kernel headers are in, apt, simulating the install on the node as the removal would leave it, shows that the new driver and every package the pin moves can be installed at the version, and apt has downloaded them all, so a mirror missing a file fails the change with the old driver in place. A helper that a package you installed needs, such as `nvidia-modprobe` under IMEX, stays and moves to the new version along with that package.

A package you installed that needs the driver itself, such as a DKMS module built against it like GDRCopy's `gdrdrv-dkms`, stops that switch with its name, before anything is removed: remove it, change the version, and install it again. Within one naming such a package stays through an upgrade or a downgrade. It also stops the recovery from a module build that failed, since that removes the driver's half-configured DKMS package first, and it stops uninstall.

DKMS builds the module for the running kernel and for the newest kernel in `/boot`, and skips, without failing, a kernel whose headers are missing. Config installs the headers for both, so a kernel update waiting for the same reboot gets a module too. When a newer kernel is waiting and the archive no longer has the running kernel's headers, as happens once Ubuntu replaces a kernel, config builds for the waiting kernel only: that is the module the reboot loads. Config also installs `gcc` when the node has none, since NVIDIA's dkms only recommends a compiler and config installs without recommends, and the GCC that built each kernel, as the kernel's headers or `/boot/config-<kernel>` name it: 22.04's HWE kernels are built with GCC 12, and the module does not build for them with 22.04's GCC 11. It installs the compilers before the headers, since installing a kernel's headers has DKMS build every module it has for that kernel. A kernel installed after the driver, on a node without its GCC, has no module, and installing its headers fails in DKMS's hook: config, when it next runs, installs the GCC, then the headers, and the module builds. When DKMS has lost the module for a kernel, config builds it again.

When the installed driver does not build for a new kernel, DKMS's hook leaves that kernel's headers half configured, and every apt install configures them again and fails, since apt ends each install by configuring whatever waits. Changing `driver-version` to a version that builds is the fix, so config installs what goes in before the driver, the compilers, the headers and the pin, configuring only those and not the headers. The headers are configured, and the hook runs, once the driver install has replaced the old driver.

## Loading the module

A driver change needs the new kernel module loaded, and the old one can be unloaded only when nothing holds the GPUs. Config tries this itself. On a first install it loads the module. On a version change it unloads the driver's modules, `nvidia_drm`, `nvidia_modeset`, `nvidia_uvm`, `nvidia_peermem` and `nvidia`, and loads the new `nvidia`, then whichever of the others were loaded. `nvidia-persistenced` holds the GPUs too: when the host's `nvidia-persistenced` service is the only process that does, config stops it for the change and starts it again after, whether or not the change succeeds. A module that will not load again after the change is a warning. Config changes nothing unless `modinfo` shows the version's module is the one the running kernel would load, so a module built only for a kernel waiting in `/boot` never leaves the node without a driver: it loads at the reboot into that kernel. On a node whose NVIDIA GPUs are all bound to `vfio-pci`, or that has none, the module refuses to load, so config only notes that.

When a process, or a module that is not the driver's, such as GDRCopy's `gdrdrv`, still holds the GPUs, config leaves the old module loaded and warns, naming each holder. The driver is installed, and workloads see a driver and library mismatch until the new module loads. Config checks the kernel's count of references to each module before it unloads any, so a refusal leaves every module loaded. It records the modules it unloads until it has loaded them again, so a swap the kernel stops halfway, or a step that is killed, loads them at the next attempt.

The `post-interrupt` step tries again after the interrupt, and fails, naming the holders, so the package does not finish on the old module. NodeWright runs a failed step again a few times, three retries by default (its `JOB_BACKOFF_LIMIT`), and then reports the package as erroring on that node. Stop what holds the GPUs, or reboot the node, for the new module to load.

When an interrupt applies, NodeWright cordons and drains the node before config runs. A drain frees the GPUs only of the pods it evicts, though. NodeWright's drain leaves DaemonSet pods running, and the GPU Operator's device plugin and DCGM exporter are DaemonSets that keep `/dev/nvidia*` open, as does Fabric Manager. The GPU Operator swaps modules in place by first evicting its own components from the node, which this package cannot do for components it does not manage. Choose the interrupt by what runs on your nodes:

- `type: reboot` frees the GPUs whatever holds them, and loads the module built for a kernel update waiting in `/boot`. Use it when DaemonSets or anything else that outlasts a drain may hold the GPUs.
- `type: noop` drains the node without a reboot, and config or `post-interrupt` replaces the module. Use it when nothing that outlasts a drain holds the GPUs; otherwise `post-interrupt` fails until something stops what does. Alongside the GPU Operator, use `reboot`.
- No `interrupt` or `configInterrupts` suits nodes that something else cordons and drains. Config replaces the module when that has freed the GPUs, and otherwise warns and leaves the new module to the next reboot. NodeWright runs `post-interrupt` and its check only after an interrupt, so nothing then confirms the module: check `nvidia-smi` yourself.

## Changing the driver version

Edit `driver-version`, to a newer or an older version. NodeWright holds a configMap change until every node has finished the package, or one is failing at `config`, `interrupt` or `post-interrupt`, then sends each node back to the `config` stage: config moves the driver to the new version and loads its module, `configInterrupts` interrupts the node, `post-interrupt` loads the module if config could not, and the post-interrupt check confirms it. A downgrade takes the same path as an upgrade. Workloads using the GPU see a driver and library mismatch from the config stage until the new module loads.

To downgrade the package itself, to an older `version` in the NodeWright resource, uninstall it first: set `uninstall.apply: true`, wait for the uninstall to finish on every node, then change `version`. NodeWright rejects a downgrade until then. The older package then installs the driver its `driver-version` names, as on a new node.

The version is a configMap key, not an environment variable, because NodeWright reruns a finished package for a configMap edit but not for an `env` edit.

## Safety

- Config refuses a node where a driver it did not install is present: an installed driver package, or a loaded module with no package behind it, as the GPU Operator's driver container leaves. Remove that driver first. The container toolkit (`nvidia-container-toolkit`, `libnvidia-container*`) is not a driver and does not count.
- Config records the packages it will install, as apt's simulation lists them, before it installs them. A run that fails or is killed partway leaves them recorded, so a retry continues and an uninstall removes them. Only driver packages the simulation shows the run installing count as its own. The simulation takes no lock, so a driver package another apt installs between the simulation and the install would count too: install no driver packages by other means while config runs.
- A run that fails or is killed can leave dpkg interrupted, or a package half configured, as a module build that fails leaves the DKMS package. The next config or uninstall finishes what dpkg was doing, and config removes the half-configured packages of its own before it installs. So a version that builds replaces one that did not. A dpkg killed while it unpacks a package leaves it needing a reinstall, which dpkg's removal refuses; config and uninstall remove it anyway (`--force-remove-reinstreq`), since it is their own.
- A config that stops after it installs the new pin, as one that refuses a switch does, leaves that pin in place over a driver it did not change. apt would move the driver to the pin's version the next time it upgrades those packages. Run config again once the cause is fixed, or set `driver-version` back.
- Uninstall gives up its claim to what it removed. Driver packages installed again later by other means are another driver, which config refuses.
- Config tells its own loaded module from another driver's by the versions it has installed since the node booted: a module that something holds stays loaded after its packages go, until the reboot. Packages of its own on the node do not make another module its own. Config, `post-interrupt` and uninstall never unload another driver's module.
- A swap unloads the old module only once the new one is built for the running kernel and nothing but `nvidia-persistenced` holds the GPUs. If the kernel then refuses the new module, as Secure Boot does an unsigned one, the node is left without a loaded driver, and config and `post-interrupt` fail until it loads.
- Config and uninstall refuse when removing the driver would also remove a package this package did not install, and name that package. With apt 3, on Ubuntu 26.04, apt would instead keep such a package by installing another driver's package in place of the one removed; they refuse that too.
- NVIDIA's keyring package (`cuda-keyring`) is downloaded only when no apt source names the repository, and installed only if its SHA-256 matches the checksum pinned in [`internal/driver/keyring.go`](internal/driver/keyring.go). Uninstall leaves it, with the repository it adds: Fabric Manager, IMEX and the container toolkit may come from that repository too.
- The package records what it installed in `/var/lib/nodewright-packages/nvidia-driver/state.json`, outside its own directory, so the record outlives the package. Uninstall runs from that record and needs no configMap.

## Requirements and limits

- The node needs its Ubuntu archive configured: the driver's dependencies, the compiler and the kernel headers come from it. It also needs to reach NVIDIA's repository or the mirror.
- dkms, the compiler and the kernel headers stay after uninstall: other modules may need them.
- apt removes the previous pin when it installs the next without purging it, so each version change leaves dpkg a record of the old pin in the config-files state (`rc` in `dpkg -l`). The record holds no file: the new pin takes over the apt preferences, and uninstall removes them.
- The module is built on the node and is not signed by Canonical or NVIDIA. With UEFI Secure Boot enforcing, the kernel loads it only if it is signed by a key the node trusts; this package enrolls none.
- The package installs the driver only. Systems with NVSwitch (HGX 8-GPU, GB200 NVL) also need Fabric Manager, and GB200 NVL needs IMEX; neither is installed. The container toolkit is not installed either.

## How the package is built

The [Dockerfile](Dockerfile) builds the Go program for the image's architecture, running `go vet` and the unit tests first, so a failing test fails the image build. The image carries only `config.json` and `skyhook_dir/nvidia-driver`, a static binary that needs nothing from the node but the commands it runs: `apt-get`, `apt-cache`, `dpkg`, `dpkg-query`, `dkms`, `uname` and `nvidia-smi`.

The binary differs between amd64 and arm64, so the release publishes the image only, and no package artifact: an artifact is one tree for every node. The kata-containers package is the same.

To work on it:

```bash
cd nvidia-driver && go test ./...          # unit tests
make validate-standalone PACKAGE=nvidia-driver   # builds the image and validates what it carries
make test-package PACKAGE=nvidia-driver          # builds the image and runs the lifecycle tests against its binary
```

The lifecycle tests run each step in Ubuntu containers against a fake repository shaped like NVIDIA's. They cover installs, version changes across the 590 renaming, a run killed during the module build or while dpkg unpacks, a module build that fails, an interrupted dpkg, a version missing a package, a failed switch, IMEX, a package that needs the driver, a kernel waiting in `/boot` or installed after the driver, a driver that does not build for a new kernel, Ubuntu's builds of NVIDIA's versions, loading and replacing the module while a process or another module holds it or not, and the refusals above. Fakes of `modinfo`, `modprobe` and `rmmod` act on a fake `/proc` and `/sys`, so the module tests run in a container. Downloading NVIDIA's keyring is covered by the unit tests only.
