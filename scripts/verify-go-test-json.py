#!/usr/bin/env python3
import argparse
import json
import subprocess
import sys
from collections import defaultdict


def parse_args(argv):
    parser = argparse.ArgumentParser(description="Strict zero-skip go test -json verifier")
    parser.add_argument("--require-test", action="append", default=[])
    parser.add_argument("--require-package", action="append", default=[])
    parser.add_argument("--min-tests", type=int, default=1)
    parser.add_argument("--input", default=None)
    parser.add_argument("--exit-code", type=int, default=0)
    parser.add_argument("command", nargs=argparse.REMAINDER)
    args = parser.parse_args(argv)
    if args.command and args.command[0] == "--":
        args.command = args.command[1:]
    return args


def verify_stream(lines, exit_code, args, echo_progress=False):
    ran_tests = set()
    passed_tests = set()
    failed_tests = set()
    skipped_tests = set()
    passed_packages = set()
    failed_packages = set()
    skipped_packages = set()
    build_failures = []
    non_json_lines = []
    outputs = defaultdict(list)
    pkg_test_passes = defaultdict(int)

    for raw in lines:
        line = raw.rstrip("\r\n")
        if not line:
            continue
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            non_json_lines.append(line)
            if echo_progress:
                print(raw, end="", flush=True)
            continue
        action = event.get("Action", "")
        pkg = event.get("Package", "")
        test = event.get("Test", "")
        out = event.get("Output", "")
        if echo_progress:
            if action in ("fail", "skip") and test:
                print(f"[{action.upper()}] {pkg} :: {test}", flush=True)
            elif action in ("pass", "fail") and not test and pkg:
                print(f"[{action.upper()}] {pkg} ({event.get('Elapsed', 0):.2f}s)", flush=True)
        if action == "output" and out:
            outputs[(pkg, test)].append(out)
        elif action == "build-output" and out:
            outputs[(pkg, "")].append(out)
        elif action == "build-fail":
            build_failures.append(pkg or event.get("ImportPath", "<unknown>"))
        elif test:
            key = (pkg, test)
            if action == "run":
                ran_tests.add(key)
            elif action == "pass":
                passed_tests.add(key)
                pkg_test_passes[pkg] += 1
            elif action == "fail":
                failed_tests.add(key)
            elif action == "skip":
                skipped_tests.add(key)
        elif pkg:
            if action == "pass":
                passed_packages.add(pkg)
            elif action == "fail":
                failed_packages.add(pkg)
            elif action == "skip":
                skipped_packages.add(pkg)

    code = exit_code() if callable(exit_code) else exit_code
    errors = []
    if code != 0:
        errors.append(f"go test exited with status {code}")
    if build_failures:
        errors.append(f"build failures: {sorted(set(build_failures))}")
    if non_json_lines:
        errors.append(f"non-JSON output lines ({len(non_json_lines)}): {non_json_lines[0][:200]}")
    if failed_tests:
        errors.append(f"failed tests ({len(failed_tests)}): {sorted(failed_tests)[:10]}")
    if failed_packages:
        errors.append(f"failed packages ({len(failed_packages)}): {sorted(failed_packages)[:10]}")
    if skipped_tests:
        errors.append(f"unexpected skipped tests ({len(skipped_tests)}): {sorted(skipped_tests)[:10]}")
    if skipped_packages:
        errors.append(f"skipped packages ({len(skipped_packages)}): {sorted(skipped_packages)[:10]}")

    clean_passed_tests = passed_tests - failed_tests - skipped_tests
    top_level_passed = {key for key in clean_passed_tests if "/" not in key[1]}
    clean_passed_packages = passed_packages - failed_packages
    if len(top_level_passed) < args.min_tests:
        errors.append(
            f"passed top-level tests {len(top_level_passed)} < required minimum {args.min_tests}"
        )
    if len(clean_passed_packages) < 1:
        errors.append("passed packages 0 < required minimum 1")

    for required in args.require_test:
        skipped_pkgs = sorted({p for p, t in skipped_tests if t == required})
        failed_pkgs = sorted({p for p, t in failed_tests if t == required})
        passed_pkgs = {p for p, t in clean_passed_tests if t == required}
        ran_pkgs = {p for p, t in ran_tests if t == required}
        if skipped_pkgs:
            errors.append(f"required test {required} was SKIPPED in {skipped_pkgs}")
        elif failed_pkgs:
            errors.append(f"required test {required} FAILED in {failed_pkgs}")
        elif not (ran_pkgs and passed_pkgs):
            errors.append(f"required test {required} did not run and pass")
        elif not (passed_pkgs & clean_passed_packages):
            errors.append(f"required test {required} passed but package did not pass: {sorted(passed_pkgs)}")

    for required_pkg in args.require_package:
        matched = [p for p in clean_passed_packages if p == required_pkg or p.endswith("/" + required_pkg)]
        if not matched:
            errors.append(f"required package {required_pkg} did not pass")
        elif sum(pkg_test_passes[p] for p in matched) < 1:
            errors.append(f"required package {required_pkg} executed 0 passing tests")

    if errors:
        for key in sorted(failed_tests | skipped_tests):
            body = "".join(outputs[key]).strip()
            if body:
                print(f"--- {key[0]} :: {key[1]} ---\n{body}", file=sys.stderr)
        for pkg in sorted(set(build_failures) | failed_packages):
            body = "".join(outputs[(pkg, "")]).strip()
            if body:
                print(f"--- {pkg} ---\n{body}", file=sys.stderr)
        for err in errors:
            print(f"VERIFY-GO-TEST-JSON ERROR: {err}", file=sys.stderr)
        return 1

    print(
        f"VERIFY-GO-TEST-JSON OK: packages_passed={len(clean_passed_packages)} "
        f"top_level_passed={len(top_level_passed)} tests_passed={len(clean_passed_tests)} "
        f"tests_skipped=0 tests_failed=0"
    )
    return 0


def main(argv=None):
    args = parse_args(sys.argv[1:] if argv is None else argv)
    if args.input is not None:
        with open(args.input, "r", encoding="utf-8") as fh:
            return verify_stream(fh, args.exit_code, args)
    if not args.command:
        print("VERIFY-GO-TEST-JSON ERROR: provide either --input or -- <command>", file=sys.stderr)
        return 2
    proc = subprocess.Popen(
        args.command,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        encoding="utf-8",
        errors="replace",
    )
    assert proc.stdout is not None
    return verify_stream(proc.stdout, proc.wait, args, echo_progress=True)


if __name__ == "__main__":
    raise SystemExit(main())
