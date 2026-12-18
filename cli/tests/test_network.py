"""Seam A: the Network section's live checks, the Wi-Fi first join and Bluetooth pairing, with scripted answers.

The whole CLI runs against the recorded M2 Max, only the Network section
(tests/live_mac.py models its Wi-Fi driver, its NetworkManager connection
and what the join watch sees after a reload, so the tests can check the
driver and the connection were put back). The recorded first-join failure is
the M2's own (6 GHz, connected, no lease); the good first join is what
omarchy-mac's check saw with its fix (5 GHz, an address in 2.6 s).
"""

from __future__ import annotations

import copy
import json
import os
import shutil
import subprocess
import tempfile
import unittest

from omarchy_m_test import changes, network
from omarchy_m_test.app import main
from omarchy_m_test.host import CommandResult, bundled_argv
from omarchy_m_test.recording import ENDED, EOF
from omarchy_m_test.safety import refusal
from tests.live_mac import (
    CONNECTION, FAILED_JOIN, LOAD, RECONNECT, UEVENT, UNLOAD, WATCH, WLAN, LiveMac, MacState, live_recording,
)
from tests.test_audio_display import SECTIONS, answer, run
from tests.test_interactive import ARGS, ENTER, check, prompts, report

RELOAD_PROMPT = network.RELOAD_QUESTION + " [Y/n] "
PAIRING_PROMPT = network.PAIRING_QUESTION + " [Y/n/s] "
FIRST_JOIN = network.FIRST_JOIN
CENTAURI_T6050 = changes.CENTAURI_T6050_DRIVER
CENTAURI_UNLOAD = changes.unload_wifi_driver_argv(["btcentauri_t6050", CENTAURI_T6050])
CENTAURI_UNLOAD_WIFI_ONLY = changes.unload_wifi_driver_argv([CENTAURI_T6050])
CENTAURI_LOAD = changes.load_wifi_driver_argv(CENTAURI_T6050)
CENTAURI_BT_LOAD = changes.load_wifi_driver_argv("btcentauri_t6050")
CENTAURI_RECONNECT = changes.reconnect_argv(CONNECTION, WLAN)
CENTAURI_RELOAD_CHECK = changes.centauri_t6050_reload_check_argv()
CENTAURI_ROOT_OF_NODE = f"/sys/class/net/{WLAN}/device/../of_node"


def first_join(answers=("s", "y"), **kwargs) -> tuple[LiveMac, dict]:
    host = run("network", answers, **kwargs)
    return host, check(host, FIRST_JOIN)


def with_mac_check_line(rec: dict, old: str, new: str) -> dict:
    rec = copy.deepcopy(rec)
    entry = next(e for e in rec["commands"] if e["argv"] == bundled_argv("mac-check"))
    assert old in entry["stdout"]
    entry["stdout"] = entry["stdout"].replace(old, new)
    return rec


# -- the first join after the driver starts ---------------------------------------------

class FirstJoinTest(unittest.TestCase):
    def assert_put_back(self, host: LiveMac) -> None:
        self.assertTrue(host.state.wifi_driver)
        self.assertTrue(host.state.connection_active)

    def test_a_good_first_join_records_when_it_joined_and_when_traffic_arrived(self):
        host, result = first_join()

        self.assertEqual((result["kind"], result["status"]), ("automatic", "pass"))
        self.assertEqual(result["classification"]["outcome"], "works")
        self.assertEqual((result["classification"]["feature"], result["classification"]["layer"]), ("wifi-5ghz-first-join", "omarchy"))
        self.assertEqual(result["evidence"], [
            "before: associated on 5 GHz (5240 MHz) with an address, on a NetworkManager connection that connects automatically",
            "reloaded the Wi-Fi driver (brcmfmac); watched the rejoin for 45 s",
            "first join: associated 2.12 s after the driver loaded",
            "first join: an address (traffic) arrived 2.60 s after the driver loaded, 0.48 s after associating",
            "band: 5 GHz (5240 MHz)",
            "joins: 1",
        ])
        commands = host.commands_run
        self.assertLess(commands.index(UNLOAD), commands.index(LOAD))
        self.assertLess(commands.index(LOAD), commands.index(WATCH))
        self.assertLess(host.output.index("Wi-Fi drops now"), host.output.index(RELOAD_PROMPT))
        self.assert_put_back(host)

    def test_the_recorded_first_join_failure_connects_without_traffic_and_fails(self):
        host, result = first_join(state=MacState(join=FAILED_JOIN))

        self.assertEqual((result["status"], result["classification"]["outcome"]), ("fail", "fails"))
        self.assertEqual(result["evidence"][2:], [
            "first join: associated 1.87 s after the driver loaded",
            "first join: associated but no address (no traffic) in the 43.13 s it stayed associated",
            "band at the end: 6 GHz (6135 MHz)",
            "joins: 1",
        ])
        # The connection didn't come back by itself: the restorer brought it up once the section ended.
        self.assertEqual(host.commands_run[-1], RECONNECT)
        self.assert_put_back(host)

    def test_a_first_join_that_drops_before_any_traffic_fails_even_if_a_later_join_gets_an_address(self):
        join = "up 150\ndown 900\nup 1100\naddress 1400\nfreq 5240\nconnection same\n"
        _, result = first_join(state=MacState(join=join))

        self.assertEqual(result["status"], "fail")
        self.assertIn("first join: no address (no traffic) before it dropped 9.00 s after the driver loaded", result["evidence"])
        self.assertIn("join 2: an address arrived 14.00 s after the driver loaded", result["evidence"])
        self.assertIn("joins: 2", result["evidence"])

    def test_a_stalled_first_join_still_fails_when_networkmanager_then_joins_another_network(self):
        # boot-1-failure.log's shape: connected, 43 s without a lease, then another saved network got one.
        join = "up 20\ndown 4300\nup 4310\naddress 4360\nfreq 2412\nconnection other\n"
        host, result = first_join(state=MacState(join=join))

        self.assertEqual(result["status"], "fail")
        self.assertIn("first join: no address (no traffic) before it dropped 43.00 s after the driver loaded", result["evidence"])
        self.assertIn("band at the end: 2.4 GHz (2412 MHz)", result["evidence"])

    def test_a_built_in_driver_isnt_reloaded(self):
        rec = live_recording()
        rec["files"]["/sys/module/brcmfmac/initstate"] = None
        host, result = first_join(rec=rec)

        self.assert_not_reloaded(host, result, "brcmfmac isn't loaded as a module", asked=True)

    def test_no_join_at_all_fails(self):
        host, result = first_join(state=MacState(join="timeout 4500\nconnection other\n"))

        self.assertEqual(result["status"], "fail")
        self.assertIn("no join: Wi-Fi didn't associate within 45 s of the driver loading", result["evidence"][-1])
        self.assert_put_back(host)

    def test_joining_another_saved_network_is_skipped_and_the_original_brought_back(self):
        host, result = first_join(state=MacState(join="up 200\naddress 300\nfreq 2412\nconnection other\n"))

        self.assertEqual(result["status"], "skip")
        self.assertIn("NetworkManager joined another saved network", result["evidence"][-1])

    def test_the_connection_is_known_by_uuid_only_and_never_reported(self):
        host, _ = first_join()

        self.assertNotIn(CONNECTION, json.dumps(report(host)))
        self.assertNotIn("<uuid>", json.dumps(report(host)))

    def assert_not_reloaded(self, host: LiveMac, result: dict, reason: str, asked: bool = False) -> None:
        self.assertEqual((result["kind"], result["status"]), ("automatic", "skip"))
        self.assertIn(reason, result["evidence"][-1])
        self.assertNotIn(UNLOAD, host.commands_run)
        self.assertEqual(RELOAD_PROMPT in prompts(host), asked)
        self.assert_put_back(host)

    def test_never_over_ssh_so_never_over_an_ssh_session_on_this_wi_fi(self):
        for env in ({"SSH_CONNECTION": "192.168.0.20 51514 192.168.0.106 22"}, {"SSH_TTY": "/dev/pts/1"}):
            with self.subTest(env=env):
                host, result = first_join(answers=["s"], rec=live_recording(env))

                self.assert_not_reloaded(host, result, "running over SSH")

    def test_never_from_a_remote_session_or_without_a_local_seat(self):
        for session, reason in (
            ({"Remote": "yes", "Seat": "", "Active": "yes"}, "running over SSH"),
            ({"Remote": "no", "Seat": "", "Active": "yes"}, "no local desktop session"),
            ({"Remote": "no", "Seat": "seat0", "Active": "no"}, "no local desktop session"),
            (None, "no local desktop session"),
        ):
            with self.subTest(session=session):
                host, result = first_join(answers=["s"], state=MacState(session=session))

                self.assert_not_reloaded(host, result, reason)

    def test_without_a_rejoin_path_the_driver_is_left_alone(self):
        not_managed = answer(live_recording(), ["nmcli", "-g", "connection.autoconnect", "connection", "show", CONNECTION], stdout="no\n")
        other_driver = live_recording()
        other_driver["files"][UEVENT] = {"text": "DRIVER=mt7921e\n"}
        no_address = answer(live_recording(), changes.addresses_argv(WLAN), 1, "0\n")
        for rec, state, reason in (
            (not_managed, None, "isn't set to connect automatically"),
            (other_driver, None, "no Wi-Fi interface driven by brcmfmac"),
            (no_address, None, "Wi-Fi has no IPv4 address now"),
            (live_recording(), MacState(wifi_up=False), "Wi-Fi isn't connected"),
            (live_recording(), MacState(connection_active=False), "NetworkManager hasn't activated a Wi-Fi connection"),
        ):
            with self.subTest(reason=reason):
                host, result = first_join(answers=["s"], rec=rec, state=state)

                self.assertEqual(result["status"], "skip")
                self.assertIn(reason, result["evidence"][-1])
                self.assertNotIn(UNLOAD, host.commands_run)
                self.assertNotIn(RELOAD_PROMPT, prompts(host))

    def test_on_24_ghz_it_asks_for_a_5_ghz_network_instead(self):
        host, result = first_join(answers=["s"], state=MacState(frequency="2437"))

        self.assert_not_reloaded(host, result, "needs a 5 GHz network")
        self.assertIn("before: associated on 2.4 GHz (2437 MHz)", result["evidence"][0])

    def test_declining_the_reload_skips_it(self):
        for reply in ("n", EOF):
            with self.subTest(reply=reply):
                host, result = first_join(answers=["s", reply])

                self.assert_not_reloaded(host, result, "you chose not to reload the Wi-Fi driver", asked=True)

    def test_enter_at_the_reload_question_goes_ahead(self):
        host, result = first_join(answers=["s", ""])

        self.assertIn(RELOAD_PROMPT, prompts(host))
        self.assertIn(UNLOAD, host.commands_run)
        self.assertEqual(result["status"], "pass")

    def test_without_sudo_off_a_terminal_nothing_is_reloaded(self):
        host, result = first_join(state=MacState(sudo_cached=False))

        self.assert_not_reloaded(host, result, "needs sudo, and it wasn't given", asked=True)

    def test_a_driver_that_wont_load_again_fails_and_its_restorer_tries_again(self):
        host, result = first_join(state=MacState(driver_loads=False))

        self.assertEqual(result["status"], "fail")
        self.assertIn("modprobe couldn't load the Wi-Fi driver again (modprobe: ERROR", result["evidence"][-1])
        self.assertNotIn(WATCH, host.commands_run)
        self.assertEqual(host.commands_run.count(LOAD), 2)
        self.assertIn("the Wi-Fi driver (loaded again)", host.output)  # the failed restorer is reported

    def test_ctrl_c_while_the_driver_is_unloaded_loads_it_and_brings_the_connection_back(self):
        class Interrupted(LiveMac):
            def run(self, argv):
                if list(argv) == ["sleep", "1"]:
                    raise KeyboardInterrupt
                return super().run(argv)

        host = Interrupted(live_recording(), answers=[ENTER, "s", "y"])
        self.assertEqual(main(ARGS, host, sections=(SECTIONS["network"],)), 130)

        self.assertEqual(host.commands_run[-2:], [LOAD, RECONNECT])
        self.assertTrue(host.state.wifi_driver)
        self.assertTrue(host.state.connection_active)

    def test_its_commands_pass_the_safety_guard(self):
        for argv in (
            UNLOAD, LOAD, WATCH, RECONNECT, changes.frequency_argv(WLAN), changes.addresses_argv(WLAN), network.PAIRED,
            CENTAURI_UNLOAD, CENTAURI_UNLOAD_WIFI_ONLY, CENTAURI_LOAD, CENTAURI_BT_LOAD,
            CENTAURI_RECONNECT, CENTAURI_RELOAD_CHECK,
        ):
            with self.subTest(argv=argv[:3]):
                self.assertIsNone(refusal(argv))


# -- Apple N1 Centauri Wi-Fi (T6050 and non-T6050) ---------------------------------------

def centauri_t6050_recording(
    *,
    bt_loaded: bool = True,
    dt_props: list[str] | None = None,
    holders: list[str] | None = None,
    holders_unreadable: bool = False,
    reload_probe: tuple[int, str] = (0, "supported\n"),
    module_live: bool = True,
) -> dict:
    rec = live_recording()
    rec["files"][UEVENT] = {"text": f"DRIVER={CENTAURI_T6050}\nPCI_ID=106B:1900\n"}
    rec["files"][f"/sys/module/{CENTAURI_T6050}/initstate"] = {"text": "live\n"} if module_live else None
    rec["files"]["/sys/module/btcentauri_t6050/initstate"] = {"text": "live\n"} if bt_loaded else None
    rec["dirs"][f"/sys/module/{CENTAURI_T6050}/holders"] = (
        None if holders_unreadable else (holders if holders is not None else (["btcentauri_t6050"] if bt_loaded else []))
    )
    rec["dirs"][CENTAURI_ROOT_OF_NODE] = (
        list(changes.CENTAURI_WARM_RESET_PROPERTIES) if dt_props is None else dt_props
    )
    return answer(rec, CENTAURI_RELOAD_CHECK, reload_probe[0], reload_probe[1])


class CentauriLiveMac(LiveMac):
    def __init__(self, rec: dict, state: MacState | None = None, *, bt_loads: bool = True, **kwargs):
        super().__init__(rec, state=state, **kwargs)
        self.bt_driver = bool(rec["files"].get("/sys/module/btcentauri_t6050/initstate"))
        self.bt_loads = bt_loads

    def _answer(self, argv: list[str]) -> CommandResult | None:
        s = self.state
        ok = CommandResult(0, "", "")
        if argv in (CENTAURI_UNLOAD, CENTAURI_UNLOAD_WIFI_ONLY):
            if not s.sudo_cached:
                return CommandResult(1, "", "sudo: a password is required\n")
            s.wifi_driver = s.connection_active = s.wifi_up = False
            if argv == CENTAURI_UNLOAD:
                self.bt_driver = False
            return ok
        if argv == CENTAURI_LOAD:
            if not s.driver_loads:
                return CommandResult(1, "", f"modprobe: ERROR: could not insert '{CENTAURI_T6050}': No such device\n")
            s.wifi_driver = True
            return ok
        if argv == CENTAURI_BT_LOAD:
            if not self.bt_loads:
                return CommandResult(1, "", "modprobe: ERROR: could not insert 'btcentauri_t6050': No such device\n")
            self.bt_driver = True
            return ok
        if argv == CENTAURI_RECONNECT:
            if not s.connection_active and s.wifi_driver and s.reconnects:
                s.connection_active = s.wifi_up = True
            return ok if s.connection_active else CommandResult(4, "", "Error: Connection activation failed.\n")
        return super()._answer(argv)


def run_centauri(answers=("s", "y"), rec: dict | None = None, state: MacState | None = None, *, bt_loads: bool = True) -> tuple[CentauriLiveMac, dict]:
    host = CentauriLiveMac(rec or centauri_t6050_recording(), state=state, bt_loads=bt_loads, answers=[ENTER, *answers])
    main(ARGS, host, sections=(SECTIONS["network"],))
    return host, check(host, FIRST_JOIN)


class CentauriFirstJoinTest(unittest.TestCase):
    def test_t6050_reloads_with_bt_companion_and_passes_on_5ghz(self):
        host, result = run_centauri(state=MacState(frequency="5180", join="up 403\naddress 403\nfreq 5180\nconnection same\n"))

        self.assertEqual((result["kind"], result["status"]), ("automatic", "pass"))
        self.assertEqual(result["evidence"], [
            "before: associated on 5 GHz (5180 MHz) with an address, on a NetworkManager connection that connects automatically",
            f"reloaded the Wi-Fi driver ({CENTAURI_T6050}); watched the rejoin for 45 s",
            "first join: associated 4.03 s after the driver loaded",
            "first join: an address (traffic) arrived 4.03 s after the driver loaded, 0.00 s after associating",
            "band: 5 GHz (5180 MHz)",
            "joins: 1",
        ])
        commands = host.commands_run
        self.assertLess(commands.index(CENTAURI_UNLOAD), commands.index(CENTAURI_LOAD))
        self.assertLess(commands.index(CENTAURI_LOAD), commands.index(WATCH))
        # Companion Bluetooth driver is restored after WATCH so BT never delays or masks Wi-Fi first-join.
        self.assertLess(commands.index(WATCH), commands.index(CENTAURI_BT_LOAD))
        self.assertIn("Bluetooth drops during the check and is loaded again when the check ends.", host.output)
        self.assertTrue(host.state.wifi_driver)
        self.assertTrue(host.bt_driver)
        self.assertTrue(host.state.connection_active)

    def test_t6050_without_bt_loaded_unloads_and_reloads_wifi_only(self):
        host, result = run_centauri(rec=centauri_t6050_recording(bt_loaded=False))

        self.assertEqual(result["status"], "pass")
        self.assertIn(CENTAURI_UNLOAD_WIFI_ONLY, host.commands_run)
        self.assertIn(CENTAURI_LOAD, host.commands_run)
        self.assertNotIn(CENTAURI_BT_LOAD, host.commands_run)

    def test_t6050_ctrl_c_restores_wifi_then_bt_then_connection(self):
        class Interrupted(CentauriLiveMac):
            def run(self, argv):
                if list(argv) == ["sleep", "1"]:
                    raise KeyboardInterrupt
                return super().run(argv)

        host = Interrupted(centauri_t6050_recording(), answers=[ENTER, "s", "y"])
        self.assertEqual(main(ARGS, host, sections=(SECTIONS["network"],)), 130)

        self.assertEqual(host.commands_run[-3:], [CENTAURI_LOAD, CENTAURI_BT_LOAD, CENTAURI_RECONNECT])
        self.assertTrue(host.state.wifi_driver)
        self.assertTrue(host.bt_driver)
        self.assertTrue(host.state.connection_active)

    def test_t6050_skips_safely_when_kernel_lacks_warm_reset_reload(self):
        for label, rec, expected in (
            (
                "pre-#3955 kernel",
                centauri_t6050_recording(reload_probe=(0, "unsupported\n")),
                "doesn't warm-reset on reload (needs aurora-silicon/linux#3955)",
            ),
            (
                "unreadable module file",
                centauri_t6050_recording(reload_probe=(1, "missing\n")),
                "module file isn't readable for this running kernel",
            ),
            (
                "missing decompressor",
                centauri_t6050_recording(reload_probe=(1, "nodecompressor zstd\n")),
                "compressed module file (needs zstd)",
            ),
            (
                "decompress error",
                centauri_t6050_recording(reload_probe=(1, "decompress_error zstd\n")),
                "couldn't decompress apple_centauri_t6050's module file with zstd",
            ),
            (
                "unexpected probe error",
                centauri_t6050_recording(reload_probe=(127, "")),
                "couldn't verify whether apple_centauri_t6050 supports warm-reset reload",
            ),
            (
                "missing DT warm-reset properties",
                centauri_t6050_recording(dt_props=["apple,function-warm-reset"]),
                "device tree has no warm-reset description",
            ),
            (
                "built-in module",
                centauri_t6050_recording(module_live=False),
                f"{CENTAURI_T6050} isn't loaded as a module",
            ),
            (
                "unexpected module holder",
                centauri_t6050_recording(holders=["btcentauri_t6050", "other_holder"]),
                f"{CENTAURI_T6050} is held by other_holder",
            ),
            (
                "unreadable holders directory",
                centauri_t6050_recording(holders_unreadable=True),
                f"couldn't read {CENTAURI_T6050}'s module holders",
            ),
        ):
            with self.subTest(label=label):
                host, result = run_centauri(answers=("s",), rec=rec)

                self.assertEqual((result["kind"], result["status"]), ("automatic", "skip"))
                self.assertIn(expected, result["evidence"][-1])
                self.assertNotIn(CENTAURI_UNLOAD, host.commands_run)
                self.assertNotIn(CENTAURI_UNLOAD_WIFI_ONLY, host.commands_run)
                self.assertNotIn(RELOAD_PROMPT, prompts(host))

    def test_t6050_on_24_ghz_asks_for_5_ghz_without_reloading(self):
        host, result = run_centauri(answers=("s",), state=MacState(frequency="2437"))

        self.assertEqual(result["status"], "skip")
        self.assertIn("needs a 5 GHz network", result["evidence"][-1])
        self.assertNotIn(CENTAURI_UNLOAD, host.commands_run)
        self.assertNotIn(RELOAD_PROMPT, prompts(host))

    def test_t6050_companion_bt_reload_failure_does_not_mask_wifi_result_and_reports_restorer(self):
        host, result = run_centauri(bt_loads=False)

        self.assertEqual(result["status"], "pass")
        self.assertIn(WATCH, host.commands_run)
        self.assertEqual(host.commands_run.count(CENTAURI_BT_LOAD), 1)
        self.assertIn("the Bluetooth driver (btcentauri_t6050, loaded again)", host.output)

    def test_t6050_passes_on_6ghz_network(self):
        host, result = run_centauri(state=MacState(frequency="6135", join="up 410\naddress 450\nfreq 6135\nconnection same\n"))

        self.assertEqual((result["kind"], result["status"]), ("automatic", "pass"))
        self.assertIn("before: associated on 6 GHz (6135 MHz) with an address, on a NetworkManager connection that connects automatically", result["evidence"])
        self.assertIn("band: 6 GHz (6135 MHz)", result["evidence"])
        self.assertTrue(host.state.wifi_driver)
        self.assertTrue(host.bt_driver)

    def test_t6050_reload_check_script_handles_plain_compressed_and_missing_modules(self):
        with tempfile.TemporaryDirectory() as tmp:
            modinfo = os.path.join(tmp, "modinfo")
            with open(modinfo, "w", encoding="utf-8") as handle:
                handle.write('#!/bin/sh\necho "$TEST_MODULE_PATH"\n')
            os.chmod(modinfo, 0o755)
            env = {**os.environ, "PATH": f"{tmp}:{os.environ.get('PATH', '')}"}

            supported_ko = os.path.join(tmp, "supported.ko")
            unsupported_ko = os.path.join(tmp, "unsupported.ko")
            with open(supported_ko, "wb") as handle:
                handle.write(b"\x00\x01N1 not in its ROM (stage %#x); warm reset\x00")
            with open(unsupported_ko, "wb") as handle:
                handle.write(b"\x00\x01centauri_t6050_rewake\x00")

            cases = [
                ("plain supported", supported_ko, 0, "supported"),
                ("plain unsupported", unsupported_ko, 0, "unsupported"),
                ("missing", os.path.join(tmp, "absent.ko"), 1, "missing"),
            ]
            if shutil.which("zstd"):
                zst_ko = os.path.join(tmp, "supported.ko.zst")
                subprocess.run(["zstd", "-q", "-o", zst_ko, supported_ko], check=True)
                cases.append(("zstd supported", zst_ko, 0, "supported"))
                corrupt_zst = os.path.join(tmp, "corrupt.ko.zst")
                with open(corrupt_zst, "wb") as handle:
                    handle.write(b"not-a-valid-zstd-frame")
                cases.append(("zstd corrupt", corrupt_zst, 1, "decompress_error zstd"))
            if shutil.which("gzip"):
                gz_ko = os.path.join(tmp, "unsupported.ko.gz")
                with open(gz_ko, "wb") as out:
                    subprocess.run(["gzip", "-c", unsupported_ko], stdout=out, check=True)
                cases.append(("gzip unsupported", gz_ko, 0, "unsupported"))

            for label, path, rc, verdict in cases:
                with self.subTest(label=label):
                    proc = subprocess.run(
                        CENTAURI_RELOAD_CHECK,
                        env={**env, "TEST_MODULE_PATH": path},
                        capture_output=True,
                        text=True,
                    )
                    self.assertEqual((proc.returncode, proc.stdout.strip()), (rc, verdict))

    def test_non_t6050_apple_centauri_skips_with_accurate_reason(self):
        rec = live_recording()
        rec["files"][UEVENT] = {"text": f"DRIVER={changes.CENTAURI_DRIVER}\nPCI_ID=106B:1902\n"}
        host, result = first_join(answers=("s",), rec=rec)

        self.assertEqual((result["kind"], result["status"]), ("automatic", "skip"))
        self.assertIn(f"{changes.CENTAURI_DRIVER} doesn't warm-reset and re-boot its firmware on module reload yet", result["evidence"][-1])
        self.assertNotIn(UNLOAD, host.commands_run)
        self.assertNotIn(RELOAD_PROMPT, prompts(host))


# -- Bluetooth pairing --------------------------------------------------------------------

class BluetoothPairingTest(unittest.TestCase):
    def pairing(self, answers, **kwargs) -> tuple[LiveMac, dict]:
        host = run("network", [*answers, ENDED], **kwargs)
        return host, check(host, network.PAIRING)

    def test_pairing_a_device_is_confirmed_by_the_human_with_the_paired_count_as_evidence(self):
        host, result = self.pairing(["y paired my headphones"], state=MacState(paired=[1, 2]))

        self.assertEqual((result["kind"], result["status"], result["classification"]["outcome"]), ("human", "pass", "works"))
        self.assertEqual(result["classification"]["feature"], "bluetooth")
        self.assertEqual(result["evidence"], [
            "Bluetooth controller powered (mac-check)",
            f"asked: {network.PAIRING_QUESTION}",
            "answer: yes",
            "note: paired my headphones",
            "paired devices: 1 before, 2 after",
        ])
        self.assertIn("The device stays paired", host.output)
        # Asked while Wi-Fi is still up: before the driver reload.
        self.assertLess(prompts(host).index(PAIRING_PROMPT), prompts(host).index(RELOAD_PROMPT))

    def test_a_device_that_wont_pair_fails(self):
        _, result = self.pairing(["n it never showed up"], state=MacState(paired=[0]))

        self.assertEqual((result["status"], result["classification"]["outcome"]), ("fail", "fails"))
        self.assertIn("paired devices: 0 before, 0 after", result["evidence"])

    def test_without_a_powered_controller_nothing_is_asked(self):
        rec = with_mac_check_line(live_recording(), "PASS  bluetooth        controller powered", "FAIL  bluetooth        controller present but not powered")
        host, result = self.pairing([], rec=rec)

        self.assertEqual((result["kind"], result["status"]), ("human", "skip"))
        self.assertEqual(result["evidence"], ["skipped: no powered Bluetooth controller (see network.bluetooth)"])
        self.assertNotIn(PAIRING_PROMPT, prompts(host))
        self.assertNotIn(network.PAIRED, host.commands_run)

    def test_a_count_bluez_cant_give_is_said_so(self):
        _, result = self.pairing(["y"], rec=answer(live_recording(), network.PAIRED, 127, stderr="sh: bluetoothctl: command not found\n"))

        self.assertEqual(result["status"], "pass")
        self.assertIn("paired devices: couldn't be counted", result["evidence"])


# -- the golden runs ---------------------------------------------------------------------

class GoldenTest(unittest.TestCase):
    def test_the_recorded_runs_over_ssh_skip_the_first_join_and_ask_for_pairing(self):
        from tests.test_audio_display import golden

        for name in ("m2-max-image2", "m1-pro-mx-mac"):
            with self.subTest(name=name):
                checks = golden(name)
                self.assertEqual(checks[FIRST_JOIN]["evidence"], ["skipped: running over SSH, where it could cut the connection"])
                self.assertEqual(checks[network.PAIRING]["kind"], "human")
                self.assertIn("answer: none (counted as skipped)", checks[network.PAIRING]["evidence"])


class WaitReconnectScriptTest(unittest.TestCase):
    def _run_script(
        self,
        interface: str,
        conn_states: list[str],
        dev_states: list[str],
    ) -> tuple[subprocess.CompletedProcess[str], list[str]]:
        with tempfile.TemporaryDirectory() as tmp:
            log = os.path.join(tmp, "calls.log")
            conn_file = os.path.join(tmp, "conn_states")
            dev_file = os.path.join(tmp, "dev_states")
            with open(conn_file, "w", encoding="utf-8") as f:
                f.write("\n".join(conn_states) + ("\n" if conn_states else ""))
            with open(dev_file, "w", encoding="utf-8") as f:
                f.write("\n".join(dev_states) + ("\n" if dev_states else ""))

            nmcli = os.path.join(tmp, "nmcli")
            with open(nmcli, "w", encoding="utf-8") as f:
                f.write(
                    "#!/bin/sh\n"
                    f'printf "nmcli %s\\n" "$*" >> "{log}"\n'
                    'pop_line() {\n'
                    '  [ -s "$1" ] || return 0\n'
                    '  head -n 1 "$1"\n'
                    '  tail -n +2 "$1" > "$1.tmp" && mv "$1.tmp" "$1"\n'
                    '}\n'
                    'if [ "$1" = "-g" ] && [ "$3" = "connection" ] && [ "$4" = "show" ]; then\n'
                    f'  pop_line "{conn_file}"\n'
                    '  exit 0\n'
                    'fi\n'
                    'if [ "$1" = "-g" ] && [ "$3" = "device" ] && [ "$4" = "show" ]; then\n'
                    f'  pop_line "{dev_file}"\n'
                    '  exit 0\n'
                    'fi\n'
                    'exit 0\n'
                )
            os.chmod(nmcli, 0o755)

            fake_sleep = os.path.join(tmp, "sleep")
            with open(fake_sleep, "w", encoding="utf-8") as f:
                f.write(f'#!/bin/sh\nprintf "sleep %s\\n" "$*" >> "{log}"\n')
            os.chmod(fake_sleep, 0o755)

            env = {**os.environ, "PATH": f"{tmp}:{os.environ.get('PATH', '')}"}
            proc = subprocess.run(
                changes.reconnect_argv("test-conn", interface),
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            calls = open(log, encoding="utf-8").read().splitlines() if os.path.exists(log) else []
            return proc, calls

    def test_already_active_connection_exits_without_waiting(self):
        proc, calls = self._run_script("nonexistent_iface_test_0", ["activated"], [])
        self.assertEqual(proc.returncode, 0)
        self.assertEqual(calls, ["nmcli -g GENERAL.STATE connection show test-conn"])

    def test_absent_interface_waits_full_budget_then_brings_connection_up(self):
        proc, calls = self._run_script(
            "nonexistent_iface_test_0",
            ["", ""],
            ["30 (disconnected)"] * 15,
        )
        self.assertEqual(proc.returncode, 0)
        self.assertEqual(calls.count("sleep 1"), 15)
        self.assertEqual(calls[-1], "nmcli --wait 35 connection up test-conn")

    def test_unavailable_states_wait_until_device_is_ready(self):
        if not os.path.isdir("/sys/class/net/lo"):
            self.skipTest("/sys/class/net/lo not present")
        proc, calls = self._run_script(
            "lo",
            ["", ""],
            ["10 (unmanaged)", "20 (unavailable)", "30 (disconnected)"],
        )
        self.assertEqual(proc.returncode, 0)
        self.assertEqual(calls.count("sleep 1"), 2)
        self.assertEqual(calls[-1], "nmcli --wait 35 connection up test-conn")

    def test_auto_activated_connection_skips_explicit_connection_up(self):
        if not os.path.isdir("/sys/class/net/lo"):
            self.skipTest("/sys/class/net/lo not present")
        proc, calls = self._run_script(
            "lo",
            ["", "activated"],
            ["20 (unavailable)", "100 (connected)"],
        )
        self.assertEqual(proc.returncode, 0)
        self.assertEqual(calls.count("sleep 1"), 1)
        self.assertFalse(any("connection up" in call for call in calls))

    def test_slow_nmcli_stays_within_single_deadline_budget(self):
        with tempfile.TemporaryDirectory() as tmp:
            log = os.path.join(tmp, "calls.log")
            clock = os.path.join(tmp, "clock")
            with open(clock, "w", encoding="utf-8") as f:
                f.write("1000\n")

            fake_date = os.path.join(tmp, "date")
            with open(fake_date, "w", encoding="utf-8") as f:
                f.write(f'#!/bin/sh\ncat "{clock}"\n')
            os.chmod(fake_date, 0o755)

            fake_sleep = os.path.join(tmp, "sleep")
            with open(fake_sleep, "w", encoding="utf-8") as f:
                f.write(
                    "#!/bin/sh\n"
                    f'printf "sleep %s\\n" "$*" >> "{log}"\n'
                    f't=$(cat "{clock}"); echo $((t + $1)) > "{clock}"\n'
                )
            os.chmod(fake_sleep, 0o755)

            nmcli = os.path.join(tmp, "nmcli")
            with open(nmcli, "w", encoding="utf-8") as f:
                f.write(
                    "#!/bin/sh\n"
                    f't=$(cat "{clock}")\n'
                    f'printf "nmcli@%s %s\\n" "$t" "$*" >> "{log}"\n'
                    f'echo $((t + 4)) > "{clock}"\n'
                    'exit 0\n'
                )
            os.chmod(nmcli, 0o755)

            env = {**os.environ, "PATH": f"{tmp}:{os.environ.get('PATH', '')}"}
            proc = subprocess.run(
                changes.reconnect_argv("test-conn", "nonexistent_iface_test_0"),
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            calls = open(log, encoding="utf-8").read().splitlines()
            self.assertEqual(proc.returncode, 0)
            self.assertLess(calls.count("sleep 1"), 15)
            # Final --wait should receive remaining budget within the 50 s deadline (elapsed + wait_secs <= 50)
            last = calls[-1]
            tag, _, rest = last.partition(" ")
            self.assertTrue(tag.startswith("nmcli@"), last)
            self.assertTrue(rest.startswith("--wait "), last)
            elapsed = int(tag.split("@", 1)[1]) - 1000
            wait_secs = int(rest.split()[1])
            self.assertGreaterEqual(wait_secs, 1)
            self.assertLess(wait_secs, 35)
            self.assertLessEqual(elapsed + wait_secs, 50)


if __name__ == "__main__":
    unittest.main()
