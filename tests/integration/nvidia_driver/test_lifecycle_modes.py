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
The package is config-only. NodeWright runs the config stage on a first install,
on every package upgrade, and on every edit of a configMap key that has changed,
so config is the one step that installs, upgrades and downgrades the driver.
Apply and upgrade are left undeclared, and run nothing.

Every step is the one Go binary, named with the step as its argument.
"""

import json
import os
from pathlib import Path

import pytest


PACKAGE = Path(__file__).resolve().parents[3] / "nvidia-driver"
STEPS = ["config", "config-check", "post-interrupt", "post-interrupt-check", "uninstall", "uninstall-check"]


def _config():
    return json.loads((PACKAGE / "config.json").read_text())


def test_the_package_declares_only_its_steps():
    assert sorted(_config()["modes"]) == sorted(STEPS)


@pytest.mark.parametrize("mode", STEPS)
def test_each_mode_runs_the_binary_with_its_name(mode):
    steps = _config()["modes"][mode]
    assert len(steps) == 1, steps
    step = steps[0]
    assert step["path"] == "nvidia-driver", step
    assert step["arguments"] == [mode], step
    assert step["on_host"] is True, step
    assert step["env"] == {}, step


def test_driver_version_is_an_expected_config_file():
    """The agent fails config and its checks early when the key is missing; uninstall is exempt."""
    assert _config()["expected_config_files"] == ["driver-version"]


def test_the_image_carries_the_binary_and_the_config(package_tree):
    """The image holds config.json and the step it names, executable, and nothing else."""
    files = sorted(str(p.relative_to(package_tree)) for p in package_tree.rglob("*") if p.is_file())
    assert files == ["config.json", "skyhook_dir/nvidia-driver"], files
    assert os.access(package_tree / "skyhook_dir" / "nvidia-driver", os.X_OK)
    assert json.loads((package_tree / "config.json").read_text()) == _config()
