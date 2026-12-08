#!/usr/bin/python3
"""Unit tests for codex_new_session_tg.py using an isolated mock dltg CLI."""

import json
import os
import stat
import subprocess
import tempfile
import unittest
from pathlib import Path

HOOK_SCRIPT = Path(__file__).resolve().parent / "codex_new_session_tg.py"


class CodexNewSessionTGHookTest(unittest.TestCase):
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
from pathlib import Path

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

    def test_new_session_forwards_first_prompt_verbatim_only_once(self):
        sid = "sess-new-001"
        r1 = self.run_hook({
            "hook_event_name": "SessionStart",
            "session_id": sid,
            "source": "startup",
        })
        self.assertEqual(r1.returncode, 0)
        self.assertEqual(r1.stdout, "")

        raw_prompt = "- 帮我排查 **prod_api** 报错\n第二行 🚀 `ls -la` <tag>"
        r2 = self.run_hook({
            "hook_event_name": "UserPromptSubmit",
            "session_id": sid,
            "prompt": raw_prompt,
        })
        self.assertEqual(r2.returncode, 0)
        self.assertEqual(r2.stdout, "")

        # 同会话第二次提问不应再发送
        r3 = self.run_hook({
            "hook_event_name": "UserPromptSubmit",
            "session_id": sid,
            "prompt": "follow up question",
        })
        self.assertEqual(r3.returncode, 0)

        captured = self.read_captured()
        self.assertEqual(len(captured), 1)
        self.assertEqual(
            captured[0]["args"],
            ["send", "--parse-mode", "plain", "--key", "codex-new-session-sess-new-001-0"],
        )
        self.assertEqual(captured[0]["stdin"], "我正在问 codex：" + raw_prompt)

    def test_resumed_session_does_not_send(self):
        sid = "sess-resume-002"
        self.run_hook({
            "hook_event_name": "SessionStart",
            "session_id": sid,
            "source": "resume",
        })
        self.run_hook({
            "hook_event_name": "UserPromptSubmit",
            "session_id": sid,
            "prompt": "should not notify",
        })
        self.assertEqual(self.read_captured(), [])

    def test_long_prompt_with_emoji_splits_on_utf16_boundary_losslessly(self):
        sid = "sess-long-003"
        self.run_hook({
            "hook_event_name": "SessionStart",
            "session_id": sid,
            "source": "startup",
        })
        # 2500 个 🚀 = 5000 个 UTF-16 码元，必定触发分片
        raw_prompt = "🚀" * 2500 + "结尾"
        r = self.run_hook({
            "hook_event_name": "UserPromptSubmit",
            "session_id": sid,
            "prompt": raw_prompt,
        })
        self.assertEqual(r.returncode, 0)

        captured = self.read_captured()
        self.assertEqual(len(captured), 2)
        for item in captured:
            utf16_units = len(item["stdin"].encode("utf-16-le")) // 2
            self.assertLessEqual(utf16_units, 4096)
        reconstructed = "".join(item["stdin"] for item in captured)
        self.assertEqual(reconstructed, "我正在问 codex：" + raw_prompt)

    def test_send_failure_logs_redacted_error_and_does_not_retry_on_followup(self):
        self.write_mock_dltg(exit_code=1)
        sid = "sess-fail-004"
        self.run_hook({
            "hook_event_name": "SessionStart",
            "session_id": sid,
            "source": "startup",
        })
        secret_prompt = "secret-prompt-text-never-log"
        r1 = self.run_hook({
            "hook_event_name": "UserPromptSubmit",
            "session_id": sid,
            "prompt": secret_prompt,
        })
        self.assertEqual(r1.returncode, 0)
        self.assertTrue(self.log_path.exists())
        log_text = self.log_path.read_text(encoding="utf-8")
        self.assertIn("dltg_send_failed", log_text)
        self.assertNotIn(secret_prompt, log_text)

        # 恢复 mock 成功，但第 2 轮追问绝不应补发
        self.write_mock_dltg(exit_code=0)
        self.run_hook({
            "hook_event_name": "UserPromptSubmit",
            "session_id": sid,
            "prompt": "second turn",
        })
        self.assertEqual(len(self.read_captured()), 1)


if __name__ == "__main__":
    unittest.main()
