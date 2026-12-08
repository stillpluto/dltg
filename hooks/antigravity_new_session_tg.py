#!/usr/bin/python3
"""Antigravity hook: forward the first user input of each new conversation to Telegram via dltg."""

import json
import os
import re
import shutil
import subprocess
import sys
import time
from datetime import datetime
from pathlib import Path
from zoneinfo import ZoneInfo

PREFIX = "我正在问 antigravity："
MAX_UTF16 = 4096
DEFAULT_DLTG_BIN = "/Users/pluto/.local/bin/dltg"
DEFAULT_STATE_DIR = Path("/Users/pluto/.gemini/config/hooks/tg-notify-state")
DEFAULT_LOG_PATH = Path("/Users/pluto/.gemini/config/hooks/tg-notify-errors.jsonl")
STALE_SECONDS = 14 * 24 * 3600
CID_RE = re.compile(r"^[a-zA-Z0-9_-]{1,128}$")


def get_state_dir():
    override = os.environ.get("DLTG_HOOK_STATE_DIR", "").strip()
    return Path(override) if override else DEFAULT_STATE_DIR


def get_log_path():
    override = os.environ.get("DLTG_HOOK_LOG_PATH", "").strip()
    return Path(override) if override else DEFAULT_LOG_PATH


def resolve_dltg_bin():
    override = os.environ.get("DLTG_BIN", "").strip()
    if override:
        return override
    if os.path.isfile(DEFAULT_DLTG_BIN) and os.access(DEFAULT_DLTG_BIN, os.X_OK):
        return DEFAULT_DLTG_BIN
    found = shutil.which("dltg")
    if found:
        return found
    return DEFAULT_DLTG_BIN


def diagnose(reason, conversation_id=None, **details):
    """Record failure metadata without logging user input or tokens."""
    log_path = get_log_path()
    record = {
        "time": datetime.now(ZoneInfo("Asia/Shanghai")).isoformat(),
        "reason": reason,
        "conversation_id": conversation_id,
    }
    record.update(details)
    try:
        log_path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        fd = os.open(str(log_path), os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
        with os.fdopen(fd, "w", encoding="utf-8") as stream:
            stream.write(json.dumps(record, ensure_ascii=False) + "\n")
    except OSError:
        pass


def cleanup_stale_states(state_dir):
    cutoff = time.time() - STALE_SECONDS
    try:
        for entry in state_dir.iterdir():
            if not entry.is_file():
                continue
            if not (entry.name.endswith(".pending") or entry.name.endswith(".sending") or entry.name.endswith(".sent")):
                continue
            try:
                if entry.stat().st_mtime < cutoff:
                    entry.unlink()
            except OSError:
                pass
    except OSError:
        pass


def utf16_len(text):
    return len(text.encode("utf-16-le")) // 2


def split_utf16(text, max_units=MAX_UTF16):
    """Split text into chunks of at most max_units UTF-16 code units without breaking characters."""
    if utf16_len(text) <= max_units:
        return [text]

    chunks = []
    buf = []
    cur = 0
    for ch in text:
        units = 2 if ord(ch) > 0xFFFF else 1
        if cur + units > max_units and buf:
            chunks.append("".join(buf))
            buf = [ch]
            cur = units
        else:
            buf.append(ch)
            cur += units
    if buf:
        chunks.append("".join(buf))
    return chunks


def write_secure_file(path, content, exclusive=False):
    flags = os.O_WRONLY | os.O_CREAT | (os.O_EXCL if exclusive else os.O_TRUNC)
    fd = os.open(str(path), flags, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as stream:
        stream.write(content)


def spawn_deliver(sending_path):
    subprocess.Popen(
        [sys.executable, str(Path(__file__).resolve()), "--deliver", str(sending_path)],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
        start_new_session=True,
        close_fds=True,
    )


def deliver_file(sending_path_str):
    sending_path = Path(sending_path_str)
    cid = None
    try:
        payload = json.loads(sending_path.read_text(encoding="utf-8"))
        cid = payload.get("conversation_id")
        full_text = payload.get("text")
        if not isinstance(cid, str) or not CID_RE.fullmatch(cid) or not isinstance(full_text, str):
            diagnose("invalid_sending_payload", cid)
            return

        chunks = split_utf16(full_text, MAX_UTF16)
        dltg_bin = resolve_dltg_bin()
        for idx, chunk in enumerate(chunks):
            cmd = [
                dltg_bin,
                "send",
                "--parse-mode",
                "plain",
                "--key",
                "agy-new-session-%s-%d" % (cid, idx),
            ]
            proc = subprocess.run(
                cmd,
                input=chunk,
                text=True,
                encoding="utf-8",
                stdout=subprocess.DEVNULL,
                stderr=subprocess.PIPE,
                timeout=20,
            )
            if proc.returncode != 0:
                diagnose(
                    "dltg_send_failed",
                    cid,
                    returncode=proc.returncode,
                    chunk_index=idx,
                    chunk_count=len(chunks),
                )
                return

        sent_path = sending_path.parent / (cid + ".sent")
        write_secure_file(sent_path, "sent\n", exclusive=False)
    except (OSError, ValueError, subprocess.SubprocessError) as err:
        diagnose("dltg_deliver_error", cid, error_type=type(err).__name__)
    finally:
        try:
            sending_path.unlink()
        except OSError:
            pass


def handle_session_start(event, state_dir, cid):
    state_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
    cleanup_stale_states(state_dir)

    sent_path = state_dir / (cid + ".sent")
    sending_path = state_dir / (cid + ".sending")
    pending_path = state_dir / (cid + ".pending")
    if sent_path.exists() or sending_path.exists():
        return

    user_input = event.get("lastUserInput")
    if isinstance(user_input, str) and user_input.strip():
        payload = json.dumps({"conversation_id": cid, "text": PREFIX + user_input}, ensure_ascii=False)
        try:
            write_secure_file(sending_path, payload, exclusive=True)
        except FileExistsError:
            return
        try:
            spawn_deliver(sending_path)
        except OSError as err:
            diagnose("spawn_deliver_failed", cid, error_type=type(err).__name__)
            try:
                sending_path.unlink()
            except OSError:
                pass
        return

    try:
        write_secure_file(pending_path, "pending\n", exclusive=True)
    except FileExistsError:
        return


def handle_pre_invocation(event, state_dir, cid):
    user_input = event.get("lastUserInput")
    if not isinstance(user_input, str) or not user_input.strip():
        return

    sent_path = state_dir / (cid + ".sent")
    pending_path = state_dir / (cid + ".pending")
    sending_path = state_dir / (cid + ".sending")
    if sent_path.exists():
        return

    # Atomically claim the one-shot .pending marker so only the first invocation delivers.
    try:
        os.replace(str(pending_path), str(sending_path))
    except FileNotFoundError:
        return
    except OSError as err:
        diagnose("claim_pending_failed", cid, error_type=type(err).__name__)
        return

    payload = json.dumps({"conversation_id": cid, "text": PREFIX + user_input}, ensure_ascii=False)
    try:
        write_secure_file(sending_path, payload, exclusive=False)
        spawn_deliver(sending_path)
    except OSError as err:
        diagnose("spawn_deliver_failed", cid, error_type=type(err).__name__)
        try:
            sending_path.unlink()
        except OSError:
            pass


def main():
    if len(sys.argv) == 3 and sys.argv[1] == "--deliver":
        deliver_file(sys.argv[2])
        return

    try:
        event = json.load(sys.stdin)
    except (ValueError, OSError):
        print("{}")
        return

    if not isinstance(event, dict):
        print("{}")
        return

    cid = event.get("conversationId")
    event_name = event.get("hookEventName")
    if not isinstance(cid, str) or not CID_RE.fullmatch(cid):
        print("{}")
        return

    state_dir = get_state_dir()
    try:
        if event_name == "SessionStart":
            handle_session_start(event, state_dir, cid)
        elif event_name == "PreInvocation":
            handle_pre_invocation(event, state_dir, cid)
    except Exception as err:
        diagnose("hook_unexpected_error", cid, error_type=type(err).__name__)

    print("{}")


if __name__ == "__main__":
    main()
