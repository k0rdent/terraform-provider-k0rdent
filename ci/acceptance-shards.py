"""Assign acceptance tests to runners and verify their combined records."""

import json
import os
from pathlib import Path
import re
import subprocess
import sys


PACKAGE = "./internal/acceptance/"
SHARD_COUNT = 5
RECORDS = Path(".testing-matrix")
WEIGHTS = Path(__file__).with_name("acceptance-shard-weights.tsv")


def test_shards():
    listed = subprocess.check_output(
        ["go", "test", PACKAGE, "-tags=testmatrix", "-list", "^(Test|Example|Fuzz)"],
        env={**os.environ, "TF_ACC": ""},
        text=True,
    )
    names = [line for line in listed.splitlines() if line.startswith(("Test", "Example", "Fuzz"))]
    if len(names) < SHARD_COUNT or len(set(names)) != len(names):
        raise ValueError("expected a nonempty, unique list of top-level acceptance tests")

    weights = {}
    for line in WEIGHTS.read_text().splitlines():
        if not line.startswith("#"):
            name, seconds = line.split("\t")
            weights[name] = int(seconds)

    # Assign the highest-weight tests first, each to the shard with the lowest
    # total weight. Tests without a recorded weight get the default weight of 4.
    costs = {name: weights.get(name, 4) for name in names}
    shards = [[] for _ in range(SHARD_COUNT)]
    loads = [0] * SHARD_COUNT
    for name in sorted(names, key=lambda name: (-costs[name], name)):
        index = loads.index(min(loads))
        shards[index].append(name)
        loads[index] += costs[name]
    return [sorted(shard) for shard in shards]


def run_shard(tests, flags):
    commit = checkout_commit()
    pattern = "^(" + "|".join(map(re.escape, tests)) + ")$"
    command = ["go", "test", PACKAGE, "-tags=testmatrix", "-json", "-run", pattern, *flags]
    results = []
    with subprocess.Popen(command, stdout=subprocess.PIPE, text=True, encoding="utf-8") as shard:
        for line in shard.stdout:
            event = json.loads(line)
            if output := event.get("Output"):
                print(output, end="", flush=True)
            name, action = event.get("Test", ""), event["Action"]
            if name and "/" not in name and action in ("pass", "skip", "fail"):
                results.append(f"{action} {name}")
        code = shard.wait()
        if code != 0:
            raise SystemExit(code)
    if commit != checkout_commit():
        raise ValueError("the checkout changed during the shard. Rerun the shard.")
    (RECORDS / "results.txt").write_text("".join(row + "\n" for row in results))
    (RECORDS / "commit.txt").write_text(commit + "\n")
    print(f"Recorded {len(results)} top-level test results")


def check_results(path, tests):
    seen = set()
    for line in path.read_text().splitlines():
        status, _, name = line.partition(" ")
        if status not in ("pass", "skip") or name not in tests or name in seen:
            raise ValueError(f"{path}: unexpected or duplicate result {line!r}")
        seen.add(name)
    if missing := sorted(tests - seen):
        raise ValueError(f"{path}: missing test results: {', '.join(missing)}")


def matrix_rows(path, tests):
    for line in path.read_text().splitlines():
        row = json.loads(line)
        if row["cell"] == "finished" or row["test"] not in tests | {"unknown"}:
            raise ValueError(f"{path}: unexpected matrix row {line}")
        yield line, row


def checkout_commit():
    return subprocess.check_output(["git", "rev-parse", "--verify", "HEAD"], text=True).strip()


def shard_artifact(cli, version, shard, attempt, commit):
    # The download step supplies only artifacts from this workflow run.
    for number in range(attempt, 0, -1):
        artifact = RECORDS / "shards" / f"acceptance-{number}-{cli}-{version}-{shard}"
        if not artifact.exists():
            continue
        tested = artifact / "commit.txt"
        if not tested.is_file() or tested.read_text().strip() != commit:
            raise ValueError(f"{artifact.name} has no matching tested commit. Rerun the shard.")
        return artifact
    raise ValueError(f"missing {cli} {version} shard {shard}. Rerun the shard.")


def merge(shards, cli, version, check_attributes):
    rows = []
    attributes = set()
    skipped = []
    attempt = int(os.environ.get("GITHUB_RUN_ATTEMPT", "1"))
    commit = checkout_commit()
    for i, shard in enumerate(shards, 1):
        tests = set(shard)
        artifact = shard_artifact(cli, version, i, attempt, commit)
        check_results(artifact / "results.txt", tests)
        for line, row in matrix_rows(artifact / "record.jsonl", tests):
            rows.append(line)
            if row["cell"] == "skipped":
                skipped.append(f'{row["test"]} ({row["why"]})')
        if check_attributes:
            attributes.update((artifact / "attributes.tsv").read_text().splitlines())

    if cli == "terraform":
        # Each shard must report a result for every test. Match testmatrix.Finish
        # by also requiring zero reported skips before marking Terraform finished.
        if skipped:
            raise ValueError("unfinished Terraform matrix: " + ", ".join(skipped))
        rows.append('{"test":"","resource":"","path":"","cell":"finished"}')
    (RECORDS / "record.jsonl").write_text("".join(row + "\n" for row in rows))
    if check_attributes:
        (RECORDS / "attributes.tsv").write_text("".join(row + "\n" for row in sorted(attributes)))
    print(f"Verified {sum(map(len, shards))} test results across {len(shards)} shards for {cli} {version}")


def main(args):
    shards = test_shards()
    command, *args = args
    if command == "merge":
        cli, version, attributes = args
        merge(shards, cli, version, attributes == "1")
    else:
        number, *flags = args
        if number not in [str(i) for i in range(1, SHARD_COUNT + 1)]:
            raise ValueError(f"expected a shard in 1..{SHARD_COUNT}, got {number!r}")
        tests = shards[int(number) - 1]
        if command == "list":
            print("\n".join(tests))
        elif command == "run":
            run_shard(tests, flags)
        else:
            raise ValueError(f"unknown command {command!r}")


if __name__ == "__main__":
    try:
        main(sys.argv[1:])
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        sys.exit(f"acceptance shards: {error}")
