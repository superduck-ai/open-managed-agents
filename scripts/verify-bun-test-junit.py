#!/usr/bin/env python3
import argparse
import os
import subprocess
import sys
import tempfile
import xml.etree.ElementTree as ET


def parse_args(argv):
    parser = argparse.ArgumentParser(description="Strict Bun test JUnit verifier")
    parser.add_argument("--min-tests", type=int, default=1)
    parser.add_argument("--input", default=None)
    parser.add_argument("--exit-code", type=int, default=0)
    parser.add_argument("command", nargs=argparse.REMAINDER)
    args = parser.parse_args(argv)
    if args.command and args.command[0] == "--":
        args.command = args.command[1:]
    return args


def attr_int(elem, key):
    return int(elem.attrib.get(key, "0"))


def verify_junit(xml_path, exit_code, min_tests):
    errors = []
    if exit_code != 0:
        errors.append(f"bun test exited with status {exit_code}")

    root = None
    if not os.path.exists(xml_path) or os.path.getsize(xml_path) == 0:
        errors.append(f"JUnit XML report missing or empty: {xml_path}")
    else:
        try:
            root = ET.parse(xml_path).getroot()
        except ET.ParseError as exc:
            errors.append(f"malformed JUnit XML: {exc}")

    if root is not None:
        suites = list(root.findall("testsuite"))
        tests = max(attr_int(root, "tests"), sum(attr_int(s, "tests") for s in suites))
        failures = max(attr_int(root, "failures"), sum(attr_int(s, "failures") for s in suites))
        errors_count = max(attr_int(root, "errors"), sum(attr_int(s, "errors") for s in suites))
        skipped = max(attr_int(root, "skipped"), sum(attr_int(s, "skipped") for s in suites))
        elapsed = root.attrib.get("time", "0")

        skipped_cases = []
        failed_cases = []
        for tc in root.iter("testcase"):
            name = f"{tc.attrib.get('file', tc.attrib.get('classname', ''))}::{tc.attrib.get('name', '')}"
            if tc.find("skipped") is not None:
                skipped_cases.append(name)
            if tc.find("failure") is not None or tc.find("error") is not None:
                failed_cases.append(name)

        skipped_total = max(skipped, len(skipped_cases))
        failures_total = max(failures + errors_count, len(failed_cases))
        if tests < min_tests:
            errors.append(f"executed tests {tests} < required minimum {min_tests}")
        if failures_total > 0:
            errors.append(f"failed tests ({failures_total}): {failed_cases[:10]}")
        if skipped_total > 0:
            errors.append(f"unexpected skipped tests ({skipped_total}): {skipped_cases[:10]}")

    if errors:
        for err in errors:
            print(f"VERIFY-BUN-TEST ERROR: {err}", file=sys.stderr)
        return 1

    print(f"VERIFY-BUN-TEST OK: tests_executed={tests} failures=0 skipped=0 time={elapsed}s")
    return 0


def main(argv=None):
    args = parse_args(sys.argv[1:] if argv is None else argv)
    if args.input is not None:
        return verify_junit(args.input, args.exit_code, args.min_tests)
    if not args.command:
        print("VERIFY-BUN-TEST ERROR: provide either --input or -- <bun test ...>", file=sys.stderr)
        return 2
    fd, junit_path = tempfile.mkstemp(prefix="bun-junit-", suffix=".xml")
    os.close(fd)
    try:
        cmd = [*args.command, "--reporter=junit", f"--reporter-outfile={junit_path}"]
        proc = subprocess.run(cmd, check=False)
        return verify_junit(junit_path, proc.returncode, args.min_tests)
    finally:
        if os.path.exists(junit_path):
            os.remove(junit_path)


if __name__ == "__main__":
    raise SystemExit(main())
