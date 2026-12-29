"""How the journey starts Pi and decides that it can be typed at."""
import os
import subprocess
import sys
import tempfile
import time
import unittest
from pathlib import Path
from unittest import mock

sys.path.insert(0, os.path.dirname(__file__))
import journey


class PiReadyTest(unittest.TestCase):
    def setUp(self):
        self.read, self.write = os.pipe()  # stands in for the PTY master
        self.addCleanup(os.close, self.read)
        self.addCleanup(os.close, self.write)
        patcher = mock.patch.object(journey, "DEADLINE", time.monotonic() + 60)
        patcher.start()
        self.addCleanup(patcher.stop)

    def test_quiet_launcher_output_is_not_ready(self):
        os.write(self.write, b"manager ready at http://127.0.0.1:1\r\n")
        with self.assertRaisesRegex(RuntimeError, "Pi not ready"):
            journey.wait_pi_ready(self.read, timeout_s=0.5, quiet_s=0.1)

    def test_footer_means_ready_even_with_colour_codes(self):
        os.write(self.write, b"0.0%/66k \x1b[2m(auto)\x1b[22m  planner")
        out = journey.wait_pi_ready(self.read, timeout_s=5, quiet_s=0.1)
        self.assertIn(b"planner", out)

    def test_already_captured_output_counts(self):
        out = journey.wait_pi_ready(self.read, seen=b"(auto)", timeout_s=5, quiet_s=0.1)
        self.assertEqual(out, b"(auto)")


class PiShimTest(unittest.TestCase):
    def test_shim_restores_offline_environment_and_passes_argv_and_status(self):
        with tempfile.TemporaryDirectory(prefix="shim space ") as tmp:
            real = Path(tmp) / "real-pi"
            real.write_text('#!/bin/sh\necho "$PI_OFFLINE $PI_SKIP_VERSION_CHECK $PI_TELEMETRY [$1] [$2]"\nexit 7\n')
            real.chmod(0o755)
            shim_dir = journey.write_pi_shim(Path(tmp) / "shim", str(real))
            r = subprocess.run(["pi", "a b", "$HOME"], env={"PATH": shim_dir}, capture_output=True, text=True)
            self.assertEqual((r.returncode, r.stdout), (7, "1 1 0 [a b] [$HOME]\n"))


if __name__ == "__main__":
    unittest.main()
