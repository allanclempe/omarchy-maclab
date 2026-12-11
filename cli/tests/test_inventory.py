"""Seam A: the hardware inventory and gap map, through the whole CLI.

The whole CLI runs against the M1 and M2 recordings, and against variants of
them that change what one part of the Mac answers (the device tree, which
drivers are bound, the kernel log, the kernel's build options, the
catalogue). Assertions are on the report's inventory block, the Hardware
section's results and what the human saw.
"""

from __future__ import annotations

import copy
import hashlib
import json
import os
import unittest

from omarchy_m_test import inventory
from omarchy_m_test.app import main
from omarchy_m_test.catalogue import parse
from omarchy_m_test.inventory import DEVICES, KERNEL_CONFIG, KERNEL_LOG, NODE_PROPERTIES
from omarchy_m_test.recording import ENDED, INTERRUPT, RecordedHost
from tests.desktop import CHECKPOINT, SECTIONS, UNANSWERED, host as desktop_host, with_home, with_section_commands
from tests.schema_validator import errors
from tests.test_core_checks import M1_PRO, M2_MAX, answer, command, results, run
from tests.test_seam_a import ENTER, REPORT_FILE, SCHEMA, golden

HERE = os.path.dirname(os.path.abspath(__file__))
CATALOGUE = os.path.join(os.path.dirname(os.path.dirname(HERE)), "catalogue", "catalogue.json")
HARDWARE_CHECKS = ("hardware.drivers", "hardware.firmware", "hardware.probe-errors", "hardware.kernel-config")
DT = "/sys/firmware/devicetree/base"


def hardware(report: dict) -> dict[str, dict]:
    return {check_id: check for check_id, check in results(report).items() if check_id in HARDWARE_CHECKS}


def unknown_hardware(report: dict) -> list[tuple[str, int]]:
    return [(entry["compatible"], entry["count"]) for entry in report["inventory"]["unclaimed"] if entry["outcome"] == "unknown-hardware"]


def edit(rec: dict, argv: list[str], change) -> dict:
    rec = copy.deepcopy(rec)
    entry = command(rec, argv)
    entry["stdout"] = change(entry["stdout"])
    return rec


class GoldenInventoryTest(unittest.TestCase):
    def test_the_m2_max_maps_its_hardware_and_lists_what_no_driver_claims(self):
        status, mac, report = run(M2_MAX)

        self.assertEqual(status, 0)
        self.assertEqual(mac.written[REPORT_FILE], golden("m2-max-image2"))
        inventory = report["inventory"]
        # Nothing is unknown: the DisplayPort audio controllers have no driver, and no Asahi one exists yet.
        self.assertEqual(unknown_hardware(report), [])
        # The video decoder has a driver whose probe failed (its firmware is missing): the catalogue knows it.
        self.assertEqual(inventory["unclaimed"], [
            {"compatible": "apple,t6020-avd", "count": 1, "outcome": "fails", "feature": "video-decoder", "layer": "asahi"},
            {"compatible": "apple,t6020-dpaudio", "count": 2, "outcome": "not-in-asahi", "feature": "dp-audio", "layer": "asahi"},
        ])
        nodes = {(n["compatible"], n["status"], n["driver"]): n["count"] for n in inventory["nodes"]}
        self.assertEqual(nodes[("apple,agx-t6021", "okay", "bound")], 1)
        self.assertEqual(nodes[("apple,t6020-pmgr-pwrstate", "okay", "bound")], 235)
        self.assertEqual(nodes[("apple,t6020-aic", "okay", "none")], 1)  # set up by the kernel core, no device
        # The power manager's register blocks: no driver of their own, but their power domains have one. Not unclaimed.
        self.assertEqual(nodes[("apple,t6020-pmgr", "okay", "unbound")], 5)
        self.assertIn(("apple,t6020-avd", "okay", "unbound"), nodes)
        self.assertTrue(any(status == "disabled" for _, status, _ in nodes))

    def test_the_m2_maxs_hardware_results(self):
        _, mac, report = run(M2_MAX)

        found = hardware(report)
        self.assertEqual({k: (v["status"], v["classification"]["outcome"]) for k, v in found.items()}, {
            "hardware.drivers": ("fail", "not-in-aurora"),
            "hardware.firmware": ("fail", "fails"),
            "hardware.probe-errors": ("fail", "not-in-aurora"),
            "hardware.kernel-config": ("pass", "works"),
        })
        self.assertEqual(found["hardware.drivers"]["evidence"], [
            "424 hardware nodes: 366 claimed by a driver, 27 with no device of their own, "
            "5 bus or register containers with no driver of their own, 23 disabled, 3 unclaimed",
            "unclaimed: apple,t6020-avd (1 node): doesn't work, but should on this Mac (Video decoder)",
            "unclaimed: apple,t6020-dpaudio (2 nodes): not yet supported by Asahi (DisplayPort audio)",
            "why they're waiting needs root without a password (debugfs devices_deferred): not read",
        ])
        self.assertEqual(found["hardware.firmware"]["evidence"], [
            "avd 287080000.avd: Direct firmware load for apple/avd-fw-v3-t1.bin failed with error -2",
            "avd 287080000.avd: failed to load firmware: -2",
        ])
        self.assertEqual(found["hardware.probe-errors"]["evidence"], ["avd 287080000.avd: probe with driver avd failed with error -2"])
        self.assertIn("GAP   hardware.drivers  not yet supported by Aurora (A driver for every hardware node)", mac.output)

    def test_the_m2_maxs_kernel_build_options_against_asahis(self):
        _, _, report = run(M2_MAX)

        config = report["inventory"]["kernel_config"]
        self.assertEqual(config["reference"], "linux-asahi 7.1.13.asahi3-2 (asahi-alarm/PKGBUILDs@d585b07)")
        differences = {d["option"]: (d["asahi"], d["kernel"]) for d in config["differences"]}
        # Aurora's USB4 additions, built only here; the function tracer Asahi turned on after this kernel was built.
        for option in ("CONFIG_USB4", "CONFIG_USB4_APPLE_SOC", "CONFIG_RESET_APPLE_CIO"):
            asahi, ours = differences[option]
            self.assertEqual((asahi, ours in ("y", "m")), ("n", True), option)
        self.assertEqual(differences["CONFIG_FUNCTION_TRACER"], ("y", "n"))
        self.assertNotIn("CONFIG_CC_VERSION_TEXT", differences)  # strings and toolchain options aren't compared
        self.assertEqual(len(differences), 22)
        self.assertEqual(config["omitted"], 0)
        evidence = results(report)["hardware.kernel-config"]["evidence"]
        self.assertEqual(evidence[1], "22 options differ: 4 built here but not by Asahi, 15 built by Asahi but not here, 3 set differently")
        self.assertIn(f"CONFIG_USB4: Asahi n, this kernel {differences['CONFIG_USB4'][1]}", evidence)

    def test_the_m1_pro_on_mx_mac(self):
        status, mac, report = run(M1_PRO)

        self.assertEqual(status, 0)
        self.assertEqual(mac.written[REPORT_FILE], golden("m1-pro-mx-mac"))
        self.assertEqual(unknown_hardware(report), [])
        self.assertEqual(report["inventory"]["unclaimed"], [
            {"compatible": "apple,t6000-dpaudio", "count": 1, "outcome": "not-in-asahi", "feature": "dp-audio", "layer": "asahi"},
        ])
        found = hardware(report)
        # The M1's recording has no kernel log: not tested, never failed.
        self.assertEqual(found["hardware.firmware"]["classification"]["outcome"], "not-tested")
        self.assertEqual(found["hardware.probe-errors"]["classification"]["outcome"], "not-tested")
        # linux-asahi built before Asahi's reference turned the function tracer on; nothing built here that Asahi doesn't.
        differences = {d["option"]: (d["asahi"], d["kernel"]) for d in report["inventory"]["kernel_config"]["differences"]}
        self.assertEqual(differences["CONFIG_FUNCTION_TRACER"], ("y", "n"))
        self.assertFalse([o for o, (asahi, ours) in differences.items() if ours in "ym" and asahi not in "ym"])

    def test_the_m1_pro_on_the_converged_image_lists_only_what_really_lacks_a_driver(self):
        rec = json.loads(open(os.path.join(HERE, "recordings", "m1-pro-converged.json"), encoding="utf-8").read())
        rec["files"][f"{rec['env']['HOME']}/.local/state/omarchy-m-test/checkpoint.json"] = None
        status, mac, report = run(rec)

        self.assertEqual(status, 0)
        self.assertEqual(mac.written[REPORT_FILE], golden("m1-pro-converged"))
        # The real M1: its video decoder's firmware is missing. The CPU frequency clusters, the
        # architected timer and U-Boot's SMBIOS node have unbound devices, by design: not unclaimed.
        self.assertEqual(report["inventory"]["unclaimed"], [
            {"compatible": "apple,t6000-avd", "count": 1, "outcome": "fails", "feature": "video-decoder", "layer": "asahi"},
        ])
        nodes = {(n["compatible"], n["status"], n["driver"]): n["count"] for n in report["inventory"]["nodes"]}
        self.assertEqual(nodes[("apple,t6000-cluster-cpufreq", "okay", "unbound")], 3)
        self.assertEqual(results(report)["cpu.frequency-scaling"]["status"], "pass")
        self.assertEqual(hardware(report)["hardware.drivers"]["evidence"][0],
                         "361 hardware nodes: 310 claimed by a driver, 31 with no device of their own, "
                         "5 that no driver binds by design (CPU frequency clusters, timer, SMBIOS), 14 disabled, 1 unclaimed")

    def test_soc_specific_cpu_frequency_clusters_are_unbound_by_design(self):
        # The MacBook Neo's device tree names only apple,t8140-cluster-cpufreq; the M3 names t8112's.
        # Linux 7.3+ also exposes /opp-table-dram (operating-points-v2-apple-dram), early-initcall
        # cluster power gates, phandle-only DCP display-power nodes, DT root cache descriptors, and
        # bootloader ATC debug-port handoff nodes (/firmware/atc0-handoff).
        from omarchy_m_test.inventory import Node
        for compatibles in (
            ("apple,t8140-cluster-cpufreq",),
            ("apple,t8122-cluster-cpufreq", "apple,t8112-cluster-cpufreq"),
            ("apple,t6041-cluster-pwrgate", "apple,cluster-pwrgate"),
            ("apple,t6050-cluster-pwrgate", "apple,cluster-pwrgate"),
            ("apple,t6041-cluster-pwrgate",),
            ("apple,t6050-cluster-pwrgate",),
            ("apple,t6041-display-power",),
            ("apple,t6040-display-power",),
            ("apple,atc-handoff",),
            ("cache",),
            ("operating-points-v2-apple-dram",),
        ):
            with self.subTest(compatibles=compatibles):
                node = Node(compatibles, "okay", "unbound")
                self.assertTrue(node.unbound_by_design)
                self.assertFalse(node.unclaimed)
        self.assertTrue(Node(("apple,t8140-dart",), "okay", "unbound").unclaimed)
        self.assertTrue(Node(("pci106b,1902",), "okay", "unbound").unclaimed)

    def test_fused_off_auto_managed_pmgr_domains_are_unbound_by_design(self):
        # On binned SoCs (e.g. 36 GiB J616c), fused-off DRAM channels carry apple,auto-managed
        # and apple-pmgr-pwrstate intentionally returns -ENODEV; always-on, deferred, or plain
        # unbound PMGR domains must still report as unclaimed.
        rec = copy.deepcopy(M2_MAX)
        rec = edit(rec, NODE_PROPERTIES, lambda s: s + (
            f"{DT}/power-gate@50282c000/compatible:apple,t6041-cluster-pwrgate\0apple,cluster-pwrgate\0\n"
            f"{DT}/display-power@502800000/compatible:apple,t6041-display-power\0\n"
            f"{DT}/l2-cache-cluster0/compatible:cache\0\n"
            f"{DT}/firmware/atc0-handoff/compatible:apple,atc-handoff\0\n"
            f"{DT}/pmgr@502280000/power-controller@340/compatible:apple,t6041-pmgr-pwrstate\0apple,t8103-pmgr-pwrstate\0\n"
            f"{DT}/pmgr@502280000/power-controller@348/compatible:apple,t6041-pmgr-pwrstate\0apple,t8103-pmgr-pwrstate\0\n"
            f"{DT}/pmgr@502280000/power-controller@350/compatible:apple,t6041-pmgr-pwrstate\0apple,t8103-pmgr-pwrstate\0\n"
            f"{DT}/pmgr@502280000/power-controller@358/compatible:apple,t6041-pmgr-pwrstate\0apple,t8103-pmgr-pwrstate\0\n"
        ))
        rec = edit(rec, DEVICES, lambda s: s + (
            "/sys/devices/platform/50282c000.power-gate/uevent:OF_FULLNAME=/power-gate@50282c000\n"
            "/sys/devices/platform/502800000.display-power/uevent:OF_FULLNAME=/display-power@502800000\n"
            "/sys/devices/platform/l2-cache-cluster0/uevent:OF_FULLNAME=/l2-cache-cluster0\n"
            "/sys/devices/platform/firmware:atc0-handoff/uevent:OF_FULLNAME=/firmware/atc0-handoff\n"
            "/sys/devices/platform/502280000.pmgr/502280000.pmgr:power-controller@340/uevent:OF_FULLNAME=/pmgr@502280000/power-controller@340\n"
            "/sys/devices/platform/502280000.pmgr/502280000.pmgr:power-controller@348/uevent:OF_FULLNAME=/pmgr@502280000/power-controller@348\n"
            "/sys/devices/platform/502280000.pmgr/502280000.pmgr:power-controller@350/uevent:OF_FULLNAME=/pmgr@502280000/power-controller@350\n"
            "/sys/devices/platform/502280000.pmgr/502280000.pmgr:power-controller@358/uevent:OF_FULLNAME=/pmgr@502280000/power-controller@358\n"
        ))
        rec.setdefault("regular_files", {}).update({
            f"{DT}/pmgr@502280000/power-controller@340": ["compatible", "apple,auto-managed", "label", "reg"],
            f"{DT}/pmgr@502280000/power-controller@348": ["compatible", "apple,auto-managed", "apple,always-on", "label", "reg"],
            f"{DT}/pmgr@502280000/power-controller@350": ["compatible", "label", "reg"],
            f"{DT}/pmgr@502280000/power-controller@358": ["compatible", "apple,auto-managed", "label", "reg"],
        })
        answer(rec, inventory.DEFERRED, stdout="502280000.pmgr:power-controller@358\tplatform: wait for supplier foo\n", returncode=0)

        _, _, report = run(rec)

        unclaimed = {e["compatible"]: e for e in report["inventory"]["unclaimed"]}
        self.assertNotIn("apple,t6041-cluster-pwrgate", unclaimed)
        self.assertNotIn("apple,t6041-display-power", unclaimed)
        self.assertNotIn("apple,atc-handoff", unclaimed)
        self.assertNotIn("cache", unclaimed)
        # @340 is fused-off auto-managed (unbound by design); @348 (always-on), @350 (not auto-managed),
        # and @358 (deferred) must all stay unclaimed (count == 3).
        self.assertEqual(unclaimed["apple,t6041-pmgr-pwrstate"]["count"], 3)
        self.assertEqual(errors(SCHEMA, report), [])

        # When devices_deferred cannot be read, we cannot tell whether an auto-managed PMGR
        # domain is waiting for a supplier, so @340 must stay unclaimed too (count == 4).
        rec_no_defer = copy.deepcopy(rec)
        answer(rec_no_defer, inventory.DEFERRED, stdout="", stderr="sudo: a password is required\n", returncode=1)
        _, _, report_no_defer = run(rec_no_defer)
        unclaimed_no_defer = {e["compatible"]: e for e in report_no_defer["inventory"]["unclaimed"]}
        self.assertEqual(unclaimed_no_defer["apple,t6041-pmgr-pwrstate"]["count"], 4)
        self.assertEqual(errors(SCHEMA, report_no_defer), [])

        # An empty-reason deferral line in devices_deferred must also keep @340 unclaimed
        # (tightening path-in-deferred_at instead of relying on a non-empty reason string).
        rec_empty_defer = copy.deepcopy(rec)
        answer(
            rec_empty_defer,
            inventory.DEFERRED,
            stdout=(
                "502280000.pmgr:power-controller@340\t\n"
                "502280000.pmgr:power-controller@358\tplatform: wait for supplier foo\n"
            ),
            returncode=0,
        )
        _, _, report_empty_defer = run(rec_empty_defer)
        unclaimed_empty_defer = {e["compatible"]: e for e in report_empty_defer["inventory"]["unclaimed"]}
        self.assertEqual(unclaimed_empty_defer["apple,t6041-pmgr-pwrstate"]["count"], 4)
        self.assertEqual(errors(SCHEMA, report_empty_defer), [])

    def test_t6050_centauri_alpha_is_by_design_only_when_sibling_fn0_uses_t6050_driver(self):
        # On T6050, apple_centauri_t6050 binds function 0 (0x1900) and requires function 1 (0x1902,
        # Wi-Fi Alpha) to remain unbound while owning its BAR0/DMA/MSIs directly. Non-T6050 N1 Macs
        # bind 0x1902 with apple_centauri, so 0x1902 must stay unclaimed unless sibling .0 is bound
        # to apple_centauri_t6050 and function 1 is not deferred.
        pci_root = "/sys/devices/platform/1cb0000000.pcie/pci0000:00/0000:00:00.0"

        def build(fn0_driver: str | None, fn1_path: str = f"{pci_root}/0000:01:00.1",
                  deferred_out: str | None = "", deferred_rc: int = 0):
            rec = copy.deepcopy(M2_MAX)
            rec = edit(rec, NODE_PROPERTIES, lambda s: s + (
                f"{DT}/pcie@1cb0000000/pci@0,0/control@0,0/compatible:pci106b,1900\0\n"
                f"{DT}/pcie@1cb0000000/pci@0,0/wifi@0,1/compatible:pci106b,1902\0\n"
                f"{DT}/pcie@1cb0000000/pci@0,0/bluetooth@0,2/compatible:pci106b,1903\0\n"
            ))
            fn0_drv = f"{pci_root}/0000:01:00.0/uevent:DRIVER={fn0_driver}\n" if fn0_driver else ""
            rec = edit(rec, DEVICES, lambda s: s + (
                f"{fn0_drv}"
                f"{pci_root}/0000:01:00.0/uevent:OF_FULLNAME=/pcie@1cb0000000/pci@0,0/control@0,0\n"
                f"{fn1_path}/uevent:OF_FULLNAME=/pcie@1cb0000000/pci@0,0/wifi@0,1\n"
                f"{pci_root}/0000:01:00.2/uevent:DRIVER=btcentauri_t6050\n"
                f"{pci_root}/0000:01:00.2/uevent:OF_FULLNAME=/pcie@1cb0000000/pci@0,0/bluetooth@0,2\n"
            ))
            if deferred_out is not None:
                answer(rec, inventory.DEFERRED, stdout=deferred_out, returncode=deferred_rc)
            return rec

        for label, rec, expect_unclaimed in (
            ("t6050 sibling bound (with deferrals)", build("apple_centauri_t6050"), False),
            ("t6050 sibling bound (without root deferrals)", build("apple_centauri_t6050", deferred_out="", deferred_rc=1), False),
            ("t6050 sibling unbound", build(None), True),
            ("non-t6050 apple_centauri on fn0", build("apple_centauri"), True),
            ("fn1 deferred with reason", build("apple_centauri_t6050", deferred_out="0000:01:00.1\tprobe deferred\n"), True),
            ("fn1 deferred with empty reason", build("apple_centauri_t6050", deferred_out="0000:01:00.1\t\n"), True),
            ("wrong pci function (.3)", build("apple_centauri_t6050", fn1_path=f"{pci_root}/0000:01:00.3"), True),
            ("non-pci platform device", build("apple_centauri_t6050", fn1_path="/sys/devices/platform/wifi-1902"), True),
        ):
            with self.subTest(label=label):
                _, _, report = run(rec)
                unclaimed = {e["compatible"] for e in report["inventory"]["unclaimed"]}
                self.assertEqual("pci106b,1902" in unclaimed, expect_unclaimed)
                nodes = {(n["compatible"], n["status"], n["driver"]): n["count"] for n in report["inventory"]["nodes"]}
                self.assertEqual(nodes[("pci106b,1902", "okay", "unbound")], 1)
                self.assertEqual(errors(SCHEMA, report), [])

    def test_the_sep_is_unclaimed_only_when_the_kernel_has_no_on_request_module_for_it(self):
        # apple-sep has no module alias: Omarchy loads it when Touch ID is turned on (the Touch ID section checks it).
        from omarchy_m_test.inventory import Node, _mark_opt_in, _state
        sep, dart = Node(("apple,sep",), "okay", "unbound"), Node(("apple,t8140-dart",), "okay", "unbound")
        for config, opt_in in (({"CONFIG_APPLE_SEP": "m"}, True), ({"CONFIG_APPLE_SEP": "y"}, False), ({}, False), (None, False)):
            with self.subTest(config=config):
                marked_sep, marked_dart = _mark_opt_in([sep, dart], config, RecordedHost(M1_PRO))
                self.assertEqual((marked_sep.opt_in, marked_sep.unclaimed), (opt_in, not opt_in))
                self.assertEqual(_state(marked_sep), "opt-in" if opt_in else "unbound")
                self.assertTrue(marked_dart.unclaimed)
        bound = _mark_opt_in([Node(("apple,sep",), "okay", "bound")], {"CONFIG_APPLE_SEP": "m"}, RecordedHost(M1_PRO))[0]
        self.assertEqual(_state(bound), "bound")

    def test_fingerprint_sensor_inventory_when_touch_id_is_off(self):
        sensor = "apple,mesa-fingerprint"
        rec = copy.deepcopy(M1_PRO)
        command(rec, NODE_PROPERTIES)["stdout"] += (
            f"{DT}/soc/fingerprint@0/compatible:{sensor}\0\n"
            f"{DT}/soc/sep@0/compatible:apple,sep\0\n"
        )
        command(rec, DEVICES)["stdout"] += (
            "/sys/devices/platform/spi1/spi1.0/uevent:OF_FULLNAME=/soc/fingerprint@0\n"
            "/sys/devices/platform/sep/uevent:OF_FULLNAME=/soc/sep@0\n"
        )
        answer(rec, KERNEL_CONFIG, stdout="CONFIG_APPLE_SEP=m\n")
        _, _, old_report = run(rec)
        self.assertIn(sensor, {n["compatible"] for n in old_report["inventory"]["unclaimed"]})
        for disabled, unloaded, parameter, deferred, unclaimed in (
            (0, 0, "sensor_spi_mode:uint", "", False),
            (1, 0, "sensor_spi_mode:uint", "", True),  # enabled but failed to load
            (0, 0, "sensor_spi_mode:uint", "spi1.0\t\n", True),
            (0, 0, "sensor_spi_mode:uint", "sep\tsupplier unavailable\n", True),
            (0, 1, "sensor_spi_mode:uint", "", True),  # loaded but sensor unbound
            (0, 0, "", "", True),                     # no evidence of a sensor driver
        ):
            with self.subTest(disabled=disabled, unloaded=unloaded, parameter=parameter, deferred=deferred):
                answer(rec, inventory.DEFERRED, stdout=deferred)
                answer(rec, ["test", "!", "-e", "/etc/omarchy-mac/touchid-on"], returncode=disabled)
                answer(rec, ["test", "!", "-e", "/sys/module/apple_sep"], returncode=unloaded)
                answer(rec, ["modinfo", "-F", "parmtype", "apple-sep"], stdout=parameter)
                _, _, report = run(rec)
                missing = {n["compatible"] for n in report["inventory"]["unclaimed"]}
                self.assertEqual(sensor in missing, unclaimed)
                self.assertEqual("apple,sep" in missing, deferred.startswith("sep\t"))

    def test_the_m2_max_on_the_converged_image_has_a_driver_for_every_node(self):
        rec = json.loads(open(os.path.join(HERE, "recordings", "m2-max-converged.json"), encoding="utf-8").read())
        rec["files"][f"{rec['env']['HOME']}/.local/state/omarchy-m-test/checkpoint.json"] = None
        status, mac, report = run(rec)

        self.assertEqual(status, 0)
        self.assertEqual(mac.written[REPORT_FILE], golden("m2-max-converged"))
        # The real M2 on image 4: the video decoder's firmware is there now, and nothing is unclaimed.
        self.assertEqual(report["inventory"]["unclaimed"], [])
        found = hardware(report)
        self.assertEqual({k: v["status"] for k, v in found.items()}, {
            "hardware.drivers": "pass", "hardware.firmware": "pass", "hardware.probe-errors": "pass", "hardware.kernel-config": "pass",
        })
        # The display coprocessors' Type-C routes waited in the initramfs for the display crossbar's module
        # (mux_apple_display_crossbar, on the root filesystem); every one of them is bound now, so it's said, not failed.
        evidence = found["hardware.probe-errors"]["evidence"]
        self.assertEqual(evidence[0], "7 deferred probe(s) pending early in this boot, bound to their drivers since "
                                      "(waiting for a module the initramfs didn't carry):")
        self.assertIn("since bound: platform 315c00000.dcp: deferred probe pending: apple-dcp: /soc/dcp@315c00000/typec-routes/route@0: "
                      "failed to get display crossbar", evidence)

    def test_a_deferred_probe_whose_device_is_still_unbound_fails(self):
        rec = json.loads(open(os.path.join(HERE, "recordings", "m2-max-converged.json"), encoding="utf-8").read())
        rec["files"][f"{rec['env']['HOME']}/.local/state/omarchy-m-test/checkpoint.json"] = None
        for entry in rec["commands"]:
            if entry["argv"] == inventory.DEVICES:
                entry["stdout"] = entry["stdout"].replace("/sys/devices/platform/soc/315c00000.dcp/uevent:DRIVER=apple-dcp\n", "")
        status, mac, report = run(rec)

        found = hardware(report)["hardware.probe-errors"]
        self.assertEqual(found["status"], "fail")
        self.assertEqual(found["evidence"][0], "platform 315c00000.dcp: deferred probe pending: apple-dcp: "
                                               "/soc/dcp@315c00000/typec-routes/route@0: failed to get display crossbar")
        self.assertEqual(found["evidence"][1], "6 deferred probe(s) pending early in this boot, bound to their drivers since "
                                               "(waiting for a module the initramfs didn't carry):")


class PrivacyTest(unittest.TestCase):
    def test_the_inventory_holds_only_node_types_statuses_and_driver_states(self):
        for rec in (M2_MAX, M1_PRO):
            _, _, report = run(rec)
            inventory = report["inventory"]
            with self.subTest(machine=report["machine"]["board"]):
                self.assertEqual(set(inventory), {"nodes", "unclaimed", "kernel_config"})
                for node in inventory["nodes"]:
                    self.assertEqual(set(node), {"compatible", "status", "driver", "count"})
                text = json.dumps({k: inventory[k] for k in ("nodes", "unclaimed")})
                self.assertNotIn("/", text)  # no node path
                self.assertNotIn("@", text)  # no unit address

    def test_other_property_values_never_reach_the_report(self):
        serial = "C02ZZ1ABCDEF"

        def add_properties(stdout: str) -> str:
            return stdout + (
                f"{DT}/soc/gpu@406400000/serial-number:{serial}\0\n"
                f"{DT}/chosen/compatible:apple,{serial}\0\n"  # a subtree the inventory skips
                f"{DT}/soc/weird@1/compatible:has spaces and \"quotes\"\0\n"
            )

        _, mac, report = run(edit(M2_MAX, NODE_PROPERTIES, add_properties))

        self.assertNotIn(serial, mac.written[REPORT_FILE])
        self.assertNotIn("quotes", mac.written[REPORT_FILE])
        self.assertEqual(errors(SCHEMA, report), [])

    def test_kernel_log_evidence_is_scrubbed(self):
        line = "Sep 26 10:00:00 kestrels-mac kernel: brcmfmac 0000:01:00.0: Direct firmware load for brcm/brcmfmac4388-pcie.apple,kestrels-mac.bin failed with error -2 (fe80::1c2b:3d4e:5f60:7a8b)"
        rec = edit(M2_MAX, KERNEL_LOG, lambda stdout: stdout + line + "\n")
        rec["files"]["/proc/sys/kernel/hostname"] = {"text": "kestrels-mac\n"}

        _, mac, report = run(rec)

        evidence = results(report)["hardware.firmware"]["evidence"]
        self.assertIn("brcmfmac 0000:01:00.0: Direct firmware load for brcm/brcmfmac4388-pcie.apple,<hostname>.bin failed with error -2 (<ip>)", evidence)
        self.assertNotIn("kestrels-mac", mac.written[REPORT_FILE])


class GapMapTest(unittest.TestCase):
    def test_hardware_the_catalogue_doesnt_know_is_unknown_hardware(self):
        with open(CATALOGUE, encoding="utf-8") as f:
            catalogue = json.load(f)
        del catalogue["hardware"]["apple,t*-avd"]
        rec = copy.deepcopy(M2_MAX)
        rec["files"]["draft.json"] = {"text": json.dumps(catalogue)}
        mac = RecordedHost(rec, answers=[ENTER, ENDED])

        main(["--dry-run", "--catalogue", "draft.json"], mac)

        report = json.loads(mac.written[REPORT_FILE])
        self.assertEqual(unknown_hardware(report), [("apple,t6020-avd", 1)])

    def test_the_macbook_neos_own_hardware_is_known(self):
        # Compatibles a MacBook Neo's device tree carries that no other Mac's does.
        with open(CATALOGUE, encoding="utf-8") as f:
            catalogue = parse(f.read())
        neo = {
            "apple,j700-pmu-rtc": "rtc",
            "apple,mesa-fingerprint": "touch-id",
            "apple,sn201202x": "usb-pd",
            "apple,t8140-ave": "video-encoder",
            "maxim,max98360a": "speakers",
        }
        for compatible, feature in neo.items():
            self.assertEqual(catalogue.feature_for_hardware([compatible])["id"], feature, compatible)
        self.assertEqual(catalogue.feature_for_hardware(["apple,t8103-pmu"])["id"], "pmu")  # the RTC pattern leaves the PMU alone

    def test_a_driver_bound_everywhere_leaves_nothing_unclaimed(self):
        def bind_all(stdout: str) -> str:
            lines = stdout.splitlines()
            devices = [line.split("/uevent:")[0] for line in lines if "/uevent:OF_FULLNAME=" in line]
            return "\n".join(lines + [f"{device}/uevent:DRIVER=bound" for device in devices]) + "\n"

        _, _, report = run(edit(M2_MAX, DEVICES, bind_all))

        self.assertEqual(report["inventory"]["unclaimed"], [])
        self.assertEqual(results(report)["hardware.drivers"]["status"], "pass")
        self.assertNotIn("unbound", {node["driver"] for node in report["inventory"]["nodes"]})

    def test_a_clean_kernel_log_passes(self):
        def clean(stdout: str) -> str:
            return "".join(line + "\n" for line in stdout.splitlines() if "avd" not in line)

        _, _, report = run(edit(M2_MAX, KERNEL_LOG, clean))

        found = hardware(report)
        self.assertEqual(found["hardware.firmware"]["status"], "pass")
        self.assertEqual(found["hardware.firmware"]["evidence"], ["no firmware-load failures in this boot's kernel log"])
        self.assertEqual(found["hardware.probe-errors"]["status"], "pass")


class UnreadableTest(unittest.TestCase):
    def test_without_a_device_tree_or_device_list_the_drivers_check_is_skipped(self):
        for argv in (NODE_PROPERTIES, DEVICES):
            with self.subTest(argv=argv[-1]):
                rec = copy.deepcopy(M2_MAX)
                answer(rec, argv, returncode=2, stderr="grep: permission denied\n")

                status, _, report = run(rec)

                self.assertEqual(status, 0)
                self.assertEqual(results(report)["hardware.drivers"]["status"], "skip")
                self.assertNotIn("nodes", report["inventory"])
                self.assertIn("kernel_config", report["inventory"])
                self.assertEqual(errors(SCHEMA, report), [])

    def test_without_proc_config_the_build_options_are_not_compared(self):
        rec = copy.deepcopy(M2_MAX)
        answer(rec, KERNEL_CONFIG, returncode=1, stderr="gzip: /proc/config.gz: No such file or directory\n")

        _, _, report = run(rec)

        self.assertEqual(results(report)["hardware.kernel-config"]["status"], "skip")
        self.assertEqual(results(report)["hardware.kernel-config"]["evidence"], ["the running kernel's build options aren't readable (/proc/config.gz)"])
        self.assertNotIn("kernel_config", report["inventory"])
        self.assertEqual(errors(SCHEMA, report), [])

    def test_skipping_the_hardware_section_leaves_the_inventory_out(self):
        mac = RecordedHost(copy.deepcopy(M2_MAX), answers=[ENTER, ENDED])

        main(["--dry-run", "--skip", "hardware"], mac)

        report = json.loads(mac.written[REPORT_FILE])
        self.assertNotIn("inventory", report)
        self.assertEqual({c["status"] for c in hardware(report).values()}, {"skip"})
        self.assertNotIn(DEVICES, mac.commands_run)
        self.assertEqual(errors(SCHEMA, report), [])


class DeferredProbeTest(unittest.TestCase):
    """devices_deferred says why an unbound device is waiting; it needs root, so it may not be read."""

    def rec(self, stdout: str, returncode: int = 0) -> dict:
        rec = copy.deepcopy(M2_MAX)
        answer(rec, inventory.DEFERRED, stdout=stdout, returncode=returncode)
        return rec

    def entry(self, report: dict) -> dict:
        return next(e for e in report["inventory"]["unclaimed"] if e["compatible"] == "apple,t6020-dpaudio")

    def test_an_unclaimed_node_says_what_its_driver_is_waiting_for(self):
        _, _, report = run(self.rec("39b504000.audio-controller\tplatform: wait for supplier /soc/dart@28b000000/mapper\n"))

        self.assertEqual(self.entry(report)["deferred"], "platform: wait for supplier mapper")
        self.assertEqual(errors(SCHEMA, report), [])
        self.assertTrue(any("waiting: platform: wait for supplier mapper" in line for line in hardware(report)["hardware.drivers"]["evidence"]))

    def test_without_root_the_reason_is_not_read_and_the_evidence_says_so(self):
        _, _, report = run(self.rec("", returncode=1))

        self.assertNotIn("deferred", self.entry(report))
        self.assertTrue(any("devices_deferred" in line for line in hardware(report)["hardware.drivers"]["evidence"]))

    def test_a_reason_keeps_no_full_node_path_or_unsafe_character(self):
        _, _, report = run(self.rec("39b504000.audio-controller\tdriver: /soc/a@1/b@2 `whoami` $(id)\n"))

        reason = self.entry(report)["deferred"]
        self.assertNotIn("/", reason)
        self.assertNotIn("`", reason)
        self.assertNotIn("$", reason)

    def test_every_distinct_reason_is_kept(self):
        _, _, report = run(self.rec("39b504000.audio-controller\tfirst reason\n39b508000.audio-controller\tsecond reason\n"))

        self.assertEqual(self.entry(report)["deferred"], "first reason; second reason")

    def test_a_reason_is_scrubbed_like_evidence(self):
        _, _, report = run(self.rec("39b504000.audio-controller\twait for aa:bb:cc:dd:ee:ff at 192.168.1.20\n"))

        reason = self.entry(report)["deferred"]
        self.assertNotIn("aa:bb:cc", reason)
        self.assertNotIn("192.168.1.20", reason)

    def test_a_long_reason_fits_the_schema(self):
        _, _, report = run(self.rec("39b504000.audio-controller\t" + "x" * 500 + "\n"))

        self.assertEqual(len(self.entry(report)["deferred"]), inventory.DEFERRAL_CHARS)
        self.assertEqual(errors(SCHEMA, report), [])


class ReferenceConfigTest(unittest.TestCase):
    def test_the_pinned_asahi_config_is_the_file_its_source_names(self):
        base = os.path.join(os.path.dirname(CATALOGUE), "asahi-kernel")
        with open(os.path.join(base, "source.json"), encoding="utf-8") as f:
            source = json.load(f)
        with open(os.path.join(base, "config"), "rb") as f:
            config = f.read()

        self.assertEqual(hashlib.sha256(config).hexdigest(), source["sha256"])
        self.assertIn(f"# Linux/arm64 {source['version'].split('.asahi')[0]} Kernel Configuration", config.decode())


class ResumeTest(unittest.TestCase):
    def test_a_resumed_run_keeps_the_inventory_without_mapping_again(self):
        first = desktop_host(with_section_commands(with_home(M2_MAX)), answers=[ENTER, *UNANSWERED, INTERRUPT])
        main(["--dry-run"], first, sections=SECTIONS)
        second = desktop_host(with_section_commands(with_home(M2_MAX, checkpoint=first.written[CHECKPOINT])), answers=[ENTER, ENTER, "y"])

        main(["--dry-run"], second, sections=SECTIONS)

        self.assertNotIn(DEVICES, second.commands_run)
        self.assertEqual(json.loads(second.written[REPORT_FILE])["inventory"], json.loads(golden("m2-max-image2"))["inventory"])


if __name__ == "__main__":
    unittest.main()
