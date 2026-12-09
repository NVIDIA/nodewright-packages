#!/usr/bin/env python3

# SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
#
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""
Lifecycle tests for the nvidia-driver package.

fake_host.sh replaces the container's apt sources with a local repository of
fake driver packages shaped like NVIDIA's CUDA repository, and fakes the PCI
devices and loaded module under FAKE_ROOT, which the step reads through its
-fs-root flag. The newest fake driver is always available, so a test that asks
for an older one passes only if the package pins it. Its modprobe loads the
module DKMS built for the running kernel, its rmmod refuses a module a fake
process (_hold_gpu) or another module holds, and `fake_host.sh reboot` ends the
processes and loads the built module, as a reboot would.

The step is the Go binary the package image carries (conftest.py), run as the
agent runs it: `nvidia-driver <step>` on the host, with SKYHOOK_DIR set. The
driver version and mirror are configMap keys; _configure writes them where the
agent puts them. The config step is the only one that installs, so these tests
run it for a first install and for every version change.

Downloading NVIDIA's keyring is covered by the Go unit tests (keyring_test.go):
here the fake repository is always an apt source already.
"""

import time
from contextlib import contextmanager
from pathlib import Path

import pytest

from tests.helpers.docker_test import DockerTestRunner


HERE = Path(__file__).parent
PACKAGE = "nvidia-driver"
STATE = "/var/lib/nodewright-packages/nvidia-driver/state.json"
CONFIGMAPS = "/skyhook-package/configmaps"
FS_ROOT = "/fake-root"
ENV = {"FAKE_ROOT": FS_ROOT}
REPO_URL = "file:/fake-repo"
R580 = "580.126.20"
R580_NEW = "580.159.03"
PENDING_KERNEL = "99.0.0-1-generic"  # fake_host.sh's
OLD = "595.91.07"
NEW = "595.112.07"
EXTRA_FILES = [(HERE / "fake_host.sh", "test/fake_host.sh")]
STEP = "/skyhook-package/skyhook_dir/nvidia-driver"

# The open headless driver as the CUDA repository names it per branch.
UNVERSIONED = ["nvidia-headless-open", "nvidia-headless-no-dkms-open", "nvidia-dkms-open", "libnvidia-compute"]
BRANCH_580 = ["nvidia-headless-580-open", "nvidia-headless-no-dkms-580-open", "nvidia-dkms-580-open", "libnvidia-compute-580"]


@contextmanager
def _host(base_image, binary, gpus=2):
    """A container set up as a GPU host with the fake repository configured."""
    runner = DockerTestRunner(package=PACKAGE, base_image=base_image)
    try:
        result = runner.run_script(
            script="../test/fake_host.sh",
            script_args=["setup"],
            env_vars={**ENV, "FAKE_GPUS": str(gpus)},
            extra_files=EXTRA_FILES + [binary],
        )
        assert result.exit_code == 0, result.stdout
        yield runner
    finally:
        runner.cleanup()


def _sh(runner, command, env=None):
    result = runner.container.exec_run(["/bin/bash", "-c", f"{command} 2>&1"], environment=env or {})
    return result.exit_code, result.output.decode("utf-8", errors="replace")


def _configure(runner, version=None, repo_url=REPO_URL):
    """Write the package's configMap keys, as a YAML value with its trailing newline. None leaves a key out."""
    command = f"rm -rf {CONFIGMAPS} && mkdir -p {CONFIGMAPS}"
    if version is not None:
        command += f' && printf "%s\\n" "$VERSION" > {CONFIGMAPS}/driver-version'
    if repo_url is not None:
        command += f' && printf "%s\\n" "$REPO_URL" > {CONFIGMAPS}/repo-url'
    code, output = _sh(runner, command, {"VERSION": version or "", "REPO_URL": repo_url or ""})
    assert code == 0, output


def _exec(runner, step, env):
    """Run a lifecycle step in the container, as the agent would."""
    environment = {"SKYHOOK_DIR": "/skyhook-package", **ENV, **env}
    result = runner.container.exec_run(
        ["/bin/bash", "-c", f"{STEP} -fs-root {FS_ROOT} {step} 2>&1"],
        workdir="/skyhook-package",
        environment=environment,
    )
    return result.exit_code, result.output.decode("utf-8", errors="replace")


def _ok(runner, step, **env):
    code, output = _exec(runner, step, env)
    assert code == 0, f"{step} exited {code}:\n{output}"
    return output


def _fails(runner, step, message, **env):
    code, output = _exec(runner, step, env)
    assert code != 0, f"{step} should have failed:\n{output}"
    assert message in output, f"{message!r} not in {step} output:\n{output}"
    return output


def _install(runner, version):
    """Configure a version and run the config step."""
    _configure(runner, version)
    _ok(runner, "config")


def _reboot(runner):
    code, output = _sh(runner, "/skyhook-package/test/fake_host.sh reboot", ENV)
    assert code == 0, output


def _hold_gpu(runner, pid=4242, comm="python3"):
    """A process with a GPU open, as a CUDA program or a pod's container has."""
    fds = f"{FS_ROOT}/proc/{pid}/fd"
    code, output = _sh(runner, f"mkdir -p {fds} && echo {comm} > {FS_ROOT}/proc/{pid}/comm && ln -s /dev/nvidia0 {fds}/3")
    assert code == 0, output


def _release_gpu(runner, pid=4242):
    """End a process _hold_gpu started."""
    code, output = _sh(runner, f"rm -rf {FS_ROOT}/proc/{pid}")
    assert code == 0, output


def _kmod(runner, command):
    """Run modprobe or rmmod, the fakes fake_host.sh installs, as an administrator or a CUDA program would."""
    code, output = _sh(runner, command)
    assert code == 0, output


def _loaded(runner, module="nvidia"):
    """The version of a loaded driver module, or "" when it is not loaded."""
    code, output = _sh(runner, f"cat {FS_ROOT}/sys/module/{module}/version")
    return output.strip() if code == 0 else ""


def _installed(runner):
    """Installed packages, name to version."""
    code, output = _sh(runner, "dpkg-query -W -f='${db:Status-Abbrev} ${Package} ${Version}\\n'")
    assert code == 0 and output.strip(), f"dpkg-query exited {code}:\n{output}"
    packages = {}
    for line in output.splitlines():
        fields = line.split()
        if len(fields) == 3 and fields[0] == "ii":
            packages[fields[1]] = fields[2]
    return packages


def _driver_packages(runner):
    return {name: v for name, v in _installed(runner).items() if name.startswith(("nvidia-", "libnvidia-"))}


def _assert_driver(runner, version, names):
    """The driver is installed at version, and so is every other driver package on the host."""
    installed = _installed(runner)
    for name in names + [f"nvidia-driver-pinning-{version}"]:
        assert name in installed, f"{name} is not installed: {sorted(installed)}"
    for name, have in _driver_packages(runner).items():
        assert have.startswith(f"{version}-"), f"{name} is {have}, want {version}"
    pins = [name for name in installed if name.startswith("nvidia-driver-pinning-")]
    assert pins == [f"nvidia-driver-pinning-{version}"], pins


def _drop_from_repo(runner, name, version):
    """Take one build of a package out of the fake repository, as a version that lacks it would."""
    code, output = _sh(runner, f"mv /fake-repo/{name}_{version}-1ubuntu1_all.deb /tmp/ && /skyhook-package/test/fake_host.sh index", ENV)
    assert code == 0, output


def _apt_install(runner, *names):
    """Install packages by other means than the package, as an administrator would."""
    code, output = _sh(runner, "DEBIAN_FRONTEND=noninteractive apt-get install -y -q " + " ".join(names))
    assert code == 0, output


def _kill_config(runner, hang, marker):
    """Start the config step and SIGKILL it, apt and dpkg once the fake hangs where hang says."""
    environment = {"SKYHOOK_DIR": "/skyhook-package", hang: "1", **ENV}
    runner.container.exec_run(
        ["/bin/bash", "-c", f"{STEP} -fs-root {FS_ROOT} config > /tmp/killed-config.log 2>&1"],
        workdir="/skyhook-package", environment=environment, detach=True,
    )
    for _ in range(240):
        if _sh(runner, f"test -e {marker}")[0] == 0:
            break
        time.sleep(0.5)
    else:
        raise AssertionError(f"{marker} never appeared:\n" + _sh(runner, "cat /tmp/killed-config.log")[1])
    code, output = _sh(runner, "/skyhook-package/test/fake_host.sh kill", ENV)
    assert code == 0, output


def _kill_config_mid_build(runner):
    """Kill config while DKMS builds the module."""
    _kill_config(runner, "FAKE_DKMS_HANG", "/tmp/fake-dkms-hung")


def _kill_config_mid_unpack(runner):
    """Kill config while dpkg unpacks the firmware, which leaves it needing a reinstall."""
    _kill_config(runner, "FAKE_UNPACK_HANG", "/tmp/fake-unpack-hung")
    code, output = _sh(runner, "dpkg-query -W -f='${db:Status-Status}' nvidia-firmware")
    assert output == "half-installed", f"nvidia-firmware is {output!r}, expected half-installed"


def test_config_installs_the_requested_version(base_image, driver_binary):
    """config installs the pinned version, not the newest, and config-check passes."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _assert_driver(host, OLD, UNVERSIONED)
        _ok(host, "config-check")


def test_config_installs_a_branch_named_driver(base_image, driver_binary):
    """Before 590 the CUDA repository names packages by branch; config installs those."""
    with _host(base_image, driver_binary) as host:
        _install(host, R580)
        _assert_driver(host, R580, BRANCH_580)
        _ok(host, "config-check")


def test_config_is_idempotent(base_image, driver_binary):
    """A second config for the installed version, as a package upgrade or a repo-url edit runs, changes nothing."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        before = _installed(host)
        output = _ok(host, "config")
        assert "already installed" in output, output
        assert _installed(host) == before


def test_config_loads_the_module_of_a_first_install(base_image, driver_binary):
    """The driver runs once config returns, with no reboot."""
    with _host(base_image, driver_binary) as host:
        _configure(host, OLD)
        output = _ok(host, "config")
        assert f"loaded the nvidia {OLD} module" in output, output
        assert "2 GPUs" in _ok(host, "post-interrupt-check")


@pytest.mark.parametrize("start, end", [(OLD, NEW), (NEW, OLD)], ids=["upgrade", "downgrade"])
def test_version_change_takes_effect_without_a_reboot(base_image, driver_binary, start, end):
    """Editing driver-version moves the driver either way, and config replaces the loaded module when nothing holds it.

    The driver's other loaded modules, such as the nvidia_uvm a CUDA program loads, load again at the new version.
    """
    with _host(base_image, driver_binary) as host:
        _install(host, start)
        _kmod(host, "modprobe nvidia_uvm")
        _configure(host, end)
        output = _ok(host, "config")
        assert f"replaced the loaded nvidia {start} module with {end}" in output, output
        _assert_driver(host, end, UNVERSIONED)
        _ok(host, "config-check")
        _ok(host, "post-interrupt-check")
        assert _loaded(host, "nvidia_uvm") == end


def test_a_version_change_leaves_a_module_a_process_holds(base_image, driver_binary):
    """config installs the new version but only warns about the old module a process holds; post-interrupt replaces it once the process ends."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _hold_gpu(host)
        _configure(host, NEW)
        output = _ok(host, "config")
        assert "warning:" in output and "python3 (pid 4242)" in output, output
        _assert_driver(host, NEW, UNVERSIONED)
        _ok(host, "config-check")
        _fails(host, "post-interrupt-check", f"loaded NVIDIA module is {OLD}")

        _fails(host, "post-interrupt", "python3 (pid 4242)")
        assert _loaded(host) == OLD
        _release_gpu(host)
        _ok(host, "post-interrupt")
        _ok(host, "post-interrupt-check")


def test_a_version_change_leaves_a_module_another_module_needs(base_image, driver_binary):
    """A module that is not the driver's, such as GDRCopy's gdrdrv, holds the driver as a process does."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _kmod(host, "modprobe gdrdrv")
        _configure(host, NEW)
        output = _ok(host, "config")
        assert "warning:" in output and "the gdrdrv module" in output, output
        _fails(host, "post-interrupt", "the gdrdrv module")
        assert _loaded(host) == OLD
        _kmod(host, "rmmod gdrdrv")
        _ok(host, "post-interrupt")
        assert _loaded(host) == NEW


def test_a_version_change_loads_again_what_an_interrupted_swap_unloaded(base_image, driver_binary):
    """A swap killed after it unloaded nvidia_uvm recorded it; a version change made before the next swap still loads it."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _kmod(host, "modprobe nvidia_uvm")
        _kmod(host, "rmmod nvidia_uvm")
        code, output = _sh(host, f"sed -i '1s/^{{/{{\"reload\":[\"nvidia_uvm\"],/' {STATE} && cat {STATE}")
        assert code == 0 and '"reload"' in output, output
        _install(host, NEW)
        assert _loaded(host, "nvidia_uvm") == NEW


def test_a_reboot_loads_the_module_a_process_held(base_image, driver_binary):
    """After a reboot interrupt the new module is loaded already, and post-interrupt has nothing to do."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _hold_gpu(host)
        _install(host, NEW)
        _reboot(host)
        _ok(host, "post-interrupt")
        _ok(host, "post-interrupt-check")


def test_a_module_the_kernel_rejects_fails_config_with_the_driver_installed(base_image, driver_binary):
    """A module the kernel will not load, as Secure Boot rejects an unsigned one, fails config, but the install is complete."""
    with _host(base_image, driver_binary) as host:
        _configure(host, OLD)
        _fails(host, "config", "Key was rejected by service", FAKE_MODPROBE_REJECT="1")
        _ok(host, "config-check")
        assert _loaded(host) == ""
        output = _ok(host, "config")
        assert "already installed" in output and f"loaded the nvidia {OLD} module" in output, output


def test_config_loads_no_module_without_a_gpu(base_image, driver_binary):
    """The nvidia module refuses to load without a GPU; config installs the driver and only notes it, and post-interrupt fails."""
    with _host(base_image, driver_binary, gpus=0) as host:
        _configure(host, OLD)
        output = _ok(host, "config")
        assert "note: found no NVIDIA GPU" in output, output
        _ok(host, "config-check")
        assert _loaded(host) == ""
        _fails(host, "post-interrupt", "found no NVIDIA GPU")


def test_a_module_loaded_over_the_install_is_left_alone(base_image, driver_binary):
    """A module of another version loaded after config, as another driver's would be, is not this package's to unload."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _sh(host, f"echo 580.105.08 > {FS_ROOT}/sys/module/nvidia/version")
        _fails(host, "config", "NVIDIA driver is already loaded (580.105.08)")
        _fails(host, "post-interrupt", "NVIDIA driver is already loaded (580.105.08)")
        assert _loaded(host) == "580.105.08"


def test_post_interrupt_fails_for_a_version_config_has_not_installed(base_image, driver_binary):
    """post-interrupt never unloads the driver for a version that is not installed."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _configure(host, NEW)
        _fails(host, "post-interrupt", f"NVIDIA driver {NEW} is not installed")
        assert _loaded(host) == OLD


def test_a_downgrade_within_a_branch_moves_every_driver_package(base_image, driver_binary):
    """Before 590 the driver needs nvidia-persistenced and nvidia-modprobe only at some version or later; they move too."""
    with _host(base_image, driver_binary) as host:
        _install(host, R580_NEW)
        _install(host, R580)
        _assert_driver(host, R580, BRANCH_580 + ["nvidia-persistenced", "nvidia-modprobe"])
        _ok(host, "config-check")


@pytest.mark.parametrize("start, end", [(R580, OLD), (OLD, R580)], ids=["580-to-595", "595-to-580"])
def test_changing_branch_naming_replaces_the_driver(base_image, driver_binary, start, end):
    """Across the 590 renaming the old packages go, so no second driver is left behind."""
    names = {R580: BRANCH_580, OLD: UNVERSIONED}
    with _host(base_image, driver_binary) as host:
        _install(host, start)
        _install(host, end)
        _assert_driver(host, end, names[end])
        installed = _installed(host)
        for name in names[start]:
            if name not in names[end]:
                assert name not in installed, f"{name} {installed.get(name)} was left installed"
        _ok(host, "config-check")
        code, output = _sh(host, "ls -A /tmp")
        left = [name for name in output.split() if name.startswith(("lock", "nvidia-driver-status"))]
        assert code == 0 and not left, f"the switch left {left} in /tmp"


def test_a_failed_switch_across_the_renaming_can_be_retried(base_image, driver_binary):
    """A switch that removed the old driver and then failed leaves the old module loaded, which is this package's own."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _reboot(host)
        _sh(host, f"touch /etc/fake-dkms-fail-{R580}")
        _configure(host, R580)
        _fails(host, "config", "Bad return status for module build")
        assert not any(name in _installed(host) for name in UNVERSIONED), _driver_packages(host)

        _sh(host, f"rm /etc/fake-dkms-fail-{R580}")
        _ok(host, "config")
        _assert_driver(host, R580, BRANCH_580)


def test_a_killed_config_can_be_retried(base_image, driver_binary):
    """A config killed partway, as at the end of a pod's grace period, leaves dpkg interrupted; the retry finishes it."""
    with _host(base_image, driver_binary) as host:
        _configure(host, OLD)
        _kill_config_mid_build(host)
        _ok(host, "config")
        _assert_driver(host, OLD, UNVERSIONED)
        _ok(host, "config-check")
        _ok(host, "uninstall")
        assert _driver_packages(host) == {}


def test_a_killed_config_can_be_uninstalled(base_image, driver_binary):
    """The packages a killed config was installing are this package's to remove."""
    with _host(base_image, driver_binary) as host:
        _configure(host, OLD)
        _kill_config_mid_build(host)
        _ok(host, "uninstall")
        assert _driver_packages(host) == {}
        _ok(host, "uninstall-check")


@pytest.mark.parametrize("start", [None, R580], ids=["first-install", "from-580"])
def test_a_version_that_fails_to_build_does_not_block_another(base_image, driver_binary, start):
    """A failed module build leaves its DKMS package broken; config for a version that builds removes it."""
    with _host(base_image, driver_binary) as host:
        if start:
            _install(host, start)
        _sh(host, f"touch /etc/fake-dkms-fail-{OLD}")
        _configure(host, OLD)
        _fails(host, "config", "Bad return status for module build")
        _install(host, NEW)
        _assert_driver(host, NEW, UNVERSIONED)
        _ok(host, "config-check")


@pytest.mark.parametrize("step", ["config", "uninstall"])
def test_an_interrupted_dpkg_is_finished_first(base_image, driver_binary, step):
    """A removal killed partway leaves dpkg interrupted, which stops apt, however the last step ended."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _sh(host, "touch /var/lib/dpkg/updates/0001")
        if step == "config":
            _install(host, NEW)
            _assert_driver(host, NEW, UNVERSIONED)
        else:
            _configure(host, None, None)
            _ok(host, "uninstall")
            assert _driver_packages(host) == {}


@pytest.mark.parametrize("step", ["config", "uninstall"])
def test_a_config_killed_while_unpacking_can_be_recovered(base_image, driver_binary, step):
    """A package killed partway through its unpack needs a reinstall, and dpkg removes it only when forced."""
    with _host(base_image, driver_binary) as host:
        _configure(host, OLD)
        _kill_config_mid_unpack(host)
        if step == "config":
            _ok(host, "config")
            _assert_driver(host, OLD, UNVERSIONED)
            _ok(host, "config-check")
        else:
            _ok(host, "uninstall")
            assert _driver_packages(host) == {}
            _ok(host, "uninstall-check")


def test_a_library_missing_from_the_version_fails_before_the_driver_changes(base_image, driver_binary):
    """apt would leave a driver library the version lacks at its newer version; config stops before it changes anything."""
    with _host(base_image, driver_binary) as host:
        _install(host, NEW)
        _apt_install(host, "libnvidia-imex1")
        _configure(host, OLD)
        _fails(host, "config", f"libnvidia-imex1 has no {OLD} build")
        installed = _installed(host)
        for name in UNVERSIONED:
            assert installed.get(name, "").startswith(f"{NEW}-"), f"{name} is {installed.get(name)}"


def test_a_package_that_needs_the_driver_stops_a_switch_across_the_renaming(base_image, driver_binary):
    """The old driver must go before the new one installs; a package that needs a driver stops that, and is named."""
    with _host(base_image, driver_binary) as host:
        _install(host, R580)
        _apt_install(host, "gdrdrv-dkms")
        _configure(host, OLD)
        _fails(host, "config", "gdrdrv-dkms")
        installed = _installed(host)
        assert "gdrdrv-dkms" in installed, sorted(installed)
        for name in BRANCH_580:
            assert installed.get(name, "").startswith(f"{R580}-"), f"{name} is {installed.get(name)}"


def test_a_package_that_needs_the_driver_stays_through_an_upgrade(base_image, driver_binary):
    """Within a branch the driver moves in place, so a package that needs it stays."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _apt_install(host, "gdrdrv-dkms")
        _install(host, NEW)
        _assert_driver(host, NEW, UNVERSIONED)
        assert "gdrdrv-dkms" in _installed(host)


def test_a_version_missing_a_build_fails_before_the_driver_changes(base_image, driver_binary):
    """apt would install the newest build of a package the version lacks; config stops before it removes anything."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _drop_from_repo(host, "nvidia-persistenced", R580)
        _configure(host, R580)
        _fails(host, "config", f"nvidia-persistenced has no {R580} build")
        installed = _installed(host)
        for name in UNVERSIONED:
            assert installed.get(name, "").startswith(f"{OLD}-"), f"{name} is {installed.get(name)}"


def test_missing_kernel_headers_fail_before_the_driver_changes(base_image, driver_binary):
    """A switch across the renaming installs the headers before it removes the old driver."""
    with _host(base_image, driver_binary) as host:
        _install(host, R580)
        _sh(host, "mkdir -p /boot && touch /boot/vmlinuz-98.0.0-1-generic")
        _configure(host, OLD)
        _fails(host, "config", "linux-headers-98.0.0-1-generic")
        installed = _installed(host)
        for name in BRANCH_580:
            assert installed.get(name, "").startswith(f"{R580}-"), f"{name} is {installed.get(name)}"


def test_imex_keeps_the_helper_it_needs(base_image, driver_binary):
    """IMEX needs nvidia-modprobe: it moves with the driver, and neither a switch nor uninstall takes the helper."""
    with _host(base_image, driver_binary) as host:
        _install(host, R580)
        _apt_install(host, "nvidia-imex")
        _install(host, OLD)
        _assert_driver(host, OLD, UNVERSIONED + ["nvidia-imex", "nvidia-modprobe"])
        _ok(host, "config-check")
        _configure(host, None, None)
        output = _ok(host, "uninstall")
        assert "nvidia-modprobe" in output, output
        installed = _installed(host)
        assert "nvidia-imex" in installed and "nvidia-modprobe" in installed, sorted(installed)
        for name in UNVERSIONED + ["nvidia-persistenced", f"nvidia-driver-pinning-{OLD}"]:
            assert name not in installed, f"{name} {installed.get(name)} was left installed"
        _ok(host, "uninstall-check")


def test_imex_moves_back_across_the_renaming(base_image, driver_binary):
    """IMEX installed beside a 595 driver moves back to 580 with it, and uninstall leaves it."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _apt_install(host, "nvidia-imex")
        _install(host, R580)
        _assert_driver(host, R580, BRANCH_580 + ["nvidia-imex"])
        _ok(host, "config-check")
        _configure(host, None, None)
        _ok(host, "uninstall")
        installed = _installed(host)
        assert "nvidia-imex" in installed, sorted(installed)
        for name in BRANCH_580 + ["nvidia-persistenced", f"nvidia-driver-pinning-{R580}"]:
            assert name not in installed, f"{name} {installed.get(name)} was left installed"
        _ok(host, "uninstall-check")


def test_config_builds_the_module_for_the_kernel_the_reboot_boots(base_image, driver_binary):
    """DKMS skips a kernel without headers, so config installs the headers for a newer kernel waiting in /boot."""
    with _host(base_image, driver_binary) as host:
        _sh(host, f"mkdir -p /boot && touch /boot/vmlinuz-{PENDING_KERNEL}")
        _install(host, OLD)
        installed = _installed(host)
        assert f"linux-headers-{PENDING_KERNEL}" in installed
        assert "gcc-12" in installed, "config did not install the GCC that built the pending kernel"
        assert _sh(host, f"test -d /var/lib/dkms/nvidia/{OLD}/{PENDING_KERNEL}")[0] == 0, "DKMS did not build for the pending kernel"
        _ok(host, "config-check")
        _sh(host, f"rm -rf /var/lib/dkms/nvidia/{OLD}/{PENDING_KERNEL}")
        _fails(host, "config-check", f"DKMS has not installed nvidia {OLD} for kernel {PENDING_KERNEL}")


def test_config_needs_only_the_headers_of_the_kernel_the_reboot_boots(base_image, driver_binary):
    """Ubuntu's archive drops a superseded kernel's headers, which its image still suggests; the module that loads is the pending kernel's."""
    with _host(base_image, driver_binary) as host:
        _apt_install(host, "linux-image-$(uname -r)")
        code, output = _sh(host, f"mkdir -p /boot && touch /boot/vmlinuz-{PENDING_KERNEL} && "
                           "rm /fake-repo/linux-headers-$(uname -r)_1.0_all.deb && /skyhook-package/test/fake_host.sh index", ENV)
        assert code == 0, output
        _configure(host, OLD)
        output = _ok(host, "config")
        assert "not built for the running kernel" in output, output
        assert _sh(host, f"test -d /var/lib/dkms/nvidia/{OLD}/{PENDING_KERNEL}")[0] == 0, "DKMS did not build for the pending kernel"
        _ok(host, "config-check")
        assert _loaded(host) == ""
        _fails(host, "post-interrupt", "not built for the running kernel")


@pytest.mark.parametrize("headers", [False, True], ids=["image-only", "headers-failed"])
def test_config_builds_the_module_for_a_kernel_installed_after_the_driver(base_image, driver_binary, headers):
    """A kernel built with another GCC, installed after the driver, has no module until config installs that GCC.

    Without the GCC, installing the kernel's headers fails in DKMS's hook and leaves them half configured.
    """
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        code, output = _sh(host, f"mkdir -p /boot && touch /boot/vmlinuz-{PENDING_KERNEL} && "
                           f"echo 'CONFIG_CC_VERSION_TEXT=\"x86_64-linux-gnu-gcc-12 (Ubuntu 12.3.0-1ubuntu1~22.04) 12.3.0\"' "
                           f"> /boot/config-{PENDING_KERNEL}")
        assert code == 0, output
        if headers:
            code, output = _sh(host, f"DEBIAN_FRONTEND=noninteractive apt-get install -y -q linux-headers-{PENDING_KERNEL}")
            assert code != 0 and "gcc-12" in output, output
        _fails(host, "config-check", f"DKMS has not installed nvidia {OLD} for kernel {PENDING_KERNEL}")
        _ok(host, "config")
        installed = _installed(host)
        assert "gcc-12" in installed, "config did not install the GCC that built the new kernel"
        assert f"linux-headers-{PENDING_KERNEL}" in installed, "the new kernel's headers are not configured"
        assert _sh(host, f"test -d /var/lib/dkms/nvidia/{OLD}/{PENDING_KERNEL}")[0] == 0, "DKMS did not build for the new kernel"
        _ok(host, "config-check")


@pytest.mark.parametrize("start, end, headers", [(OLD, NEW, True), (OLD, NEW, False), (R580, OLD, True)],
                         ids=["upgrade-headers-failed", "upgrade-image-only", "switch-headers-failed"])
def test_a_version_change_replaces_a_driver_that_does_not_build_on_a_new_kernel(base_image, driver_binary, start, end, headers):
    """Another version is the fix for a driver that does not build on a new kernel.

    Until the driver changes, DKMS's hook fails for that kernel's headers, and apt configures them again at every install.
    """
    names = {R580: BRANCH_580, OLD: UNVERSIONED, NEW: UNVERSIONED}
    with _host(base_image, driver_binary) as host:
        _install(host, start)
        _apt_install(host, "gcc-12")
        assert _sh(host, f"touch /etc/fake-dkms-fail-{start} && mkdir -p /boot && touch /boot/vmlinuz-{PENDING_KERNEL}")[0] == 0
        if headers:
            code, output = _sh(host, f"DEBIAN_FRONTEND=noninteractive apt-get install -y -q linux-headers-{PENDING_KERNEL}")
            assert code != 0, output
        _install(host, end)
        _assert_driver(host, end, names[end])
        assert f"linux-headers-{PENDING_KERNEL}" in _installed(host), "the new kernel's headers are not configured"
        assert _sh(host, f"test -d /var/lib/dkms/nvidia/{end}/{PENDING_KERNEL}")[0] == 0, "DKMS did not build for the new kernel"
        _ok(host, "config-check")


def test_config_builds_a_module_dkms_lost(base_image, driver_binary):
    """A module removed from DKMS, as `dkms remove` does, is built again by config."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        assert _sh(host, f"rm -rf /var/lib/dkms/nvidia/{OLD}")[0] == 0
        _fails(host, "config-check", f"DKMS has not installed nvidia {OLD}")
        output = _ok(host, "config")
        assert f"building the nvidia {OLD} module" in output, output
        _ok(host, "config-check")


def test_a_switch_that_cannot_download_the_driver_keeps_the_old_one(base_image, driver_binary):
    """A mirror missing a file fails the switch before it removes the old driver."""
    with _host(base_image, driver_binary) as host:
        _install(host, R580)
        missing = f"nvidia-kernel-common_{OLD}-1ubuntu1_all.deb"
        assert _sh(host, f"mv /fake-repo/{missing} /tmp/")[0] == 0
        _configure(host, OLD)
        _fails(host, "config", "nvidia-kernel-common")
        installed = _installed(host)
        for name in BRANCH_580:
            assert installed.get(name, "").startswith(f"{R580}-"), f"{name} is {installed.get(name)}"
        assert _sh(host, f"mv /tmp/{missing} /fake-repo/")[0] == 0
        _install(host, OLD)
        _assert_driver(host, OLD, UNVERSIONED)


def test_package_downgrade_reinstalls_the_driver(base_image, driver_binary):
    """A package downgrade is an uninstall of the newer package, then a fresh install of the older one."""
    with _host(base_image, driver_binary) as host:
        _install(host, NEW)
        _configure(host, None, None)
        _ok(host, "uninstall")
        _ok(host, "uninstall-check")
        _install(host, OLD)
        _assert_driver(host, OLD, UNVERSIONED)
        _ok(host, "config-check")


def test_config_requires_a_version(base_image, driver_binary):
    """Without the driver-version key, config fails before changing anything."""
    with _host(base_image, driver_binary) as host:
        _configure(host, None)
        _fails(host, "config", "configMap key driver-version is required")
        assert _driver_packages(host) == {}
        assert not host.file_exists(STATE)


@pytest.mark.parametrize(
    "version",
    ["latest", "595", "595.91.07-1ubuntu1", "595.91.07;true", "595.91.07 595.112.07", "595.91.07\n595.112.07"],
    ids=["word", "branch", "package-version", "shell", "two-words", "two-lines"],
)
def test_config_rejects_a_malformed_version(base_image, driver_binary, version):
    """config accepts only one driver version such as 595.91.07."""
    with _host(base_image, driver_binary) as host:
        _configure(host, version)
        _fails(host, "config", "is not a driver version")
        assert _driver_packages(host) == {}


@pytest.mark.parametrize("version", ["999.1.1", "535.309.01"], ids=["no-pin", "no-open-driver"])
def test_config_fails_for_a_version_the_repository_lacks(base_image, driver_binary, version):
    """A version without a pin or without the open driver fails before anything is installed, though Ubuntu builds 535's."""
    with _host(base_image, driver_binary) as host:
        _configure(host, version)
        _fails(host, "config", "is not available")
        assert _driver_packages(host) == {}
        assert not host.file_exists(STATE)


def test_config_refuses_a_version_another_source_builds_higher(base_image, driver_binary):
    """NVIDIA's pin matches Ubuntu's build of 570.211.01 too, which sorts higher, so apt would install Ubuntu's."""
    with _host(base_image, driver_binary) as host:
        _configure(host, "570.211.01")
        _fails(host, "config", "also built by another apt source")
        assert _driver_packages(host) == {}
        assert not host.file_exists(STATE)


def test_config_refuses_a_driver_it_did_not_install(base_image, driver_binary):
    """A driver already installed by other means is left alone, and config says why."""
    with _host(base_image, driver_binary) as host:
        code, output = _sh(host, "DEBIAN_FRONTEND=noninteractive apt-get install -y -q nvidia-headless-open")
        assert code == 0, output
        before = _installed(host)
        _configure(host, OLD)
        _fails(host, "config", "nvidia-headless-open")
        assert _installed(host) == before


def test_config_refuses_a_loaded_driver_it_did_not_install(base_image, driver_binary):
    """A loaded module with no driver packages, as the GPU Operator leaves, stops config."""
    with _host(base_image, driver_binary) as host:
        _sh(host, f"mkdir -p {FS_ROOT}/sys/module/nvidia && echo 580.105.08 > {FS_ROOT}/sys/module/nvidia/version")
        _configure(host, OLD)
        _fails(host, "config", "NVIDIA driver is already loaded")
        assert _driver_packages(host) == {}


def test_config_refuses_a_module_loaded_after_its_uninstall(base_image, driver_binary):
    """After uninstall, a module of another version, such as the GPU Operator's, is not this package's."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _reboot(host)
        _configure(host, None, None)
        _ok(host, "uninstall")
        _sh(host, f"mkdir -p {FS_ROOT}/sys/module/nvidia && echo 580.105.08 > {FS_ROOT}/sys/module/nvidia/version")
        _configure(host, OLD)
        _fails(host, "config", "NVIDIA driver is already loaded (580.105.08)")
        assert _driver_packages(host) == {}


def test_config_refuses_a_driver_installed_after_its_uninstall(base_image, driver_binary):
    """uninstall gives up what it removed: the same packages installed again by other means are not this package's."""
    with _host(base_image, driver_binary) as host:
        _install(host, R580)
        _configure(host, None, None)
        _ok(host, "uninstall")
        _apt_install(host, "nvidia-headless-580-open")
        before = _installed(host)
        _configure(host, OLD)
        _fails(host, "config", "another NVIDIA driver is installed")
        assert _installed(host) == before


def test_a_module_this_package_loaded_stays_its_own_through_version_changes(base_image, driver_binary):
    """Every version config installs during a boot is this package's, not only the last, so the boot's module is too.

    A process holds the GPUs, so the boot's module stays loaded through each change.
    """
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _reboot(host)
        _hold_gpu(host)
        _install(host, R580)
        _configure(host, None, None)
        _ok(host, "uninstall")
        _install(host, NEW)
        _assert_driver(host, NEW, UNVERSIONED)
        assert _loaded(host) == OLD


def test_config_check_fails_before_config(base_image, driver_binary):
    with _host(base_image, driver_binary) as host:
        _configure(host, OLD)
        _fails(host, "config-check", "not installed")


def test_config_check_fails_for_another_version(base_image, driver_binary):
    """After a driver-version edit and before the config stage applies it, the check fails."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _configure(host, NEW)
        _fails(host, "config-check", NEW)


def test_config_check_fails_without_the_dkms_module(base_image, driver_binary):
    """The packages alone are not enough: DKMS must have built the module for the running kernel."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _sh(host, "rm -rf /var/lib/dkms/nvidia")
        _fails(host, "config-check", "DKMS")


def test_failed_module_build_can_be_retried(base_image, driver_binary):
    """A failed DKMS build fails config; the retry treats the half-installed driver as its own."""
    with _host(base_image, driver_binary) as host:
        _configure(host, OLD)
        _fails(host, "config", "Bad return status for module build", FAKE_DKMS_FAIL="1")
        _fails(host, "config-check", "not installed")
        _ok(host, "config")
        _ok(host, "config-check")
        _ok(host, "uninstall")
        assert _driver_packages(host) == {}


def test_post_interrupt_check_passes_after_reboot(base_image, driver_binary):
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _reboot(host)
        output = _ok(host, "post-interrupt-check")
        assert "2 GPUs" in output, output


def test_post_interrupt_check_fails_while_no_module_is_loaded(base_image, driver_binary):
    """Until the module loads, the driver is installed but not running."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _kmod(host, "rmmod nvidia")
        _fails(host, "post-interrupt-check", "NVIDIA module is not loaded")


def test_post_interrupt_check_fails_when_a_gpu_is_missing(base_image, driver_binary):
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _reboot(host)
        _fails(host, "post-interrupt-check", "1 of 2", FAKE_NVIDIA_SMI_HIDE="1")


def test_post_interrupt_check_fails_without_gpus(base_image, driver_binary):
    with _host(base_image, driver_binary, gpus=0) as host:
        _install(host, OLD)
        _reboot(host)
        _fails(host, "post-interrupt-check", "no NVIDIA GPU")


def test_uninstall_removes_what_config_installed(base_image, driver_binary):
    """uninstall needs no configMap, purges the driver, and keeps what it did not install."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _fails(host, "uninstall-check", "still installed")
        _kmod(host, "modprobe nvidia_uvm")
        _configure(host, None, None)
        output = _ok(host, "uninstall")
        assert f"unloaded the nvidia {OLD} module" in output, output
        assert _loaded(host) == "" and _loaded(host, "nvidia_uvm") == ""
        assert _driver_packages(host) == {}
        _, prefs = _sh(host, "ls /etc/apt/preferences.d")
        assert "nvidia-driver-pin" not in prefs, prefs
        # dkms and the headers are general-purpose, and not the driver's.
        assert "dkms" in _installed(host)
        _ok(host, "uninstall-check")


def test_uninstall_leaves_a_module_a_process_holds(base_image, driver_binary):
    """uninstall removes the driver, and only warns about the module a process holds, which goes at the next reboot."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        _hold_gpu(host)
        _configure(host, None, None)
        output = _ok(host, "uninstall")
        assert "warning:" in output and "python3 (pid 4242)" in output, output
        assert _driver_packages(host) == {}
        assert _loaded(host) == OLD
        _ok(host, "uninstall-check")


def test_uninstall_without_a_driver_is_a_noop(base_image, driver_binary):
    """uninstall on a node it never touched leaves a driver installed by other means."""
    with _host(base_image, driver_binary) as host:
        code, output = _sh(host, "DEBIAN_FRONTEND=noninteractive apt-get install -y -q nvidia-headless-open")
        assert code == 0, output
        before = _installed(host)
        output = _ok(host, "uninstall")
        assert "nothing to uninstall" in output, output
        assert _installed(host) == before
        _ok(host, "uninstall-check")


def test_uninstall_refuses_to_remove_a_package_that_needs_the_driver(base_image, driver_binary):
    """apt would remove a dependent package along with the driver; uninstall stops instead."""
    with _host(base_image, driver_binary) as host:
        _install(host, OLD)
        code, output = _sh(host, "DEBIAN_FRONTEND=noninteractive apt-get install -y -q fake-consumer")
        assert code == 0, output
        before = _installed(host)
        _fails(host, "uninstall", "fake-consumer")
        assert _installed(host) == before


def test_config_fails_for_an_unconfigured_mirror(base_image, driver_binary):
    """A mirror must already be an apt source: config cannot know its signing key."""
    with _host(base_image, driver_binary) as host:
        _configure(host, OLD, repo_url="https://mirror.example.com/cuda/repos/ubuntu2404/x86_64")
        _fails(host, "config", "is not an apt source")
        assert _driver_packages(host) == {}


def test_unsupported_release_fails(driver_binary):
    """Only releases NVIDIA's CUDA repository serves are supported."""
    runner = DockerTestRunner(package=PACKAGE, base_image="ubuntu:20.04")
    try:
        result = runner.run_script(
            script="nvidia-driver", script_args=["config"], configmaps={"driver-version": OLD}, extra_files=[driver_binary]
        )
        assert result.exit_code != 0, result.stdout
        assert "Ubuntu 20.04 is not supported" in result.stdout, result.stdout
    finally:
        runner.cleanup()
