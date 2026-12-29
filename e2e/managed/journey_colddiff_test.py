import os, pty, subprocess, sys, time, unittest
sys.path.insert(0, os.path.dirname(__file__))
import journey

def _spawn(msg, code):
    master, slave = pty.openpty()
    p = subprocess.Popen([sys.executable, "-c",
        f"import os,sys; os.write(1, {msg!r}); sys.exit({code})"],
        stdout=slave, stderr=slave, stdin=subprocess.DEVNULL)
    os.close(slave)
    return p, master

class ColdDiffDrainTest(unittest.TestCase):
    def test_fast_loser_output_captured_when_drained_in_parallel(self):
        # Loser exits almost immediately; draining the winner first would
        # let its PTY buffer be discarded on slave close.
        loser, lm = _spawn(b"splash-man: config mismatch: different config\n", 1)
        winner, wm = _spawn(b"manager ready\n", 0)
        try:
            outs, _ = journey.drain_contenders_parallel(
                [loser, winner], [lm, wm], time.monotonic() + 5)
            self.assertIn(b"config mismatch", outs[0].lower())
            self.assertIn(b"manager ready", outs[1])
            self.assertEqual(loser.wait(timeout=3), 1)
            self.assertEqual(winner.wait(timeout=3), 0)
        finally:
            for proc, master in ((loser, lm), (winner, wm)):
                if proc.poll() is None:
                    proc.kill()
                    proc.wait(timeout=3)
                os.close(master)

if __name__ == "__main__":
    unittest.main()
