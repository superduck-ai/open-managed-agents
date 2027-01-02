#!/usr/bin/env python3
import argparse
import json
import os
import re
import subprocess
import sys

TEST_FUNC_RE = re.compile(r"(?m)^func (Test[A-Z0-9_]\w*)\s*\(\s*\w*\s*\*testing\.T\b")
BUILD_TAG_RE = re.compile(r"(?m)^//go:build (.+)$")


def parse_args(argv):
    parser = argparse.ArgumentParser(description="Select tagged Go integration tests deterministically by shard")
    parser.add_argument("--package", required=True)
    parser.add_argument("--shard", default="1/1")
    parser.add_argument("--exclude-file", action="append", default=[])
    parser.add_argument("--exclude-test", action="append", default=[])
    parser.add_argument("--exclude-list-file", action="append", default=[])
    parser.add_argument("--format", choices=("regex", "count", "list"), default="regex")
    return parser.parse_args(argv)


def go_list_test_files(pkg, tags=None, quiet=False):
    cmd = ["go", "list", "-json"]
    if tags:
        cmd.append(f"-tags={tags}")
    cmd.append(pkg)
    raw = subprocess.check_output(cmd, text=True, stderr=subprocess.DEVNULL if quiet else None)
    data = json.loads(raw)
    directory = data["Dir"]
    files = list(data.get("TestGoFiles", [])) + list(data.get("XTestGoFiles", []))
    return directory, sorted(set(files))


def discover_tagged_tests(pkg, exclude_files, exclude_tests):
    directory, tagged_files = go_list_test_files(pkg, tags="integration")
    try:
        _, default_files = go_list_test_files(pkg, tags=None, quiet=True)
    except subprocess.CalledProcessError:
        default_files = []
    default_set = set(default_files)
    exclude_file_patterns = [re.compile(p) for p in exclude_files]
    exclude_test_patterns = [re.compile(p) for p in exclude_tests]

    tests = []
    for name in tagged_files:
        if name in default_set:
            continue
        if any(p.search(name) for p in exclude_file_patterns):
            continue
        path = os.path.join(directory, name)
        with open(path, "r", encoding="utf-8") as fh:
            body = fh.read()
        tag_match = BUILD_TAG_RE.search(body)
        if not tag_match or "integration" not in tag_match.group(1):
            continue
        for fn in TEST_FUNC_RE.findall(body):
            if any(p.search(fn) for p in exclude_test_patterns):
                continue
            tests.append(fn)
    return sorted(set(tests))


def shard_slice(items, shard_spec):
    parts = shard_spec.split("/")
    if len(parts) != 2:
        raise SystemExit(f"invalid --shard {shard_spec!r}, expected index/total")
    idx, total = int(parts[0]), int(parts[1])
    if idx < 1 or total < 1 or idx > total:
        raise SystemExit(f"invalid --shard {shard_spec!r}")
    return [item for i, item in enumerate(items) if i % total == idx - 1]


def load_exclude_list(paths):
    excluded = set()
    for path in paths:
        with open(path, "r", encoding="utf-8") as fh:
            for raw in fh:
                line = raw.split("#", 1)[0].strip()
                if line:
                    excluded.add(line)
    return excluded


def main(argv=None):
    args = parse_args(sys.argv[1:] if argv is None else argv)
    exclude_tests = list(args.exclude_test)
    for name in sorted(load_exclude_list(args.exclude_list_file)):
        exclude_tests.append(f"^{re.escape(name)}$")
    tests = discover_tagged_tests(args.package, args.exclude_file, exclude_tests)
    selected = shard_slice(tests, args.shard)
    if not selected:
        print(f"no tagged integration tests selected for {args.package} shard {args.shard}", file=sys.stderr)
        return 1
    if args.format == "count":
        print(len(selected))
    elif args.format == "list":
        for name in selected:
            print(name)
    else:
        print("^(" + "|".join(re.escape(name) for name in selected) + ")$")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
