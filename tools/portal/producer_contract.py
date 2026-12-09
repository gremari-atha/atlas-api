"""Export actual Notipay HTTP/event bytes from an isolated source copy."""

import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile


def main():
    artifacts = Path(sys.argv[1]).resolve()
    root = Path(__file__).resolve().parents[3]
    source = root.parent / "atlas-notipay"
    if not artifacts.is_dir() or not (artifacts / "intent.json").is_file():
        raise ValueError("owned contract artifact directory and intent required")
    # Only build inputs, no operator .env, git tree, dependencies or local caches.
    names = ["go.mod", "go.sum", "internal", "cmd", "tests"]
    hashes = {}
    with tempfile.TemporaryDirectory(prefix="notipay-contract-", dir="/tmp/opencode") as temp:
        target = Path(temp)
        for name in names:
            path = source / name
            if path.is_file():
                shutil.copyfile(path, target / name)
            else:
                shutil.copytree(path, target / name, ignore=shutil.ignore_patterns("node_modules", "test-results", "__pycache__"))
        for path in sorted(target.rglob("*")):
            if path.is_file():
                hashes[str(path.relative_to(target))] = hashlib.sha256(path.read_bytes()).hexdigest()
        shutil.copyfile(Path(__file__).with_name("producer_contract_test.go.txt"), target / "tests" / "atlas_portal_contract_test.go")
        env = {k: v for k, v in os.environ.items() if not k.startswith(("DATABASE_", "REDIS_", "COMPOSE_", "SECRETS_"))}
        env["ATLAS_CONTRACT_DIR"] = str(artifacts)
        command = ["go", "test", "./tests", "-run", "^TestAtlasPortalExportContract$", "-count=1", "-v"]
        with (artifacts / "producer.log").open("w") as log:
            result = subprocess.run(command, cwd=target, env=env, stdout=log, stderr=subprocess.STDOUT)
        (artifacts / "producer-sources.json").write_text(json.dumps(hashes, indent=2))
        if any(hashlib.sha256((source / name).read_bytes()).hexdigest() != digest for name, digest in hashes.items()):
            raise RuntimeError("Notipay source changed during contract test")
        return result.returncode


if __name__ == "__main__":
    sys.exit(main())
