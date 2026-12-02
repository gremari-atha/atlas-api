"""Safety contract for the required disposable integration command."""

import os
from pathlib import Path
import subprocess
import socket
import sys
import unittest


class GateSafetyTest(unittest.TestCase):
    def test_unreachable_required_services_are_a_failure(self):
        with socket.socket() as unavailable:
            unavailable.bind(("127.0.0.1", 0))
            env = dict(os.environ,
                       TEST_DATABASE_URL="postgres://portal_test:synthetic@127.0.0.1:15432/atlas_portal_test?sslmode=disable",
                       TEST_REDIS_URL="redis://127.0.0.1:15479/15",
                       TEST_NOTIPAY_ORIGIN=f"http://127.0.0.1:{unavailable.getsockname()[1]}")
            result = subprocess.run(
                [sys.executable, str(Path(__file__).with_name("gate.py"))],
                env=env, capture_output=True, text=True,
            )
        self.assertNotEqual(result.returncode, 0)

    def test_rejects_non_disposable_targets_without_echoing_credentials(self):
        valid = {
            "TEST_DATABASE_URL": "postgres://portal_test:synthetic@127.0.0.1:15432/atlas_portal_test?sslmode=disable",
            "TEST_REDIS_URL": "redis://127.0.0.1:15479/15",
            "TEST_NOTIPAY_ORIGIN": "http://127.0.0.1:15480",
        }
        for name, value in (
            ("TEST_DATABASE_URL", "postgres://user:CANARY_SECRET@remote.invalid:15432/atlas_portal_test"),
            ("TEST_DATABASE_URL", "postgres://user:CANARY_SECRET@127.0.0.1:5432/atlas"),
            ("TEST_REDIS_URL", "redis://127.0.0.1:6379/0"),
            ("TEST_NOTIPAY_ORIGIN", "https://provider.invalid"),
        ):
            with self.subTest(name=name, value=value):
                env = dict(os.environ, **valid)
                env[name] = value
                result = subprocess.run(
                    [sys.executable, str(Path(__file__).with_name("gate.py"))],
                    env=env, capture_output=True, text=True,
                )
                self.assertEqual(result.returncode, 2, result.stderr)
                self.assertIn("disposable", result.stderr)
                self.assertNotIn("CANARY_SECRET", result.stdout + result.stderr)

    def test_missing_environment_fails_instead_of_skipping(self):
        env = {k: v for k, v in os.environ.items() if not k.startswith("TEST_")}
        result = subprocess.run(
            [sys.executable, str(Path(__file__).with_name("gate.py"))],
            env=env, capture_output=True, text=True,
        )
        self.assertEqual(result.returncode, 2, result.stderr)
        self.assertIn("TEST_DATABASE_URL is required", result.stderr)


if __name__ == "__main__":
    unittest.main()
