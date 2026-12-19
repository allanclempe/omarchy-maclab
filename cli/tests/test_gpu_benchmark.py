"""Synthetic host/protocol fixtures only; none is a GPU runtime measurement."""
import copy
import gzip
import hashlib
import json
import os
from pathlib import Path
import sys
import unittest
from unittest import mock
import tempfile
import subprocess
import importlib.util
from omarchy_m_test import signing
from omarchy_m_test.host import RealHost

from omarchy_m_test import gpu_benchmark as gpu, gpu_schema, bundled
from omarchy_m_test.app import main
from omarchy_m_test.host import CommandResult, SigningError

SCHEMA=json.loads(bundled.gpu_document_schema())
HASH='1'*64
GPU='Apple M3 Pro (G15S C1)'
HEALTH={'temperatures_mc':[45000],'cpu_frequency_khz':[1800000],'devfreq_hz':[618000000],
        'ac':'online','memory_total_bytes':16*1024**3,'memory_available_bytes':12*1024**3}

def probe(work='compute',negative=False,timestamps=True,driver_id=26):
    """Invented protocol values, never labelled as recorded hardware evidence."""
    result={'status':'pass','reason':'negative-control-detected' if negative else 'completed',
      'identity':{'protocol':1,'suite':1,'device_name':GPU,'vendor_id':0x10005,'device_id':6030,'device_type':1,
        'driver_id':driver_id,'api_version':4206592,'driver_version':1,'timestamp_bits':64 if timestamps else 0,
        'timestamp_period_ps':1000,'source_sha256':HASH},
      'result':{'mismatches':1 if negative else 0,'width':1920 if work in ('raster','texture') else 0,
        'height':1080 if work in ('raster','texture') else 0,
        'operations':gpu.OPERATIONS[work]//gpu.QUERIES[work] if negative else gpu.OPERATIONS[work],
        'record_ns':1000,'submit_wait_ns':10000,'thread_cpu_ns':2000,'gpu_timestamp_ns':5000 if timestamps else 0,
        'gpu_timestamp_queries':(1 if negative else gpu.QUERIES[work]) if timestamps else 0,
        'gpu_timestamp_status':'supported' if timestamps else 'unsupported','bo_lifetime_ns':20000 if work=='bo-lifetime' else 0,
        'owned_bytes_peak':64*1024**2 if work=='copy' else 1024**2},
      'helper_sha256':HASH,'driver_libraries':[{'role':'implementation','sha256':HASH,'system_provider':True}],
      'before':HEALTH,'after':HEALTH,'samples':[HEALTH],'kernel_fault_log_available':True}
    return copy.deepcopy(result)

class Mac:
    def __init__(self,answer='y',fault=None,ac='online'):
        self.answer=answer;self.fault=fault;self.ac=ac;self.calls=[];self.written={};self.output=[];self.posts=[];self.signs=[];self.private=[]
    def run(self,args):
        self.calls.append(list(args))
        if args==['uname','-m']:return CommandResult(0,'aarch64\n','')
        if args==['uname','-r']:return CommandResult(0,'7.2.11-fixture\n','')
        if args==gpu.PACKAGE_QUERY:return CommandResult(0,'mesa-aurora 1:26.3.0-1\nvulkan-aurora 1:26.3.0-1\n','')
        raise AssertionError('unexpected operation: '+str(args))
    def read_file(self,path):
        if path in self.written:return self.written[path].encode()
        data={'/proc/device-tree/model':b'Apple MacBook Pro (16-inch, M3 Pro, 2023)\0',
              '/proc/device-tree/compatible':b'apple,j516s\0apple,t6030\0apple,arm-platform\0',
              '/proc/config.gz':gzip.compress(b'CONFIG_DRM_ASAHI=y\n'),'/etc/hostname':b'private-owner-laptop\n'}
        if path not in data:raise FileNotFoundError(path)
        return data[path]
    def list_dir(self,path):
        if path=='/home':return ['private-owner']
        raise FileNotFoundError(path)
    def run_bundled(self,name,args):
        self.calls.append(['bundled:'+name,*args]);assert name=='gpu-benchmark'
        if args==['snapshot']:
            snap=copy.deepcopy(HEALTH);snap['ac']=self.ac
            return CommandResult(0,json.dumps({'status':'pass','snapshot':snap}),'')
        result=probe(args[0],len(args)==2)
        if self.fault:result=self.fault(result,args)
        return CommandResult(0,json.dumps(result),'')
    def prompt(self,_):return self.answer
    def env(self,key):return '/home/private-owner' if key=='HOME' else None
    def show(self,s):self.output.append(s)
    def sleep(self,_):pass
    def write_file(self,path,text,private=False):self.written[path]=text;self.private.append(private)
    def machine_sign(self,key_path,namespace,message):
        self.signs.append((namespace,message))
        raise SigningError('deliberately absent fixture key /home/private-owner/10.0.0.7')

class ProtocolTests(unittest.TestCase):
    def test_full_success_and_exact_dimensions(self):
        self.assertEqual(gpu.parse_run(json.dumps(probe('raster')),'raster')['status'],'pass')
        bad=probe('raster');bad['result']['width']=1919
        self.assertEqual(gpu.parse_run(json.dumps(bad),'raster')['status'],'fail')
    def test_wrong_pixels_software_and_mixed_provider_cannot_pass(self):
        mutations=[lambda p:p['result'].update(mismatches=1),lambda p:p['identity'].update(device_name='llvmpipe'),
                   lambda p:p['driver_libraries'][0].update(system_provider=False)]
        for mutate in mutations:
            p=probe();mutate(p);self.assertEqual(gpu.parse_run(json.dumps(p),'compute')['status'],'fail')
    def test_native_apple_identity_is_a_required_pair(self):
        self.assertEqual(gpu.parse_run(json.dumps(probe(driver_id=26)),'compute')['status'],'pass')
        self.assertEqual(gpu.parse_run(json.dumps(probe(driver_id=35)),'compute')['status'],'pass')
        # No PCI-vendor override or arbitrary Mesa/software/MoltenVK admission.
        for update in ({'vendor_id':0x106b},{'vendor_id':0x1002},{'driver_id':14},
                       {'driver_id':13},{'driver_id':25},{'driver_id':34},{'driver_id':36},
                       {'device_type':4},{'device_type':2},{'device_type':3},{'api_version':4194304},
                       {'device_name':'llvmpipe'},{'device_name':'Apple M1 translated'}):
            p=probe();p['identity'].update(update)
            self.assertEqual(gpu.parse_run(json.dumps(p),'compute')['status'],'fail',update)
        for update in ({'vendor_id':0x106b},{'device_type':4},{'api_version':4194304},{'device_name':'llvmpipe'}):
            p=probe(driver_id=35);p['identity'].update(update)
            self.assertEqual(gpu.parse_run(json.dumps(p),'compute')['status'],'fail',update)

    def test_unequal_dispatch_work_is_rejected(self):
        p=probe('submit-batched');p['result']['operations']=4096
        self.assertEqual(gpu.parse_run(json.dumps(p),'submit-batched')['status'],'fail')
        self.assertEqual(gpu.OPERATIONS['submit-batched'],gpu.OPERATIONS['submit-single'])
    def test_unsupported_gpu_time_is_absent_not_cpu_time_or_zero(self):
        run=gpu.parse_run(json.dumps(probe(timestamps=False)),'compute')
        self.assertEqual(run['status'],'pass');self.assertNotIn('gpu_timestamp_ns',run['measurements'])
        metric=next(x for x in gpu.metrics_for([{'phase':'measured',**run}]) if x['id']=='gpu_timestamp_ns')
        self.assertEqual(metric['status'],'unsupported');self.assertEqual(metric['statistics'],{})
    def test_missing_availability_or_float_timing_cannot_pass(self):
        for field,value in [('gpu_timestamp_queries',0),('record_ns',1.5)]:
            p=probe();p['result'][field]=value
            self.assertEqual(gpu.parse_run(json.dumps(p),'compute')['status'],'fail')
    def test_negative_control_requires_exact_single_mismatch(self):
        p=probe(negative=True);self.assertEqual(gpu.parse_run(json.dumps(p),'compute',True)['status'],'pass')
        p['result']['mismatches']=0;self.assertEqual(gpu.parse_run(json.dumps(p),'compute',True)['status'],'fail')
    def test_statistics_preserve_order_and_honest_spread(self):
        s=gpu.summarize([7,1,6,2,5,3,4]);self.assertEqual(s['median'],4);self.assertEqual(s['iqr'],3)
        self.assertEqual(s['raw'],[7,1,6,2,5,3,4]);self.assertNotIn('confidence_interval',s)

class CliTests(unittest.TestCase):
    def test_whole_offline_run_matches_new_schema_and_uses_no_normal_checks(self):
        mac=Mac();self.assertEqual(main(['--gpu-benchmark','--accept-gpu-risk'],mac),0)
        doc=json.loads(mac.written['omarchy-m-test-gpu-benchmark.json'])
        self.assertEqual(gpu_schema.errors(SCHEMA,doc),[])
        self.assertEqual(len(doc['schedule']),7*9);self.assertTrue(all(x['status']=='pass' for x in doc['cases']))
        self.assertEqual(mac.posts,[]);self.assertTrue(all(mac.private));self.assertEqual(mac.signs[0][0],gpu.NAMESPACE)
        self.assertFalse(any(c[0].startswith('bundled:') and c[0]!='bundled:gpu-benchmark' for c in mac.calls))
        self.assertFalse(any(c[0] in ('sudo','curl','systemctl','cryptsetup') for c in mac.calls))
    def test_failing_probe_private_paths_never_escape_document_or_signing(self):
        private='/home/private-owner/assets/10.0.0.7/725346d2-f127-47bc-b464-9dd46155e8d6.pak'
        def bad(value,args):return {'status':'fail','reason':'probe-execution','stderr':private,'asset_path':private,'before':{'ac':'online','hostname':private}}
        mac=Mac(fault=bad);self.assertEqual(main(['--gpu-benchmark','--accept-gpu-risk'],mac),2)
        text=next(iter(mac.written.values()));signed_input=mac.signs[0][1].decode()
        for secret in (private,'private-owner','10.0.0.7','725346d2-f127-47bc-b464-9dd46155e8d6'):
            self.assertNotIn(secret,text);self.assertNotIn(secret,signed_input)
        self.assertEqual(gpu_schema.errors(SCHEMA,json.loads(text)),[])
    def test_missing_helper_is_truthful_unsupported_no_samples(self):
        mac=Mac(fault=lambda *_:{'status':'unsupported','reason':'helper-not-built'})
        self.assertEqual(main(['--gpu-benchmark','--accept-gpu-risk'],mac),2)
        doc=json.loads(next(iter(mac.written.values())));self.assertEqual(doc['status'],'unsupported');self.assertEqual(doc['schedule'],[])
        self.assertTrue(all(not x['runs'] for x in doc['cases']))
    def test_decline_and_bad_repetition_do_not_run_work(self):
        for argv in (['--gpu-benchmark'],['--gpu-benchmark','--benchmark-repetitions','1']):
            mac=Mac(answer='n');self.assertIn(main(argv,mac),(1,4));self.assertEqual(mac.calls,[]);self.assertEqual(mac.written,{})
    def test_changed_implementation_stops_experiment(self):
        n=0
        def drift(value,args):
            nonlocal n;n+=1
            if n>=3:value['helper_sha256']='2'*64
            return value
        mac=Mac(fault=drift);self.assertEqual(main(['--gpu-benchmark','--accept-gpu-risk'],mac),2)
        self.assertEqual(json.loads(next(iter(mac.written.values())))['status'],'fail')
    def test_seeded_schedule_is_reproducible_and_not_grouped_by_workload(self):
        a=gpu.execute(Mac(),seed=42);b=gpu.execute(Mac(),seed=42)
        self.assertEqual(a['schedule'],b['schedule']);self.assertEqual(len(set(x['workload'] for x in a['schedule'][:7])),7)
    def test_custom_kernel_embedded_personal_hint_is_redacted(self):
        class PersonalMac(Mac):
            def run(self, args):
                if args == ['uname', '-r']:
                    return CommandResult(0, '7.2-private-owner-custom', '')
                return super().run(args)
        mac = PersonalMac()
        self.assertEqual(main(['--gpu-benchmark', '--accept-gpu-risk'], mac), 0)
        self.assertNotIn('private-owner', next(iter(mac.written.values())))
        self.assertNotIn('private-owner', mac.signs[0][1].decode())

    def test_comparison_rejects_float_documents_and_changed_kernel(self):
        doc = gpu.execute(Mac())
        other = copy.deepcopy(doc)
        other['machine']['kernel'] = 'another-kernel'
        self.assertFalse(gpu.compare(doc, other)['comparable_stack'])
        other = copy.deepcopy(doc)
        other['cases'][0]['runs'][0]['measurements']['record_ns'] = 1000.0
        self.assertFalse(gpu.integer_document(other))

    def test_real_signature_uses_dedicated_namespace_and_detects_tampering(self):
        with tempfile.TemporaryDirectory() as state:
            class SigningMac(Mac):
                def env(self, key):
                    return state if key == 'XDG_STATE_HOME' else super().env(key)
                def machine_sign(self, key_path, namespace, message):
                    return RealHost().machine_sign(key_path, namespace, message)
            mac = SigningMac()
            self.assertEqual(main(['--gpu-benchmark', '--accept-gpu-risk'], mac), 0)
            document = json.loads(next(iter(mac.written.values())))
            self.assertEqual(gpu_schema.errors(SCHEMA, document), [])
            allowed = Path(state) / 'allowed_signers'
            sig = Path(state) / 'document.sig'
            allowed.write_text('machine namespaces="' + gpu.NAMESPACE + '" ' + document['signature']['public_key'] + '\n')
            sig.write_text(document['signature']['signature'] + '\n')
            command = ['ssh-keygen', '-Y', 'verify', '-f', str(allowed), '-I', 'machine', '-n', gpu.NAMESPACE, '-s', str(sig)]
            self.assertEqual(subprocess.run(command, input=signing.canonical(document), capture_output=True).returncode, 0)
            document['protocol']['order_seed'] += 1
            self.assertNotEqual(subprocess.run(command, input=signing.canonical(document), capture_output=True).returncode, 0)

    def test_comparison_never_invents_significance_or_combined_score(self):
        a=gpu.execute(Mac());b=copy.deepcopy(a);b['machine']['chip']='M1'
        result=gpu.compare(a,b);self.assertTrue(result['comparable_stack']);self.assertNotIn('score',result)
        self.assertTrue(all(x['median_change_ppm']==0 for x in result['metrics']))
        b['stack']['packages'][0]['version']='2.0';self.assertFalse(gpu.compare(a,b)['comparable_stack'])

    def test_bundled_schema_matches_repo_schema(self):
        repo_schema = Path(__file__).parents[2] / 'schema' / 'gpu-benchmark-v1.schema.json'
        if not repo_schema.is_file():
            self.skipTest('repo schema directory not present')
        self.assertEqual(json.loads(bundled.gpu_document_schema()), json.loads(repo_schema.read_text()))

    def test_battery_offline_refuses_before_running_workloads(self):
        for argv in (['--gpu-benchmark', '--accept-gpu-risk'],
                     ['--gpu-benchmark', '--dry-run', '--accept-gpu-risk']):
            with self.subTest(argv=argv):
                mac = Mac(ac='offline')
                self.assertEqual(main(argv, mac), 2)
                joined = '\n'.join(mac.output)
                self.assertIn('AC power is not confirmed', joined)
                self.assertIn('Plug in AC power', joined)
                self.assertIn('Nothing ran.', joined)
                self.assertNotIn('privacy/schema boundary', joined)
                self.assertIn(['bundled:gpu-benchmark', 'snapshot'], mac.calls)
                self.assertFalse(any(c[0] == 'bundled:gpu-benchmark' and c[1] != 'snapshot' for c in mac.calls))
                self.assertNotIn(gpu.PACKAGE_QUERY, mac.calls)
                self.assertEqual(mac.written, {})
                self.assertEqual(mac.signs, [])
                self.assertEqual(mac.posts, [])

    def test_unknown_ac_refuses_before_running_workloads(self):
        mac = Mac(ac='unknown')
        self.assertEqual(main(['--gpu-benchmark', '--accept-gpu-risk'], mac), 2)
        joined = '\n'.join(mac.output)
        self.assertIn('AC status could not be determined', joined)
        self.assertIn('Nothing ran.', joined)
        self.assertFalse(any(c[0] == 'bundled:gpu-benchmark' and c[1] != 'snapshot' for c in mac.calls))
        self.assertEqual(mac.written, {})

    def test_failed_snapshot_refuses_before_launching_workloads(self):
        mac = Mac(ac='online')
        with mock.patch.object(gpu, 'snapshot', return_value={}):
            self.assertEqual(main(['--gpu-benchmark', '--accept-gpu-risk'], mac), 2)
        joined = '\n'.join(mac.output)
        self.assertIn('AC status could not be determined', joined)
        self.assertFalse(any(c[0] == 'bundled:gpu-benchmark' and c[1] != 'snapshot' for c in mac.calls))
        self.assertEqual(mac.written, {})
        self.assertEqual(mac.signs, [])

    def test_dry_run_on_ac_runs_locally_and_never_uploads(self):
        mac = Mac(ac='online')
        self.assertEqual(main(['--gpu-benchmark', '--dry-run', '--accept-gpu-risk'], mac), 0)
        doc = json.loads(mac.written['omarchy-m-test-gpu-benchmark.json'])
        self.assertEqual(gpu_schema.errors(SCHEMA, doc), [])
        self.assertEqual(mac.posts, [])

    def test_non_pass_case_prints_stop_reason(self):
        mac = Mac(fault=lambda *_: {'status': 'guard-inconclusive', 'reason': 'ac-not-confirmed', 'before': {**HEALTH, 'ac': 'offline'}})
        self.assertEqual(main(['--gpu-benchmark', '--accept-gpu-risk'], mac), 2)
        joined = '\n'.join(mac.output)
        self.assertIn('guard-inconclusive (ac-not-confirmed)', joined)
        self.assertEqual(gpu_schema.errors(SCHEMA, json.loads(mac.written['omarchy-m-test-gpu-benchmark.json'])), [])

    def test_schema_boundary_failure_reports_concrete_schema_path(self):
        stricter = copy.deepcopy(SCHEMA)
        stricter['properties']['tool']['properties']['name'] = {'const': 'other-tool'}
        mac = Mac(fault=lambda *_: {'status': 'unsupported', 'reason': 'helper-not-built'})
        with mock.patch.object(bundled, 'gpu_document_schema', return_value=json.dumps(stricter).encode()):
            self.assertEqual(main(['--gpu-benchmark', '--accept-gpu-risk'], mac), 4)
        joined = '\n'.join(mac.output)
        self.assertIn('privacy/schema boundary', joined)
        self.assertIn('$.tool.name:', joined)
        self.assertNotIn('private-owner', joined)
        self.assertEqual(mac.written, {})
        self.assertEqual(mac.signs, [])

    def test_lab_test_mode_validates_writes_compares_and_refuses_battery(self):
        cli_dir = str(Path(__file__).parents[1])
        script = (
            "import json\n"
            "from omarchy_m_test.app import main\n"
            "from omarchy_m_test import bundled, gpu_schema\n"
            "from tests.test_gpu_benchmark import Mac\n"
            "schema = json.loads(bundled.gpu_document_schema())\n"
            "ac_mac = Mac(ac='online')\n"
            "ac_status = main(['--gpu-benchmark', '--accept-gpu-risk', '--output', 'a.json'], ac_mac)\n"
            "doc = json.loads(ac_mac.written['a.json'])\n"
            "ac_mac.written['b.json'] = ac_mac.written['a.json']\n"
            "cmp_status = main(['--gpu-compare', 'a.json', 'b.json', '--output', 'cmp.json'], ac_mac)\n"
            "bat_mac = Mac(ac='offline')\n"
            "bat_status = main(['--gpu-benchmark', '--accept-gpu-risk'], bat_mac)\n"
            "print(json.dumps({\n"
            "  'ac_status': ac_status,\n"
            "  'tool_name': doc['tool']['name'],\n"
            "  'schema_errors': gpu_schema.errors(schema, doc),\n"
            "  'cmp_status': cmp_status,\n"
            "  'bat_status': bat_status,\n"
            "  'bat_output': bat_mac.output,\n"
            "  'bat_calls': bat_mac.calls,\n"
            "  'bat_written': list(bat_mac.written),\n"
            "}))\n"
        )
        env = {k: v for k, v in os.environ.items() if k not in ('LAB_TEST', 'LAB_MACHINE_KEY')}
        env['LAB_TEST'] = '1'
        done = subprocess.run([sys.executable, '-B', '-c', script], cwd=cli_dir, env=env, capture_output=True, text=True, timeout=60)
        self.assertEqual(done.returncode, 0, done.stderr)
        res = json.loads(done.stdout)
        self.assertEqual(res['ac_status'], 0)
        self.assertEqual(res['tool_name'], 'lab')
        self.assertEqual(res['schema_errors'], [])
        self.assertEqual(res['cmp_status'], 0)
        self.assertEqual(res['bat_status'], 2)
        bat_text = '\n'.join(res['bat_output'])
        self.assertIn('AC power is not confirmed', bat_text)
        self.assertNotIn('privacy/schema boundary', bat_text)
        self.assertFalse(any(c[0] == 'bundled:gpu-benchmark' and c[1] != 'snapshot' for c in res['bat_calls']))
        self.assertEqual(res['bat_written'], [])


class LauncherGuards(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        path = Path(__file__).parents[1] / 'omarchy_m_test/gpu_native/launcher.py'
        spec = importlib.util.spec_from_file_location('gpu_host_operation_fixture', path)
        cls.operation = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(cls.operation)

    def _write_supply(self, root, name, files):
        entry = Path(root) / name
        entry.mkdir(parents=True, exist_ok=True)
        for key, value in files.items():
            (entry / key).write_text(f'{value}\n')

    def test_own_memory_and_thermal_guards_fail_closed(self):
        op = self.operation
        self.assertIsNone(op.guard(copy.deepcopy(HEALTH)))
        for update, reason in (({'ac':'unknown'},'ac-not-confirmed'),
                               ({'ac':'offline'},'ac-not-confirmed'),
                               ({'temperatures_mc':[]},'temperature-unavailable'),
                               ({'temperatures_mc':[85000]},'experimental-temperature-stop'),
                               ({'memory_available_bytes':1024**3},'memory-reserve')):
            h=copy.deepcopy(HEALTH);h.update(update)
            self.assertEqual(op.guard(h),reason)

    def test_read_ac_laptop_online_offline_and_unknown(self):
        op = self.operation
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            laptop_model = root / 'model'
            laptop_model.write_bytes(b'Apple MacBook Pro (16-inch, M4 Max)\0')

            # Laptop on AC (macsmc-ac online=1, battery present, idle USB-C ports online=0)
            ps = root / 'ac_online'
            self._write_supply(ps, 'macsmc-ac', {'type': 'Mains', 'online': '1'})
            self._write_supply(ps, 'macsmc-battery', {'type': 'Battery', 'scope': 'System', 'present': '1'})
            self._write_supply(ps, 'tps6598x-source-psy-1-0a', {'type': 'USB', 'online': '0'})
            self.assertEqual(op.read_ac(ps, laptop_model), 'online')

            # Laptop on battery (macsmc-ac online=0, even if a USB port reports online=1)
            ps = root / 'on_battery'
            self._write_supply(ps, 'macsmc-ac', {'type': 'Mains', 'online': '0'})
            self._write_supply(ps, 'macsmc-battery', {'type': 'Battery', 'scope': 'System', 'present': '1'})
            self._write_supply(ps, 'tps6598x-source-psy-1-08', {'type': 'USB', 'online': '1'})
            self.assertEqual(op.read_ac(ps, laptop_model), 'offline')

            # Laptop without Mains supply charging over USB-PD
            ps = root / 'usb_only_online'
            self._write_supply(ps, 'macsmc-battery', {'type': 'Battery', 'scope': 'System', 'present': '1'})
            self._write_supply(ps, 'tps6598x-source-psy-1-08', {'type': 'USB', 'online': '1'})
            self.assertEqual(op.read_ac(ps, laptop_model), 'online')

            # Laptop with only macsmc-battery and no online attribute -> unknown (fail closed)
            ps = root / 'battery_only'
            self._write_supply(ps, 'macsmc-battery', {'type': 'Battery', 'scope': 'System', 'present': '1'})
            self.assertEqual(op.read_ac(ps, laptop_model), 'unknown')

            # Bring-up MacBook without battery driver yet: must NOT be misclassified as desktop
            ps = root / 'bringup_laptop_empty'
            ps.mkdir()
            self.assertEqual(op.read_ac(ps, laptop_model), 'unknown')
            ps = root / 'bringup_laptop_usb_off'
            self._write_supply(ps, 'tps6598x-source-psy-1-0a', {'type': 'USB', 'online': '0'})
            self.assertEqual(op.read_ac(ps, laptop_model), 'offline')

            # Missing /sys/class/power_supply directory -> unknown (fail closed)
            self.assertEqual(op.read_ac(root / 'nonexistent', laptop_model), 'unknown')

    def test_read_ac_desktop_mac_without_battery_confirms_online(self):
        op = self.operation
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for model in ('Apple Mac Studio (M4 Max, 2025)',
                          'Apple Mac mini (M2, 2023)',
                          'Apple iMac (24-inch (4-port), M4, 2024)',
                          'Apple Mac Pro (2023)'):
                with self.subTest(model=model):
                    model_file = root / 'model'
                    model_file.write_bytes(model.encode() + b'\0')
                    empty_ps = root / 'empty_ps'
                    empty_ps.mkdir(exist_ok=True)
                    ac = op.read_ac(empty_ps, model_file)
                    self.assertEqual(ac, 'online')
                    h = copy.deepcopy(HEALTH); h['ac'] = ac
                    self.assertIsNone(op.guard(h))

            # Mac mini with Bluetooth mouse battery (scope=Device) and idle USB-C ports (online=0)
            mini_model = root / 'mini_model'
            mini_model.write_bytes(b'Apple Mac mini (M4 Pro, 2024)\0')
            ps = root / 'desktop_peripherals'
            self._write_supply(ps, 'hidpp_battery_0', {'type': 'Battery', 'scope': 'Device', 'present': '1'})
            self._write_supply(ps, 'tps6598x-source-psy-1-0a', {'type': 'USB', 'online': '0'})
            self.assertEqual(op.read_ac(ps, mini_model), 'online')

            # Desktop with a system-scoped UPS battery and no online mains -> fails closed
            ps = root / 'desktop_ups'
            self._write_supply(ps, 'hid-ups', {'type': 'Battery', 'scope': 'System', 'present': '1'})
            self.assertEqual(op.read_ac(ps, mini_model), 'unknown')

            # Desktop with a system-scoped type=UPS reporting online=0 -> authoritative offline
            ps = root / 'desktop_ups_type'
            self._write_supply(ps, 'ups-0', {'type': 'UPS', 'scope': 'System', 'online': '0'})
            self.assertEqual(op.read_ac(ps, mini_model), 'offline')

            # Desktop with a system-scoped type=UPS missing online or with non-integer online -> unknown
            ps = root / 'desktop_ups_missing_online'
            self._write_supply(ps, 'ups-0', {'type': 'UPS', 'scope': 'System'})
            self.assertEqual(op.read_ac(ps, mini_model), 'unknown')

            ps = root / 'desktop_ups_bad_online'
            self._write_supply(ps, 'ups-0', {'type': 'UPS', 'scope': 'System', 'online': 'bad'})
            self.assertEqual(op.read_ac(ps, mini_model), 'unknown')

            # Desktop with a system-scoped type=Mains missing online -> unknown;
            # an online USB power supply next to an unreadable Mains still yields online.
            ps = root / 'desktop_mains_missing_online'
            self._write_supply(ps, 'mains-0', {'type': 'Mains', 'scope': 'System'})
            self.assertEqual(op.read_ac(ps, mini_model), 'unknown')

            ps = root / 'desktop_mains_unreadable_usb_online'
            self._write_supply(ps, 'mains-0', {'type': 'Mains', 'scope': 'System'})
            self._write_supply(ps, 'usb-pd-0', {'type': 'USB', 'online': '1'})
            self.assertEqual(op.read_ac(ps, mini_model), 'online')

    def test_desktop_models_match_catalogue_battery_flag(self):
        cat = json.loads((Path(__file__).resolve().parents[2] / 'catalogue' / 'catalogue.json').read_text())
        for board in cat['boards'].values():
            dt_model = f"Apple {board['name']}"
            is_desktop = dt_model.startswith(self.operation.DESKTOP_MODELS)
            self.assertEqual(is_desktop, board['hardware'].get('battery') is False, dt_model)

    def test_source_tree_without_native_binary_never_starts_a_probe(self):
        self.assertEqual(self.operation.run('compute'), {'status':'unsupported','reason':'helper-not-built'})

    def test_aurora_vulkan_library_and_fault_regex(self):
        import re
        from unittest import mock
        op = self.operation
        pattern = re.compile(op.FAULTS['gpu-fault'], re.I)
        for bad in ('aurora: command timeout', 'aurora: GPU faulted', 'asahi: GPU faulted', 'agx: resetting', 'aurora: ring hung', 'asahi: WorkQueue: signal_fault() called with no event and pending jobs.', 'aurora: WorkQueue: signal_fault() called'):
            self.assertIsNotNone(pattern.search(bad), bad)
        for benign in ('aurora: power state changed', 'aurora: using default configuration'):
            self.assertIsNone(pattern.search(benign), benign)
        with tempfile.TemporaryDirectory() as tmp:
            lib = Path(tmp) / 'libvulkan_aurora.so'
            lib.write_bytes(b'vk')
            fake_maps = f'1000-2000 r-xp 0000 00:00 1 {lib}\n'
            real_read_text = Path.read_text
            def fake_read(self, *args, **kwargs):
                if str(self) == '/proc/123/maps':
                    return fake_maps
                return real_read_text(self, *args, **kwargs)
            with mock.patch.object(Path, 'read_text', fake_read):
                rows = op.mappings(123)
            self.assertEqual(len(rows), 1)
            self.assertEqual(rows[0]['role'], 'implementation')
            self.assertFalse(rows[0]['system_provider'])

    def test_launcher_allows_honeykrisp_and_borealis_driver_ids(self):
        op = self.operation
        self.assertEqual(op.NATIVE_DRIVER_IDS, (26, 35))
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            bin_dir = root / 'bin'
            bin_dir.mkdir()
            src_names = ('benchmark.c', 'compute.comp', 'fullscreen.vert', 'raster.frag', 'texture.frag')
            sources = {}
            for name in src_names:
                p = root / name
                p.write_text(f'// {name}\n')
                sources[name] = op.digest(p)
            source_sha = hashlib.sha256(
                json.dumps(sources, sort_keys=True, separators=(',', ':')).encode()
            ).hexdigest()
            binary = bin_dir / 'gpu-benchmark-vulkan'
            # Minimal 20-byte ELF64 little-endian aarch64 header (e_machine=183)
            binary.write_bytes(b'\x7fELF\x02\x01' + b'\x00' * 12 + (183).to_bytes(2, 'little'))
            (bin_dir / 'gpu-benchmark-build.json').write_text(json.dumps({
                'suite': 1, 'executable_sha256': op.digest(binary),
                'sources': sources, 'source_sha256': source_sha,
            }))
            drivers = [
                {'role': 'implementation', 'sha256': HASH, 'system_provider': True},
                {'role': 'loader', 'sha256': HASH, 'system_provider': True},
            ]
            def run_with_driver_id(driver_id):
                p = probe('compute', driver_id=driver_id)
                id_rec = {'kind': 'identity', **p['identity'], 'source_sha256': source_sha}
                res_rec = {'kind': 'result', 'workload': 'compute', **p['result']}
                payload = (json.dumps(id_rec) + '\n' + json.dumps(res_rec) + '\n').encode()
                r_out, w_out = os.pipe()
                r_err, w_err = os.pipe()
                os.write(w_out, payload); os.close(w_out); os.close(w_err)
                fake_proc = mock.MagicMock()
                fake_proc.pid = 4242
                fake_proc.stdout = os.fdopen(r_out, 'rb', buffering=0)
                fake_proc.stderr = os.fdopen(r_err, 'rb', buffering=0)
                fake_proc.poll.return_value = 0
                fake_proc.wait.return_value = 0
                try:
                    with mock.patch.object(op, 'ROOT', root), \
                         mock.patch.object(op, 'snapshot', return_value=copy.deepcopy(HEALTH)), \
                         mock.patch.object(op, 'fault_counts', return_value={'available': True, 'counts': {'gpu-fault': 0}}), \
                         mock.patch.object(op, 'mappings', return_value=drivers), \
                         mock.patch.object(op.subprocess, 'Popen', return_value=fake_proc):
                        return op.run('compute')
                finally:
                    fake_proc.stdout.close()
                    fake_proc.stderr.close()

            for native_id in (26, 35):
                res = run_with_driver_id(native_id)
                self.assertEqual(res['status'], 'pass', native_id)
                self.assertEqual(res['identity']['driver_id'], native_id)
            for bad_id in (13, 14, 25, 34, 36):
                res = run_with_driver_id(bad_id)
                self.assertEqual(res['status'], 'fail', bad_id)
                self.assertEqual(res['reason'], 'probe-protocol-or-correctness', bad_id)

    def test_mappings_recognizes_aurora_and_legacy_vulkan_providers(self):
        op = self.operation
        maps_text = '\n'.join([
            '1000-2000 r-xp 0000 00:00 1 /usr/lib/libvulkan.so.1.4.363',
            '2000-3000 r-xp 0000 00:00 2 /usr/lib/libvulkan_aurora.so',
            '3000-4000 r-xp 0000 00:00 3 /usr/lib/libvulkan_lvp.so',
            '4000-5000 r-xp 0000 00:00 4 /tmp/libvulkan_aurora.so',
        ]) + '\n'
        hashes = {
            '/usr/lib/libvulkan.so.1.4.363': 'a' * 64,
            '/usr/lib/libvulkan_aurora.so': 'b' * 64,
            '/tmp/libvulkan_aurora.so': 'c' * 64,
        }
        orig_read_text = Path.read_text
        def fake_read_text(self, *args, **kwargs):
            if str(self) == '/proc/4242/maps':
                return maps_text
            return orig_read_text(self, *args, **kwargs)
        with mock.patch.object(Path, 'read_text', fake_read_text), \
             mock.patch.object(Path, 'resolve', lambda self: self), \
             mock.patch.object(op, 'digest', side_effect=lambda p: hashes[str(p)]):
            got = op.mappings(4242)
        self.assertEqual(got, [
            {'role': 'implementation', 'sha256': 'b' * 64, 'system_provider': True},
            {'role': 'implementation', 'sha256': 'c' * 64, 'system_provider': False},
            {'role': 'loader', 'sha256': 'a' * 64, 'system_provider': True},
        ])
        for legacy in ('libvulkan_asahi.so', 'libvulkan_honeykrisp.so', 'libvulkan_borealis.so', 'libvulkan_aurora.so.1'):
            single = f'1000-2000 r-xp 0000 00:00 1 /usr/lib/{legacy}\n'
            with mock.patch.object(Path, 'read_text', lambda self, *a, s=single, **kw: s), \
                 mock.patch.object(Path, 'resolve', lambda self: self), \
                 mock.patch.object(op, 'digest', return_value='d' * 64):
                self.assertEqual(
                    op.mappings(4242),
                    [{'role': 'implementation', 'sha256': 'd' * 64, 'system_provider': True}],
                    legacy,
                )

    def test_fault_counts_matches_aurora_gpu_faults_and_ignores_benign_default(self):
        op = self.operation
        journal = '\n'.join([
            'aurora: using default configuration',
            'aurora: power state changed',
            'aurora: command timeout',
            'aurora: GPU fault at 0x1000',
            'asahi: timed out waiting for firmware',
            'agx: reset requested',
        ]).encode()
        done = subprocess.CompletedProcess(['journalctl'], 0, stdout=journal, stderr=b'')
        with mock.patch.object(op.subprocess, 'run', return_value=done):
            res = op.fault_counts()
        self.assertTrue(res['available'])
        self.assertEqual(res['counts']['gpu-fault'], 4)
        self.assertEqual(res['counts']['kernel-fault'], 0)

if __name__=='__main__':unittest.main()
