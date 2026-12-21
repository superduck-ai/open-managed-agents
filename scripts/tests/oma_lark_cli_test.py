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

    def test_wrong_binding_or_token_rejected(self):
        for key, value in (("authorized", False), ("secret_name", "OTHER"), ("placeholder", "invalid")):
            self.reply(**{key: value})
            with self.assertRaises(SystemExit):
                self.invoke(*ARGS)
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
        self.execute.assert_called_once()
        self.assertEqual(self.execute.call_args.args[1][1:], ARGS)
        self.assertEqual(os.environ[TOKEN], "oma_ph_example")

    def test_local_commands_do_not_use_credentials(self):
        for args in (["docs", "+fetch", "--help"], ["--version"], ["schema", "wiki.spaces.list"], [*ARGS, "--dry-run"]):
            os.environ[TOKEN] = "oma_ph_mounted"
            self.invoke(*args)
            self.assertNotIn(TOKEN, os.environ)
        self.urlopen.assert_not_called()
        self.assertEqual(self.execute.call_count, 4)

    def test_option_value_named_help_is_not_a_help_command(self):
        self.reply()
        self.invoke("im", "+messages-send", "--as=user", "--text", "help")
        self.urlopen.assert_called_once()
        self.execute.assert_called_once()


if __name__ == "__main__":
    unittest.main()
