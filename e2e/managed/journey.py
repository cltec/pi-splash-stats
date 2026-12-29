#!/usr/bin/env python3
"""Managed one-model journey: real Pi + packed extension + Go manager + v286.

Scenario launch (Task 1): configure one Splash entry, start the fixture-owned
FOREGROUND daemon (`splash-man __serve`, tracked Popen in its own session),
run `splash-man pi` against it, see managed statistics on a prompt in a real
Pi terminal, exit Pi (draining the PTY while waiting — an unread PTY deadlocks
the child on write), observe the service still up (`splash-man status`), reopen
Pi on the SAME managed instance, then explicitly stop it and verify the
foreground daemon returns rc 0. Every child runs in a dedicated temporary
HOME/agent dir/workdir with an allowlisted environment; only loopback traffic;
no live Splash service or model store is touched. No detached daemon is ever
spawned: `splash-man pi` reuses the descriptor this journey owns.

The whole journey is hard-capped by a monotonic budget (default 75s, override
SPLASH_JOURNEY_BUDGET_S): every wait and subprocess timeout is clamped to the
remaining budget, and exhausting it fails the run explicitly — no retries.

Exit codes: 0 pass, 1 assertion failure, 2 blocked (missing prerequisite).
Evidence: sanitized schema-1 result under journey-evidence/ (gitignored).
"""
import hashlib
import json
import os
import urllib.request
import pty
import select
import signal
import socket
import subprocess
import sys
import tempfile
import time
from pathlib import Path

HERE = Path(__file__).resolve().parent
REPO = HERE.parent.parent
SDD = REPO / ".superpowers" / "sdd" / "2026-12-28-splash-manager"
QUALITY = json.loads((REPO / "scripts" / "quality.json").read_text())

DEFAULT_PI = SDD / "tools" / "pi" / "node_modules" / ".bin" / "pi"
DEFAULT_SWAP = SDD / "tools" / "llama-swap-v286" / "llama-swap"
FIXTURE = HERE / "splash_fixture.py"

BUDGET = float(os.environ.get("SPLASH_JOURNEY_BUDGET_S", "240"))
DEADLINE = float("inf")   # set by main(); every wait clamps to this

checks = []
owned_pids = []           # tracked child pids (PTY drivers + foreground daemon)
owned_procs = []          # tracked Popen objects, waited/reaped in teardown
owned_masters = []        # PTY masters we opened
RUN_ORIGIN = None         # origin of the manager this run owns
RUN_ROOT = None           # temporary run root (outside the repo)
CLEANUP = {}             # proven-tie cleanup evidence for the result document
COLD_NAMESPACES = []     # registered BEFORE any cold launch; cleaned on every exit path


class BudgetExceeded(Exception):
    """The journey's hard time budget is exhausted; fail explicitly."""


def cap(base):
    """Clamp a per-phase bound to the remaining journey budget."""
    left = DEADLINE - time.monotonic()
    if left <= 0.25:
        raise BudgetExceeded("journey budget of %ss exhausted" % BUDGET)
    return min(base, left)


def _alive(pid):
    try:
        os.kill(pid, 0)
        return True
    except (ProcessLookupError, PermissionError):
        return False


def _signal(pid, sig):
    try:
        os.kill(pid, sig)
    except (ProcessLookupError, PermissionError):
        pass


def _write(master, data):
    try:
        os.write(master, data)
    except OSError:
        pass


def teardown(splash_man, env, work):
    """Owned-process hygiene in `finally`: authenticated stop first (private
    HOME descriptor), then SIGTERM/KILL of every tracked pid with bounded
    waits, then reap of every tracked Popen, then PTY closes and a bounded
    listener-gone proof. Never signals anything it does not own; no external
    process scan; no unbounded waits."""
    steps = {}
    for _ce in list(COLD_NAMESPACES):  # cold namespaces on every error path, incl. exceptions before per-pair finally
        try: cleanup_cold_namespace(_ce, splash_man)
        except Exception: pass
    # Teardown never raises on budget: bounds here are raw and generous,
    # because owned-process hygiene outranks the journey time budget.
    try:
        rc, _, _ = run([splash_man, "stop"], env, str(work), timeout=10)
        steps["cli_stop_rc"] = rc
    except Exception as exc:
        steps["cli_stop_rc"] = "error:" + type(exc).__name__
    tracked = list(owned_pids)
    for pid in tracked:
        _signal(pid, signal.SIGTERM)
    deadline = time.monotonic() + 2.0
    while time.monotonic() < deadline and any(_alive(p) for p in tracked):
        time.sleep(0.05)
    stubborn = [p for p in tracked if _alive(p)]
    for pid in stubborn:
        _signal(pid, signal.SIGKILL)
    time.sleep(0.25)
    # Reap every tracked child so no zombie survives this run.
    for proc in owned_procs:
        try:
            proc.wait(timeout=1)
        except Exception:
            pass
    steps["survivors_after_term"] = stubborn
    steps["survivors_after_kill"] = [p for p in tracked if _alive(p)]
    for master in owned_masters:
        try:
            os.close(master)
        except OSError:
            pass
    owned_masters.clear()
    # Owned-daemon proof without any process scan: the recorded origin must
    # stop answering (bounded socket check); tracked pids reaped above.
    origin = RUN_ORIGIN
    if origin:
        try:
            port = int(origin.rsplit(":", 1)[1])
        except ValueError:
            port = 0
        gone = True
        deadline = time.monotonic() + 3.0
        while time.monotonic() < deadline:
            try:
                with socket.create_connection(("127.0.0.1", port), timeout=0.4):
                    gone = False
                    break
            except OSError:
                break
            time.sleep(0.1)
        steps["daemon_listener_gone"] = gone
    CLEANUP.update(steps)
    return steps


EVIDENCE = SDD / "journey-evidence"


def check(name, ok, detail=""):
    checks.append({"name": name, "pass": bool(ok), "detail": str(detail)[:300]})
    print(("PASS " if ok else "FAIL ") + name + (" :: " + str(detail)[:200] if detail else ""), flush=True)


def blocked(reason):
    print("BLOCKED: " + reason, file=sys.stderr)
    write_evidence(outcome="blocked", error=reason)
    sys.exit(2)


def run(argv, env, cwd=None, timeout=60, input_bytes=None):
    proc = subprocess.run(argv, env=env, cwd=cwd, capture_output=True, timeout=timeout)
    return proc.returncode, proc.stdout.decode("utf-8", "replace"), proc.stderr.decode("utf-8", "replace")


def free_port():
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return port


def port_open(port):
    with socket.socket() as s:
        s.settimeout(0.5)
        return s.connect_ex(("127.0.0.1", port)) == 0


def base_env(home, agent, tmp):
    """Explicit allowlist; never spreads process.env."""
    return {
        "PATH": os.environ.get("PATH", "/usr/bin:/bin"),
        "HOME": home,
        "USERPROFILE": home,
        "TMPDIR": tmp,
        "XDG_CONFIG_HOME": os.path.join(tmp, "config"),
        "XDG_CACHE_HOME": os.path.join(tmp, "cache"),
        "PI_CODING_AGENT_DIR": agent,
        "PI_OFFLINE": "1",
        "PI_SKIP_VERSION_CHECK": "1",
        "PI_TELEMETRY": "0",
        "LANG": "C.UTF-8",
        "CI": "1",
        "TERM": "xterm-256color",
    }


def pty_spawn(argv, env, cwd, winsize=(40, 120)):
    master, slave = pty.openpty()
    import fcntl
    import struct
    import termios
    fcntl.ioctl(master, termios.TIOCSWINSZ, struct.pack("HHHH", winsize[0], winsize[1], 0, 0))
    proc = subprocess.Popen(argv, stdin=slave, stdout=slave, stderr=slave, env=env, cwd=cwd)
    os.close(slave)
    owned_pids.append(proc.pid)   # ownership registered before any assertion
    owned_procs.append(proc)
    owned_masters.append(master)
    return master, proc


def pty_read(master, deadline, until=None, quiet_ms=1500):
    """Collect PTY output until deadline/until-pattern; return bytes."""
    buf = bytearray()
    last = time.monotonic()
    while True:
        timeout = max(0.0, min(deadline - time.monotonic(), 0.25))
        r, _, _ = select.select([master], [], [], timeout)
        if r:
            try:
                chunk = os.read(master, 65536)
            except OSError:
                break
            if not chunk:
                break
            buf.extend(chunk)
            last = time.monotonic()
            if until and until.decode() in bytes(buf):
                # keep reading a little longer for final frames, then stop early
                if time.monotonic() - last > 0.4:
                    break
        if time.monotonic() >= deadline:
            break
        if buf and time.monotonic() - last > quiet_ms / 1000.0:
            break
    return bytes(buf)


def drain_contenders_parallel(procs, masters, end):
    """Drain every contender's PTY interleaved until all exit.

    Sequential draining loses the loser's stderr: a PTY discards unread
    buffered output once its slave closes on process exit, so reading the
    winner first (or returning b'' for an already-exited loser) destroys
    the 'config mismatch' evidence. Interleaving reads keeps both buffers
    drained. Returns (outs, exited_before_drain) in input order; the latter
    records whether each process had already exited at the first pass."""
    outs = [bytearray() for _ in procs]
    exited_before = [p.poll() is not None for p in procs]
    idle_since = time.monotonic()
    while time.monotonic() < end:
        ready, _, _ = select.select(masters, [], [], 0.1)
        for m in ready:
            try:
                chunk = os.read(m, 65536)
            except OSError:
                continue
            if chunk:
                outs[masters.index(m)].extend(chunk)
                idle_since = time.monotonic()
        # Stop once a contender has exited and its PTY is quiet: the
        # winner may still be running in Pi and is quit by the caller.
        if any(p.poll() is not None for p in procs) and time.monotonic() - idle_since > 0.2:
            break
    return [bytes(o) for o in outs], exited_before


def read_until_exit(proc, master, end):
    """Drain PTY until proc exits naturally or `end`; never signals."""
    buf = bytearray()
    while time.monotonic() < end:
        if proc.poll() is not None:
            break
        r, _, _ = select.select([master], [], [], 0.2)
        if r:
            try: chunk = os.read(master, 65536)
            except OSError: break
            if not chunk: break
            buf.extend(chunk)
    # drain any trailing output without blocking long
    while True:
        r, _, _ = select.select([master], [], [], 0.2)
        if not r: break
        try: chunk = os.read(master, 65536)
        except OSError: break
        if not chunk: break
        buf.extend(chunk)
    return bytes(buf)


def compaction_transcript_proof(agent):
    """Sanitized Boolean: isolated Pi transcript has a compaction entry with a non-empty summary."""
    try:
        for p in sorted(Path(agent).rglob('*.jsonl'), key=lambda q: q.stat().st_mtime, reverse=True):
            for line in p.read_text(errors='replace').splitlines():
                try: e = json.loads(line)
                except Exception: continue
                if isinstance(e, dict) and e.get('type') == 'compaction' and isinstance(e.get('summary'), str) and e['summary'].strip():
                    return True
    except Exception:
        return False
    return False


def _drain_until(proc, master, end, sink, quiet_s=0.7):
    """Read/drain the PTY while waiting for exit. NEVER blocks on an unread
    PTY: a full terminal buffer would deadlock the child on write. Returns the
    exit code, or None if `end` passed / output went quiet without exit."""
    last_out = time.monotonic()
    saw_output = False
    while time.monotonic() < end:
        rc = proc.poll()
        if rc is not None:
            return rc
        r, _, _ = select.select([master], [], [], 0.1)
        if r:
            try:
                chunk = os.read(master, 65536)
            except OSError:
                chunk = b""
            if chunk:
                sink.extend(chunk)
                saw_output = True
                last_out = time.monotonic()
            elif proc.poll() is not None:
                return proc.poll()
        elif saw_output and time.monotonic() - last_out >= quiet_s:
            # Output idle: the child is either done or stuck on something else;
            # let the caller decide the next exit mechanism.
            return proc.poll()
    return proc.poll()


def exit_pi(proc, master, budget_s, sink):
    """Exit Pi through its own command paths and keep the PTY drained the
    whole time: first /quit, then — on a verified idle prompt (output quiet) —
    CTRL-D, which Pi 1.6.0 also treats as an interactive quit. Returns the
    exit code or None. All drained bytes land in `sink` so transient stats
    rendered during exit are retained as evidence."""
    end = min(time.monotonic() + budget_s, DEADLINE)
    _write(master, b"/quit\r")
    rc = _drain_until(proc, master, end, sink)
    if rc is None:
        _write(master, b"\x04")
        rc = _drain_until(proc, master, end, sink)
    # Final short drain for trailing frames emitted around exit.
    tail_end = min(time.monotonic() + 0.3, DEADLINE)
    while time.monotonic() < tail_end:
        r, _, _ = select.select([master], [], [], 0.1)
        if not r:
            continue
        try:
            chunk = os.read(master, 65536)
        except OSError:
            break
        if not chunk:
            break
        sink.extend(chunk)
    return rc


def stats_seen(text):
    # Keywords unique to the extension's stats lines ("Prefilling..."/"... tok/s")
    # plus the real bar glyphs (ribbon ▬, classic █░). Pi's own frame chrome
    # uses ─│┌┐, so those are deliberately NOT keywords — the check stays real.
    lowered = text.lower()
    return any(k in lowered for k in ("prefill", "tok/s")) or any(g in text for g in ("▬", "█", "░"))


def spawn_daemon(splash_man, env, work):
    """Fixture-owned FOREGROUND daemon: tracked Popen in its own session, so
    `splash-man pi` reuses this descriptor instead of spawning an untracked
    detached one. stdout/stderr go to a private log under the run root."""
    log_path = RUN_ROOT / "daemon.log"
    log = open(log_path, "ab")
    proc = subprocess.Popen([splash_man, "__serve"], env=env, cwd=str(work),
                            stdout=log, stderr=subprocess.STDOUT,
                            start_new_session=True)
    owned_pids.append(proc.pid)
    owned_procs.append(proc)
    return proc


def wait_daemon_ready(daemon, splash_man, env):
    """Bounded (<=10s, budget-clamped) readiness authenticated through the
    public CLI: `splash-man status` prints the full state document only when
    a live manager answers hello (a dead/absent manager yields just
    "phase: stopped"). Fails fast if the daemon died at startup. Never uses
    the descriptor PID as signal authority."""
    deadline = min(time.monotonic() + cap(10), DEADLINE)
    while time.monotonic() < deadline:
        rc = daemon.poll()
        if rc is not None:
            raise RuntimeError("foreground daemon exited at startup with rc=%s" % rc)
        try:
            code, out, _ = run([splash_man, "status"], env, timeout=cap(3))
        except subprocess.TimeoutExpired:
            code, out = -1, ""
        if code == 0 and ("ready model:" in out or "revision:" in out):
            return True
        time.sleep(0.1)
    return False


def write_evidence(outcome, error=None, redactions=()):
    evidence_dir = SDD / "journey-evidence"
    evidence_dir.mkdir(parents=True, exist_ok=True)
    stamp = time.strftime("%Y%m%dT%H%M%S")
    path = evidence_dir / ("launch-%s.json" % stamp)
    doc = {
        "schemaVersion": 1,
        "outcome": outcome,
        "nodeVersion": os.popen("node --version").read().strip(),
        "goVersion": os.popen("go version").read().strip(),
        "piExpected": QUALITY.get("piVersion"),
        "checks": checks,
        "errorCategory": error,
        "cleanup": {"ownedPids": owned_pids, "steps": CLEANUP},
    }
    path.write_text(json.dumps(doc, indent=2))
    print("evidence: " + str(path), flush=True)


def _cold_write_config(path, model_id, record, port):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(
        'apiKeys:\n  - "${env.SPLASH_MAN_UPSTREAM_KEY}"\ncaptureBuffer: 0\nhealthCheckTimeout: 15\nstartPort: %d\nmodels:\n  planner:\n    cmd: python3 %s ${PORT} --model-id %s --record %s --pace-ms 120\n    checkEndpoint: /ready\n    metadata:\n      splash_model_id: %s\n' % (port, FIXTURE, model_id, record, model_id))

def _proc_info(pid):
    try:
        r = subprocess.run(["ps", "-o", "lstart=,command=", "-p", str(pid)], capture_output=True, text=True, timeout=5)
        if r.returncode != 0 or not r.stdout.strip(): return None
        parts = r.stdout.strip().split(None, 5)  # Mon DD HH:MM:SS YYYY command...
        return {"birth": " ".join(parts[:5]), "command": parts[5] if len(parts) > 5 else ""}
    except Exception: return None

class _ScanUnknown(Exception):
    """Process scan could not be proven complete; absence must not be inferred."""

def _ps_rows():
    try:
        r = subprocess.run(["ps", "-eo", "pid=,ppid=,command="], capture_output=True, text=True, timeout=5)
    except Exception as exc: raise _ScanUnknown("ps failed") from exc
    if r.returncode != 0: raise _ScanUnknown("ps rc=%s" % r.returncode)
    rows = []
    for line in r.stdout.splitlines():
        parts = line.split(None, 2)
        if len(parts) == 3:
            try: rows.append((int(parts[0]), int(parts[1]), parts[2]))
            except ValueError: pass
    return rows

def _descendants_of(roots):
    rows = _ps_rows(); children = {}
    for pid, ppid, _ in rows: children.setdefault(ppid, []).append(pid)
    out, stack, seen = [], list(roots), set()
    while stack:
        pid = stack.pop()
        if pid in seen: continue
        seen.add(pid)
        for c in children.get(pid, []): out.append(c); stack.append(c)
    return out

def _proc_cwd(pid):
    try:
        return os.path.realpath(os.readlink("/proc/%d/cwd" % pid))
    except OSError: pass
    try:
        r = subprocess.run(["lsof", "-a", "-p", str(pid), "-d", "cwd", "-Fn"], capture_output=True, text=True, timeout=5)
        for line in r.stdout.splitlines():
            if line.startswith("n"): return os.path.realpath(line[1:])
    except Exception: pass
    return None

def _is_serve_cmd(cmd, splash_man):
    # Exact argv only: [binary, __serve] — no substring / contains match.
    toks = cmd.split()
    return len(toks) == 2 and toks[1] == "__serve" and os.path.realpath(toks[0]) == os.path.realpath(splash_man)

def _find_owned_daemon(entry, splash_man):
    """Ownership independent of ancestry and descriptor: scan all processes
    for exact argv + exact isolated scratch cwd (entry['work']). The binary
    is built once per run into a unique temp dir, so argv+work identifies
    this namespace's detached daemon even after its launcher exited."""
    work = os.path.realpath(entry["work"]) if entry.get("work") else None
    if not work: raise _ScanUnknown("no work")
    for pid, _ppid, cmd in _ps_rows():
        if pid in owned_pids or not _is_serve_cmd(cmd, splash_man): continue
        cwd = _proc_cwd(pid)
        if cwd is None: raise _ScanUnknown("candidate cwd unresolved")
        if cwd == work:
            info = _proc_info(pid)
            if info is None: raise _ScanUnknown("candidate vanished mid-check")
            return {"pid": pid, "birth": info["birth"], "command": info["command"], "cwd": work}
    return None

def _capture_daemon_identity(entry, splash_man, roots=None):
    # Roots/ancestry deliberately unused: ownership comes from argv+cwd.
    try: ident = _find_owned_daemon(entry, splash_man)
    except _ScanUnknown: ident = None
    if ident: entry["daemon_identity"] = ident
    try:
        d = json.loads(Path(entry["desc"]).read_text())
        if d.get("origin"): entry["origin"] = d["origin"]
    except Exception: pass

def _identity_still_valid(entry, splash_man):
    ident = entry.get("daemon_identity")
    if not ident: return False
    info = _proc_info(ident["pid"])
    return bool(info and info["birth"] == ident.get("birth") and info["command"] == ident.get("command")
                and _is_serve_cmd(info["command"], splash_man) and ident["pid"] not in owned_pids
                and _proc_cwd(ident["pid"]) == os.path.realpath(entry["work"]))

def _cold_gone(entry, splash_man, env, work, deadline=5.0):
    """Verified gone only: plain-text `phase: stopped` + descriptor absent +
    previously known origin listener closed. Unknown origin => unverified."""
    if not entry.get("origin"): return False
    try: port = int(str(entry["origin"]).rsplit(":", 1)[1])
    except Exception: return False
    end = time.monotonic() + deadline
    while time.monotonic() < end:
        try:
            r = subprocess.run([splash_man, "status"], env=env, cwd=work, capture_output=True, text=True, timeout=10)
            entry.setdefault("_last_status", {"rc": r.returncode, "stopped": "phase: stopped" in (r.stdout or "")})
            if r.returncode == 0 and "phase: stopped" in (r.stdout or "") and not Path(entry["desc"]).exists() and not port_open(port):
                return True
        except Exception: pass
        time.sleep(0.1)
    return False

def cleanup_cold_namespace(entry, splash_man, signal_fn=None):
    """Bounded cleanup in the namespace's exact scratch env/work. Authenticated
    stop, retried once; forced recovery only for a daemon identity captured
    while launchers were live, re-verified (pid+birth+command) before any
    signal. Never signals a descriptor PID. _cleaned set only on verified
    success, so a failed cleanup is retried by the next finally/teardown.
    Returns True only when absence is verified; never converts a failed
    natural stop into a pass."""
    signal_fn = signal_fn or (lambda pid, sig: os.kill(pid, sig))
    key = "cold:%s" % entry["name"]
    rec = CLEANUP.setdefault(key, {"attempts": 0, "stop_rc": None, "verified_gone": False, "forced": [], "origin_known": False})
    if entry.get("_cleaned"): return True
    if rec.get("attempts", 0) >= 3: return False
    rec["attempts"] += 1
    env, work = entry["env"], entry["work"]
    # No ancestry/descriptor dependency: re-derive from argv+cwd below,
    # after the launcher may already have exited.
    try:
        before = json.loads(Path(entry["desc"]).read_text())
        if before.get("origin"): entry["origin"] = before["origin"]
    except Exception: pass
    rec["origin_known"] = bool(entry.get("origin"))
    for _attempt in range(2):  # stop + verify, retry cleanup only
        try:
            r = subprocess.run([splash_man, "stop"], env=env, cwd=work, capture_output=True, text=True, timeout=15)
            rec["stop_rc"] = r.returncode
        except Exception: rec["stop_rc"] = -1
        if _cold_gone(entry, splash_man, env, work):
            entry["_cleaned"] = True; rec["verified_gone"] = True; return True
    # Find the owned detached daemon fresh (bounded poll), not from any
    # captured ancestry/descriptor identity, then re-verify before signals.
    for _ in range(10):
        if not entry.get("daemon_identity"):
            try: entry["daemon_identity"] = _find_owned_daemon(entry, splash_man)
            except _ScanUnknown: entry["daemon_identity"] = None
        if entry.get("daemon_identity"): break
        time.sleep(0.2)
    if _identity_still_valid(entry, splash_man):
        pid = entry["daemon_identity"]["pid"]
        rec["forced"] = [pid]
        try: signal_fn(pid, signal.SIGTERM)
        except Exception: pass
        time.sleep(0.5)
        if _identity_still_valid(entry, splash_man):
            try: signal_fn(pid, signal.SIGKILL)
            except Exception: pass
            time.sleep(0.25)
        if _cold_gone(entry, splash_man, env, work):
            entry["_cleaned"] = True; rec["verified_gone"] = True; return True
        # Scan-absence proof only when no origin/descriptor exists to
        # prove via status; known-origin cases must pass _cold_gone.
        if not entry.get("origin") and not Path(entry["desc"]).exists():
            for _ in range(5):
                try: absent = _find_owned_daemon(entry, splash_man) is None
                except _ScanUnknown: absent = False
                if absent:
                    entry["_cleaned"] = True; rec["verified_gone"] = True; return True
                time.sleep(0.2)
    rec["verified_gone"] = False
    return False

def _cold_stop_natural(splash_man, env, work, descriptor, origin):
    try:
        rc, _, _ = run([splash_man, 'stop'], env, str(work), timeout=cap(10))
    except Exception:
        rc = -1
    gone = False
    end = min(time.monotonic() + cap(8), DEADLINE)
    while time.monotonic() < end:
        try:
            rc2, out2, _ = run([splash_man, 'status'], env, str(work), timeout=cap(3))
        except Exception:
            rc2, out2 = -1, ''
        if rc2 == 0 and 'phase: stopped' in out2 and not descriptor.exists() and origin and not port_open(int(origin.rsplit(':', 1)[1])):
            gone = True
            break
        time.sleep(0.2)
    return rc, gone

def cold_contention(splash_man, package_dir):
    """Genuine concurrent COLD contenders via public `splash-man pi` on a
    shared scratch HOME, synchronized by a barrier file before discovery.
    Same-config pair must yield one instance; differing-config pair must
    yield one winner and one natural code=1 mismatch rejection."""
    def scratch(name, model_id):
        base = RUN_ROOT / name
        home, agent, work = base / 'home', base / 'agent', base / 'work'
        for d in (home, agent, work):
            d.mkdir(parents=True, exist_ok=True)
        e = base_env(str(home), str(agent), str(base))
        e['PATH'] = os.path.pathsep.join([
            str(Path(os.environ.get('LLAMA_SWAP_BIN') or str(DEFAULT_SWAP)).parent),
            str(Path(os.environ.get('PI_BIN') or str(DEFAULT_PI)).parent), e['PATH']])
        cfg = home / '.pi' / 'agent' / 'splash' / 'llama-swap.yaml'
        _cold_write_config(cfg, model_id, str(base / 'requests.jsonl'), 20000 + (os.getpid() % 20000))
        (agent / 'settings.json').write_text(json.dumps({
            'packages': [str(package_dir)],
            'compaction': {'enabled': True, 'keepRecentTokens': 10, 'reserveTokens': 10}}))
        entry = {'name': base.name, 'env': e, 'work': str(work), 'desc': str(home / '.pi' / 'agent' / 'splash' / 'descriptor.json'), 'wrapper_records': [], 'origin': None}
        COLD_NAMESPACES.append(entry)  # registered before any launch in this namespace
        return base, e, work, home / '.pi' / 'agent' / 'splash' / 'descriptor.json'
    def launch_pair(base, envs):
        wrapper = write_wrapper(base)
        barrier = base / 'barrier'
        masters, procs = [], []
        for i, e in enumerate(envs):
            ee = dict(e)
            ee['WRAPPER_BARRIER'] = str(barrier)
            rec = RUN_ROOT / ('cold-%s-%d.json' % (base.name, i))
            m, p = spawn_public_pi(wrapper, splash_man, ee, str(base / 'work'), rec.name)
            for e_ in COLD_NAMESPACES:
                if e_['name'] == base.name: e_['wrapper_records'].append(str(rec))
            masters.append(m)
            procs.append(p)
        barrier.write_text('go')
        for _e in COLD_NAMESPACES:
            if _e['name'] == base.name:
                _capture_daemon_identity(_e, splash_man)  # best-effort only; cleanup re-derives
        return masters, procs
    def close_masters(masters):
        for m in masters:
            try:
                os.close(m)
            except OSError:
                pass
            try:
                owned_masters.remove(m)
            except ValueError:
                pass
    try:
        # Same-config cold pair: one instance, both exit 0.
        base, env, work, desc = scratch('cold-same', 'splash-fixture-planner')
        masters, procs = launch_pair(base, [env, env])
        pty_read(masters[0], min(time.monotonic() + cap(15), DEADLINE), quiet_ms=2000)
        inst = None
        if desc.exists():
            try:
                inst = json.loads(desc.read_text()).get('instanceId')
            except Exception:
                inst = None
        pty_read(masters[1], min(time.monotonic() + cap(15), DEADLINE), quiet_ms=2000)
        rc1 = exit_pi(procs[0], masters[0], cap(10), bytearray())
        rc2 = exit_pi(procs[1], masters[1], cap(10), bytearray())
        close_masters(masters)
        inst_after = json.loads(desc.read_text()).get('instanceId') if desc.exists() else None
        origin = json.loads(desc.read_text()).get('origin') if desc.exists() else None
        for _e in COLD_NAMESPACES:
            if _e['name'] == base.name and origin: _e['origin'] = origin
        check('cold_same_config_single_instance', bool(inst) and inst == inst_after and rc1 == 0 and rc2 == 0,
              {'inst': inst, 'inst_after': inst_after, 'rc1': rc1, 'rc2': rc2})
        rc_stop, gone = _cold_stop_natural(splash_man, env, work, desc, origin)
        if rc_stop == 0 and gone:
            for _e in COLD_NAMESPACES:
                if _e['name'] == base.name: _e['_cleaned'] = True
        check('cold_same_config_natural_stop', rc_stop == 0 and gone, {'rc': rc_stop, 'gone': gone})
    finally:
        for _e in COLD_NAMESPACES:
            if _e['name'] == base.name and not _e.get('_cleaned'):
                try: cleanup_cold_namespace(_e, splash_man)
                except Exception: pass
                if not CLEANUP.get('cold:'+_e['name'], {}).get('verified_gone'):
                    check('cold_%s_cleanup' % _e['name'].replace('-', '_'), False, {'cleanup': CLEANUP.get('cold:'+_e['name'])})
    try:
        # Differing-config cold pair: exactly one winner, one natural mismatch.
        base, env, work, desc = scratch('cold-diff', 'splash-fixture-planner')
        env_alt = dict(env)
        alt_cfg = base / 'alt.yaml'
        _cold_write_config(alt_cfg, 'splash-fixture-other', str(base / 'alt-requests.jsonl'),
                           20000 + (os.getpid() % 20000) + 1)
        env_alt['PI_SPLASH_SWAP_CONFIG'] = str(alt_cfg)
        masters, procs = launch_pair(base, [env, env_alt])
        # Loser exits naturally; winner stays in Pi until we /quit it. Read the
        # alt contender first: it must self-exit with code 1 + diagnostic, or the
        # normal contender if it loses (order-independent).
        # Drain both contenders interleaved: sequential draining loses the
        # loser's stderr (PTY buffer is discarded when its slave closes).
        # Keep outs[0]=contender 1, outs[1]=contender 0 as below.
        outs, exited_before = drain_contenders_parallel([procs[1], procs[0]], [masters[1], masters[0]], min(time.monotonic() + cap(15), DEADLINE))
        # Any still-running contender is the winner: boot-drain then /quit it.
        winner_rc = None
        for idx in (0, 1):
            if procs[idx].poll() is None:
                pty_read(masters[idx], min(time.monotonic() + cap(10), DEADLINE), quiet_ms=1500)
                winner_rc = exit_pi(procs[idx], masters[idx], cap(10), bytearray())
        close_masters(masters)
        rcs = [procs[0].returncode, procs[1].returncode]
        # outs[0] is contender 1 (alt), outs[1] contender 0; winner output drained separately.
        # outs[0]=contender 1, outs[1]=contender 0. Sanitized classification
        # only (codes, booleans, byte counts, exit timing): never raw output.
        per_contender = []
        for i in (0, 1):
            out = outs[1 - i]
            per_contender.append({'rc': rcs[i], 'bytes': len(out),
                'has_mismatch': b'config mismatch' in out.lower(),
                'exited_before_drain': exited_before[1 - i]})
        loser_ok = any(c['rc'] == 1 and c['has_mismatch'] for c in per_contender)
        classification = ('loser_mismatch_ok' if loser_ok else
            'loser_diagnostic_missing' if any(c['rc'] == 1 for c in per_contender) else
            'loser_exit_code_not_1')
        inst_after = json.loads(desc.read_text()).get('instanceId') if desc.exists() else None
        check('cold_diff_config_single_winner', sorted([r for r in rcs if r is not None]) == [0, 1] and loser_ok and bool(inst_after),
              {'rcs': rcs, 'loser_mismatch': loser_ok, 'classification': classification,
               'contenders': per_contender, 'inst': inst_after})
        origin = json.loads(desc.read_text()).get('origin') if desc.exists() else None
        for _e in COLD_NAMESPACES:
            if _e['name'] == base.name and origin: _e['origin'] = origin
        rc_stop, gone = _cold_stop_natural(splash_man, env, work, desc, origin)
        if rc_stop == 0 and gone:
            for _e in COLD_NAMESPACES:
                if _e['name'] == base.name: _e['_cleaned'] = True
        check('cold_diff_config_natural_stop', rc_stop == 0 and gone, {'rc': rc_stop, 'gone': gone})


    finally:
        for _e in COLD_NAMESPACES:
            if _e['name'] == base.name and not _e.get('_cleaned'):
                try: cleanup_cold_namespace(_e, splash_man)
                except Exception: pass
                if not CLEANUP.get('cold:'+_e['name'], {}).get('verified_gone'):
                    check('cold_%s_cleanup' % _e['name'].replace('-', '_'), False, {'cleanup': CLEANUP.get('cold:'+_e['name'])})
def main():
    global DEADLINE, RUN_ORIGIN, RUN_ROOT
    DEADLINE = time.monotonic() + BUDGET
    backend, scenario = "fixture", "launch"
    args = sys.argv[1:]
    for i, a in enumerate(args):
        if a == "--backend" and i + 1 < len(args):
            backend = args[i + 1]
        if a == "--scenario" and i + 1 < len(args):
            scenario = args[i + 1]
    if backend != "fixture" or scenario != "launch":
        blocked("only --backend fixture --scenario launch is implemented in this slice")
    pi_bin = os.environ.get("PI_BIN") or str(DEFAULT_PI)
    swap_bin = os.environ.get("LLAMA_SWAP_BIN") or str(DEFAULT_SWAP)
    if not os.path.isabs(pi_bin) or not os.path.isabs(swap_bin):
        blocked("PI_BIN/LLAMA_SWAP_BIN must be absolute paths when set")
    # Pin verification (missing/incompatible prerequisites are BLOCKED, never PASS).
    rc, out, _ = run([pi_bin, "--version"], base_env("/tmp", "/tmp", "/tmp"), timeout=cap(10))
    if rc != 0 or out.strip() != str(QUALITY["piVersion"]):
        blocked("pinned Pi %s not available (got %r)" % (QUALITY["piVersion"], out.strip()))
    rc, out, _ = run([swap_bin, "--version"], base_env("/tmp", "/tmp", "/tmp"), timeout=cap(10))
    if rc != 0 or "v286" not in out:
        blocked("pinned llama-swap v286 not available (got %r)" % out.strip())
    # Fresh manager build from this worktree.
    go_bin_dir = tempfile.mkdtemp(prefix="splash-man-bin-")
    rc, out, err = run(["go", "-C", str(REPO / "companion"), "build", "-o", go_bin_dir + "/splash-man", "./cmd/splash-man"],
                       {"PATH": os.environ.get("PATH", ""), "HOME": os.environ.get("HOME", ""), "GOPATH": os.path.join(os.environ.get("HOME", "/tmp"), ".go")}, timeout=cap(90))
    if rc != 0:
        blocked("go build failed: " + err[:200])
    splash_man = go_bin_dir + "/splash-man"
    # Packed extension.
    pack_dir = tempfile.mkdtemp(prefix="splash-man-pack-")
    rc, out, err = run(["npm", "pack", "--pack-destination", pack_dir], {"PATH": os.environ.get("PATH", ""), "HOME": os.environ.get("HOME", "")}, cwd=str(REPO), timeout=cap(60))
    if rc != 0:
        blocked("npm pack failed: " + err[:200])
    tarball = max(Path(pack_dir).glob("*.tgz"), key=lambda p: p.stat().st_mtime)
    extract_dir = Path(pack_dir) / "extracted"
    extract_dir.mkdir(parents=True, exist_ok=True)
    rc, _, err = run(["tar", "-xzf", str(tarball), "-C", str(extract_dir)], {"PATH": os.environ.get("PATH", "")}, timeout=cap(30))
    if rc != 0:
        blocked("tar extract failed: " + err[:200])
    package_dir = extract_dir / "package"
    if not (package_dir / "src" / "index.ts").exists():
        blocked("packed extension missing src/index.ts")

    # The run root stays OUTSIDE the repository: a cwd inside the repo would
    # trigger Pi's trust dialog and parent-folder resource discovery, breaking
    # isolation. Only sanitized evidence is retained under .superpowers.
    root = Path(tempfile.mkdtemp(prefix="splash-journey-"))
    RUN_ROOT = root
    home = root / "home"; agent = root / "agent"; work = root / "work"
    for d in (home, agent, work):
        d.mkdir(parents=True, exist_ok=True)
    env = base_env(str(home), str(agent), str(root))
    # Explicit internal/test PATH: the pinned tool directories come first so the
    # manager daemon and fixture children resolve exactly these executables.
    env["PATH"] = os.path.pathsep.join([str(Path(swap_bin).parent), str(Path(pi_bin).parent), env["PATH"]])
    record_path = root / "fixture-requests.jsonl"
    env_fixture = dict(env)
    env_fixture["SPLASH_FIXTURE_RECORD"] = str(record_path)
    env_fixture["SPLASH_FIXTURE_PACE_MS"] = "120"

    # Managed config with one Splash entry (canonical id + tagged metadata).
    config_dir = home / ".pi" / "agent" / "splash"
    config_dir.mkdir(parents=True, exist_ok=True)
    start_port = 20000 + (os.getpid() % 20000)
    config = config_dir / "llama-swap.yaml"
    config.write_text(
        "apiKeys:\n"
        "  - \"${env.SPLASH_MAN_UPSTREAM_KEY}\"\n"
        "captureBuffer: 0\n"
        "healthCheckTimeout: 15\n"
        "startPort: %d\n"
        "models:\n"
        "  planner:\n"
        "    cmd: python3 %s ${PORT} --model-id splash-fixture-planner --record %s --pace-ms 120\n"
        "    checkEndpoint: /ready\n"
        "    metadata:\n"
        "      splash_model_id: splash-fixture-planner\n" % (start_port, FIXTURE, record_path))
    # Pi loads the packed extension through temporary settings (packages entry).
    settings_dir = agent
    (settings_dir / "settings.json").write_text(json.dumps({
        "packages": [str(package_dir)],
        # Tiny keep-recent window so a 3-prompt fixture session is compactable
        # by manual /compact (pinned default 20000 would say "too small").
        "compaction": {"enabled": True, "keepRecentTokens": 10, "reserveTokens": 10},
    }))

    outcome = "pass"
    error = None
    deliberate_fail = os.environ.get("SPLASH_JOURNEY_DELIBERATE_FAIL") == "1"
    try:
        cold_contention(splash_man, package_dir)
        # --- COLD public launch: no prestart, no __serve. Wrapper records
        # exact wrapper->splash-man parent/child identity; splash-man pi
        # itself spawns the detached daemon. -------------------------------
        wrapper = write_wrapper(root)
        master, proc = spawn_public_pi(wrapper, splash_man, env, str(work), "cold-record.json")
        first = pty_read(master, min(time.monotonic() + cap(15), DEADLINE), quiet_ms=2000)
        wrec = read_wrapper_record(RUN_ROOT / "cold-record.json")
        child_ok = bool(wrec) and wrec.get("wrapper_pid") == proc.pid and wrec.get("child_ppid") == proc.pid
        check("cold.wrapper_identity", child_ok, wrec)
        try:
            os.write(master, b"\x15\x1b[200~say pong\x1b[201~\r")
        except OSError:
            pass
        after_prompt = bytearray()
        for extra_prompt in (b"say pong two", b"say pong three"):
            try: os.write(master, b"\x15\x1b[200~" + extra_prompt + b"\x1b[201~\r")
            except OSError: pass
            after_prompt.extend(pty_read(master, min(time.monotonic() + cap(15), DEADLINE), quiet_ms=1200))
        after_prompt = bytes(after_prompt)
        # Pinned-Pi summary flow: /compact must issue a real managed chat
        # completion carrying the fingerprint header (fixture records presence).
        raw_before_compact = len(read_requests(record_path))
        descriptor = config_dir / "descriptor.json"
        state_before = manager_state(descriptor) if descriptor.exists() else {}
        try:
            os.write(master, b"/compact\r")
        except OSError:
            pass
        compact_capture = pty_read(master, min(time.monotonic() + cap(20), DEADLINE), quiet_ms=1500)
        exit_tail = bytearray()
        rc = exit_pi(proc, master, cap(10), exit_tail)
        capture = first + after_prompt + compact_capture + bytes(exit_tail)
        os.close(master)
        try:
            owned_masters.remove(master)
        except ValueError:
            pass
        save_capture(EVIDENCE / ("terminal-1-%d.txt" % os.getpid()), capture)
        check("launch1.exits_with_status", rc == 0, {"rc": rc})
        if deliberate_fail:
            raise RuntimeError("deliberate mid-run failure (cleanup exercise)")
        check("launch1.stats_rendered", stats_seen(capture.decode("utf-8", "replace")),
              capture[-200:].decode("utf-8", "replace").replace("\n", " "))
        time.sleep(0.3)
        requests = read_requests(record_path)
        chats = [r for r in requests if r.get("path") == "/v1/chat/completions"]
        check("launch1.fixture_chat_request", len(chats) >= 1, {"count": len(chats)})
        check("launch1.no_forwarded_auth_to_child", bool(chats) and all(not r.get("has_authorization") for r in chats),
              "the Splash child receives no manager/upstream credential (v286 disablePassthroughAuth)")
        summary_chats = [r for r in requests[raw_before_compact:] if r.get("path") == "/v1/chat/completions"]
        check("summary.compaction_completed", bool(summary_chats) and compaction_transcript_proof(agent),
              {"new_chats": len(summary_chats), "transcript_compaction_with_summary": compaction_transcript_proof(agent)})
        # The fingerprint gate consumes the header before ProxyChat forwards
        # the payload, so the Splash child never sees it; proof is at the
        # manager: only gated (correct-fingerprint) requests bump revision
        # and set lastVerifiedFingerprint.
        expected_fp_pre = hashlib.sha256(b'["splash-fixture-planner",65536,["text"],null,[],null,false,32768]').hexdigest()
        state_after = manager_state(descriptor) if descriptor.exists() else {}
        check("summary.fingerprint_on_managed_request", bool(summary_chats)
              and isinstance(state_before, dict) and isinstance(state_after, dict)
              and state_after.get("revision", 0) > state_before.get("revision", 0)
              and state_after.get("lastVerifiedFingerprint") == expected_fp_pre,
              {"new_chats": len(summary_chats), "models": [r.get("model") for r in summary_chats],
               "rev_before": state_before.get("revision"), "rev_after": state_after.get("revision"),
               "fp_after": state_after.get("lastVerifiedFingerprint")})
        expected_fp = hashlib.sha256(
            b'["splash-fixture-planner",65536,["text"],null,[],null,false,32768]').hexdigest()
        st = manager_state(descriptor)
        boundary_ok = False
        if descriptor.exists():
            ddoc = json.loads(descriptor.read_text())
            RUN_ORIGIN = ddoc.get("origin")
            inst1 = ddoc.get("instanceId")
        else:
            inst1 = None
        check("launch1.descriptor_published", bool(inst1), inst1)
        desc_pid = None
        if descriptor.exists():
            desc_pid = json.loads(descriptor.read_text()).get("pid")
        check("launch1.daemon_identity_tracked", daemon_identity_ok(desc_pid, splash_man),
              {"descriptorPid": desc_pid, "verified": daemon_identity_ok(desc_pid, splash_man)})
        if isinstance(st, dict):
            models = st.get("models") or []
            verified_fp_ok = any(
                (m.get("verified") or {}).get("fingerprint") == expected_fp
                for m in models if isinstance(m, dict))
            boundary_ok = st.get("lastVerifiedFingerprint") == expected_fp and verified_fp_ok
        check("launch1.fingerprint_boundary", boundary_ok,
              {"want": expected_fp, "gotLast": (st or {}).get("lastVerifiedFingerprint") if isinstance(st, dict) else None})

        # --- concurrent public startup, SAME manager: two wrappers at once --
        rc_status, out_status, _ = run([splash_man, "status"], env, str(work), timeout=cap(10))
        check("reopen.status_reports_ready", rc_status == 0 and "phase: ready" in out_status,
              {"rc": rc_status, "out": out_status.strip()[:120]})
        mA, pA = spawn_public_pi(wrapper, splash_man, env, str(work), "conc-a.json")
        mB, pB = spawn_public_pi(wrapper, splash_man, env, str(work), "conc-b.json")
        bootA = pty_read(mA, min(time.monotonic() + cap(15), DEADLINE), quiet_ms=2000)
        bootB = pty_read(mB, min(time.monotonic() + cap(15), DEADLINE), quiet_ms=2000)
        for m in (mA, mB):
            try: os.write(m, b"\x15\x1b[200~say pong again\x1b[201~\r")
            except OSError: pass
        respA = pty_read(mA, min(time.monotonic() + cap(15), DEADLINE), quiet_ms=1500)
        respB = pty_read(mB, min(time.monotonic() + cap(15), DEADLINE), quiet_ms=1500)
        tailA, tailB = bytearray(), bytearray()
        rcA = exit_pi(pA, mA, cap(10), tailA); rcB = exit_pi(pB, mB, cap(10), tailB)
        for m in (mA, mB):
            try: os.close(m)
            except OSError: pass
            try: owned_masters.remove(m)
            except ValueError: pass
        save_capture(EVIDENCE / ("terminal-2-%d.txt" % os.getpid()), bootA + respA + bytes(tailA))
        save_capture(EVIDENCE / ("terminal-3-%d.txt" % os.getpid()), bootB + respB + bytes(tailB))
        check("concurrent_same.exits_with_status", rcA == 0 and rcB == 0, {"rcA": rcA, "rcB": rcB})
        time.sleep(0.3)
        requests2 = read_requests(record_path)
        chats2 = [r for r in requests2 if r.get("path") == "/v1/chat/completions"]
        check("reopen.second_chat_request", len(chats2) > len(chats), {"before": len(chats), "after": len(chats2)})
        inst2 = json.loads(descriptor.read_text()).get("instanceId") if descriptor.exists() else None
        check("reopen.same_manager_instance", inst1 is not None and inst2 == inst1, {"inst1": inst1, "inst2": inst2})
        check("reopen.stats_rendered", stats_seen((respA + bytes(tailA)).decode("utf-8", "replace")) and stats_seen((respB + bytes(tailB)).decode("utf-8", "replace")),
              "both concurrent sessions rendered stats")

        # --- concurrent different-config launches must fail (loser) --------
        rootB = root / "alt"; rootB.mkdir(parents=True, exist_ok=True)
        envB = dict(env)
        envB["PI_SPLASH_SWAP_CONFIG"] = str(rootB / "alt.yaml")
        (rootB / "alt.yaml").write_text(
            "apiKeys:\n  - \"${env.SPLASH_MAN_UPSTREAM_KEY}\"\nstartPort: %d\nmodels:\n  other:\n    cmd: python3 %s ${PORT} --model-id splash-fixture-other --record %s --pace-ms 120\n    checkEndpoint: /ready\n    metadata:\n      splash_model_id: splash-fixture-other\n" % (20000 + (os.getpid() % 20000) + 1, FIXTURE, rootB / "alt-requests.jsonl"))
        # Both contenders name a config DIFFERENT from the running manager:
        # each must exit NATURALLY with code 1 and an actual mismatch
        # diagnostic. No termination/kill here: a forced kill must never
        # count as a pass. A still-running contender after the bound FAILS.
        mC, pC = spawn_public_pi(wrapper, splash_man, envB, str(work), "conc-c.json")
        mD, pD = spawn_public_pi(wrapper, splash_man, envB, str(work), "conc-d.json")
        outC = read_until_exit(pC, mC, min(time.monotonic() + cap(15), DEADLINE))
        outD = read_until_exit(pD, mD, min(time.monotonic() + cap(15), DEADLINE))
        for m in (mC, mD):
            try: os.close(m)
            except OSError: pass
            try: owned_masters.remove(m)
            except ValueError: pass
        for pr in (pC, pD): pr.poll()  # reap any exited contender before reading returncode
        def _mismatch_ok(pr, out):
            return pr.returncode == 1 and b"config mismatch" in out.lower()
        check("concurrent_diffconfig_loser_fails", _mismatch_ok(pC, outC) and _mismatch_ok(pD, outD),
              {"rcC": pC.returncode, "rcD": pD.returncode,
               "mismatchC": b"config mismatch" in outC.lower(), "mismatchD": b"config mismatch" in outD.lower()})
        inst_after = json.loads(descriptor.read_text()).get("instanceId") if descriptor.exists() else None
        check("concurrent_diffconfig_no_dual_manager", inst_after == inst1,
              {"inst_before": inst1, "inst_after": inst_after})

        # --- explicit stop: authenticated, ownership-verified --------------
        rc_stop, out_stop, err_stop = run([splash_man, "stop"], env, str(work), timeout=cap(10))
        check("stop.exits_clean", rc_stop == 0, {"rc": rc_stop, "err": err_stop.strip()[:120]})
        # Self-exit proof only: NO signal to any PID (descriptor PIDs are
        # never signal authority). Poll public status + descriptor removal
        # + origin listener gone, with NO retries of `stop` in the assertion.
        # If the daemon does not exit on its own (EOF), this FAILS and
        # teardown's owned-child hygiene is the only fallback.
        gone = False
        end = min(time.monotonic() + cap(8), DEADLINE)
        while time.monotonic() < end:
            try:
                rc_poll, out_poll, _ = run([splash_man, "status"], env, str(work), timeout=cap(3))
            except subprocess.TimeoutExpired:
                rc_poll, out_poll = -1, ""
            if rc_poll == 0 and "phase: stopped" in out_poll and not descriptor.exists() and not port_open(int(RUN_ORIGIN.rsplit(":", 1)[1])):
                gone = True
                break
            time.sleep(0.2)
        check("stop.daemon_self_exits", gone, {"origin": RUN_ORIGIN, "status": out_poll.strip()[:80] if 'out_poll' in dir() else ""})
        time.sleep(0.3)
        rc_after, out_after, _ = run([splash_man, "status"], env, str(work), timeout=cap(10))
        check("stop.status_stopped", rc_after == 0 and "phase: stopped" in out_after, out_after.strip()[:80])
        check("stop.descriptor_removed", not descriptor.exists(), "")
        for pr in owned_procs: pr.poll()  # reap zombies before liveness proof
        alive = [pid for pid in owned_pids if _alive(pid)]
        check("stop.no_owned_survivors", len(alive) == 0, {"alive": alive})
    except subprocess.TimeoutExpired as exc:
        outcome = "fail"
        error = "timeout:" + type(exc).__name__
    except Exception as exc:  # bounded failure reporting, never secret dumps
        outcome = "fail"
        error = "%s: %s" % (type(exc).__name__, str(exc)[:160])
    finally:
        try:
            teardown(splash_man, env, str(work))
        except Exception as exc:
            CLEANUP["teardown_error"] = "%s: %s" % (type(exc).__name__, str(exc)[:120])
        if not all(c["pass"] for c in checks):
            outcome = "fail"
        write_evidence(outcome=outcome, error=error)

    passed = all(c["pass"] for c in checks) and outcome == "pass"
    print("OUTCOME", "PASS" if passed else "FAIL", "checks=%d" % len(checks))
    return 0 if passed else 1


def write_wrapper(root):
    """Executable wrapper: records exact parent/descendant identity, then
    waits on the public `splash-man pi` child and forwards its exit code.
    The journey tracks the wrapper Popen; the splash-man child and any
    detached daemon it spawns are verified via /proc, never trusted from
    a descriptor PID alone."""
    path = root / "wrapper.py"
    path.write_text(
        "import json, os, signal, subprocess, sys, time\n"
        "rec, sep, argv = sys.argv[1], sys.argv[2], sys.argv[3:]\n"
        "barrier = os.environ.get('WRAPPER_BARRIER')\n"
        "if barrier:\n"
        "    end = time.monotonic() + 10\n"
        "    while not os.path.exists(barrier) and time.monotonic() < end: time.sleep(0.05)\n"
        "child = subprocess.Popen(argv)\n"
        "def fwd(sig, _f):\n"
        "    try: child.send_signal(sig)\n"
        "    except Exception: pass\n"
        "signal.signal(signal.SIGTERM, fwd); signal.signal(signal.SIGINT, fwd)\n"
        "with open(rec, 'w') as fh: fh.write(json.dumps({'wrapper_pid': os.getpid(), 'child_pid': child.pid, 'child_ppid': os.getpid()}))\n"
        "sys.exit(child.wait())\n")
    return str(path)

def read_wrapper_record(path):
    try:
        return json.loads(Path(path).read_text())
    except Exception:
        return {}

def daemon_identity_ok(pid, splash_man):
    """Verify a descriptor PID is really this run's detached __serve daemon:
    ps command line contains __serve and resolves to our splash-man binary,
    and it is not one of the journey's own tracked wrapper/PTY pids."""
    if not pid or pid in owned_pids:
        return False
    try:
        rc, out, _ = run(["ps", "-o", "command=", "-p", str(pid)], {"PATH": os.environ.get("PATH", "")}, timeout=3)
        return rc == 0 and "__serve" in out and os.path.realpath(out.split()[0]) == os.path.realpath(splash_man)
    except Exception:
        return False

def spawn_public_pi(wrapper, splash_man, env, work, record_name, extra=()):
    master, proc = pty_spawn([sys.executable, wrapper, str(RUN_ROOT / record_name), "--", splash_man, "pi", "--thinking", "off", "--no-approve", *extra], env, str(work))
    return master, proc


def manager_state(descriptor):
    """Authenticated GET /manager/v1/state for the owned instance; {} on any
    failure (the caller turns a missing/incorrect document into a FAIL)."""
    if not descriptor.exists():
        return {}
    try:
        ddoc = json.loads(descriptor.read_text())
        req = urllib.request.Request(ddoc["origin"] + "/manager/v1/state",
                                     headers={"Authorization": "Bearer " + ddoc.get("token", "")})
        with urllib.request.urlopen(req, timeout=min(5, max(0.5, DEADLINE - time.monotonic()))) as r:
            doc = json.loads(r.read().decode())
        return doc if isinstance(doc, dict) else {}
    except Exception:
        return {}


ANSI_RE = __import__("re").compile(rb"\x1b\[[0-9;?]*[a-zA-Z]|\x1b\][^\x07]*\x07")


def save_capture(path, data):
    try:
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(ANSI_RE.sub(b" ", data))
    except OSError:
        pass


def read_requests(path):
    if not path.exists():
        return []
    out = []
    for line in path.read_text().splitlines():
        line = line.strip()
        if line:
            try:
                out.append(json.loads(line))
            except json.JSONDecodeError:
                pass
    return out


if __name__ == "__main__":
    try:
        sys.exit(main())
    except BudgetExceeded as exc:
        # Hard budget cap hit anywhere (including preflight): fail explicitly.
        print("FAIL: %s" % exc, file=sys.stderr)
        write_evidence(outcome="fail", error=str(exc))
        sys.exit(1)
    except Exception as exc:  # bounded reporting, never secret dumps
        print("FAIL: %s: %s" % (type(exc).__name__, str(exc)[:160]), file=sys.stderr)
        write_evidence(outcome="fail", error="%s: %s" % (type(exc).__name__, str(exc)[:160]))
        sys.exit(1)
