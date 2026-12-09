#!/usr/bin/env bash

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

# Test stand-in for a GPU host with NVIDIA's CUDA apt repository.
#
#   fake_host.sh setup    Replace the apt sources with a local flat repository of
#                         fake driver packages, create fake PCI devices and a
#                         boot ID under ${FAKE_ROOT}, and put modinfo, modprobe
#                         and rmmod for them first in PATH. FAKE_GPUS sets the
#                         GPU count.
#   fake_host.sh reboot   End the fake processes, unload every module, load the
#                         module DKMS built for the running kernel and change the
#                         boot ID, as a reboot would.
#   fake_host.sh modinfo | modprobe | rmmod ARGS
#                         What the fake tools setup installs run.
#   fake_host.sh index    Index the repositories again, after a test removes a
#                         package from one.
#   fake_host.sh kill     SIGKILL the step and the apt, dpkg and DKMS processes
#                         under it, as the end of a pod's grace period would.
#
# The fake packages copy the names, Source fields and dependency shape of the real
# ones: 590 and later use unversioned names (nvidia-headless-open), earlier
# branches carry the branch (nvidia-headless-580-open). nvidia-driver-pinning-<v>
# ships the same apt preferences the real package does, as a conffile, so apt
# resolves the requested version only if the pin works: the newest fake version
# is always available too. Where the real shape has tripped the package, the fake
# copies it: nvidia-persistenced needs libnvidia-cfg1, a virtual package before
# 590 and a real one after, whose library file both ship; IMEX changes source
# after 580.126.20; gdrdrv-dkms needs whichever driver provides
# nvidia-dkms-kernel; and libnvidia-imex1 exists at one version only. A second
# repository stands in for Ubuntu's archive, which builds some driver versions
# too, as transitional packages for a later branch.

set -euo pipefail

ROOT="${FAKE_ROOT:?FAKE_ROOT is required}"
REPO=/fake-repo
UBUNTU=/fake-ubuntu
# The repository build_pkg puts a package in.
DEST="${REPO}"
KERNEL="$(uname -r)"
# A kernel installed but not yet booted, for a test to put in /boot.
PENDING_KERNEL=99.0.0-1-generic
STAGE=""

# new_pkg NAME VERSION: start a package tree and print its path.
new_pkg() {
  local dir="${STAGE}/$1_$2"
  mkdir -p "${dir}/DEBIAN"
  printf '%s\n' "${dir}"
}

# build_pkg DIR NAME VERSION [FIELD...]: write the control file and build the .deb.
build_pkg() {
  local dir=$1 name=$2 version=$3
  shift 3
  {
    printf 'Package: %s\nVersion: %s\nArchitecture: all\n' "${name}" "${version}"
    printf 'Maintainer: Test <test@example.com>\nDescription: fake %s\n' "${name}"
    [[ $# -gt 0 ]] && printf '%s\n' "$@"
  } > "${dir}/DEBIAN/control"
  dpkg-deb --root-owner-group --build "${dir}" "${DEST}/${name}_${version}_all.deb" > /dev/null
}

# simple_pkg NAME VERSION [FIELD...]: a package with no files.
simple_pkg() {
  local dir
  dir="$(new_pkg "$1" "$2")"
  build_pkg "${dir}" "$@"
}

# pinning_pkg VERSION SOURCE: the real package's apt preferences, for one version.
pinning_pkg() {
  local version=$1 source=$2 imex="src:nvidia-imex" dir
  # Before 590 the pins name IMEX's old source too.
  if (( ${version%%.*} < 590 )); then
    imex="src:imex src:nvidia-imex"
  fi
  dir="$(new_pkg "nvidia-driver-pinning-${version}" "${version}-1ubuntu1")"
  mkdir -p "${dir}/etc/apt/preferences.d"
  echo /etc/apt/preferences.d/nvidia-driver-pin > "${dir}/DEBIAN/conffiles"
  cat > "${dir}/etc/apt/preferences.d/nvidia-driver-pin" <<EOF
Package: src:${source}:any src:nvidia-kmod-open:any
Pin: version ${version}-*
Pin-Priority: 1000

Package: src:nvidia-modprobe src:nvidia-persistenced src:nvidia-settings src:nvidia-xconfig ${imex}
Pin: version ${version}-*
Pin-Priority: 1000
EOF
  build_pkg "${dir}" "nvidia-driver-pinning-${version}" "${version}-1ubuntu1" \
    "Source: ${source}" \
    "Provides: nvidia-driver-pinning" "Conflicts: nvidia-driver-pinning" "Replaces: nvidia-driver-pinning"
}

# fake_nvidia_smi VERSION: an nvidia-smi that answers like the real one for the
# loaded module in ${FAKE_ROOT}/sys/module/nvidia and the NVIDIA GPUs
# under ${FAKE_ROOT}/sys/bus/pci/devices. FAKE_NVIDIA_SMI_HIDE=1 makes
# it report one GPU fewer, as when a GPU falls off the bus.
fake_nvidia_smi() {
  cat <<EOF
#!/usr/bin/env bash
set -euo pipefail
root="\${FAKE_ROOT:-}"
if [[ ! -r "\${root}/sys/module/nvidia/version" ]]; then
  echo "NVIDIA-SMI has failed because it couldn't communicate with the NVIDIA driver." >&2
  exit 9
fi
if [[ "\$(cat "\${root}/sys/module/nvidia/version")" != "$1" ]]; then
  echo "Failed to initialize NVML: Driver/library version mismatch" >&2
  exit 18
fi
count=0
for dev in "\${root}"/sys/bus/pci/devices/*; do
  [[ "\$(cat "\${dev}/vendor" 2>/dev/null)" == 0x10de ]] || continue
  case "\$(cat "\${dev}/class" 2>/dev/null)" in 0x0300*|0x0302*) count=\$((count + 1)) ;; esac
done
[[ "\${FAKE_NVIDIA_SMI_HIDE:-}" == 1 ]] && count=\$((count - 1))
if (( count <= 0 )); then
  echo "No devices were found"
  exit 6
fi
for ((i = 0; i < count; i++)); do echo "$1"; done
EOF
}

# driver_pkgs VERSION: the open headless driver, as the CUDA repository splits it.
driver_pkgs() {
  local version=$1 deb="$1-1ubuntu1" branch="${1%%.*}" s="" source="nvidia-graphics-drivers" shared="=" dir
  if (( branch < 590 )); then
    # The helpers shared across branches are only a floor before 590.
    s="-${branch}"
    source="nvidia-graphics-drivers-${branch}"
    shared=">="
  fi

  pinning_pkg "${version}" "${source}"
  simple_pkg "nvidia-headless${s}-open" "${deb}" "Source: ${source}" \
    "Depends: nvidia-headless-no-dkms${s}-open, nvidia-dkms${s}-open" \
    "Provides: nvidia-headless" "Conflicts: nvidia-headless" "Replaces: nvidia-headless"
  simple_pkg "nvidia-headless-no-dkms${s}-open" "${deb}" "Source: ${source}" \
    "Depends: nvidia-kernel-common${s} (= ${deb}), nvidia-kernel-source${s}-open (= ${deb}), libnvidia-compute${s} (= ${deb})"
  simple_pkg "nvidia-kernel-common${s}" "${deb}" "Source: ${source}" \
    "Depends: nvidia-firmware${s} (= ${deb}), nvidia-modprobe (${shared} ${deb})" \
    "Provides: nvidia-kernel-common" "Conflicts: nvidia-kernel-common" "Replaces: nvidia-kernel-common"
  simple_pkg "nvidia-kernel-source${s}-open" "${deb}" "Source: ${source}" \
    "Provides: nvidia-kernel-source${s:+, nvidia-kernel-source-open}" "Conflicts: nvidia-kernel-source" "Replaces: nvidia-kernel-source"
  # FAKE_UNPACK_HANG=1 stalls the firmware's unpack, for `fake_host.sh kill`,
  # which leaves it needing a reinstall.
  dir="$(new_pkg "nvidia-firmware${s}" "${deb}")"
  cat > "${dir}/DEBIAN/preinst" <<'PREINST'
#!/bin/sh
if [ "${FAKE_UNPACK_HANG:-}" = 1 ]; then
  touch /tmp/fake-unpack-hung
  sleep 600
fi
PREINST
  chmod 0755 "${dir}/DEBIAN/preinst"
  build_pkg "${dir}" "nvidia-firmware${s}" "${deb}" "Source: ${source}" \
    "Provides: nvidia-firmware" "Conflicts: nvidia-firmware" "Replaces: nvidia-firmware"
  simple_pkg nvidia-modprobe "${deb}"
  simple_pkg nvidia-persistenced "${deb}" "Depends: libnvidia-cfg1"
  # libnvidia-cfg1 is virtual before 590, provided by the branch's package, and
  # real after; both ship the library, which dpkg will not let two packages own.
  dir="$(new_pkg "libnvidia-cfg1${s}" "${deb}")"
  mkdir -p "${dir}/usr/lib/fake-nvidia"
  echo "${version}" > "${dir}/usr/lib/fake-nvidia/libnvidia-cfg.so.1"
  if [[ -n "${s}" ]]; then
    build_pkg "${dir}" "libnvidia-cfg1${s}" "${deb}" "Source: ${source}" \
      "Provides: libnvidia-cfg1 (= ${deb}), libnvidia-cfg1-any" "Conflicts: libnvidia-cfg1-any" "Replaces: libnvidia-cfg1-any"
  else
    build_pkg "${dir}" libnvidia-cfg1 "${deb}" "Source: ${source}" "Replaces: libnvidia-cfg1"
  fi
  # IMEX is not part of the driver, but its version follows the driver's. Up to
  # 580.126.20 it comes from another source and needs nothing of the driver's.
  if [[ "${version}" == 580.126.20 ]]; then
    simple_pkg nvidia-imex "${version}-1" "Source: imex"
  else
    simple_pkg nvidia-imex "${deb}" "Depends: nvidia-modprobe"
  fi
  # A library of the driver's that only the newest fake version has.
  if [[ "${version}" == 595.112.07 ]]; then
    simple_pkg libnvidia-imex1 "${deb}" "Source: ${source}"
  fi

  dir="$(new_pkg "libnvidia-compute${s}" "${deb}")"
  mkdir -p "${dir}/usr/bin"
  fake_nvidia_smi "${version}" > "${dir}/usr/bin/nvidia-smi"
  chmod 0755 "${dir}/usr/bin/nvidia-smi"
  # Before 590 the branch's library stands in for the unversioned one.
  build_pkg "${dir}" "libnvidia-compute${s}" "${deb}" "Source: ${source}" \
    "Depends: libnvidia-cfg1${s} (= ${deb}), nvidia-persistenced (${shared} ${deb})" \
    ${s:+"Provides: libnvidia-compute" "Conflicts: libnvidia-compute" "Replaces: libnvidia-compute"}

  # The DKMS package builds the module at configure time and removes it before
  # it goes. Like DKMS it builds for the running kernel and for the newest
  # kernel in /boot, and skips, still succeeding, a kernel without headers.
  # FAKE_DKMS_HANG=1 stalls it, as a long build does, for `fake_host.sh kill`.
  dir="$(new_pkg "nvidia-dkms${s}-open" "${deb}")"
  cat > "${dir}/DEBIAN/postinst" <<EOF
#!/bin/sh
set -e
if [ "\$1" = configure ]; then
  if [ "\${FAKE_DKMS_HANG:-}" = 1 ]; then
    touch /tmp/fake-dkms-hung
    sleep 600
  fi
  dkms add -m nvidia -v ${version}
  newest="\$(ls /boot 2> /dev/null | sed -n 's/^vmlinuz-//p' | sort -V | tail -n 1)"
  for kernel in "\$(uname -r)" \${newest}; do
    if [ -d "/lib/modules/\${kernel}/build" ]; then
      dkms install -m nvidia -v ${version} -k "\${kernel}"
    fi
  done
fi
EOF
  cat > "${dir}/DEBIAN/prerm" <<EOF
#!/bin/sh
set -e
rm -rf "/var/lib/dkms/nvidia/${version}" "/var/lib/fake-dkms/nvidia/${version}"
EOF
  chmod 0755 "${dir}/DEBIAN/postinst" "${dir}/DEBIAN/prerm"
  build_pkg "${dir}" "nvidia-dkms${s}-open" "${deb}" "Source: ${source}" \
    "Depends: dkms (>= 3.1.8), nvidia-kernel-source${s}-open (= ${deb}), nvidia-kernel-common${s} (= ${deb})" \
    "Provides: nvidia-dkms-kernel" "Conflicts: nvidia-dkms-kernel" "Replaces: nvidia-dkms-kernel"
}

# A dkms that registers a module's source (add), installs a module by creating
# its tree (install, and autoinstall for every registered module), and whose
# status reports the trees. Like NVIDIA's dkms 3, it only recommends the
# compiler, and its hook builds every registered module for a kernel whose
# headers are installed. A build fails without the module's source or the
# kernel's headers, without a C compiler, or without the GCC that built the
# kernel, which its headers' .config names, as the kernel's build does.
# FAKE_DKMS_FAIL=1 fails it, as a broken toolchain would, and so does
# /etc/fake-dkms-fail-<version>, as a version that does not build on the
# kernel would.
dkms_pkg() {
  local dir
  dir="$(new_pkg dkms 3.1.8-1)"
  mkdir -p "${dir}/usr/sbin" "${dir}/etc/kernel/header_postinst.d"
  cat > "${dir}/etc/kernel/header_postinst.d/dkms" <<'EOF'
#!/bin/sh
exec dkms autoinstall -k "$1"
EOF
  chmod 0755 "${dir}/etc/kernel/header_postinst.d/dkms"
  cat > "${dir}/usr/sbin/dkms" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
registry=/var/lib/fake-dkms
command="${1:-}"
case "${command}" in
  status | add | install | autoinstall) ;;
  *) echo "fake dkms: only status, add, install and autoinstall are supported" >&2; exit 2 ;;
esac
shift
module="" version="" kernel=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    -m) module=$2; shift ;;
    -v) version=$2; shift ;;
    -k) kernel=$2; shift ;;
  esac
  shift
done
if [[ "${command}" == add ]]; then
  mkdir -p "${registry}/${module}/${version}"
  exit 0
fi
if [[ "${command}" == autoinstall ]]; then
  failed=0
  for source in "${registry}"/*/*; do
    [[ -d "${source}" ]] || continue
    "$0" install -m "$(basename "$(dirname "${source}")")" -v "$(basename "${source}")" -k "${kernel}" || failed=1
  done
  if (( failed )); then
    echo "Error! One or more modules failed to install during autoinstall." >&2
    exit 1
  fi
  exit 0
fi
if [[ "${command}" == install ]]; then
  if [[ ! -d "${registry}/${module}/${version}" ]]; then
    echo "Error! Could not find module source for ${module}/${version}" >&2
    exit 3
  fi
  if [[ ! -d "/lib/modules/${kernel}/build" ]]; then
    echo "Error! Your kernel headers for kernel ${kernel} cannot be found" >&2
    exit 1
  fi
  compiler="$(sed -n 's/^CONFIG_CC_VERSION_TEXT="[a-z0-9_]*-linux-gnu-\(gcc-[0-9]*\) .*/\1/p' "/lib/modules/${kernel}/build/.config" 2> /dev/null || true)"
  if ! command -v cc > /dev/null; then
    echo "make[1]: cc: No such file or directory" >&2
  elif [[ -n "${compiler}" ]] && ! command -v "${compiler}" > /dev/null; then
    echo "make[1]: ${compiler}: No such file or directory" >&2
  elif [[ "${FAKE_DKMS_FAIL:-}" != 1 && ! -e "/etc/fake-dkms-fail-${version}" ]]; then
    mkdir -p "/var/lib/dkms/${module}/${version}/${kernel}"
    exit 0
  fi
  echo "Error! Bad return status for module build on kernel: ${kernel}" >&2
  exit 10
fi
for tree in /var/lib/dkms/*/*/*; do
  [[ -d "${tree}" ]] || continue
  k="${tree##*/}"; v="${tree%/*}"; m="${v%/*}"; v="${v##*/}"; m="${m##*/}"
  [[ -z "${module}" || "${module}" == "${m}" ]] || continue
  [[ -z "${version}" || "${version}" == "${v}" ]] || continue
  [[ -z "${kernel}" || "${kernel}" == "${k}" ]] || continue
  echo "${m}/${v}, ${k}, $(uname -m): installed"
done
EOF
  chmod 0755 "${dir}/usr/sbin/dkms"
  build_pkg "${dir}" dkms 3.1.8-1 "Recommends: gcc | c-compiler"
}

# A gcc that provides cc, which the fake DKMS package needs to build.
gcc_pkg() {
  local dir
  dir="$(new_pkg gcc 11.2.0-1ubuntu1)"
  mkdir -p "${dir}/usr/bin"
  printf '#!/bin/sh\nexit 0\n' > "${dir}/usr/bin/cc"
  chmod 0755 "${dir}/usr/bin/cc"
  build_pkg "${dir}" gcc 11.2.0-1ubuntu1 "Provides: c-compiler"
  dir="$(new_pkg gcc-12 12.3.0-1ubuntu1)"
  mkdir -p "${dir}/usr/bin"
  printf '#!/bin/sh\nexit 0\n' > "${dir}/usr/bin/gcc-12"
  chmod 0755 "${dir}/usr/bin/gcc-12"
  build_pkg "${dir}" gcc-12 12.3.0-1ubuntu1
}

# headers_postinst KERNEL: a kernel headers package's postinst, which runs the
# hooks other packages install for new headers, as Ubuntu's does: DKMS's builds
# every registered module for the kernel, and a build that fails fails it.
headers_postinst() {
  cat <<EOF
#!/bin/sh
set -e
if [ "\$1" = configure ] && [ -d /etc/kernel/header_postinst.d ]; then
  run-parts --report --exit-on-error --arg=$1 /etc/kernel/header_postinst.d
fi
EOF
}

# Ubuntu's archive, as far as the package meets it: the restricted pocket's
# builds of NVIDIA's versions, transitional packages for 580, one sorting
# above NVIDIA's own build; and the running kernel, which suggests its headers,
# so apt knows their name even once the archive drops them.
ubuntu_pkgs() {
  DEST="${UBUNTU}"
  simple_pkg nvidia-headless-535-open 535.309.01-0ubuntu0.22.04.2 "Source: nvidia-graphics-drivers-535" \
    "Depends: nvidia-headless-580-open"
  simple_pkg nvidia-headless-570-open 570.211.01-1ubuntu1.22.04.1 "Source: nvidia-graphics-drivers-570" \
    "Depends: nvidia-headless-580-open"
  simple_pkg "linux-image-${KERNEL}" 1.0 "Suggests: linux-headers-${KERNEL}"
  DEST="${REPO}"
}

# fake_pci ADDRESS VENDOR CLASS
fake_pci() {
  local dev="${ROOT}/sys/bus/pci/devices/$1"
  mkdir -p "${dev}"
  echo "$2" > "${dev}/vendor"
  echo "$3" > "${dev}/class"
}

write_index() {
  local repo deb
  for repo in "${REPO}" "${UBUNTU}"; do
    (
      cd "${repo}"
      : > Packages
      for deb in *.deb; do
        {
          dpkg-deb -f "${deb}"
          echo "Filename: ./${deb}"
          echo "Size: $(stat -c %s "${deb}")"
          echo "SHA256: $(sha256sum "${deb}" | cut -d' ' -f1)"
          echo
        } >> Packages
      done
    )
  done
}

setup() {
  local i dir gpus="${FAKE_GPUS:-2}"
  STAGE="$(mktemp -d)"
  mkdir -p "${REPO}" "${UBUNTU}"

  driver_pkgs 580.126.20
  driver_pkgs 580.159.03
  driver_pkgs 595.91.07
  driver_pkgs 595.112.07
  # 535 publishes a pin but no open headless driver.
  pinning_pkg 535.309.01 nvidia-graphics-drivers-535
  # 570.211.01 publishes both, but Ubuntu's build of it sorts higher.
  pinning_pkg 570.211.01 nvidia-graphics-drivers-570
  simple_pkg nvidia-headless-570-open 570.211.01-1ubuntu1 "Source: nvidia-graphics-drivers-570"
  ubuntu_pkgs
  dkms_pkg
  gcc_pkg
  dir="$(new_pkg "linux-headers-${KERNEL}" 1.0)"
  mkdir -p "${dir}/lib/modules/${KERNEL}/build"
  touch "${dir}/lib/modules/${KERNEL}/build/Makefile"
  headers_postinst "${KERNEL}" > "${dir}/DEBIAN/postinst"
  chmod 0755 "${dir}/DEBIAN/postinst"
  build_pkg "${dir}" "linux-headers-${KERNEL}" 1.0
  # The pending kernel was built with another GCC than gcc's, as 22.04's HWE
  # kernels are with GCC 12.
  dir="$(new_pkg "linux-headers-${PENDING_KERNEL}" 1.0)"
  mkdir -p "${dir}/lib/modules/${PENDING_KERNEL}/build"
  touch "${dir}/lib/modules/${PENDING_KERNEL}/build/Makefile"
  printf 'CONFIG_CC_VERSION_TEXT="x86_64-linux-gnu-gcc-12 (Ubuntu 12.3.0-1ubuntu1~22.04) 12.3.0"\n' \
    > "${dir}/lib/modules/${PENDING_KERNEL}/build/.config"
  headers_postinst "${PENDING_KERNEL}" > "${dir}/DEBIAN/postinst"
  chmod 0755 "${dir}/DEBIAN/postinst"
  build_pkg "${dir}" "linux-headers-${PENDING_KERNEL}" 1.0
  simple_pkg fake-consumer 1.0 "Depends: libnvidia-compute"
  # GDRCopy's module, which builds against whichever driver provides this.
  simple_pkg gdrdrv-dkms 2.5-1 "Depends: nvidia-dkms-kernel"
  write_index
  rm -rf "${STAGE}"

  rm -f /etc/apt/sources.list /etc/apt/sources.list.d/*
  echo "deb [trusted=yes] file:${REPO} ./" > /etc/apt/sources.list.d/fake-nvidia.list
  echo "deb [trusted=yes] file:${UBUNTU} ./" > /etc/apt/sources.list.d/fake-ubuntu.list
  apt-get -qq update

  for ((i = 0; i < gpus; i++)); do
    fake_pci "0000:0${i}:00.0" 0x10de 0x030200
  done
  # An NVSwitch and a NIC, neither of which nvidia-smi lists as a GPU.
  fake_pci 0000:80:00.0 0x10de 0x068000
  fake_pci 0000:81:00.0 0x15b3 0x020700
  new_boot
  kmod_tools
}

# kmod_tools: modinfo, modprobe and rmmod in /usr/local/sbin, ahead of kmod's,
# that run this script's fakes of them on ${FAKE_ROOT}.
kmod_tools() {
  local tool self
  self="$(realpath "$0")"
  for tool in modinfo modprobe rmmod; do
    printf '#!/bin/sh\nFAKE_ROOT=%s exec %s %s "$@"\n' "${ROOT}" "${self}" "${tool}" > "/usr/local/sbin/${tool}"
    chmod 0755 "/usr/local/sbin/${tool}"
  done
}

# built_module: the version of the nvidia module DKMS built for the running
# kernel, which is the one modprobe loads; nothing when there is none.
built_module() {
  local tree version=""
  for tree in /var/lib/dkms/nvidia/*/"${KERNEL}"; do
    [[ -d "${tree}" ]] || continue
    version="${tree%/*}"
    version="${version##*/}"
  done
  echo "${version}"
}

# fake_modinfo -F version nvidia: the version of the module modprobe loads.
fake_modinfo() {
  local version
  version="$(built_module)"
  if [[ "$*" != "-F version nvidia" || -z "${version}" ]]; then
    echo "modinfo: ERROR: Module ${*: -1} not found." >&2
    return 1
  fi
  echo "${version}"
}

# fake_modprobe NAME: load a module and the modules it needs, as modprobe does:
# the driver's from what DKMS built for the running kernel, which must match a
# loaded nvidia, and any other, such as GDRCopy's gdrdrv, on top of nvidia.
# Loading a loaded module does nothing. nvidia refuses to load without a GPU,
# and with FAKE_MODPROBE_REJECT=1, as Secure Boot rejects an unsigned module.
fake_modprobe() {
  local name=$1 version needs=nvidia dev gpu=""
  [[ -d "${ROOT}/sys/module/${name}" ]] && return 0
  version="$(built_module)"
  if [[ -z "${version}" ]]; then
    echo "modprobe: FATAL: Module ${name} not found in directory /lib/modules/${KERNEL}" >&2
    return 1
  fi
  if [[ "${name}" == nvidia ]]; then
    if [[ "${FAKE_MODPROBE_REJECT:-}" == 1 ]]; then
      echo "modprobe: ERROR: could not insert 'nvidia': Key was rejected by service" >&2
      return 1
    fi
    for dev in "${ROOT}"/sys/bus/pci/devices/*; do
      [[ "$(cat "${dev}/vendor" 2> /dev/null)" == 0x10de ]] || continue
      case "$(cat "${dev}/class" 2> /dev/null)" in 0x0300* | 0x0302*) gpu=1 ;; esac
    done
    if [[ -z "${gpu}" ]]; then
      echo "modprobe: ERROR: could not insert 'nvidia': No such device" >&2
      return 1
    fi
    mkdir -p "${ROOT}/sys/module/nvidia/holders" "${ROOT}/proc/driver/nvidia"
    echo "${version}" > "${ROOT}/sys/module/nvidia/version"
    echo "NVRM version: NVIDIA UNIX Open Kernel Module  ${version}" > "${ROOT}/proc/driver/nvidia/version"
    return 0
  fi
  [[ "${name}" == nvidia_drm ]] && needs=nvidia_modeset
  fake_modprobe "${needs}"
  if [[ "${name}" == nvidia_* && "$(cat "${ROOT}/sys/module/nvidia/version")" != "${version}" ]]; then
    echo "modprobe: ERROR: could not insert '${name}': Invalid argument" >&2
    return 1
  fi
  mkdir -p "${ROOT}/sys/module/${name}/holders"
  [[ "${name}" == nvidia_* ]] && echo "${version}" > "${ROOT}/sys/module/${name}/version"
  touch "${ROOT}/sys/module/${needs}/holders/${name}"
}

# fake_rmmod NAME: unload a module, which the kernel refuses while another
# module needs it, or, for nvidia, while a process holds a GPU open.
fake_rmmod() {
  local name=$1 holders="" holder fd
  if [[ ! -d "${ROOT}/sys/module/${name}" ]]; then
    echo "rmmod: ERROR: Module ${name} is not currently loaded" >&2
    return 1
  fi
  for holder in "${ROOT}/sys/module/${name}/holders"/*; do
    [[ -e "${holder}" ]] && holders+=" ${holder##*/}"
  done
  if [[ -n "${holders}" ]]; then
    echo "rmmod: ERROR: Module ${name} is in use by:${holders}" >&2
    return 1
  fi
  if [[ "${name}" == nvidia ]]; then
    for fd in "${ROOT}"/proc/[0-9]*/fd/*; do
      if [[ "$(readlink "${fd}" 2> /dev/null)" == /dev/nvidia* ]]; then
        echo "rmmod: ERROR: Module nvidia is in use" >&2
        return 1
      fi
    done
    rm -rf "${ROOT}/proc/driver/nvidia"
  fi
  rm -rf "${ROOT}/sys/module/${name}"
  rm -f "${ROOT}"/sys/module/*/holders/"${name}"
}

# new_boot: a boot ID, which the kernel changes at every boot.
new_boot() {
  mkdir -p "${ROOT}/proc/sys/kernel/random"
  cat /proc/sys/kernel/random/uuid > "${ROOT}/proc/sys/kernel/random/boot_id"
}

reboot() {
  rm -rf "${ROOT}/sys/module" "${ROOT}/proc/driver/nvidia" "${ROOT}"/proc/[0-9]*
  new_boot
  # A module that fails to load, as on a node without a GPU, leaves the boot
  # without it.
  [[ -n "$(built_module)" ]] || return 0
  fake_modprobe nvidia 2> /dev/null || true
}

kill_step() {
  local proc comm
  for proc in /proc/[0-9]*; do
    comm="$(cat "${proc}/comm" 2> /dev/null)" || continue
    case "${comm}" in
      nvidia-driver | apt-get | dpkg | sleep | preinst | nvidia-dkms*) kill -KILL "${proc##*/}" 2> /dev/null || true ;;
    esac
  done
}

case "${1:-}" in
  setup) setup ;;
  reboot) reboot ;;
  kill) kill_step ;;
  index) write_index ;;
  modinfo) shift; fake_modinfo "$@" ;;
  modprobe) fake_modprobe "$2" ;;
  rmmod) fake_rmmod "$2" ;;
  *) echo "usage: $0 setup|reboot|kill|index|modinfo|modprobe|rmmod" >&2; exit 2 ;;
esac
