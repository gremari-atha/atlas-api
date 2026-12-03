"""Required integration entry point; never reads an application .env file."""

import os
import argparse
import sys
import json
from pathlib import Path
import socket
import subprocess
from urllib.request import build_opener, ProxyHandler
from urllib.parse import urlsplit, parse_qs


def validate_targets():
    for name, schemes in (
        ("TEST_DATABASE_URL", ("postgres", "postgresql")),
        ("TEST_REDIS_URL", ("redis",)),
        ("TEST_NOTIPAY_ORIGIN", ("http",)),
    ):
        raw = os.environ.get(name)
        if not raw:
            raise ValueError(f"{name} is required")
        try:
            url = urlsplit(raw)
            valid = (url.scheme in schemes and url.hostname == "127.0.0.1"
                     and url.port is not None and url.port >= 1024 and not url.fragment)
            if name == "TEST_DATABASE_URL":
                valid = (valid and url.username == "portal_test"
                         and url.port != 5432
                         and url.path == "/atlas_portal_test"
                         and parse_qs(url.query) == {"sslmode": ["disable"]})
            elif name == "TEST_REDIS_URL":
                valid = valid and url.port != 6379 and url.path == "/15" and not url.query and not url.username
            else:
                valid = valid and url.path == "" and not url.query and not url.username
        except ValueError:
            valid = False
        if not valid:
            raise ValueError(f"{name} must target the disposable loopback test stack")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--test-run", help="Focused Go test regex (not the full checkpoint gate)")
    args = parser.parse_args()
    try:
        validate_targets()
    except ValueError as error:
        print(error, file=sys.stderr)
        return 2
    try:
        # Ignore ambient HTTP proxies; fixtures must be loopback, never live.
        with build_opener(ProxyHandler({})).open(
            os.environ["TEST_NOTIPAY_ORIGIN"] + "/health", timeout=3
        ) as response:
            if json.load(response) != {"fixture": "atlas-portal-disposable"}:
                raise ValueError()
        url = urlsplit(os.environ["TEST_REDIS_URL"])
        with socket.create_connection((url.hostname, url.port), timeout=3) as redis:
            redis.sendall(b"*2\r\n$6\r\nSELECT\r\n$2\r\n15\r\n*1\r\n$4\r\nPING\r\n")
            stream = redis.makefile("rb")
            if stream.readline() != b"+OK\r\n" or stream.readline() != b"+PONG\r\n":
                raise ValueError()
    except Exception:
        print("Required disposable service preflight failed (details redacted)", file=sys.stderr)
        return 1
    env = dict(os.environ, ATLAS_TEST_DATABASE_URL=os.environ["TEST_DATABASE_URL"],
               ATLAS_REQUIRE_INTEGRATION="1")
    # Explicitly exclude ambient production configuration from child tests.
    for name in ("DATABASE_URL", "REDIS_URL"):
        env.pop(name, None)
    root = Path(__file__).resolve().parents[2]
    commands = [
        # Legacy selection fixtures temporarily register partially migrated
        # tenants. Do not let the tenant CLI enumerate another package's setup.
        # In-test concurrency/race tests remain fully concurrent.
        ["go", "test", "-p=1", "-race", "-count=1", "-json", "./..."],
        ["go", "vet", "./..."],
        ["go", "build", "./cmd/server", "./cmd/migrate"],
        ["node", "--test", "tools/portal/browser/navigation.test.mjs"],
    ]
    if args.test_run:
        commands[0][-1:-1] = ["-run", args.test_run]
        print("FOCUSED SLICE ONLY; required full checkpoint gate still needs an unfiltered run", flush=True)
    for command in commands:
        result = subprocess.run(command, cwd=root, env=env, capture_output=True, text=True)
        print(result.stdout, end="")
        print(result.stderr, end="", file=sys.stderr)
        if result.returncode:
            return result.returncode
        if command[1] == "test":
            events = [json.loads(line) for line in result.stdout.splitlines() if line.startswith("{")]
            # Go emits package-level skip for packages with no test files.
            # Only an actual skipped test can hide a required assertion.
            if any(event.get("Action") == "skip" and event.get("Test") for event in events):
                print("Required suite contains skipped tests", file=sys.stderr)
                return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
