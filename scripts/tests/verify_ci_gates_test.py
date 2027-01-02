#!/usr/bin/env python3
import os
import subprocess
import sys
import tempfile
import unittest

REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(__file__), "..", ".."))
GO_VERIFIER = os.path.join(REPO_ROOT, "scripts", "verify-go-test-json.py")
BUN_VERIFIER = os.path.join(REPO_ROOT, "scripts", "verify-bun-test-junit.py")


class VerifyGoTestJSONTests(unittest.TestCase):
    def run_verifier(self, lines, extra_args, exit_code=0):
        with tempfile.NamedTemporaryFile("w", suffix=".jsonl", delete=False) as fh:
            fh.write("\n".join(lines) + "\n")
            path = fh.name
        try:
            return subprocess.run(
                [sys.executable, GO_VERIFIER, "--input", path, "--exit-code", str(exit_code), *extra_args],
                capture_output=True,
                text=True,
                check=False,
            )
        finally:
            os.remove(path)

    def test_passing_required_target_exits_zero(self):
        lines = [
            '{"Action":"run","Package":"example/tests","Test":"TestMemorySandboxCrossSessionLifetime"}',
            '{"Action":"pass","Package":"example/tests","Test":"TestMemorySandboxCrossSessionLifetime","Elapsed":12.3}',
            '{"Action":"pass","Package":"example/tests","Elapsed":12.4}',
        ]
        res = self.run_verifier(lines, ["--require-test", "TestMemorySandboxCrossSessionLifetime"])
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn("tests_passed=1 tests_skipped=0", res.stdout)

    def test_skipped_target_fails_non_zero(self):
        lines = [
            '{"Action":"run","Package":"example/tests","Test":"TestMemorySandboxCrossSessionLifetime"}',
            '{"Action":"output","Package":"example/tests","Test":"TestMemorySandboxCrossSessionLifetime","Output":"    e2e_test.go:44: hosted E2B credentials required\\n"}',
            '{"Action":"skip","Package":"example/tests","Test":"TestMemorySandboxCrossSessionLifetime","Elapsed":0.01}',
            '{"Action":"pass","Package":"example/tests","Elapsed":0.01}',
        ]
        res = self.run_verifier(lines, ["--require-test", "TestMemorySandboxCrossSessionLifetime"])
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("SKIPPED", res.stderr)

    def test_empty_match_fails_non_zero(self):
        lines = [
            '{"Action":"output","Package":"example/tests","Output":"testing: warning: no tests to run\\n"}',
            '{"Action":"pass","Package":"example/tests","Elapsed":0.01}',
        ]
        res = self.run_verifier(lines, ["--require-test", "TestMemorySandboxCrossSessionLifetime"])
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("did not run and pass", res.stderr)

    def test_fail_then_pass_still_fails(self):
        lines = [
            '{"Action":"run","Package":"example/tests","Test":"TestMemorySandboxCrossSessionLifetime"}',
            '{"Action":"fail","Package":"example/tests","Test":"TestMemorySandboxCrossSessionLifetime","Elapsed":1.0}',
            '{"Action":"pass","Package":"example/tests","Test":"TestMemorySandboxCrossSessionLifetime","Elapsed":1.0}',
            '{"Action":"pass","Package":"example/tests","Elapsed":1.0}',
        ]
        res = self.run_verifier(lines, ["--require-test", "TestMemorySandboxCrossSessionLifetime"])
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("FAILED", res.stderr)

    def test_skipped_subtest_fails_non_zero(self):
        lines = [
            '{"Action":"run","Package":"example/tests","Test":"TestMemorySandboxCrossSessionLifetime"}',
            '{"Action":"run","Package":"example/tests","Test":"TestMemorySandboxCrossSessionLifetime/sub"}',
            '{"Action":"skip","Package":"example/tests","Test":"TestMemorySandboxCrossSessionLifetime/sub","Elapsed":0.01}',
            '{"Action":"pass","Package":"example/tests","Test":"TestMemorySandboxCrossSessionLifetime","Elapsed":0.1}',
            '{"Action":"pass","Package":"example/tests","Elapsed":0.1}',
        ]
        res = self.run_verifier(lines, ["--require-test", "TestMemorySandboxCrossSessionLifetime"])
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("unexpected skipped tests", res.stderr)

    def test_non_zero_exit_code_fails(self):
        lines = [
            '{"Action":"run","Package":"example/tests","Test":"TestMemorySandboxCrossSessionLifetime"}',
            '{"Action":"pass","Package":"example/tests","Test":"TestMemorySandboxCrossSessionLifetime","Elapsed":1.0}',
            '{"Action":"pass","Package":"example/tests","Elapsed":1.0}',
        ]
        res = self.run_verifier(lines, ["--require-test", "TestMemorySandboxCrossSessionLifetime"], exit_code=1)
        self.assertNotEqual(res.returncode, 0)


class VerifyBunTestJUnitTests(unittest.TestCase):
    def run_verifier(self, xml_body, extra_args=None, exit_code=0):
        with tempfile.NamedTemporaryFile("w", suffix=".xml", delete=False) as fh:
            fh.write(xml_body)
            path = fh.name
        try:
            return subprocess.run(
                [sys.executable, BUN_VERIFIER, "--input", path, "--exit-code", str(exit_code), *(extra_args or [])],
                capture_output=True,
                text=True,
                check=False,
            )
        finally:
            os.remove(path)

    def test_passing_junit_exits_zero(self):
        xml = '<testsuites name="bun test" tests="5" failures="0" skipped="0" time="1.2"><testsuite name="a"><testcase name="ok" file="a.test.ts"/></testsuite></testsuites>'
        res = self.run_verifier(xml)
        self.assertEqual(res.returncode, 0, res.stderr)
        self.assertIn("tests_executed=5 failures=0 skipped=0", res.stdout)

    def test_skipped_junit_fails_non_zero(self):
        xml = '<testsuites name="bun test" tests="5" failures="0" skipped="1" time="1.2"><testsuite name="a"><testcase name="s" file="a.test.ts"><skipped/></testcase></testsuite></testsuites>'
        res = self.run_verifier(xml)
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("unexpected skipped tests", res.stderr)

    def test_zero_tests_fails_non_zero(self):
        xml = '<testsuites name="bun test" tests="0" failures="0" skipped="0" time="0.1"></testsuites>'
        res = self.run_verifier(xml)
        self.assertNotEqual(res.returncode, 0)
        self.assertIn("executed tests 0", res.stderr)


if __name__ == "__main__":
    unittest.main()
