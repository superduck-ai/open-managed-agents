import io
import json
import os
from pathlib import Path
import runpy
import unittest
from unittest.mock import patch
from urllib.error import HTTPError

SCRIPT = Path(__file__).resolve().parents[1] / "oma-lark-cli"
TOKEN = "LARKSUITE_CLI_USER_ACCESS_TOKEN"
ENV = {"OMA_TOOL_CALL_ID": "call", "OMA_TOOL_CALL_UUID": "uuid", "LARKSUITE_CLI_APP_ID": "cli_example"}
ARGS = ["docs", "+fetch", "--as", "user", "--doc", "example"]


class LarkCLITest(unittest.TestCase):
    def setUp(self):
        self.enterContext(patch.dict(os.environ, ENV, clear=True))
        self.urlopen = self.enterContext(patch("urllib.request.urlopen"))
        self.execute = self.enterContext(patch("os.execv"))
        self.help = self.enterContext(patch("subprocess.run"))
        self.help.return_value.stdout = (
            "      --text string   plain text\n"
            "      --json          JSON output\n"
            "  -h, --help          show help\n"
        )

    def invoke(self, *args):
        with patch("sys.argv", [str(SCRIPT), *args]):
            runpy.run_path(str(SCRIPT), run_name="__main__")

    def test_denied_never_falls_back_to_mounted_credential(self):
        os.environ[TOKEN] = "oma_ph_mounted"
        for status in (400, 403, 409, 502):
            self.urlopen.side_effect = HTTPError("", status, "", {}, io.BytesIO())
            with self.assertRaises(SystemExit):
                self.invoke(*ARGS)
        self.execute.assert_not_called()

    def test_pending_ends_turn_without_starting_cli(self):
        os.environ[TOKEN] = "oma_ph_mounted"
        self.urlopen.return_value = io.BytesIO(b'{"authorization_pending":true}')
        with self.assertRaisesRegex(SystemExit, "尚未执行"):
            self.invoke(*ARGS)
        self.assertEqual(self.urlopen.call_args.args[0].headers["X-oma-oauth-mode"], "next-turn")
        self.assertNotIn(TOKEN, os.environ)
        self.execute.assert_not_called()

    def test_wrong_binding_or_token_rejected(self):
        for key, value in (("authorized", False), ("secret_name", "OTHER"), ("placeholder", "invalid")):
            self.reply(**{key: value})
            with self.assertRaises(SystemExit):
                self.invoke(*ARGS)
        self.execute.assert_not_called()

    def test_flag_like_text_does_not_bypass_identity_check(self):
        with self.assertRaisesRegex(SystemExit, "Specify --as user"):
            self.invoke("im", "+messages-send", "--text", "--dry-run")
        self.urlopen.assert_not_called()
        self.execute.assert_not_called()

    def test_no_implicit_bot_or_unbound_request(self):
        for args in (["docs", "+fetch"], ["docs", "+fetch", "--as=bot"], [*ARGS, "--as=bot"]):
            with self.assertRaises(SystemExit):
                self.invoke(*args)
        del os.environ["OMA_TOOL_CALL_UUID"]
        with self.assertRaises(SystemExit):
            self.invoke(*ARGS)
        self.urlopen.assert_not_called()
        self.execute.assert_not_called()

    def reply(self, **overrides):
        data = dict(authorized=True, secret_name=TOKEN, placeholder="oma_ph_example")
        self.urlopen.return_value = io.BytesIO(json.dumps({**data, **overrides}).encode())

    def test_grant_runs_original_command_once(self):
        self.reply()
        self.invoke(*ARGS)
        request = self.urlopen.call_args.args[0]
        self.assertEqual(request.full_url, "http://oma.internal/oauth")
        self.assertEqual(request.headers["X-oma-tool-call"], "uuid")
        data = json.loads(request.data)
        self.assertEqual(data["parent_call_id"], "call")
        self.assertEqual(data["target_host"], "open.feishu.cn")
        self.assertEqual(data["secret_name"], TOKEN)
        self.assertTrue(data["invocation_id"])
        self.assertNotIn("provider", data)
        self.execute.assert_called_once()
        self.assertEqual(self.execute.call_args.args[1][1:], ARGS)
        self.assertEqual(os.environ[TOKEN], "oma_ph_example")
        self.help.assert_not_called()

    def test_explicit_provider_is_sent_with_the_request(self):
        os.environ["OMA_LARK_OAUTH_PROVIDER"] = "custom:example"
        self.reply()
        self.invoke(*ARGS)
        self.assertEqual(json.loads(self.urlopen.call_args.args[0].data)["provider"], "custom:example")

    def test_identity_in_option_value_or_positional_argument_is_ignored(self):
        for args in (["--text", "--as=user"], ["--", "--as=user"]):
            with self.assertRaisesRegex(SystemExit, "Specify --as user"):
                self.invoke("im", "+messages-send", *args)
        self.urlopen.assert_not_called()
        self.execute.assert_not_called()

    def test_identity_after_boolean_flag(self):
        self.reply()
        self.invoke("docs", "+fetch", "--json", "--as=user")
        self.urlopen.assert_called_once()

    def test_unknown_skills_subcommand_is_not_local(self):
        with self.assertRaisesRegex(SystemExit, "Specify --as user"):
            self.invoke("skills", "publish")
        self.urlopen.assert_not_called()
        self.execute.assert_not_called()

    def test_embedded_skills_run_without_credentials(self):
        os.environ.clear()
        for args in (["skills", "list"], ["skills", "read", "lark-doc/references/lark-doc-xml.md"]):
            with self.subTest(args=args):
                os.environ[TOKEN] = "oma_ph_mounted"
                self.invoke(*args)
                self.assertNotIn(TOKEN, os.environ)
                self.assertEqual(self.execute.call_args.args[1][1:], args)
        self.urlopen.assert_not_called()

    def test_local_commands_do_not_use_credentials(self):
        cases = (
            ["docs", "+fetch", "--help"], ["--version"], ["schema", "wiki.spaces.list"],
        )
        for args in cases:
            os.environ[TOKEN] = "oma_ph_mounted"
            self.invoke(*args)
            self.assertNotIn(TOKEN, os.environ)
        self.urlopen.assert_not_called()
        self.assertEqual(self.execute.call_count, len(cases))

    def test_preview_uses_no_credential_or_authorization(self):
        cases = (
            [*ARGS, "--dry-run"],
            ["im", "+messages-send", "--text", "--help", "--dry-run"],
            ["docs", "+fetch", "--doc=example", "--json", "--dry-run=true"],
        )
        for args in cases:
            os.environ[TOKEN] = "oma_ph_mounted"
            self.invoke(*args)
            self.assertEqual(os.environ[TOKEN], "invalid-dry-run-token")
        self.urlopen.assert_not_called()
        self.assertEqual(self.execute.call_count, len(cases))

    def test_disabled_preview_requires_authorization(self):
        self.reply()
        self.invoke(*ARGS, "--dry-run", "--dry-run=false")
        self.urlopen.assert_called_once()
        self.assertEqual(os.environ[TOKEN], "oma_ph_example")

    def test_flag_like_values_are_passed_through_with_authorization(self):
        for value in ("help", "--help", "-h", "--version", "-v", "--dry-run", "--as=user"):
            with self.subTest(value=value):
                self.reply()
                self.urlopen.reset_mock()
                self.execute.reset_mock()
                args = ["im", "+messages-send", "--text", value, "--as=user"]
                self.invoke(*args)
                self.urlopen.assert_called_once()
                self.execute.assert_called_once()
                self.assertEqual(self.execute.call_args.args[1][1:], args)

    def test_local_flag_after_option_terminator_is_positional(self):
        self.reply()
        self.invoke(*ARGS, "--", "--help")
        self.urlopen.assert_called_once()

    def test_help_lookup_excludes_option_values(self):
        self.reply()
        self.invoke("im", "+messages-send", "--chat-id", "example", "--as", "user", "--text", "--help")
        self.help.assert_called_once()
        self.assertEqual(self.help.call_args.args[0][1:], ["help", "im", "+messages-send"])
        self.urlopen.assert_called_once()


if __name__ == "__main__":
    unittest.main()
