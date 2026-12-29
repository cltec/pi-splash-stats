import json, os, socket, subprocess, sys, tempfile, unittest
from pathlib import Path
sys.path.insert(0, os.path.dirname(__file__))
import journey

FAKE = '''#!/usr/bin/env python3
import os, socket, sys, time
mode = sys.argv[1] if len(sys.argv) > 1 else ""
if mode == "__serve":
    import signal as _sig
    def _term(_s, _f):
        try: os.unlink(os.environ["FAKE_DESC"])
        except OSError: pass
        os._exit(0)
    _sig.signal(_sig.SIGTERM, _term)
    s = socket.socket(); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    s.bind(("127.0.0.1", int(os.environ["FAKE_PORT"]))); s.listen(5)
    while True:
        _conn, _addr = s.accept()
        _conn.close()
if mode == "stop":
    n = int(open(os.environ["FAKE_COUNTER"]).read() or "0") + 1
    open(os.environ["FAKE_COUNTER"], "w").write(str(n))
    if n >= int(os.environ.get("FAKE_STOP_OK_ON", "999")):
        try: os.unlink(os.environ["FAKE_DESC"])
        except OSError: pass
    print("stopping"); sys.exit(0 if n >= int(os.environ.get("FAKE_STOP_OK_ON", "999")) else 1)
if mode == "status":
    try:
        with socket.create_connection(("127.0.0.1", int(os.environ["FAKE_PORT"])), timeout=0.3):
            print("phase: running"); sys.exit(0)
    except OSError:
        print("phase: stopped"); sys.exit(0)
'''

class ColdCleanupTest(unittest.TestCase):
    def setUp(self):
        journey.COLD_NAMESPACES.clear(); journey.CLEANUP.clear()
        self.tmp = tempfile.TemporaryDirectory(); d = Path(self.tmp.name)
        self.man = d / "fake-man"; self.man.write_text(FAKE); self.man.chmod(0o755)
        self.counter = d / "counter"; self.counter.write_text("0")
        self.desc = d / "desc.json"
        self.env = {"PATH": os.environ["PATH"], "FAKE_PORT": "0", "FAKE_COUNTER": str(self.counter), "FAKE_DESC": str(self.desc)}
        # Pick a free port, then use it for the fake daemon.
        with socket.socket() as s:
            s.bind(("127.0.0.1", 0)); self.port = s.getsockname()[1]
        self.env["FAKE_PORT"] = str(self.port)

    def tearDown(self):
        self.tmp.cleanup()

    def _entry(self, origin=None):
        return {"name": "cold-same", "env": dict(self.env), "work": self.tmp.name,
                "desc": str(self.desc), "wrapper_records": [], "origin": origin, "daemon_identity": None}

    def _start_daemon(self):
        # Launcher-like parent shell holding a real __serve daemon child.
        p = subprocess.Popen(["sh", "-c", f'"{self.man}" __serve & wait'], env=self.env, start_new_session=True)
        def _reap(p=p):
            # Owned process group only (pgid == shell pid); never descriptor/user PIDs.
            try: os.killpg(p.pid, 9)
            except Exception: pass
            try: p.wait(timeout=3)
            except Exception: pass
        self.addCleanup(_reap)
        # Deterministic: only return once the daemon is actually bound, so
        # `phase: stopped` can never be a pre-bind race.
        for _ in range(50):
            if journey.port_open(self.port): return p
            import time; time.sleep(0.1)
        raise AssertionError("fake daemon did not bind")

    def test_failed_stop_forced_via_identity_captured_while_live(self):
        self.desc.write_text(json.dumps({"origin": f"http://127.0.0.1:{self.port}", "pid": 9999}))
        parent = self._start_daemon()
        try:
            entry = self._entry(); entry["_live_roots"] = [parent.pid]
            for _ in range(40):
                journey._capture_daemon_identity(entry, str(self.man), [parent.pid])
                if entry.get("daemon_identity"): break
                import time; time.sleep(0.1)
            self.assertIn("daemon_identity", entry)
            self.assertNotEqual(entry["daemon_identity"]["pid"], 9999)
            self.assertEqual(entry["origin"], f"http://127.0.0.1:{self.port}")
            signaled = []
            def do_signal(pid, s):
                signaled.append(pid); os.kill(pid, s)
            result = journey.cleanup_cold_namespace(entry, str(self.man), signal_fn=do_signal)
            self.assertTrue(result)
            self.assertEqual(signaled, [entry["daemon_identity"]["pid"]])
            self.assertTrue(journey.CLEANUP["cold:cold-same"]["verified_gone"])
        finally:
            if parent.poll() is None: parent.kill(); parent.wait(timeout=3)

    def test_unknown_origin_not_proven_by_descriptor_absence(self):
        entry = self._entry(origin=None)  # descriptor absent, status would say stopped
        self.assertFalse(journey.cleanup_cold_namespace(entry, str(self.man)))
        self.assertFalse(journey.CLEANUP["cold:cold-same"]["verified_gone"])
        # Retry allowed (not _cleaned): second call attempts again.
        self.assertFalse(journey.cleanup_cold_namespace(entry, str(self.man)))

    def test_stale_identity_never_signaled(self):
        parent = self._start_daemon()
        try:
            entry = self._entry(f"http://127.0.0.1:{self.port}")
            for _ in range(40):
                journey._capture_daemon_identity(entry, str(self.man), [parent.pid])
                if entry.get("daemon_identity"): break
                import time; time.sleep(0.1)
            entry["daemon_identity"]["birth"] = "1970-01-01 00:00:00"  # identity changed
            self.assertFalse(journey._identity_still_valid(entry, str(self.man)))
            signaled = []
            result = journey.cleanup_cold_namespace(
                entry, str(self.man), signal_fn=lambda pid, s: signaled.append(pid))
            self.assertFalse(result); self.assertEqual(signaled, [])
        finally:
            if parent.poll() is None: parent.kill(); parent.wait(timeout=3)

    def test_stop_retry_reaches_verified_without_forcing(self):
        self.env["FAKE_STOP_OK_ON"] = "2"  # first stop fails, retry succeeds
        self.desc.write_text(json.dumps({"origin": f"http://127.0.0.1:{self.port}"}))
        entry = self._entry(f"http://127.0.0.1:{self.port}")
        self.assertTrue(journey.cleanup_cold_namespace(entry, str(self.man)))
        self.assertEqual(journey.CLEANUP["cold:cold-same"]["stop_rc"], 0)

if __name__ == "__main__":
    unittest.main()
