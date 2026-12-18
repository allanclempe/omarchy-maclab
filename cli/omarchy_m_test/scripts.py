"""omarchy-mac's own check scripts, wrapped: their PASS/FAIL/SKIP lines become results.

The scripts are vendored in vendor/omarchy-mac/ (see ORIGIN there)
and run through Host.run_bundled:

  mac-check                          every Omarchy stack and reference runs
  apple-audio-check.sh --no-sound    the converged image only (plays and records nothing)
  apple-display-check.sh --read-only the converged image only (changes no brightness)

mac-check runs its root-only checks (boot check, boot-file hashes, snapshots)
through sudo -n and prints SKIP "needs passwordless sudo" without it; those
become skipped results. Each result keeps the script's own lines as evidence.
Lines no result maps (mac-check's INFO lines, pending migrations, core dumps)
are software state rather than hardware results and stay out of the report;
the boot-loader line fills the report's system block.

Nothing they run can hold up the run (host.py): each IPC tool a script calls
has its own time limit, and a "TIMEOUT pactl 15" line (the host's shim) turns
the line right after it, if it's a failed result, into a skip; a script that runs out of time
altogether keeps the results it printed, and the rest are skipped as timed
out. A timeout is never a failure.
"""

from __future__ import annotations

import errno
import re
from dataclasses import dataclass, field

from .host import SHIM_MARKER, CommandResult, Host, TimedOut
from .recording import RecordingMiss
from .system import System

# mac-check id -> check id.
MAC_CHECK = {
    "kernel": "boot.kernel-package",
    "boot-check": "boot.chain",
    "boot-file": "boot.files",
    "repos": "packages.repositories",
    "kernel-repo": "packages.kernel-updates",
    "vendor-firmware": "setup.vendor-firmware",
    "units": "system.failed-units",
    "snapshots": "system.snapshots",
    "displays": "display.outputs",
    "sound-cards": "audio.sound-cards",
    "default-sink": "audio.default-sink",
    "speakersafetyd": "audio.speaker-protection",
    "wifi": "network.wifi",
    "wifi-backend": "network.wifi-backend",
    "bluetooth": "network.bluetooth",
}
# apple-audio-check.sh description -> check id.
AUDIO_CHECK = {
    "speaker amps unlocked this boot": "audio.speaker-amps-unlocked",
    "speaker DSP sink present": "audio.speaker-dsp",
    "mic mapper running": "audio.microphone-mapping",
}
# apple-display-check.sh description -> check id.
DISPLAY_CHECK = {
    "the display controller card exists": "display.controller",
    "appledrm is showing the notch strip": "display.notch-strip",
    "the panel backlight is apple-panel-bl": "display.backlight",
    "ALS and keyboard LED are available": "input.ambient-light",
    # Macs without a keyboard backlight (the MacBook Neo) report the sensor alone.
    "the ambient light sensor reads lux": "input.ambient-light",
    "the ALS keyboard loop runs": "input.auto-keyboard-light",
}

# The automatic keyboard light (omarchy-brightness-keyboard-auto and its user unit) came with the omarchy-mac line;
# Omarchy doesn't ship it yet. Without the tool, apple-display-check fails both lines that call it: the light sensor
# is then judged by its lux reading alone. The loop is left as the script reports it, with the tool's absence noted
# in its evidence. With the tool installed, both lines are judged as the script reports them. On Macs whose keyboard
# LED carries a prefix (e.g. apple::kbd_backlight, white:kbd_backlight), the vendored script skips both lines and
# _keyboard_auto stands in while apple-display-check.sh checks only bare kbd_backlight.
LEDS_CLASS = "/sys/class/leds"
KEYBOARD_AUTO_LUX = "the ambient light sensor reads lux"
KEYBOARD_AUTO = "omarchy-brightness-keyboard-auto"
KEYBOARD_AUTO_AVAILABLE_CMD = [KEYBOARD_AUTO, "--available"]
KEYBOARD_AUTO_ACTIVE_CMD = ["systemctl", "--user", "is-active", "--quiet", f"{KEYBOARD_AUTO}.service"]
KEYBOARD_AUTO_AVAILABLE = "ALS and keyboard LED are available"
KEYBOARD_AUTO_LOOP = "the ALS keyboard loop runs"
KEYBOARD_AUTO_COMMAND = ["sh", "-c", f"command -v {KEYBOARD_AUTO}"]
KEYBOARD_AUTO_UNIT = ["systemctl", "--user", "show", f"{KEYBOARD_AUTO}.service", "--property=LoadState", "--value"]
KEYBOARD_AUTO_MISSING = f"{KEYBOARD_AUTO} isn't installed: Omarchy doesn't ship the automatic keyboard light yet"

# apple-display-check reads the strip from appledrm's show_notch parameter. Kernels newer than the parameter drop it
# ("appledrm: unknown parameter 'show_notch' ignored"): runtime policy lives in /sys/class/drm/card*-eDP-*/notch
# ("shown" or "hidden"), the boot loader's choice in /chosen (aurora,show-notch, falling back to asahi,show-notch),
# and when neither is present the built-in panel's native mode tells whether the notch rows are included. Without
# the parameter the script's line fails on every Mac, so the strip is judged from what is left: no notch on the
# board (skipped), live DRM notch sysfs, /chosen, then the panel's native mode.
NOTCH_STRIP = "appledrm is showing the notch strip"
NOTCH_PARAMETER = "/sys/module/appledrm/parameters/show_notch"
NOTCH_CHOSEN_DIR = "/proc/device-tree/chosen"
NOTCH_CHOSEN_NAMES = ("aurora,show-notch", "asahi,show-notch")
DRM = "/sys/class/drm"
# The built-in panels' native modes with the notch rows: 14" and 16" MacBook Pro (including PROLED XDR
# 3024x1986 and 3472x2266), 13" and 15" MacBook Air (M2 on). Without the strip each is shorter: 1890, 2160,
# 1600 and 1800 rows.
NOTCH_PANEL_MODES = {
    "3024x1964", "3024x1986",
    "3456x2234", "3472x2266",
    "2560x1664", "2880x1864",
}
_MODE = re.compile(r"^[0-9]+x[0-9]+$")
_DRM_EDP = re.compile(r"^card(\d+)-eDP-(\d+)$")
_CHOSEN_FALSE_LABELS = frozenset({b"0", b"n", b"no", b"false", b"off"})

# Lab-only auto-unlock (scripts/lab-only-autounlock, docs/encrypted-macs.md) adds one key slot for a key file
# the initramfs carries, which omarchy-apple-silicon-boot-check counts as the throwaway provisioning slot. It is
# on when its mkinitcpio drop-in carries /etc/cryptsetup-keys.d/<volume>.key and this boot's command line gave
# the volume that key: rd.luks.name=<uuid>=<volume> and rd.luks.key=<uuid>=<that key>. That the key file really
# opens the extra slot goes unchecked: that takes `cryptsetup open --test-passphrase`, and the tool runs cryptsetup
# only for status and isLuks (safety.py), so the result says the slot wasn't verified.
EXTRA_KEYSLOT = re.compile(r"throwaway LUKS keyslot still present after provisioning \((\d+) keyslots, expected (\d+)\)")
AUTOUNLOCK_DROPIN = "/etc/mkinitcpio.conf.d/99-lab-only-autounlock.conf"
AUTOUNLOCK_KEY = re.compile(r"FILES\+=\((/etc/cryptsetup-keys\.d/([A-Za-z0-9_-]+)\.key)\)")
CMDLINE = "/proc/cmdline"
AUTOUNLOCK_PRESENT = "lab-only auto-unlock key slot present (scripts/lab-only-autounlock)"
AUTOUNLOCK_UNVERIFIED = ("the extra key slot wasn't verified as the lab's auto-unlock key: omarchy-m-test never opens"
                         " the disk with a key, so only the drop-in and this boot's rd.luks.key= say it is")

_MAC_CHECK_LINE = re.compile(r"^(PASS|FAIL|WARN|SKIP|INFO)\s+(\S+)\s+(.*?)\s*$")
_AUDIO_LINE = re.compile(r"^(PASS|FAIL) (.+?)\s*$")
_DISPLAY_LINE = re.compile(r"^(ok|FAIL) - (.+?)\s*$")
TIMED_OUT = "TIMEOUT"  # a line's status after the shim's marker: skipped, and so is its result (unless another line failed)
_TIMEOUT_LINE = re.compile(rf"^{SHIM_MARKER} (\S+) (\d+|-)$")


@dataclass
class ScriptResults:
    results: list[dict] = field(default_factory=list)
    boot_loader: str = "unknown"


def _result(check_id: str, status: str, evidence: list[str]) -> dict:
    return {"id": check_id, "kind": "automatic", "status": status, "evidence": evidence}


def _from_lines(check_id: str, lines: list[tuple[str, str]], nothing: str) -> dict:
    """One result from a script's (status, line) pairs for it: any FAIL fails, any timeout or all SKIP skips."""
    if not lines:
        return _result(check_id, "skip", [nothing])
    statuses = {status for status, _ in lines}
    if "FAIL" in statuses:
        status = "fail"
    elif TIMED_OUT in statuses or statuses == {"SKIP"}:
        status = "skip"
    else:
        status = "pass"
    return _result(check_id, status, [line for _, line in lines])


def _lines(run: CommandResult):
    """A script's output lines, each with the timeout the shim reported just before it, if any: (line, timeout).

    Only the line right after the marker gets it: a check's result line follows its own command's
    timeout at once, and anything the script prints in between (a diagnostic's output, a note)
    breaks the link, so a diagnostic's timeout rarely lands on another check's failure. When it does,
    the skipped result still shows the FAIL line in its evidence.
    """
    timeout = None
    for raw in run.stdout.splitlines():
        marker = _TIMEOUT_LINE.match(raw.strip())
        if marker:
            program, seconds = marker.groups()
            timeout = f"{program} timed out" + (f" after {seconds}s" if seconds != "-" else "")
            continue
        yield raw, timeout
        timeout = None


def _timed_out(status: str, raw: str, timeout: str | None) -> tuple[str, str]:
    """A failing line after a program timed out: skipped, with the timeout as its evidence."""
    if timeout and status in ("FAIL", "WARN"):
        return TIMED_OUT, f"skip: {timeout} ({raw.rstrip()})"
    return status, raw.rstrip()


def _why_not(name: str, run) -> str:
    if run.timed_out:
        return f"skip: {name} timed out after {run.timed_out}s"
    detail = (run.stderr.strip().splitlines() or run.stdout.strip().splitlines() or [f"exit {run.returncode}"])[-1]
    return f"{name} didn't run: {detail}"


def _read(host: Host, path: str) -> str | None:
    try:
        return host.read_file(path).decode("utf-8", "replace")
    except OSError:
        return None


def _lab_autounlock(host: Host) -> bool:
    """Lab-only auto-unlock is enabled and unlocked this boot's root volume."""
    dropin = (_read(host, AUTOUNLOCK_DROPIN) or "").strip()
    found = AUTOUNLOCK_KEY.fullmatch(dropin)
    if not found:
        return False
    key, volume = found.groups()
    words = (_read(host, CMDLINE) or "").split()
    uuids = {word.split("=")[1] for word in words if re.fullmatch(rf"rd\.luks\.name=[^=]+={re.escape(volume)}", word)}
    return any(f"rd.luks.key={uuid}={key}" in words for uuid in uuids)


def _boot_check(host: Host, lines: list[tuple[str, str]]) -> list[tuple[str, str]]:
    """boot-check's lines, with the one extra key slot lab-only auto-unlock adds skipped rather than failed.

    The boot check stops at its first problem, so the rest of the boot chain goes unchecked: skipped, not passed.
    Any other extra slot still fails.
    """
    for i, (status, raw) in enumerate(lines):
        extra = EXTRA_KEYSLOT.search(raw) if status == "FAIL" else None
        if extra and _lab_autounlock(host):
            slots, expected = int(extra[1]), int(extra[2])
            if slots == expected + 1:
                return [*lines[:i], ("SKIP", raw), ("SKIP", f"{AUTOUNLOCK_PRESENT}: it is the extra key slot"),
                        ("SKIP", AUTOUNLOCK_UNVERIFIED),
                        ("SKIP", "the boot check stops there, so the rest of the boot chain wasn't checked"), *lines[i + 1:]]
            if slots > expected + 1:
                return [*lines[:i + 1], (status, f"{AUTOUNLOCK_PRESENT}: it is one of the extra key slots, not all of them"), *lines[i + 1:]]
    return lines


def _keyboard_auto_state(host: Host) -> tuple[str, str | None]:
    """Return ('missing', None), ('present', None), ('timed_out', reason), or ('unknown', reason) for omarchy-brightness-keyboard-auto."""
    try:
        command = host.run(KEYBOARD_AUTO_COMMAND)
    except TimedOut as stopped:
        return "timed_out", f"sh timed out after {stopped.seconds}s"
    if command.timed_out:
        return "timed_out", f"sh timed out after {command.timed_out}s"
    if command.returncode not in (1, 127) or command.stdout.strip():
        return "present", None
    try:
        unit = host.run(KEYBOARD_AUTO_UNIT)
    except TimedOut as stopped:
        return "timed_out", f"systemctl timed out after {stopped.seconds}s"
    if unit.timed_out:
        return "timed_out", f"systemctl timed out after {unit.timed_out}s"
    if unit.returncode == 0 and unit.stdout.strip() == "not-found":
        return "missing", None
    if unit.returncode != 0:
        detail = (unit.stderr.strip().splitlines() or unit.stdout.strip().splitlines() or [f"exit {unit.returncode}"])[-1]
        return "unknown", f"systemctl couldn't check {KEYBOARD_AUTO} unit ({detail})"
    return "present", None


def _has_named_kbd_backlight(host: Host) -> bool:
    """A keyboard backlight LED exists under /sys/class/leds matching *kbd_backlight."""
    try:
        leds = host.list_dir(LEDS_CLASS)
    except OSError:
        return False
    return any(name.endswith("kbd_backlight") for name in leds)


def _run_keyboard_auto_check(host: Host, argv: list[str], program: str, label: str, *, fail_on_exit: int | None = None) -> tuple[str, str]:
    try:
        run = host.run(argv)
    except TimedOut as stopped:
        return TIMED_OUT, f"skip: {program} timed out after {stopped.seconds}s (FAIL - {label})"
    if run.timed_out:
        return TIMED_OUT, f"skip: {program} timed out after {run.timed_out}s (FAIL - {label})"
    if run.returncode == 0:
        return "PASS", f"ok - {label}"
    if fail_on_exit is not None and run.returncode != fail_on_exit:
        detail = (run.stderr.strip().splitlines() or run.stdout.strip().splitlines() or [f"exit {run.returncode}"])[-1]
        return "SKIP", f"skip: {program} couldn't check {label} ({detail})"
    return "FAIL", f"FAIL - {label}"


def _keyboard_auto(host: Host, found: dict[str, list[tuple[str, str]]]) -> dict[str, list[tuple[str, str]]]:
    """apple-display-check's lines, adjusted for two cases:
    - Macs whose keyboard LED uses a prefixed name (apple::kbd_backlight, white:kbd_backlight), which the
      vendored apple-display-check.sh skips because it tests only /sys/class/leds/kbd_backlight;
    - Macs where omarchy-brightness-keyboard-auto isn't installed yet, so the lux reading alone judges
      input.ambient-light while input.auto-keyboard-light fails with the tool's absence noted.
    """
    if KEYBOARD_AUTO_AVAILABLE not in found and KEYBOARD_AUTO_LOOP not in found:
        # Stands in for apple-display-check.sh:88 while it checks only bare kbd_backlight.
        if KEYBOARD_AUTO_LUX not in found or not _has_named_kbd_backlight(host):
            return found
        adjusted = dict(found)
        state, why = _keyboard_auto_state(host)
        if state == "timed_out":
            adjusted[KEYBOARD_AUTO_AVAILABLE] = [(TIMED_OUT, f"skip: {why} (FAIL - {KEYBOARD_AUTO_AVAILABLE})")]
            adjusted[KEYBOARD_AUTO_LOOP] = [(TIMED_OUT, f"skip: {why} (FAIL - {KEYBOARD_AUTO_LOOP})")]
            return adjusted
        if state == "unknown":
            adjusted[KEYBOARD_AUTO_AVAILABLE] = [("SKIP", f"skip: {why}")]
            adjusted[KEYBOARD_AUTO_LOOP] = [("SKIP", f"skip: {why}")]
            return adjusted
        if state == "missing":
            adjusted[KEYBOARD_AUTO_LOOP] = [("FAIL", f"FAIL - {KEYBOARD_AUTO_LOOP}"), ("INFO", KEYBOARD_AUTO_MISSING)]
            return adjusted
        adjusted[KEYBOARD_AUTO_AVAILABLE] = [_run_keyboard_auto_check(host, KEYBOARD_AUTO_AVAILABLE_CMD, KEYBOARD_AUTO, KEYBOARD_AUTO_AVAILABLE)]
        adjusted[KEYBOARD_AUTO_LOOP] = [_run_keyboard_auto_check(host, KEYBOARD_AUTO_ACTIVE_CMD, "systemctl", KEYBOARD_AUTO_LOOP, fail_on_exit=3)]
        return adjusted
    if not any(status == "FAIL" for status, _ in found.get(KEYBOARD_AUTO_AVAILABLE, [])):
        return found
    state, why = _keyboard_auto_state(host)
    if state == "timed_out":
        adjusted = dict(found)
        adjusted[KEYBOARD_AUTO_AVAILABLE] = [
            (TIMED_OUT, f"skip: {why} ({raw})") if status == "FAIL" else (status, raw)
            for status, raw in found[KEYBOARD_AUTO_AVAILABLE]
        ]
        if KEYBOARD_AUTO_LOOP in found:
            adjusted[KEYBOARD_AUTO_LOOP] = [
                (TIMED_OUT, f"skip: {why} ({raw})") if status == "FAIL" else (status, raw)
                for status, raw in found[KEYBOARD_AUTO_LOOP]
            ]
        return adjusted
    if state == "unknown":
        adjusted = dict(found)
        adjusted[KEYBOARD_AUTO_AVAILABLE] = [
            ("SKIP", f"skip: {why} ({raw})") if status == "FAIL" else (status, raw)
            for status, raw in found[KEYBOARD_AUTO_AVAILABLE]
        ]
        if KEYBOARD_AUTO_LOOP in found:
            adjusted[KEYBOARD_AUTO_LOOP] = [
                ("SKIP", f"skip: {why} ({raw})") if status == "FAIL" else (status, raw)
                for status, raw in found[KEYBOARD_AUTO_LOOP]
            ]
        return adjusted
    if state != "missing":
        return found
    adjusted = dict(found)
    adjusted[KEYBOARD_AUTO_AVAILABLE] = [*(("SKIP", raw) if status == "FAIL" else (status, raw)
                                          for status, raw in found[KEYBOARD_AUTO_AVAILABLE]), ("SKIP", KEYBOARD_AUTO_MISSING)]
    if KEYBOARD_AUTO_LOOP in found:
        adjusted[KEYBOARD_AUTO_LOOP] = [*found[KEYBOARD_AUTO_LOOP], ("INFO", KEYBOARD_AUTO_MISSING)]
    return adjusted


def _edp_sort_key(name: str) -> tuple[int, int, str]:
    match = _DRM_EDP.match(name)
    if match:
        return int(match.group(1)), int(match.group(2)), name
    return (10**9, 10**9, name)


def _read_checked(host: Host, path: str, *, allow_enodev: bool = False) -> tuple[str, bytes | None]:
    """Read path distinguishing present ('ok'), confirmed absent ('missing'), and unreadable/unrecorded ('error')."""
    try:
        return "ok", host.read_file(path)
    except FileNotFoundError:
        return "missing", None
    except OSError as exc:
        if allow_enodev and exc.errno == errno.ENODEV:
            return "missing", None
        return "error", None
    except RecordingMiss:
        return "error", None


def _parameter_missing(host: Host, path: str) -> bool:
    """True only when path is absent (FileNotFoundError); unreadable or unrecorded keeps the script's answer."""
    state, _ = _read_checked(host, path)
    return state == "missing"


def _edp_connectors(host: Host) -> list[str] | None:
    """eDP connectors under /sys/class/drm, sorted deterministically and preferring connected ones.

    Returns [] when /sys/class/drm is absent, or None when listing fails due to an error/unrecorded dir.
    """
    try:
        names = sorted((name for name in host.list_dir(DRM) if "-eDP-" in name), key=_edp_sort_key)
    except FileNotFoundError:
        return []
    except (OSError, RecordingMiss):
        return None
    connected: list[str] = []
    unknown: list[str] = []
    disconnected: list[str] = []
    for name in names:
        state, raw = _read_checked(host, f"{DRM}/{name}/status")
        status = raw.decode("utf-8", "replace").strip() if state == "ok" and raw is not None else ""
        if status == "connected":
            connected.append(name)
        elif status == "disconnected":
            disconnected.append(name)
        else:
            unknown.append(name)
    return connected or unknown or disconnected


def _drm_notch(host: Host) -> tuple[str, str | None, bool | None]:
    """Live kernel notch state from /sys/class/drm/card*-eDP-*/notch.

    Returns ('ok', connector, shown), ('missing', None, None) when confirmed absent (ENOENT/ENODEV),
    or ('error', None, None) when an authoritative read failed or returned an unrecognized value.
    """
    connectors = _edp_connectors(host)
    if connectors is None:
        return "error", None, None
    for name in connectors:
        state, raw = _read_checked(host, f"{DRM}/{name}/notch", allow_enodev=True)
        if state == "error":
            return "error", None, None
        if state == "missing":
            continue
        assert raw is not None
        value = raw.decode("utf-8", "replace").strip()
        if value == "shown":
            return "ok", name, True
        if value == "hidden":
            return "ok", name, False
        return "error", None, None
    return "missing", None, None


def _chosen_cstr(value: bytes) -> bytes | None:
    """First non-empty NUL-terminated C string from a /chosen property, matching aurora_chosen_read_string()."""
    nul = value.find(0)
    if nul <= 0:
        return None
    return value[:nul]


def is_notch_chosen_path(path: str) -> bool:
    return any(path == f"{NOTCH_CHOSEN_DIR}/{name}" for name in NOTCH_CHOSEN_NAMES)


def notch_chosen_projection(value: bytes) -> bytes:
    """Canonical privacy-safe projection of /chosen/*show-notch for recordings, preserving precedence and verdict."""
    cstr = _chosen_cstr(value)
    if cstr is None:
        return b"" if not value else b"\x00"
    if cstr == b"1":
        return b"1\x00"
    lower = cstr.lower()
    if lower in _CHOSEN_FALSE_LABELS:
        return lower + b"\x00"
    return b"other\x00"


def _chosen_shows_notch(host: Host) -> tuple[str, bool | None, str]:
    """The boot loader's choice from /chosen (aurora,show-notch, then asahi,show-notch).

    Returns ('ok', shown, detail), ('missing', None, ''), or ('error', None, '') when reading failed.
    Matches dcp_boot_show_notch() / aurora_chosen_read_string(): prefers aurora,show-notch and falls back to
    asahi,show-notch when the preferred property is absent, empty, NUL-only, or unterminated. Only the
    NUL-terminated string "1" shows the notch; any other present value ("0", "n", "false", "off",
    empty, NUL-only, unterminated, or binary) hides it.
    """
    invalid: tuple[str, bytes] | None = None
    for name in NOTCH_CHOSEN_NAMES:
        state, value = _read_checked(host, f"{NOTCH_CHOSEN_DIR}/{name}")
        if state == "error":
            return "error", None, ""
        if state != "ok" or value is None:
            continue
        cstr = _chosen_cstr(value)
        if cstr is None:
            if invalid is None:
                invalid = (name, value)
            continue
        if cstr == b"1":
            return "ok", True, f"/chosen {name} is 1"
        lower = cstr.lower()
        if lower in _CHOSEN_FALSE_LABELS:
            return "ok", False, f"/chosen {name} is {lower.decode('ascii')}"
        return "ok", False, f"/chosen {name} does not enable the notch"
    if invalid is not None:
        name, value = invalid
        detail = f"/chosen {name} is empty" if not value else f"/chosen {name} is not a NUL-terminated '1'"
        return "ok", False, detail
    return "missing", None, ""


def _panel_mode(host: Host) -> str | None:
    """The built-in panel's first (preferred) mode, as WxH."""
    connectors = _edp_connectors(host)
    if not connectors:
        return None
    for name in connectors:
        state, raw = _read_checked(host, f"{DRM}/{name}/modes")
        if state != "ok" or raw is None:
            continue
        modes = raw.decode("utf-8", "replace").split()
        if modes and _MODE.match(modes[0]):
            return modes[0]
    return None


def _notch_strip(host: Host, has_notch: bool | None, found: dict[str, list[tuple[str, str]]]) -> dict[str, list[tuple[str, str]]]:
    """apple-display-check's strip line, judged without show_notch when this kernel has no such parameter.

    A failed line is only looked into when /sys/module/appledrm/parameters/show_notch is missing: with the parameter
    present (or unreadable), the script's answer stands. A Mac the catalogue says has no notch skips the check.
    On the others, /sys/class/drm/card*-eDP-*/notch gives the live kernel policy first; if absent, /chosen
    (aurora,show-notch, falling back to asahi,show-notch) gives the boot loader's choice, and when neither is
    present the panel's native mode does (the full height of a notched panel is the strip shown). If an
    authoritative probe fails with an I/O or replay error, or none of these apply, the script's failure stands.
    """
    lines = found.get(NOTCH_STRIP, [])
    if not any(status == "FAIL" for status, _ in lines) or not _parameter_missing(host, NOTCH_PARAMETER):
        return found
    if has_notch is False:
        status, note = "SKIP", "this Mac has no notch; this kernel has no appledrm show_notch parameter"
    elif has_notch is None:
        return found
    else:
        prefix = "this kernel has no appledrm show_notch parameter"
        drm_state, connector, drm_shown = _drm_notch(host)
        if drm_state == "error":
            return found
        if drm_state == "ok" and connector is not None and drm_shown is not None:
            state = "shown" if drm_shown else "hidden"
            if drm_shown:
                status, note = "PASS", f"{prefix}; {DRM}/{connector}/notch is {state}"
            else:
                return {**found, NOTCH_STRIP: [*lines, ("FAIL", f"{prefix}; {DRM}/{connector}/notch is {state}")]}
        else:
            chosen_state, chosen_shown, detail = _chosen_shows_notch(host)
            if chosen_state == "error":
                return found
            if chosen_state == "ok" and chosen_shown is not None:
                if chosen_shown:
                    status, note = "PASS", f"{prefix}; {detail}"
                else:
                    return {**found, NOTCH_STRIP: [*lines, ("FAIL", f"{prefix}; {detail}")]}
            else:
                mode = _panel_mode(host)
                if mode in NOTCH_PANEL_MODES:
                    status, note = "PASS", f"{prefix}; the panel runs {mode}, the notch rows included"
                else:
                    seen = f"no DRM notch state or /chosen show-notch is set and the panel runs {mode or 'an unknown mode'}"
                    return {**found, NOTCH_STRIP: [*lines, ("FAIL", f"{prefix}; {seen}")]}
    return {**found, NOTCH_STRIP: [*((status, raw) if st == "FAIL" else (st, raw) for st, raw in lines), (status, note)]}


def mac_check(host: Host) -> ScriptResults:
    run = host.run_bundled("mac-check")
    found: dict[str, list[tuple[str, str]]] = {}
    boot_loader = "unknown"
    for raw, timeout in _lines(run):
        match = _MAC_CHECK_LINE.match(raw)
        if not match:
            continue
        status, key, detail = match.groups()
        if key == "boot-loader":
            boot_loader = "limine" if detail.startswith("Limine") else "grub" if detail.startswith("GRUB") else "unknown"
        if key in MAC_CHECK:
            found.setdefault(key, []).append(_timed_out(status, raw, timeout))
    if "boot-check" in found:
        found["boot-check"] = _boot_check(host, found["boot-check"])
    ran = (bool(found) or run.returncode in (0, 1)) and not run.timed_out
    results = [
        _from_lines(check_id, found.get(key, []), f"mac-check reported nothing for {key}" if ran else _why_not("mac-check", run))
        for key, check_id in MAC_CHECK.items()
    ]
    return ScriptResults(results, boot_loader)


def _manual_check(host: Host, system: System, name: str, args: list[str], pattern: re.Pattern, mapping: dict[str, str],
                  adjust=None) -> list[dict]:
    if system.stack != "converged":
        why = f"{name} checks the converged image's omarchy-mac integration; not run on {system.describe()}"
        return [_result(check_id, "skip", [why]) for check_id in mapping.values()]
    run = host.run_bundled(name, args)
    found: dict[str, list[tuple[str, str]]] = {}
    for raw, timeout in _lines(run):
        match = pattern.match(raw)
        if match and match.group(2) in mapping:
            status = "PASS" if match.group(1) == "ok" else match.group(1)
            found.setdefault(match.group(2), []).append(_timed_out(status, raw, timeout))
    if adjust:
        found = adjust(host, found)
    ran = (bool(found) or run.returncode in (0, 1)) and not run.timed_out
    # A check several descriptions map to gets one result from all their lines.
    results = []
    for check_id in dict.fromkeys(mapping.values()):
        described = [description for description, mapped in mapping.items() if mapped == check_id]
        lines = [line for description in described for line in found.get(description, [])]
        nothing = f"{name} reported nothing for {described[0]!r}" if ran else _why_not(name, run)
        results.append(_from_lines(check_id, lines, nothing))
    return results


def audio_check(host: Host, system: System) -> list[dict]:
    return _manual_check(host, system, "apple-audio-check", ["--no-sound"], _AUDIO_LINE, AUDIO_CHECK)


def display_check(host: Host, system: System, has_notch: bool | None = None) -> list[dict]:
    """has_notch: the catalogue's fact for this board (None when it doesn't know)."""
    def adjust(host: Host, found: dict[str, list[tuple[str, str]]]) -> dict[str, list[tuple[str, str]]]:
        return _notch_strip(host, has_notch, _keyboard_auto(host, found))

    return _manual_check(host, system, "apple-display-check", ["--read-only"], _DISPLAY_LINE, DISPLAY_CHECK, adjust)
