"""Changes a section makes to the machine, each with its restorer registered first.

Volume (set_volume): the default sink is resolved to its PipeWire node id
once, so a sink that changes mid-section (headphones plugged in) isn't the
one put back. Its volume and mute are read, the restorers registered, then
the volume set and the sink unmuted. The level is capped at MAX_VOLUME (30%):
sound is never played louder, whatever a check asks for.

Wi-Fi (drop_wifi): Wi-Fi is soft-blocked with rfkill and unblocked by the
restorer. It is only dropped when there's a rejoin path: every Wi-Fi radio is
unblocked now and a Wi-Fi interface is connected (operstate up), so the
network is a known one iwd or NetworkManager rejoins by itself once the
radio is back. Never over SSH or without a local seat (presence.py), even if
the section forgot to say it's disruptive. rfkill works for the user at the
local seat (systemd gives them /dev/rfkill), so no sudo is needed.

Wi-Fi driver (wifi_link, reload_wifi_driver): the Mac's Wi-Fi driver is
unloaded and loaded again (`sudo -n modprobe -r brcmfmac_wcc brcmfmac`, then
`sudo -n modprobe brcmfmac` on Broadcom Macs; `sudo -n modprobe -r
btcentauri_t6050 apple_centauri_t6050`, then `sudo -n modprobe
apple_centauri_t6050` on T6050 Apple N1 Macs whose device tree and kernel
support warm-reset reload via aurora-silicon/linux#3955, with `btcentauri_t6050`
loaded again by its restorer after the rejoin watch ends), as a boot or
omarchy-mac's resume recovery starts it. Only with a rejoin path: presence allows it (never over SSH, so never over
an SSH session carried by this Wi-Fi, and only at a local seat), the interface
is driven by a supported Mac Wi-Fi driver and associated, and NetworkManager
has it activated on a saved connection set to connect automatically, so
NetworkManager joins that network again by itself once the driver is back.
Restorers are registered before the driver is unloaded: load the Wi-Fi driver
(and any unloaded Bluetooth companion driver, both no-ops when already loaded)
and, after them, bring the original connection back up if it isn't activated
(`nmcli connection up UUID`). The connection is known by its UUID only; its
network name is never read.

Each helper returns a reason when it didn't make the change, for the check's
evidence; None when it did.
"""

from __future__ import annotations

import re
from dataclasses import dataclass

from . import packages, presence
from .session import Context

SINK = "@DEFAULT_AUDIO_SINK@"
MAX_VOLUME = 0.30
NET = "/sys/class/net"
RFKILL_STATE = ["rfkill", "--noheadings", "--raw", "--output", "TYPE,SOFT,HARD"]
WIFI_OFF = ["rfkill", "block", "wlan"]
WIFI_ON = ["rfkill", "unblock", "wlan"]
WIFI_DRIVER = "brcmfmac"
WIFI_DRIVER_MODULES = ("brcmfmac_wcc", "brcmfmac")  # unloaded in this order; brcmfmac_wcc only when loaded
LOAD_WIFI_DRIVER = ["sudo", "-n", "modprobe", WIFI_DRIVER]
CENTAURI_T6050_DRIVER = "apple_centauri_t6050"
CENTAURI_DRIVER = "apple_centauri"
CENTAURI_WARM_RESET_PROPERTIES = ("apple,function-warm-reset", "apple,warm-reset-writes")
# Unload order per supported Mac Wi-Fi driver: companion/holder modules first, Wi-Fi driver last.
WIFI_DRIVERS: dict[str, tuple[str, ...]] = {
    WIFI_DRIVER: WIFI_DRIVER_MODULES,
    CENTAURI_T6050_DRIVER: ("btcentauri_t6050", CENTAURI_T6050_DRIVER),
}
# Companion modules that must be loaded back if they were unloaded alongside the Wi-Fi driver.
WIFI_COMPANION_RELOAD: dict[str, tuple[str, ...]] = {
    CENTAURI_T6050_DRIVER: ("btcentauri_t6050",),
}
# Run as `sh -c SCRIPT`: checks whether the running kernel's apple_centauri_t6050 module carries
# aurora-silicon/linux#3955 ("N1 not in its ROM"), which warm-resets the N1 on module reload.
CENTAURI_T6050_RELOAD_CHECK_SCRIPT = (
    'p=$(modinfo -F filename apple_centauri_t6050 2>/dev/null); '
    '[ -n "$p" ] && [ -r "$p" ] || { echo missing; exit 1; }; '
    'case "$p" in '
    '*.zst) command -v zstd >/dev/null 2>&1 || { echo "nodecompressor zstd"; exit 1; }; '
    'zstd -t -- "$p" >/dev/null 2>&1 || { echo "decompress_error zstd"; exit 1; }; '
    'zstd -dc -- "$p" 2>/dev/null | grep -aF "N1 not in its ROM" >/dev/null ;; '
    '*.xz) command -v xz >/dev/null 2>&1 || { echo "nodecompressor xz"; exit 1; }; '
    'xz -t -- "$p" >/dev/null 2>&1 || { echo "decompress_error xz"; exit 1; }; '
    'xz -dc -- "$p" 2>/dev/null | grep -aF "N1 not in its ROM" >/dev/null ;; '
    '*.gz) command -v gzip >/dev/null 2>&1 || { echo "nodecompressor gzip"; exit 1; }; '
    'gzip -t -- "$p" >/dev/null 2>&1 || { echo "decompress_error gzip"; exit 1; }; '
    'gzip -dc -- "$p" 2>/dev/null | grep -aF "N1 not in its ROM" >/dev/null ;; '
    '*) grep -aF "N1 not in its ROM" -- "$p" >/dev/null ;; '
    'esac && echo supported || echo unsupported'
)
# Run as `sh -c SCRIPT sh INTERFACE`: prints the associated channel's frequency in MHz, nothing else (no network name).
FREQUENCY_SCRIPT = 'iw dev "$1" link 2>/dev/null | awk \'/freq:/ { print int($2); exit }\''
# Run as `sh -c SCRIPT sh INTERFACE`: how many IPv4 addresses (not link-local) the interface has; never the addresses.
ADDRESSES_SCRIPT = 'ip -4 -o address show dev "$1" 2>/dev/null | grep -v " inet 169\\.254\\." | grep -c " inet "'
# Run as `sh -c SCRIPT sh UUID`: brings the connection up unless it's activated already.
RECONNECT_SCRIPT = '[ "$(nmcli -g GENERAL.STATE connection show "$1" 2>/dev/null)" = activated ] || nmcli --wait 45 connection up "$1"'
# Run as `sh -c SCRIPT sh UUID INTERFACE`: waits briefly for an interface whose driver warm-resets
# asynchronously and for NetworkManager/iwd to leave unmanaged/unavailable (10/20), then reconnects.
WAIT_RECONNECT_SCRIPT = (
    'now=$(date +%s); end=$((now + 50)); poll_end=$((now + 15)); '
    '[ "$(timeout 5 nmcli -g GENERAL.STATE connection show "$1" 2>/dev/null)" = activated ] && exit 0; '
    'i=0; while [ "$i" -lt 15 ] && [ "$(date +%s)" -lt "$poll_end" ]; do '
    's=$(timeout 5 nmcli -g GENERAL.STATE device show "$2" 2>/dev/null); '
    'if [ -d "/sys/class/net/$2" ] && [ -n "$s" ]; then '
    'case "$s" in "10 "*|"20 "*) ;; *) break ;; esac; '
    'fi; sleep 1; i=$((i + 1)); done; '
    '[ "$(timeout 5 nmcli -g GENERAL.STATE connection show "$1" 2>/dev/null)" = activated ] && exit 0; '
    'rem=$((end - $(date +%s))); [ "$rem" -gt 35 ] && rem=35; [ "$rem" -lt 1 ] && rem=1; '
    'timeout $((rem + 5)) nmcli --wait "$rem" connection up "$1"'
)

_VOLUME = re.compile(r"^Volume:\s+([0-9]+(?:\.[0-9]+)?)(\s+\[MUTED\])?\s*$")
_NODE = re.compile(r"^id\s+([0-9]+),")


@dataclass(frozen=True)
class Volume:
    node: str
    level: str   # as wpctl printed it, e.g. "0.45"
    muted: bool


def read_volume(ctx: Context) -> Volume | None:
    """The default sink's node id, volume and mute; None without a default sink."""
    inspected = ctx.host.run(["wpctl", "inspect", SINK])
    node = _NODE.match(inspected.stdout.strip().splitlines()[0]) if inspected.returncode == 0 and inspected.stdout.strip() else None
    if node is None:
        return None
    current = ctx.host.run(["wpctl", "get-volume", node.group(1)])
    found = _VOLUME.match(current.stdout.strip()) if current.returncode == 0 else None
    if found is None:
        return None
    return Volume(node.group(1), found.group(1), bool(found.group(2)))


def set_volume(ctx: Context, level: float) -> str | None:
    """Set the default sink to `level` (0-1, capped at 30%) and unmute it; both are put back when the section ends."""
    level = max(0.0, min(level, MAX_VOLUME))
    before = read_volume(ctx)
    if before is None:
        return "no default audio output (wpctl found no sink)"
    changed = ctx.change("the speaker volume", ["wpctl", "set-volume", before.node, f"{level:.2f}"], ["wpctl", "set-volume", before.node, before.level])
    if changed.returncode != 0:
        return f"wpctl couldn't set the volume ({(changed.stderr or changed.stdout).strip() or changed.returncode})"
    if before.muted:
        unmuted = ctx.change("the speaker mute", ["wpctl", "set-mute", before.node, "0"], ["wpctl", "set-mute", before.node, "1"])
        if unmuted.returncode != 0:
            return f"wpctl couldn't unmute the speaker ({(unmuted.stderr or unmuted.stdout).strip() or unmuted.returncode})"
    return None


def wifi_connected(ctx: Context) -> bool:
    """A Wi-Fi interface is associated with a network right now."""
    try:
        names = ctx.host.list_dir(NET)
    except OSError:
        return False
    for name in names:
        try:
            if "wireless" not in ctx.host.list_dir(f"{NET}/{name}"):
                continue
            if ctx.host.read_file(f"{NET}/{name}/operstate").decode("ascii", "replace").strip() == "up":
                return True
        except OSError:
            continue
    return False


def drop_wifi(ctx: Context) -> str | None:
    """Turn Wi-Fi off; it's turned back on (and rejoins) when the section ends."""
    blocked = presence.of(ctx.host, ctx.cache).blocks()
    if blocked:
        return blocked
    state = ctx.host.run(RFKILL_STATE)
    if state.returncode != 0:
        return "rfkill can't read the radios"
    radios = [line.split() for line in state.stdout.splitlines() if line.split()[:1] == ["wlan"]]
    if not radios:
        return "no Wi-Fi radio"
    if any(radio[1:3] != ["unblocked", "unblocked"] for radio in radios):
        return "Wi-Fi is already off"
    if not wifi_connected(ctx):
        return "Wi-Fi isn't connected, so there's no network to rejoin"
    result = ctx.change("Wi-Fi (turned back on to rejoin its network)", WIFI_OFF, WIFI_ON)
    if result.returncode != 0:
        return f"rfkill couldn't turn Wi-Fi off ({(result.stderr or result.stdout).strip() or result.returncode})"
    return None


@dataclass(frozen=True)
class WifiLink:
    """The Wi-Fi connection a driver reload has to come back to."""

    interface: str
    connection: str  # NetworkManager's UUID for it: never reported
    frequency: int | None  # MHz, None if iw couldn't say
    driver: str = WIFI_DRIVER


def frequency_argv(interface: str) -> list[str]:
    return ["sh", "-c", FREQUENCY_SCRIPT, "sh", interface]


def addresses_argv(interface: str) -> list[str]:
    return ["sh", "-c", ADDRESSES_SCRIPT, "sh", interface]


def reconnect_argv(connection: str, interface: str | None = None) -> list[str]:
    if interface is None:
        return ["sh", "-c", RECONNECT_SCRIPT, "sh", connection]
    return ["sh", "-c", WAIT_RECONNECT_SCRIPT, "sh", connection, interface]


def unload_wifi_driver_argv(modules: list[str]) -> list[str]:
    return ["sudo", "-n", "modprobe", "-r", *modules]


def load_wifi_driver_argv(module: str = WIFI_DRIVER) -> list[str]:
    return ["sudo", "-n", "modprobe", module]


def centauri_t6050_reload_check_argv() -> list[str]:
    return ["sh", "-c", CENTAURI_T6050_RELOAD_CHECK_SCRIPT]


def _driver(ctx: Context, interface: str) -> str | None:
    try:
        uevent = ctx.host.read_file(f"{NET}/{interface}/device/uevent").decode("ascii", "replace")
    except OSError:
        return None
    return next((line.partition("=")[2].strip() for line in uevent.splitlines() if line.startswith("DRIVER=")), None)


def _is_live_module(ctx: Context, module: str) -> bool:
    try:  # a loaded module says "live"; a built-in one has no initstate and can't be unloaded
        return ctx.host.read_file(f"/sys/module/{module}/initstate").decode("ascii", "replace").strip() == "live"
    except OSError:
        return False


def _unexpected_holders(ctx: Context, driver: str) -> list[str] | None:
    allowed = set(WIFI_DRIVERS.get(driver, ()))
    try:
        holders = ctx.host.list_dir(f"/sys/module/{driver}/holders")
    except OSError:
        return None
    return [holder for holder in holders if holder not in allowed]


def _centauri_t6050_reload_reason(ctx: Context, interface: str) -> str | None:
    if not _is_live_module(ctx, CENTAURI_T6050_DRIVER):
        return f"{CENTAURI_T6050_DRIVER} isn't loaded as a module, so it can't be reloaded"
    extra = _unexpected_holders(ctx, CENTAURI_T6050_DRIVER)
    if extra is None:
        return f"couldn't read {CENTAURI_T6050_DRIVER}'s module holders, so it can't be unloaded safely"
    if extra:
        return f"{CENTAURI_T6050_DRIVER} is held by {', '.join(extra)}, so it can't be unloaded safely"
    try:
        dt_props = set(ctx.host.list_dir(f"{NET}/{interface}/device/../of_node"))
    except OSError:
        dt_props = set()
    if not all(prop in dt_props for prop in CENTAURI_WARM_RESET_PROPERTIES):
        return (
            f"this Mac's device tree has no warm-reset description for {CENTAURI_T6050_DRIVER}, "
            "so unloading it would leave Wi-Fi and Bluetooth down until reboot"
        )
    probe = ctx.host.run(centauri_t6050_reload_check_argv())
    verdict = probe.stdout.strip()
    if probe.returncode == 0 and verdict == "supported":
        return None
    if verdict == "missing":
        return (
            f"{CENTAURI_T6050_DRIVER}'s module file isn't readable for this running kernel, "
            "so unloading it could leave Wi-Fi and Bluetooth down"
        )
    if verdict.startswith("nodecompressor "):
        tool = verdict.partition(" ")[2].strip() or "a decompressor"
        return (
            f"couldn't inspect {CENTAURI_T6050_DRIVER}'s compressed module file (needs {tool}), "
            "so unloading it was skipped"
        )
    if verdict.startswith("decompress_error "):
        tool = verdict.partition(" ")[2].strip() or "the decompressor"
        return (
            f"couldn't decompress {CENTAURI_T6050_DRIVER}'s module file with {tool}, "
            "so unloading it was skipped"
        )
    if probe.returncode == 0 and verdict == "unsupported":
        return (
            f"{CENTAURI_T6050_DRIVER} on this kernel doesn't warm-reset on reload "
            "(needs aurora-silicon/linux#3955), so unloading it would leave Wi-Fi and Bluetooth down until reboot"
        )
    return (
        f"couldn't verify whether {CENTAURI_T6050_DRIVER} supports warm-reset reload, "
        "so unloading it was skipped"
    )


def wifi_link(ctx: Context) -> tuple[str | None, WifiLink | None]:
    """The rejoin path for a Wi-Fi driver reload: (why there's none, or None; the link to come back to)."""
    blocked = presence.of(ctx.host, ctx.cache).blocks()
    if blocked:
        return blocked, None
    try:
        names = ctx.host.list_dir(NET)
    except OSError:
        return "no network interfaces to look at", None
    interface = None
    driver = None
    centauri_seen = False
    for name in names:
        try:
            if "wireless" not in ctx.host.list_dir(f"{NET}/{name}"):
                continue
        except OSError:
            continue
        found_driver = _driver(ctx, name)
        if found_driver in WIFI_DRIVERS:
            interface = name
            driver = found_driver
            break
        if found_driver == CENTAURI_DRIVER:
            centauri_seen = True
    if interface is None or driver is None:
        if centauri_seen:
            return (
                f"{CENTAURI_DRIVER} doesn't warm-reset and re-boot its firmware on module reload yet, "
                "so unloading it would leave Wi-Fi down until reboot",
                None,
            )
        return (
            f"no Wi-Fi interface driven by {WIFI_DRIVER} or {CENTAURI_T6050_DRIVER} "
            "(the Mac's Broadcom or Apple N1 Wi-Fi)",
            None,
        )
    if driver == CENTAURI_T6050_DRIVER:
        why = _centauri_t6050_reload_reason(ctx, interface)
        if why:
            return why, None
    if not wifi_connected(ctx):
        return "Wi-Fi isn't connected, so there's no network to rejoin", None

    device = ctx.host.run(["nmcli", "-g", "GENERAL.STATE,GENERAL.CON-UUID", "device", "show", interface])
    if device.returncode != 0:
        return "NetworkManager doesn't manage the Wi-Fi, so nothing would rejoin the network", None
    lines = device.stdout.strip().splitlines()
    if len(lines) != 2 or not lines[0].startswith("100 ") or not lines[1].strip():
        return "NetworkManager hasn't activated a Wi-Fi connection, so nothing would rejoin the network", None
    connection = lines[1].strip()
    autoconnect = ctx.host.run(["nmcli", "-g", "connection.autoconnect", "connection", "show", connection])
    if autoconnect.returncode != 0 or autoconnect.stdout.strip() != "yes":
        return "the Wi-Fi connection isn't set to connect automatically, so nothing would rejoin it", None
    addresses = ctx.host.run(addresses_argv(interface)).stdout.strip()
    if not addresses.isdigit() or int(addresses) == 0:
        return "Wi-Fi has no IPv4 address now, so there's nothing to compare a rejoin with", None
    found = ctx.host.run(frequency_argv(interface)).stdout.strip()
    return None, WifiLink(interface, connection, int(found) if found.isdigit() else None, driver=driver)


def reload_wifi_driver(ctx: Context, link: WifiLink) -> tuple[str | None, bool]:
    """Unload and load the Wi-Fi driver; the driver and the connection are put back when the section ends.

    Trusts a WifiLink returned by wifi_link (which already verified device-tree and kernel reload gates).
    Returns (why it wasn't reloaded, or None; whether the driver was unloaded and wouldn't load again).
    """
    blocked = presence.of(ctx.host, ctx.cache).blocks()
    if blocked:
        return blocked, False
    if not packages.sudo_ready(ctx):
        return "reloading the Wi-Fi driver needs sudo, and it wasn't given", False
    driver = link.driver
    if driver not in WIFI_DRIVERS:
        return f"reloading {driver} isn't supported", False
    modules = [module for module in WIFI_DRIVERS[driver] if _is_live_module(ctx, module)]
    if driver not in modules:
        return f"{driver} isn't loaded as a module, so it can't be reloaded", False
    if driver == CENTAURI_T6050_DRIVER:
        extra = _unexpected_holders(ctx, driver)
        if extra is None:
            return f"couldn't read {driver}'s module holders, so it can't be unloaded safely", False
        if extra:
            return f"{driver} is held by {', '.join(extra)}, so it can't be unloaded safely", False
    companions = [module for module in WIFI_COMPANION_RELOAD.get(driver, ()) if module in modules]
    reconnect = reconnect_argv(link.connection, link.interface if driver == CENTAURI_T6050_DRIVER else None)
    ctx.changes.register("the Wi-Fi connection (brought back up if it isn't)", reconnect)
    for companion in reversed(companions):
        ctx.changes.register(f"the Bluetooth driver ({companion}, loaded again)", load_wifi_driver_argv(companion), sudo=True)
    load_driver = load_wifi_driver_argv(driver)
    ctx.changes.register("the Wi-Fi driver (loaded again)", load_driver, sudo=True)
    unloaded = ctx.host.run(unload_wifi_driver_argv(modules))
    if unloaded.returncode != 0:
        return f"modprobe couldn't unload the Wi-Fi driver ({(unloaded.stderr or unloaded.stdout).strip() or unloaded.returncode})", False
    ctx.host.run(["sleep", "1"])
    loaded = ctx.host.run(load_driver)
    if loaded.returncode != 0:
        return f"modprobe couldn't load the Wi-Fi driver again ({(loaded.stderr or loaded.stdout).strip() or loaded.returncode})", True
    # Companion Bluetooth drivers (e.g. btcentauri_t6050) are restored by the registered LIFO
    # restorer after the Wi-Fi rejoin watch finishes (and on Ctrl-C), so Bluetooth probe timing or
    # failure never shifts the Wi-Fi rejoin clock or masks the Wi-Fi first-join verdict.
    return None, False
