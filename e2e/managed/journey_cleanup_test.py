import json, os, subprocess, sys, tempfile, unittest
from pathlib import Path
sys.path.insert(0, os.path.dirname(__file__))
import journey

class ColdCleanupTest(unittest.TestCase):
    def _entry(self, tmp, desc_pid=9999):
        d = Path(tmp)
        (d / "desc.json").write_text(json.dumps({"pid": desc_pid, "origin": "run-1", "instance": "inst-1"}))
        rec = d / "cold-rec.json"
        rec.write_text(json.dumps({"wrapper_pid": 100, "child_ppid": 100, "child_pid": 200}))
        return {"name": "cold-same", "env": {"X": "1"}, "work": str(d), "desc": str(d / "desc.json"),
                "wrapper_records": [str(rec)], "origin": None}

    def _fake_man(self, tmp, stop_rc):
        # Fake manager: stop fails (stop_rc) or succeeds; status reports stopped only if state file set.
        p = Path(tmp) / "fake-man"; state = Path(tmp) / "state"
        p.write_text(f"""#!/bin/sh
if [ "$1" = __serve ]; then while :; do sleep 1; done; fi
if [ "$1" = stop ]; then echo {stop_rc}; exit {stop_rc}; fi
if [ -f "{state}" ]; then echo '{{"phase":"stopped"}}'; exit 0; fi
echo '{{"phase":"running"}}'; exit 0
""")
        p.chmod(0o755)
        return str(p)

    def test_natural_stop_failure_forced_only_via_captured_descendants(self):
        import signal as sigmod
        with tempfile.TemporaryDirectory() as tmp:
            man = self._fake_man(tmp, 1)
            entry = self._entry(tmp)
            child = subprocess.Popen([man, "__serve"])
            signaled = []
            def do_signal(pid, s):
                signaled.append((pid, s)); os.kill(pid, s)
            try:
                result = journey.cleanup_cold_namespace(
                    entry, man, signal_fn=do_signal,
                    descendants_fn=lambda root: [child.pid] if root == 200 else [],
                    verify_fn=lambda e: child.poll() is not None)
                self.assertTrue(result)
                self.assertTrue(signaled and all(pid == child.pid for pid, _ in signaled))
                self.assertTrue(all(pid != 9999 for pid, _ in signaled), "descriptor PID must never be signaled")
                self.assertEqual(journey.CLEANUP["cold:cold-same"]["natural_stop"], False)
            finally:
                if child.poll() is None:
                    child.kill(); child.wait(timeout=3)

    def test_forced_recovery_without_captured_identity_signals_nothing_and_not_pass(self):
        with tempfile.TemporaryDirectory() as tmp:
            man = self._fake_man(tmp, 1)
            entry = self._entry(tmp); entry["wrapper_records"] = []
            signaled = []
            result = journey.cleanup_cold_namespace(
                entry, man, signal_fn=lambda pid, sig: signaled.append(pid),
                descendants_fn=lambda root: [201], verify_fn=lambda e: False)
            self.assertFalse(result)  # cleanup failure must not become PASS
            self.assertEqual(signaled, [])
            self.assertFalse(journey.CLEANUP["cold:cold-same"]["verified_gone"])

    def test_cleanup_is_idempotent(self):
        with tempfile.TemporaryDirectory() as tmp:
            man = self._fake_man(tmp, 0)
            entry = self._entry(tmp)
            calls = []
            journey.cleanup_cold_namespace(entry, man, verify_fn=lambda e: calls.append(1) or True)
            journey.cleanup_cold_namespace(entry, man, verify_fn=lambda e: calls.append(1) or True)
            self.assertEqual(len(calls), 1)

if __name__ == "__main__":
    unittest.main()
