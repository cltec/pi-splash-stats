"""Cleanup proof regressions: only a kernel ECHILD result means "gone"."""
import os
import signal
import subprocess
import sys
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(__file__))
import journey
import reaper


class FakeKernel:
    """Injected waitpid/child-list/kill/clock. `children` stay alive until a
    signal listed in `dies_on` reaches them; exited ones are reaped once."""

    def __init__(self, children=(), dies_on=(signal.SIGTERM, signal.SIGKILL), hidden=()):
        self.live = list(children)
        self.hidden = list(hidden)   # descendants not (yet) in the child list
        self.zombies = []
        self.dies_on = dies_on
        self.signals = []
        self.now = 0.0

    def waitpid(self, pid, options):
        assert (pid, options) == (-1, os.WNOHANG)
        if self.zombies:
            return self.zombies.pop(0), 0
        if not self.live and not self.hidden:
            raise ChildProcessError()
        return 0, 0

    def children(self):
        return list(self.live)

    def kill(self, pid, sig):
        self.signals.append((pid, sig))
        if pid in self.live and sig in self.dies_on:
            self.live.remove(pid)
            self.zombies.append(pid)

    def clock(self):
        return self.now

    def sleep(self, seconds):
        self.now += seconds

    def reaper(self, **override):
        parts = dict(waitpid=self.waitpid, children=self.children, kill=self.kill,
                     clock=self.clock, sleep=self.sleep)
        parts.update(override)
        return reaper.Reaper(**parts)


def _boom(*_args):
    raise OSError("boom")


class DrainTest(unittest.TestCase):
    def test_echild_is_gone(self):
        kernel = FakeKernel()
        self.assertTrue(kernel.reaper().drain(1))

    def test_exited_children_are_reaped_until_echild(self):
        kernel = FakeKernel()
        kernel.zombies = [11, 12]
        self.assertTrue(kernel.reaper().drain(1))
        self.assertEqual(kernel.zombies, [])

    def test_leftover_child_at_deadline_is_not_gone_and_not_signalled(self):
        kernel = FakeKernel(children=[11])
        self.assertFalse(kernel.reaper().drain(1))
        self.assertGreaterEqual(kernel.now, 1)
        self.assertEqual(kernel.signals, [])

    def test_endless_reaping_still_times_out(self):
        kernel = FakeKernel()

        def waitpid(_pid, _options):
            kernel.now += 0.5
            return 11, 0
        self.assertFalse(kernel.reaper(waitpid=waitpid).drain(1))

    def test_unknown_result_is_not_gone(self):
        self.assertFalse(FakeKernel().reaper(waitpid=lambda *_: None).drain(1))

    def test_exception_is_not_gone(self):
        self.assertFalse(FakeKernel().reaper(waitpid=_boom).drain(1))


class RecoverTest(unittest.TestCase):
    def test_signals_only_listed_children(self):
        kernel = FakeKernel(children=[11, 12])
        self.assertTrue(kernel.reaper().recover(5))
        self.assertEqual(sorted(kernel.signals), [(11, signal.SIGTERM), (12, signal.SIGTERM)])

    def test_escalates_to_kill(self):
        kernel = FakeKernel(children=[11], dies_on=(signal.SIGKILL,))
        self.assertTrue(kernel.reaper().recover(5))
        self.assertEqual(kernel.signals, [(11, signal.SIGTERM), (11, signal.SIGKILL)])

    def test_survivor_at_deadline_is_not_gone(self):
        kernel = FakeKernel(children=[11], dies_on=())
        self.assertFalse(kernel.reaper().recover(3))

    def test_unlisted_descendant_is_never_signalled_nor_gone(self):
        kernel = FakeKernel(children=[11], hidden=[99])
        self.assertFalse(kernel.reaper().recover(3))
        self.assertNotIn(99, [pid for pid, _ in kernel.signals])

    def test_unreadable_child_list_signals_nothing_and_is_not_gone(self):
        kernel = FakeKernel(children=[11])
        self.assertFalse(kernel.reaper(children=_boom).recover(3))
        self.assertEqual(kernel.signals, [])

    def test_signal_error_is_not_gone(self):
        kernel = FakeKernel(children=[11])
        self.assertFalse(kernel.reaper(kill=_boom).recover(3))


class JourneyCleanupTest(unittest.TestCase):
    def setUp(self):
        journey.COLD_NAMESPACES.clear()
        journey.CLEANUP.clear()
        journey.checks.clear()
        journey.owned_masters.clear()
        stopped = subprocess.CompletedProcess([], 0, "", "")
        for patcher in (mock.patch.object(journey.subprocess, "run", return_value=stopped),
                        mock.patch("builtins.print")):
            patcher.start()
            self.addCleanup(patcher.stop)
        self.entry = {"name": "cold-same", "env": {}, "work": "/", "desc": "/nonexistent"}

    def use(self, kernel):
        patcher = mock.patch.object(journey, "REAPER", kernel.reaper())
        patcher.start()
        self.addCleanup(patcher.stop)

    def test_cleanup_passes_when_everything_reaped_without_signals(self):
        kernel = FakeKernel()
        self.use(kernel)
        self.assertTrue(journey.cleanup_cold_namespace(self.entry, "splash-man"))
        self.assertEqual(kernel.signals, [])

    def test_forced_recovery_never_converts_a_failed_stop_into_a_pass(self):
        kernel = FakeKernel(children=[11])
        self.use(kernel)
        self.assertFalse(journey.cleanup_cold_namespace(self.entry, "splash-man"))
        self.assertEqual(kernel.signals, [(11, signal.SIGTERM)])
        self.assertFalse(journey.CLEANUP["cold:cold-same"]["natural"])
        self.assertTrue(journey.CLEANUP["cold:cold-same"]["recovered"])

    def test_teardown_fails_the_run_when_a_child_is_left(self):
        self.use(FakeKernel(children=[11]))
        journey.teardown("splash-man", {}, "/")
        self.assertEqual([(c["name"], c["pass"]) for c in journey.checks],
                         [("cleanup.all_descendants_reaped", False)])

    def test_teardown_passes_only_on_echild(self):
        self.use(FakeKernel())
        journey.teardown("splash-man", {}, "/")
        self.assertEqual([(c["name"], c["pass"]) for c in journey.checks],
                         [("cleanup.all_descendants_reaped", True)])


class PlatformTest(unittest.TestCase):
    def test_non_linux_is_refused_with_act_guidance(self):
        with mock.patch.object(reaper.sys, "platform", "darwin"):
            with self.assertRaisesRegex(RuntimeError, "act -j managed"):
                reaper.become_subreaper()


# Runs in its own interpreter so the test runner never becomes a subreaper.
ORPHAN_PROBE = r"""
import os, subprocess, sys, time
sys.path.insert(0, sys.argv[1])
import reaper
reaper.become_subreaper()
# The launcher starts a setsid orphan, prints its PID and exits.
launcher = subprocess.run([sys.executable, "-c",
    "import subprocess;print(subprocess.Popen(['sleep','30'],start_new_session=True,"
    "stdout=subprocess.DEVNULL,stderr=subprocess.DEVNULL).pid)"], capture_output=True, text=True, check=True)
orphan = int(launcher.stdout)
kernel = reaper.Reaper()
print("adopted", orphan in reaper.child_pids())
print("drain_while_alive", kernel.drain(0.2))
print("recovered", kernel.recover(5))
try:
    os.waitpid(-1, os.WNOHANG)
    print("echild False")
except ChildProcessError:
    print("echild True")
"""


class LinuxOrphanTest(unittest.TestCase):
    def test_setsid_orphan_is_adopted_and_reaped_to_echild(self):
        r = subprocess.run([sys.executable, "-B", "-c", ORPHAN_PROBE, os.path.dirname(os.path.abspath(__file__))],
                           capture_output=True, text=True, timeout=30)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(r.stdout.split("\n")[:-1],
                         ["adopted True", "drain_while_alive False", "recovered True", "echild True"])


if __name__ == "__main__":
    unittest.main()
