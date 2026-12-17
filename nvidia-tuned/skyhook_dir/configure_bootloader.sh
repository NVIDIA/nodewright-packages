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

# Makes the active profile's [bootloader] cmdline reach the booted kernel.
#
# tuned writes the resolved [bootloader] stanza to /etc/tuned/bootcmdline as
# TUNED_BOOT_CMDLINE, then rewrites /etc/default/grub itself. What that takes to reach the
# kernel depends on the distribution, so this step has one mechanism per family:
#
# Debian family: GRUB_CMDLINE_LINUX_DEFAULT is assembled from /etc/default/grub.d/
# instead, so tuned's rewrite is ignored and the profile's cmdline silently never
# applies. This step writes a /etc/default/grub.d/ drop-in that sources tuned's file,
# then regenerates grub. Sourcing /etc/default/grub.d/*.cfg is a Debian-family patch to
# grub-mkconfig.
#
# SLES and openSUSE Leap: tuned's own grub2 integration works, because SUSE's
# grub2-mkconfig reads /etc/default/grub and tuned ships /etc/grub.d/00_tuned. What tuned
# does not do reliably is regenerate grub.cfg: on SLES 15 SP7 the config it left defined
# tuned_params but no linux line passed it, so the arguments never reached the kernel.
# This step checks tuned's pieces are in place and regenerates with
# update-bootloader --refresh. No drop-in: SUSE never reads /etc/default/grub.d/.
#
# SUSE with grub2-bls or systemd-boot: there is no grub.cfg, and tuned has no integration
# for these loaders, though it still writes bootcmdline. update-bootloader runs sdbootutil,
# which builds every boot entry's options from /etc/kernel/cmdline plus the drop-ins in
# /etc/kernel/cmdline.d/. This step writes TUNED_BOOT_CMDLINE to a drop-in there and
# refreshes. /etc/kernel/cmdline itself is never touched.
#
# RHEL-family grub2-mkconfig ignores /etc/default/grub.d/ too and is not supported. The
# package as a whole falls back to os/common profiles on untested distributions, so this
# step cannot assume the OS gate happened upstream and checks for itself. It fails rather
# than skipping quietly: a node that reports success while running none of the tuning it
# was selected for is the worse outcome. Set CONFIGURE_BOOTLOADER=false to opt out
# deliberately.
#
# Gated on ${SKYHOOK_DIR}/profiles/service/${service}/bootloader.enabled, so services
# without the marker are a no-op. The marker is service-wide rather than per-accelerator:
# every accelerator reached through such a service wants its cmdline on the host.
#
# Runs after the config step that applies the profile, because /etc/tuned/bootcmdline
# only exists once tuned has activated it.
#
# Lands on the kernel command line, so it needs `interrupt: {type: reboot}`.

set -euo pipefail

CONFIGMAP_DIR="${SKYHOOK_DIR}/configmaps"
PROFILES_DIR="${SKYHOOK_DIR}/profiles"

# Overridable so tests can point at a stub.
TUNED_GRUB_DROPIN="${TUNED_GRUB_DROPIN:-/etc/default/grub.d/99-nvidia-tuned-cmdline.cfg}"
TUNED_BOOTCMDLINE="${TUNED_BOOTCMDLINE:-/etc/tuned/bootcmdline}"
OS_RELEASE="${OS_RELEASE:-/etc/os-release}"
GRUB_DEFAULTS="${GRUB_DEFAULTS:-/etc/default/grub}"
BOOTLOADER_SYSCONFIG="${BOOTLOADER_SYSCONFIG:-/etc/sysconfig/bootloader}"
# No marker line inside: sdbootutil versions before comment support pass every line of a
# drop-in to the kernel, so the filename alone identifies the file as this package's.
KERNEL_CMDLINE_DROPIN="${KERNEL_CMDLINE_DROPIN:-/etc/kernel/cmdline.d/99-nvidia-tuned.conf}"
# Where a drop-in being removed waits for the refresh, outside cmdline.d so sdbootutil
# ignores it. Its presence means a removal did not finish, so a retry refreshes again.
KERNEL_CMDLINE_REMOVING="$(dirname "$(dirname "${KERNEL_CMDLINE_DROPIN}")")/$(basename "${KERNEL_CMDLINE_DROPIN}").removing"
# The base files sdbootutil reads before falling back to /proc/cmdline.
KERNEL_CMDLINE="${KERNEL_CMDLINE:-/etc/kernel/cmdline}"
KERNEL_CMDLINE_USR="${KERNEL_CMDLINE_USR:-/usr/lib/kernel/cmdline}"

# Identifies a drop-in this package owns. The eks and aks services write their own
# grub.d file from inside the tuned profile; scoping removal to our marker keeps this
# step from deleting theirs when it stands down on a node running one of them.
DROPIN_MARKER="Managed by the nvidia-tuned Skyhook package (configure_bootloader.sh)"

# 99- sorts after every numbered producer, so this assignment is evaluated last and its
# arguments win where a token is set twice.
#
# Appends to GRUB_CMDLINE_LINUX_DEFAULT rather than replacing it, which is where this
# differs from the older in-profile script the eks and aks services use. Replacing it
# drops whatever the platform put there, which on a bare-metal host includes the serial
# console arguments an operator needs to reach a node that fails to come up.
#
# Deliberately a different filename from that script's 99_tuned.cfg: the two must be able
# to coexist on a node that has switched services, and this step must never remove a file
# it did not write.
#
# Unquoted heredoc: ${TUNED_BOOTCMDLINE} is baked in now, the escaped names stay literal
# for grub to expand at config-generation time.
DROPIN_CONTENT="$(cat <<EOF
# ${DROPIN_MARKER}. Do not edit.
#
# Sources the cmdline tuned resolved from the active profile's [bootloader] stanza.
# Without this, a profile's [bootloader] settings never reach the kernel on Ubuntu.
if [ -f ${TUNED_BOOTCMDLINE} ]; then
    . ${TUNED_BOOTCMDLINE}
    GRUB_CMDLINE_LINUX_DEFAULT="\${GRUB_CMDLINE_LINUX_DEFAULT} \${TUNED_BOOT_CMDLINE}"
fi
EOF
)"

# Returns 0 when the drop-in exists and this package wrote it.
dropin_is_ours() {
    [[ -f "${TUNED_GRUB_DROPIN}" ]] && grep -qF "${DROPIN_MARKER}" "${TUNED_GRUB_DROPIN}"
}

# Returns 0 unless CONFIGURE_BOOTLOADER switches the step off.
bootloader_requested() {
    local setting
    setting="$(printf '%s' "${CONFIGURE_BOOTLOADER:-true}" | tr '[:upper:]' '[:lower:]')"
    case "${setting}" in
        false | 0 | no | off) return 1 ;;
        *) return 0 ;;
    esac
}

# Returns 0 when the configured service opts in.
bootloader_enabled() {
    local service

    [[ -f "${CONFIGMAP_DIR}/service" ]] || return 1
    service="$(xargs < "${CONFIGMAP_DIR}/service")"
    [[ -n "${service}" ]] || return 1

    [[ -f "${PROFILES_DIR}/service/${service}/bootloader.enabled" ]]
}

# Prints the bootloader mechanism this distribution gets: debian (the grub.d drop-in),
# suse (tuned's native grub2 integration), or nothing when it is unsupported.
#
# Debian checks ID and ID_LIKE so derivatives that do carry the grub.d patch (Pop, Mint,
# and the vendor rebuilds these nodes run) are recognised without an explicit
# allowlist. SUSE matches ID for SLES, where this step was tested, and openSUSE Leap,
# which shares its bootloader stack: Tumbleweed, Slowroll and the transactional variants
# (MicroOS, Leap Micro) fall through to unsupported.
bootloader_os_family() {
    local ids

    [[ -r "${OS_RELEASE}" ]] || return 0
    # set +u inside the subshell: os-release is a fragment, not a script of ours.
    ids="$(
        set +u
        # shellcheck source=/dev/null
        . "${OS_RELEASE}" 2>/dev/null
        printf '%s %s' "${ID:-}" "${ID_LIKE:-}"
    )"

    case " ${ids} " in
        *" debian "* | *" ubuntu "*) echo debian ;;
        " sles"* | " opensuse-leap "*) echo suse ;;
    esac
}

# SUSE's LOADER_TYPE (grub2, grub2-efi, grub2-bls, systemd-boot, ...), or empty.
bootloader_loader_type() {
    (
        set +u
        # shellcheck source=/dev/null
        . "${BOOTLOADER_SYSCONFIG}" 2>/dev/null
        printf '%s' "${LOADER_TYPE:-}"
    )
}

# Returns 0 when /etc/default/grub passes tuned's $tuned_params on to the kernel.
#
# Evaluated the way grub2-mkconfig does rather than grepped, so a commented-out or later
# overridden line does not count.
tuned_placeholder_present() {
    local cmdline
    cmdline="$(
        set +u
        # shellcheck source=/dev/null
        . "${GRUB_DEFAULTS}" 2>/dev/null
        printf '%s' "${GRUB_CMDLINE_LINUX_DEFAULT:-}"
    )"
    [[ "${cmdline}" == *[$]tuned_params* ]]
}

# Reports the distribution for error messages.
os_pretty_name() {
    (
        set +u
        # shellcheck source=/dev/null
        . "${OS_RELEASE}" 2>/dev/null
        printf '%s' "${PRETTY_NAME:-${ID:-unknown}}"
    )
}

# Debian-family only, so update-grub is the mechanism. No grub2-mkconfig fallback: it
# would regenerate a RHEL-family grub.cfg that ignores the drop-in, turning an
# unsupported platform into a silent no-op instead of a visible failure.
regenerate_grub() {
    if [[ -n "${SKIP_SYSTEM_OPERATIONS:-}" ]]; then
        echo "SKIP_SYSTEM_OPERATIONS set: not regenerating the bootloader config"
        return 0
    fi

    if ! command -v update-grub >/dev/null 2>&1; then
        echo "ERROR: update-grub is not available, so the drop-in cannot be applied."
        echo "  This step supports GRUB on Debian-family distributions. A node booting"
        echo "  through something else (systemd-boot, a UKI) needs CONFIGURE_BOOTLOADER=false"
        echo "  and its kernel arguments set by whatever owns them."
        return 1
    fi

    update-grub
}

# SUSE only. update-bootloader rather than grub2-mkconfig directly: it is what SUSE's own
# grub2 package scripts call, and it finds grub.cfg for LOADER_TYPE itself.
refresh_bootloader() {
    if [[ -n "${SKIP_SYSTEM_OPERATIONS:-}" ]]; then
        echo "SKIP_SYSTEM_OPERATIONS set: not regenerating the bootloader config"
        return 0
    fi

    if ! command -v update-bootloader >/dev/null 2>&1; then
        echo "ERROR: update-bootloader is not available (perl-Bootloader on SLE 15, update-bootloader on SLE 16), so grub.cfg cannot be regenerated"
        return 1
    fi

    update-bootloader --refresh
}

# Returns 0 when sdbootutil reads /etc/kernel/cmdline.d/. sdbootutil is a shell script
# and every version that reads the drop-ins names that path in its source, from the first
# (openSUSE/sdbootutil ff5ea17) on; it carries no version number to compare instead.
sdbootutil_reads_dropins() {
    local path
    path="$(command -v sdbootutil 2>/dev/null)" || return 1
    grep -qF 'kernel/cmdline.d' "${path}"
}

# Removes the cmdline.d drop-in and refreshes the boot entries. The drop-in waits at
# KERNEL_CMDLINE_REMOVING until the refresh succeeds, so an interrupted removal is
# finished by the next run, and a failed refresh puts it back.
remove_kernel_cmdline_dropin() {
    if [[ -f "${KERNEL_CMDLINE_DROPIN}" ]]; then
        mv -f "${KERNEL_CMDLINE_DROPIN}" "${KERNEL_CMDLINE_REMOVING}"
    fi
    [[ -f "${KERNEL_CMDLINE_REMOVING}" ]] || return 1

    if ! refresh_bootloader; then
        mv -f "${KERNEL_CMDLINE_REMOVING}" "${KERNEL_CMDLINE_DROPIN}"
        echo "ERROR: could not refresh the boot entries; restored ${KERNEL_CMDLINE_DROPIN}"
        exit 1
    fi
    rm -f "${KERNEL_CMDLINE_REMOVING}"
}

# Writes the cmdline.d drop-in and refreshes the boot entries, putting the previous
# drop-in back if the refresh fails.
apply_kernel_cmdline_dropin() {
    local content="$1" backup=""

    if [[ -f "${KERNEL_CMDLINE_DROPIN}" ]]; then
        backup="$(mktemp)"
        cp "${KERNEL_CMDLINE_DROPIN}" "${backup}"
    fi

    mkdir -p "$(dirname "${KERNEL_CMDLINE_DROPIN}")"
    printf '%s\n' "${content}" > "${KERNEL_CMDLINE_DROPIN}"

    if ! refresh_bootloader; then
        if [[ -n "${backup}" ]]; then
            mv "${backup}" "${KERNEL_CMDLINE_DROPIN}"
        else
            rm -f "${KERNEL_CMDLINE_DROPIN}"
        fi
        echo "ERROR: could not refresh the boot entries; restored the previous state of ${KERNEL_CMDLINE_DROPIN}"
        exit 1
    fi

    if [[ -n "${backup}" ]]; then
        rm -f "${backup}"
    fi
    # The refresh rebuilt the entries without any drop-in an earlier run was removing.
    rm -f "${KERNEL_CMDLINE_REMOVING}"
}

# Drop a drop-in this package previously wrote. Called when the service gate stops
# matching, so a custom resource switched from rke2 to a no-reboot service does not keep
# contributing the old cmdline on every future boot with no package owning it.
remove_dropin() {
    if [[ "${1:-}" == suse ]] && remove_kernel_cmdline_dropin; then
        echo "Removed ${KERNEL_CMDLINE_DROPIN}; a reboot is required to drop the profile cmdline"
    fi

    dropin_is_ours || return 0

    # SUSE grub2-mkconfig never read it, so there is no generated config to update.
    if [[ "${1:-}" == suse ]]; then
        rm -f "${TUNED_GRUB_DROPIN}"
        echo "Removed ${TUNED_GRUB_DROPIN}; this distribution never reads it"
        return 0
    fi

    local backup
    backup="$(mktemp)"
    cp "${TUNED_GRUB_DROPIN}" "${backup}"
    rm -f "${TUNED_GRUB_DROPIN}"

    if ! regenerate_grub; then
        mv "${backup}" "${TUNED_GRUB_DROPIN}"
        echo "ERROR: could not regenerate the bootloader config; restored ${TUNED_GRUB_DROPIN}"
        exit 1
    fi

    rm -f "${backup}"
    echo "Removed ${TUNED_GRUB_DROPIN}; a reboot is required to drop the profile cmdline"
}

# The only place an operator will look, so name the cause and both ways forward.
fail_unsupported_os() {
    cat <<EOF
ERROR: This node's distribution does not support the bootloader mechanism this step uses.

  Detected: $(os_pretty_name)

  The step supports Debian-family distributions, where it writes ${TUNED_GRUB_DROPIN}
  and relies on grub-mkconfig sourcing /etc/default/grub.d/*.cfg (a Debian-family patch),
  and SLES and openSUSE Leap, where it relies on tuned's own grub2 integration.
  RHEL-family grub2-mkconfig reads /etc/default/grub and /etc/grub.d/ and ignores the
  grub.d directory, so the drop-in would be written, GRUB would regenerate without error,
  and none of the profile's kernel arguments would reach the booted kernel.

  This fails rather than passing quietly because the alternative is a node that reports
  success while running none of the tuning it was selected for.

  Either:
    - use a service that does not carry [bootloader] tuning (bcm re-roots the same
      accelerators onto a bootloader-free profile chain), or
    - set CONFIGURE_BOOTLOADER=false in the package env on the custom resource to skip
      this step and its checks, and set the kernel arguments by another route.
EOF
    exit 1
}

fail_unsupported_loader() {
    cat <<EOF
ERROR: This node's bootloader is not one this step can configure.

  Detected: LOADER_TYPE=${1:-<unset>} in ${BOOTLOADER_SYSCONFIG} on $(os_pretty_name)

  On SUSE the step supports LOADER_TYPE grub2 and grub2-efi, through tuned's grub2
  integration, and grub2-bls and systemd-boot, through a drop-in in /etc/kernel/cmdline.d/
  that sdbootutil adds to every boot entry. Any other loader, or none, is not configured.

  Set CONFIGURE_BOOTLOADER=false in the package env on the custom resource to skip this
  step and its checks, and set the kernel arguments by another route.
EOF
    exit 1
}

fail_no_placeholder() {
    cat <<EOF
ERROR: ${GRUB_DEFAULTS} does not pass \$tuned_params to the kernel, so the profile's
  [bootloader] cmdline cannot reach the booted kernel.

  tuned's bootloader plugin appends that reference to GRUB_CMDLINE_LINUX_DEFAULT when it
  applies a profile carrying a [bootloader] stanza. Its absence means the plugin did not
  run, or the line was removed or overridden afterwards.

  Where to look:
    - tuned-adm active
    - cat ${TUNED_BOOTCMDLINE}
    - grep -n tuned ${GRUB_DEFAULTS}
    - /var/log/tuned/tuned.log
EOF
    exit 1
}

# Debian family: write the grub.d drop-in sourcing tuned's file, then regenerate.
configure_dropin() {
    # Not fatal. The drop-in guards on the file, so it starts contributing as soon as
    # tuned writes one, and a profile chain carrying no [bootloader] stanza legitimately
    # produces no bootcmdline at all. configure_bootloader_check.sh reports the mismatch.
    if [[ ! -f "${TUNED_BOOTCMDLINE}" ]]; then
        echo "WARNING: ${TUNED_BOOTCMDLINE} does not exist; the active profile chain resolved no [bootloader] settings"
    fi

    # Deliberately no "content already current, skipping" short-circuit. The drop-in is
    # static but the file it sources is not: changing intent rewrites
    # /etc/tuned/bootcmdline while leaving this file byte-identical, and grub only picks
    # the new value up when it is regenerated. Skipping on unchanged content would leave
    # the node booting the previous intent's cmdline.
    local backup=""
    if [[ -f "${TUNED_GRUB_DROPIN}" ]]; then
        backup="$(mktemp)"
        cp "${TUNED_GRUB_DROPIN}" "${backup}"
    fi

    mkdir -p "$(dirname "${TUNED_GRUB_DROPIN}")"
    printf '%s\n' "${DROPIN_CONTENT}" > "${TUNED_GRUB_DROPIN}"

    if ! regenerate_grub; then
        if [[ -n "${backup}" ]]; then
            mv "${backup}" "${TUNED_GRUB_DROPIN}"
            echo "ERROR: could not regenerate the bootloader config; restored the previous ${TUNED_GRUB_DROPIN}"
        else
            rm -f "${TUNED_GRUB_DROPIN}"
            echo "ERROR: could not regenerate the bootloader config; removed ${TUNED_GRUB_DROPIN}"
        fi
        exit 1
    fi

    if [[ -n "${backup}" ]]; then
        rm -f "${backup}"
    fi

    echo "Wrote ${TUNED_GRUB_DROPIN}; a reboot is required for the profile cmdline to take effect"
}

# A variable tuned resolved into bootcmdline from the active profile chain, or empty.
tuned_bootcmdline_value() {
    local var="$1"
    (
        set +u
        # shellcheck source=/dev/null
        . "${TUNED_BOOTCMDLINE}" 2>/dev/null
        printf '%s' "${!var:-}"
    )
}

# SUSE grub2-bls and systemd-boot: hand tuned's cmdline to sdbootutil as a drop-in.
configure_bls() {
    local cmdline
    cmdline="$(tuned_bootcmdline_value TUNED_BOOT_CMDLINE)"

    # Fatal here, unlike grub2: nothing reads bootcmdline at refresh time on these
    # loaders, so a drop-in written from an empty value would stay empty.
    if [[ -z "${cmdline//[[:space:]]/}" ]]; then
        echo "ERROR: ${TUNED_BOOTCMDLINE} sets no TUNED_BOOT_CMDLINE, so there is nothing to add to the boot entries."
        echo "  Check that tuned applied the profile (tuned-adm active) and that its chain carries a [bootloader] stanza."
        exit 1
    fi

    if ! sdbootutil_reads_dropins; then
        cat <<EOF
ERROR: sdbootutil is missing or does not read /etc/kernel/cmdline.d/, so the profile's
  [bootloader] cmdline cannot reach the boot entries.

  Detected: LOADER_TYPE=$(bootloader_loader_type) in ${BOOTLOADER_SYSCONFIG} on $(os_pretty_name)

  This step never edits /etc/kernel/cmdline. Update sdbootutil to a version that reads
  cmdline.d drop-ins, or set CONFIGURE_BOOTLOADER=false in the package env on the custom
  resource to skip this step and its checks, and set the kernel arguments by another route.
EOF
        exit 1
    fi

    # Without a base file sdbootutil builds the entries on /proc/cmdline, which carries the
    # profile's arguments after the first reboot, so removing the drop-in could not drop them.
    if [[ ! -f "${KERNEL_CMDLINE}" && ! -f "${KERNEL_CMDLINE_USR}" ]]; then
        cat <<EOF
ERROR: neither ${KERNEL_CMDLINE} nor ${KERNEL_CMDLINE_USR} exists, so sdbootutil builds the
  boot entries from /proc/cmdline and the profile's arguments could not be removed again.

  Detected: LOADER_TYPE=$(bootloader_loader_type) in ${BOOTLOADER_SYSCONFIG} on $(os_pretty_name)

  This step never edits /etc/kernel/cmdline. Write the node's base command line there
  first, or set CONFIGURE_BOOTLOADER=false in the package env on the custom resource to
  skip this step and its checks, and set the kernel arguments by another route.
EOF
        exit 1
    fi

    if [[ -n "$(tuned_bootcmdline_value TUNED_BOOT_INITRD_ADD)" ]]; then
        echo "WARNING: the profile sets an initrd overlay (TUNED_BOOT_INITRD_ADD); it is not applied on LOADER_TYPE=$(bootloader_loader_type)"
    fi

    # Rewritten and refreshed on every pass, as on grub2, so an intent change lands.
    apply_kernel_cmdline_dropin "${cmdline}"
    echo "Wrote ${KERNEL_CMDLINE_DROPIN} and refreshed the boot entries; a reboot is required for the profile cmdline to take effect"
}

# SUSE: tuned already wires its cmdline into /etc/default/grub and /etc/grub.d/00_tuned,
# so only confirm that and regenerate grub.cfg from it. BLS loaders go through cmdline.d.
configure_tuned_native() {
    local loader

    loader="$(bootloader_loader_type)"
    case "${loader}" in
        grub2 | grub2-efi) remove_dropin suse ;;
        grub2-bls | systemd-boot)
            if dropin_is_ours; then
                rm -f "${TUNED_GRUB_DROPIN}"
            fi
            configure_bls
            return
            ;;
        *) fail_unsupported_loader "${loader}" ;;
    esac

    if ! tuned_placeholder_present; then
        fail_no_placeholder
    fi

    # Not fatal, as on Debian: 00_tuned emits whatever bootcmdline holds when grub.cfg is
    # generated. configure_bootloader_check.sh reports the mismatch.
    if [[ ! -f "${TUNED_BOOTCMDLINE}" ]]; then
        echo "WARNING: ${TUNED_BOOTCMDLINE} does not exist; the active profile chain resolved no [bootloader] settings"
    fi

    # Deliberately no "grub.cfg already current, skipping" short-circuit either. tuned
    # patches grub.cfg in place when it applies a profile, and whether the linux lines
    # carry $tuned_params depends on how grub.cfg was last generated, which is exactly what
    # SLES 15 SP7 got wrong. Regenerating on every pass makes grub.cfg follow the current
    # /etc/default/grub and bootcmdline, whatever produced the file before.
    if ! refresh_bootloader; then
        echo "ERROR: could not regenerate the bootloader config; the profile cmdline will not apply on the next boot"
        exit 1
    fi

    echo "Regenerated the bootloader config from tuned's settings; a reboot is required for the profile cmdline to take effect"
}

main() {
    local family

    if ! bootloader_requested; then
        echo "Bootloader step switched off via CONFIGURE_BOOTLOADER; nothing to configure"
        return 0
    fi

    family="$(bootloader_os_family)"

    if ! bootloader_enabled; then
        echo "Bootloader drop-in not enabled for this service; nothing to configure"
        remove_dropin "${family}"
        return 0
    fi

    # After the service gate, so an unsupported distribution running a service that never
    # wanted a drop-in is not failed for it.
    case "${family}" in
        debian) configure_dropin ;;
        suse) configure_tuned_native ;;
        *) fail_unsupported_os ;;
    esac
}

main "$@"
