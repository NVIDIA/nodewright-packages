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
The package's step is a Go program its Dockerfile builds. These fixtures build
the package image once per test process, the way CI builds it, so the tests run
the binary that ships, and building it runs the Go unit tests.

The image is built only on this machine, untagged, and never pushed.
"""

import subprocess
from pathlib import Path

import pytest


PACKAGE_DIR = Path(__file__).resolve().parents[3] / "nvidia-driver"
BINARY = "skyhook_dir/nvidia-driver"


@pytest.fixture(scope="session")
def package_image():
    """The ID of the package image, built for the container engine's own architecture."""
    result = subprocess.run(
        ["docker", "build", "--quiet", str(PACKAGE_DIR)],
        check=True, capture_output=True, text=True,
    )
    return result.stdout.strip().splitlines()[-1]


@pytest.fixture(scope="session")
def package_tree(package_image, tmp_path_factory):
    """The /skyhook-package the image carries, copied out of it."""
    out = tmp_path_factory.mktemp("package")
    container = subprocess.run(
        ["docker", "create", package_image], check=True, capture_output=True, text=True,
    ).stdout.strip()
    try:
        subprocess.run(["docker", "cp", f"{container}:/skyhook-package/.", str(out)], check=True)
    finally:
        subprocess.run(["docker", "rm", container], check=False, capture_output=True)
    return out


@pytest.fixture(scope="session")
def driver_binary(package_tree):
    """The step binary, to stage at its place in the package with extra_files."""
    return (package_tree / BINARY, BINARY)
