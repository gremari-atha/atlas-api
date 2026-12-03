"""Run the required gate in an owned, tmpfs-backed disposable Compose project."""

import os
import argparse
from pathlib import Path
import subprocess
import sys
import tempfile
import threading
import uuid

from notipay_fixture import server


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--test-run", help="Focused Go test regex; omit for required full checkpoint gate")
    args = parser.parse_args()
    root = Path(__file__).resolve().parents[2]
    project = "atlas-portal-test-" + uuid.uuid4().hex[:12]
    compose = ["docker", "compose", "--env-file", "/dev/null", "-f",
               str(Path(__file__).with_name("compose.yaml")), "-p", project]
    # Do not let inherited Compose variables select services/files elsewhere.
    env = {k: v for k, v in os.environ.items() if not k.startswith("COMPOSE_")}
    env["TMPDIR"] = "/tmp/opencode"
    try:
        subprocess.run(compose + ["up", "-d", "--wait", "--wait-timeout", "90"], env=env, check=True)

        def port(service, internal):
            address = subprocess.check_output(compose + ["port", service, str(internal)], env=env, text=True).strip()
            if not address.startswith("127.0.0.1:"):
                raise RuntimeError("Test service must bind loopback only")
            return int(address.rsplit(":", 1)[1])

        db_url = (f"postgres://portal_test:portal_test_synthetic_only@127.0.0.1:{port('database', 5432)}"
                  "/atlas_portal_test?sslmode=disable")
        redis_url = f"redis://127.0.0.1:{port('redis', 6379)}/15"
        redis_info = subprocess.check_output(compose + ["exec", "-T", "redis", "redis-cli", "INFO", "server"], env=env, text=True)
        for line in redis_info.splitlines():
            if line.startswith("redis_version:"):
                print(line + "; isolated project=" + project + "; database=15", flush=True)
        # Build migrator from source, run in a cwd without a production .env.
        with tempfile.TemporaryDirectory(prefix="atlas-portal-test-", dir="/tmp/opencode") as temp:
            sandbox = Path(temp)
            (sandbox / "migrations").symlink_to(root / "migrations", target_is_directory=True)
            binary = sandbox / "migrate"
            subprocess.run(["go", "build", "-o", str(binary), "./cmd/migrate"], cwd=root, env=env, check=True)
            migrate_env = dict(env, DATABASE_URL=db_url)
            subprocess.run([str(binary), "master", "up"], cwd=sandbox, env=migrate_env, check=True)
            with server() as fixture:
                thread = threading.Thread(target=fixture.serve_forever, daemon=True)
                thread.start()
                try:
                    gate_env = dict(env, TEST_DATABASE_URL=db_url, TEST_REDIS_URL=redis_url,
                                    PORTAL_TEST_NETWORK=project + "_default",
                                    TEST_NOTIPAY_ORIGIN=f"http://127.0.0.1:{fixture.server_port}")
                    command = [sys.executable, str(Path(__file__).with_name("gate.py"))]
                    if args.test_run:
                        command += ["--test-run", args.test_run]
                    return subprocess.run(command,
                                          env=gate_env, cwd=root).returncode
                finally:
                    fixture.shutdown()
    finally:
        subprocess.run(compose + ["down", "--timeout", "10"], env=env, check=True)


if __name__ == "__main__":
    sys.exit(main())
