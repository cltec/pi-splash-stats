import json, os, socket, subprocess, sys, tempfile, unittest
from pathlib import Path
sys.path.insert(0, os.path.dirname(__file__))
import journey

GO_STUB = r"""
package main
import ("fmt";"net";"os";"os/signal";"strconv";"syscall";"time")
func env(k string) string { return os.Getenv(k) }
func main() {
 if len(os.Args) < 2 { return }
 switch os.Args[1] {
 case "__serve":
  ch := make(chan os.Signal, 1); signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
  go func(){ <-ch; os.Remove(env("FAKE_DESC")); os.Exit(0) }()
  ln, err := net.Listen("tcp", "127.0.0.1:"+env("FAKE_PORT")); if err != nil { panic(err) }
  for { c, err := ln.Accept(); if err != nil { return }; c.Close() }
 case "stop":
  n, _ := strconv.Atoi(read(env("FAKE_COUNTER"))); n++
  os.WriteFile(env("FAKE_COUNTER"), []byte(strconv.Itoa(n)), 0o644)
  ok := n >= atoi(env("FAKE_STOP_OK_ON"), 999)
  if ok { os.Remove(env("FAKE_DESC")) }
  fmt.Println("stopping"); if !ok { os.Exit(1) }
 case "status":
  c, err := net.DialTimeout("tcp", "127.0.0.1:"+env("FAKE_PORT"), 300*time.Millisecond)
  if err != nil { fmt.Println("phase: stopped"); return }
  c.Close(); fmt.Println("phase: running")
 }
}
func atoi(s string, d int) int { n, err := strconv.Atoi(s); if err != nil { return d }; return n }
func read(f string) string { b, _ := os.ReadFile(f); return string(b) }
"""


class ColdCleanupTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        d = Path(tempfile.mkdtemp(prefix="fake-man-")); cls._stubdir = d
        (d / "main.go").write_text(GO_STUB.strip())
        (d / "go.mod").write_text("module fakeman\n\ngo 1.22\n")
        r = subprocess.run(["go", "build", "-o", str(d / "fake-man"), "."], cwd=str(d),
                           capture_output=True, text=True, timeout=60)
        if r.returncode != 0: raise AssertionError("go stub build failed: " + r.stderr[:200])
    @classmethod
    def tearDownClass(cls):
        import shutil; shutil.rmtree(cls._stubdir, ignore_errors=True)
    def setUp(self):
        journey.COLD_NAMESPACES.clear(); journey.CLEANUP.clear()
        self.tmp = tempfile.TemporaryDirectory(); d = Path(self.tmp.name)
        self.man = Path(self.__class__._stubdir) / "fake-man"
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
        p = subprocess.Popen(["sh", "-c", f'"{self.man}" __serve & wait'], env=self.env, start_new_session=True, cwd=self.tmp.name)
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
            entry = self._entry()
            for _ in range(40):
                journey._capture_daemon_identity(entry, str(self.man))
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

    def test_early_launcher_exit_no_parent_no_descriptor(self):
        import time
        def free_port():
            with socket.socket() as _s: _s.bind(("127.0.0.1", 0)); return _s.getsockname()[1]
        other = Path(self.tmp.name) / "sibling"; other.mkdir()
        sib_env = dict(self.env); sib_env["FAKE_PORT"] = str(free_port())
        sibling = subprocess.Popen([str(self.man), "__serve"], env=sib_env,
                                   start_new_session=True, cwd=str(other))
        self.addCleanup(lambda: (sibling.terminate(), sibling.wait(timeout=3)))
        entry = self._entry()  # origin None, no _live_roots, no daemon_identity
        entry["env"] = dict(self.env); entry["env"]["FAKE_STOP_OK_ON"] = "999"
        def _kill_owned():
            for _ in range(10):
                ident = journey._find_owned_daemon(entry, str(self.man))
                if not ident: return
                try: os.kill(ident["pid"], 9)
                except OSError: return
                time.sleep(0.1)
        self.addCleanup(_kill_owned)  # registered before any assertion below
        launcher = subprocess.Popen(["sh", "-c", f'"{self.man}" __serve & exit'],
                                     env=self.env, start_new_session=True, cwd=self.tmp.name)
        self.addCleanup(lambda: launcher.poll() is None and (launcher.kill(), launcher.wait(timeout=3)))
        self.assertEqual(launcher.wait(timeout=5), 0)  # launcher gone before cleanup
        self.assertFalse(self.desc.exists())
        signaled = []
        def do_signal(pid, s):
            signaled.append(pid); os.kill(pid, s)
        self.assertTrue(journey.cleanup_cold_namespace(entry, str(self.man), signal_fn=do_signal))
        self.assertEqual(len(signaled), 1)
        self.assertNotEqual(signaled[0], sibling.pid)
        self.assertIsNone(sibling.poll())  # foreign/sibling untouched
        self.assertTrue(journey.CLEANUP["cold:cold-same"]["verified_gone"])
        self.assertIsNone(journey._find_owned_daemon(entry, str(self.man)))

    def test_failed_scan_cannot_authorize_cleanup(self):
        entry = self._entry(); entry["env"]["FAKE_STOP_OK_ON"] = "999"
        orig = journey._ps_rows
        def boom():
            raise journey._ScanUnknown("ps failed")
        journey._ps_rows = boom
        self.addCleanup(setattr, journey, "_ps_rows", orig)
        signaled = []
        self.assertFalse(journey.cleanup_cold_namespace(entry, str(self.man),
            signal_fn=lambda pid, sig: signaled.append(pid)))
        self.assertEqual(signaled, [])
        self.assertFalse(entry.get("_cleaned"))
        self.assertFalse(journey.CLEANUP["cold:cold-same"]["verified_gone"])

    def test_unknown_cwd_cannot_authorize_cleanup(self):
        import time
        parent = self._start_daemon()
        try:
            entry = self._entry(f"http://127.0.0.1:{self.port}")
            for _ in range(40):
                journey._capture_daemon_identity(entry, str(self.man))
                if entry.get("daemon_identity"): break
                time.sleep(0.1)
            self.assertIn("daemon_identity", entry)
            orig = journey._proc_cwd
            journey._proc_cwd = lambda pid: None
            self.addCleanup(setattr, journey, "_proc_cwd", orig)
            with self.assertRaises(journey._ScanUnknown):
                journey._find_owned_daemon(entry, str(self.man))
            signaled = []
            self.assertFalse(journey.cleanup_cold_namespace(entry, str(self.man),
                signal_fn=lambda pid, sig: signaled.append(pid)))
            self.assertEqual(signaled, [])
            self.assertFalse(entry.get("_cleaned"))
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
                journey._capture_daemon_identity(entry, str(self.man))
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
