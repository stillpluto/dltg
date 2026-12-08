#!/usr/bin/python3
"""Unit tests for antigravity_new_session_tg.py using an isolated mock dltg CLI."""

import json
import os
import stat
import subprocess
import tempfile
import time
import unittest
from pathlib import Path

HOOK_SCRIPT = Path(__file__).resolve().parent / "antigravity_new_session_tg.py"


class AntigravityNewSessionTGHookTest(unittest.TestCase):
    def setUp(self):
        self.tmpdir = tempfile.TemporaryDirectory()
        self.root = Path(self.tmpdir.name)
        self.state_dir = self.root / "state"
        self.log_path = self.root / "errors.jsonl"
        self.capture_path = self.root / "captured.jsonl"
        self.mock_dltg = self.root / "dltg"
        self.write_mock_dltg(exit_code=0)

    def tearDown(self):
        self.tmpdir.cleanup()

    def write_mock_dltg(self, exit_code=0):
        script = f"""#!/usr/bin/python3
import json, sys
payload = {{
    "args": sys.argv[1:],
    "stdin": sys.stdin.read(),
}}
with open({json.dumps(str(self.capture_path))}, "a", encoding="utf-8") as f:
    f.write(json.dumps(payload, ensure_ascii=False) + "\\n")
sys.exit({int(exit_code)})
"""
        self.mock_dltg.write_text(script, encoding="utf-8")
        os.chmod(self.mock_dltg, os.stat(self.mock_dltg).st_mode | stat.S_IXUSR)

    def run_hook(self, event):
        env = os.environ.copy()
        env["DLTG_BIN"] = str(self.mock_dltg)
        env["DLTG_HOOK_STATE_DIR"] = str(self.state_dir)
        env["DLTG_HOOK_LOG_PATH"] = str(self.log_path)
        return subprocess.run(
            ["/usr/bin/python3", str(HOOK_SCRIPT)],
            input=json.dumps(event, ensure_ascii=False),
            text=True,
            encoding="utf-8",
            capture_output=True,
            env=env,
            timeout=10,
        )

    def read_captured(self):
        if not self.capture_path.exists():
            return []
        return [
            json.loads(line)
            for line in self.capture_path.read_text(encoding="utf-8").splitlines()
            if line.strip()
        ]

    def wait_until(self, predicate, timeout=5.0):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if predicate():
                return True
            time.sleep(0.05)
        return predicate()

    def test_session_start_with_input_delivers_async_once_without_plaintext_left(self):
        cid = "conv-start-001"
        raw_input = "- 第一行\n**第二行** 🚀 <tag>"
        r1 = self.run_hook({
            "hookEventName": "SessionStart",
            "conversationId": cid,
            "lastUserInput": raw_input,
        })
        self.assertEqual(r1.returncode, 0)
        self.assertEqual(r1.stdout.strip(), "{}")

        sent_path = self.state_dir / (cid + ".sent")
        sending_path = self.state_dir / (cid + ".sending")
        self.assertTrue(
            self.wait_until(lambda: sent_path.exists() and not sending_path.exists()),
            "background deliver did not finish in time",
        )

        # 后续 PreInvocation 绝不再重复发
        r2 = self.run_hook({
            "hookEventName": "PreInvocation",
            "conversationId": cid,
            "lastUserInput": "follow up prompt",
        })
        self.assertEqual(r2.returncode, 0)
        self.assertEqual(r2.stdout.strip(), "{}")

        captured = self.read_captured()
        self.assertEqual(len(captured), 1)
        self.assertEqual(
            captured[0]["args"],
            ["send", "--parse-mode", "plain", "--key", "agy-new-session-conv-start-001-0"],
        )
        self.assertEqual(captured[0]["stdin"], "我正在问 antigravity：" + raw_input)
        self.assertNotIn(raw_input, sent_path.read_text(encoding="utf-8"))

    def test_session_start_empty_then_first_pre_invocation_sends_once(self):
        cid = "conv-pre-002"
        r1 = self.run_hook({
            "hookEventName": "SessionStart",
            "conversationId": cid,
            "lastUserInput": "",
        })
        self.assertEqual(r1.returncode, 0)
        self.assertEqual(r1.stdout.strip(), "{}")
        self.assertEqual(self.read_captured(), [])

        first_prompt = "帮我查一下部署日志"
        r2 = self.run_hook({
            "hookEventName": "PreInvocation",
            "conversationId": cid,
            "lastUserInput": first_prompt,
        })
        self.assertEqual(r2.returncode, 0)
        self.assertEqual(r2.stdout.strip(), "{}")

        sent_path = self.state_dir / (cid + ".sent")
        self.assertTrue(self.wait_until(lambda: sent_path.exists()))

        # 同会话第 2 次 PreInvocation 忽略
        r3 = self.run_hook({
            "hookEventName": "PreInvocation",
            "conversationId": cid,
            "lastUserInput": "second turn",
        })
        self.assertEqual(r3.returncode, 0)
        self.assertEqual(r3.stdout.strip(), "{}")

        captured = self.read_captured()
        self.assertEqual(len(captured), 1)
        self.assertEqual(captured[0]["stdin"], "我正在问 antigravity：" + first_prompt)

    def test_existing_session_pre_invocation_without_session_start_is_ignored(self):
        r = self.run_hook({
            "hookEventName": "PreInvocation",
            "conversationId": "conv-existing-003",
            "lastUserInput": "old conversation message",
        })
        self.assertEqual(r.returncode, 0)
        self.assertEqual(r.stdout.strip(), "{}")
        time.sleep(0.2)
        self.assertEqual(self.read_captured(), [])

    def test_long_prompt_splits_on_utf16_boundary_losslessly(self):
        cid = "conv-long-004"
        raw_input = "🚀" * 2500 + "结尾"
        r = self.run_hook({
            "hookEventName": "SessionStart",
            "conversationId": cid,
            "lastUserInput": raw_input,
        })
        self.assertEqual(r.returncode, 0)
        self.assertEqual(r.stdout.strip(), "{}")

        sent_path = self.state_dir / (cid + ".sent")
        self.assertTrue(self.wait_until(lambda: sent_path.exists()))

        captured = self.read_captured()
        self.assertEqual(len(captured), 2)
        for item in captured:
            utf16_units = len(item["stdin"].encode("utf-16-le")) // 2
            self.assertLessEqual(utf16_units, 4096)
        self.assertEqual("".join(item["stdin"] for item in captured), "我正在问 antigravity：" + raw_input)

    def test_deliver_failure_logs_redacted_error_and_cleans_sending(self):
        self.write_mock_dltg(exit_code=1)
        cid = "conv-fail-005"
        secret_prompt = "secret-agy-prompt-must-not-appear"
        r1 = self.run_hook({
            "hookEventName": "SessionStart",
            "conversationId": cid,
            "lastUserInput": secret_prompt,
        })
        self.assertEqual(r1.returncode, 0)
        self.assertEqual(r1.stdout.strip(), "{}")

        sending_path = self.state_dir / (cid + ".sending")
        self.assertTrue(
            self.wait_until(lambda: self.log_path.exists() and not sending_path.exists()),
            "failure log or sending cleanup did not finish in time",
        )
        log_text = self.log_path.read_text(encoding="utf-8")
        self.assertIn("dltg_send_failed", log_text)
        self.assertNotIn(secret_prompt, log_text)

        # 恢复 mock 成功，后续 PreInvocation 不应补发
        self.write_mock_dltg(exit_code=0)
        r2 = self.run_hook({
            "hookEventName": "PreInvocation",
            "conversationId": cid,
            "lastUserInput": "follow up",
        })
        self.assertEqual(r2.returncode, 0)
        time.sleep(0.2)
        self.assertEqual(len(self.read_captured()), 1)


if __name__ == "__main__":
    unittest.main()
