"""Kernel-backed proof that the journey left no process behind (Linux only).

The harness becomes a child subreaper, so every detached descendant reparents to
it when its launcher exits. "Gone" means one thing: ``waitpid(-1)`` answered
ECHILD. A timeout, a survivor, an unexpected answer or an exception is never
"gone". No process listing is consulted.
"""
import ctypes
import os
import signal
import sys
import time
from pathlib import Path

PR_SET_CHILD_SUBREAPER = 36


def child_pids():
    """PIDs in the kernel's child list of this process. They stay unreaped until
    we wait for them, so none of them can be reused while we signal it."""
    pids = set()
    for task in Path("/proc/self/task").iterdir():
        pids.update(int(pid) for pid in (task / "children").read_text().split())
    return sorted(pids)


def become_subreaper():
    """Adopt orphaned descendants. Call before starting any process."""
    if sys.platform != "linux":
        raise RuntimeError("the managed journey is Linux-only (child subreaper); run `act -j managed`")
    libc = ctypes.CDLL(None, use_errno=True)
    if libc.prctl(PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0) != 0:
        raise OSError(ctypes.get_errno(), "prctl(PR_SET_CHILD_SUBREAPER) failed")
    child_pids()  # fail now, not at cleanup, if the kernel has no child lists


class Reaper:
    def __init__(self, waitpid=os.waitpid, children=child_pids, kill=os.kill,
                 clock=time.monotonic, sleep=time.sleep):
        self._waitpid = waitpid
        self._children = children
        self._kill = kill
        self._clock = clock
        self._sleep = sleep

    def drain(self, timeout):
        """Reap without signalling. True only if ECHILD is reached in time."""
        try:
            end = self._clock() + timeout
            while True:
                try:
                    pid, _status = self._waitpid(-1, os.WNOHANG)
                except ChildProcessError:
                    return True
                if self._clock() >= end:
                    return False
                if pid == 0:
                    self._sleep(0.02)
        except Exception:
            return False

    def recover(self, timeout, grace=2.0):
        """Forced recovery after a failed natural stop: SIGTERM, then SIGKILL,
        the listed children (adopted grandchildren appear as parents die).
        Success means the processes are gone, never that the run passed."""
        try:
            start = self._clock()
            sent = set()
            while self._clock() < start + timeout:
                sig = signal.SIGTERM if self._clock() < start + grace else signal.SIGKILL
                for pid in self._children():
                    if (pid, sig) not in sent:
                        sent.add((pid, sig))
                        try:
                            self._kill(pid, sig)
                        except ProcessLookupError:
                            pass
                if self.drain(0.1):
                    return True
            return False
        except Exception:
            return False
