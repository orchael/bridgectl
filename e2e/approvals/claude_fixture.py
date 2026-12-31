"""Offline end-to-end approval test with a real Claude Code terminal.

Only the Messages endpoint is synthetic. Run as a non-root user inside
the isolated test image with just loopback available. The endpoint emits
fixed tool calls and never evaluates commands or arbitrary input.
"""
import json
import os
import socket
import subprocess
import tempfile
import threading
import time
import uuid
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

CLAUDE_VERSION = "2.1.332"
MODEL = "claude-sonnet-4-6"
FIXTURE_KEY = "offline-approval-fixture-410"
FILES = {"APPROVE410": "approve410", "REJECT410": "reject410"}


def content_for(body, workspace):
    """Handle the active user message only. Never replay tools from history."""
    messages = body.get("messages", [])
    latest = messages[-1] if messages else {}
    content = latest.get("content", [])
    if isinstance(content, str):
        content = [{"type": "text", "text": content}]
    # After a denial Claude can include the rejected tool result and the
    # next user message in one request. Acknowledge that fresh marker but
    # never emit another tool call from a request containing a tool result.
    result = any(item["type"] == "tool_result" for item in content)
    can_bash = any(tool.get("name") == "Bash" for tool in body.get("tools", []))
    for item in reversed(content):
        if item["type"] != "text":
            continue
        prompt = item["text"].strip()
        if prompt == "MARKER410":
            return {"type": "text", "text": "READY410"}
        if not result and prompt in FILES and latest.get("role") == "user" and can_bash:
            command = f"printf '%s' '{'x' * 220}' > {workspace / FILES[prompt]}"
            return {"type": "tool_use", "name": "Bash",
                    "id": "toolu_" + uuid.uuid4().hex,
                    "input": {"command": command, "description": "Test one-time Bash permission"}}
    if result:
        return {"type": "text", "text": "DONE410"}
    # CLI startup, background traffic and requests without a test prompt.
    return {"type": "text", "text": "OK"}


def stream_events(message):
    block = message["content"][0]
    start = dict(message, content=[], stop_reason=None)
    start["usage"] = dict(message["usage"], output_tokens=0)
    yield {"type": "message_start", "message": start}
    if block["type"] == "tool_use":
        empty = dict(block, input={})
        delta = {"type": "input_json_delta", "partial_json": json.dumps(block["input"])}
    else:
        empty = dict(block, text="")
        delta = {"type": "text_delta", "text": block["text"]}
    yield {"type": "content_block_start", "index": 0, "content_block": empty}
    yield {"type": "content_block_delta", "index": 0, "delta": delta}
    yield {"type": "content_block_stop", "index": 0}
    yield {"type": "message_delta", "delta": {"stop_reason": message["stop_reason"],
                                             "stop_sequence": None},
           "usage": {"output_tokens": message["usage"]["output_tokens"]}}
    yield {"type": "message_stop"}


class Messages(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass  # Never log HTTP headers or prompt data.

    def reply(self, data, mime="application/json"):
        if not isinstance(data, bytes):
            data = json.dumps(data).encode()
        self.send_response(200)
        self.send_header("Content-Type", mime)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        if self.path.partition("?")[0] == "/v1/models":
            self.reply({"data": [{"id": MODEL, "type": "model", "display_name": "Sonnet",
                                  "created_at": "2026-01-01T00:00:00Z"}], "has_more": False})
        else:
            self.send_error(404)

    def do_POST(self):
        path = self.path.partition("?")[0]
        if path == "/v1/messages/count_tokens":
            self.reply({"input_tokens": 100})
            return
        if path != "/v1/messages":
            self.send_error(404)
            return
        length = int(self.headers.get("Content-Length", "0"))
        if not 0 < length <= 4 * 1024 * 1024:
            self.send_error(413)
            return
        body = json.loads(self.rfile.read(length))
        block = content_for(body, self.server.workspace)
        reason = "tool_use" if block["type"] == "tool_use" else "end_turn"
        print("Claude offline Messages response:", block.get("text", reason), flush=True)
        msg = {"id": "msg_" + uuid.uuid4().hex, "type": "message", "role": "assistant",
               "model": body.get("model", MODEL), "content": [block], "stop_reason": reason,
               "stop_sequence": None, "usage": {"input_tokens": 100, "output_tokens": 80}}
        if body.get("stream"):
            payload = "".join(f"event: {ev['type']}\ndata: {json.dumps(ev)}\n\n"
                              for ev in stream_events(msg))
            self.reply(payload.encode(), "text/event-stream")
        else:
            self.reply(msg)


def run(root, api):
    daemon = os.environ["BRIDGECTL_E2E_BINARY"]
    agent = os.environ["CLAUDE_E2E_BINARY"]
    driver = os.environ["BRIDGECTL_E2E_DRIVER"]
    if not all(Path(exe).is_absolute() for exe in (daemon, agent, driver)):
        raise RuntimeError("provide absolute daemon, agent and driver paths")
    home, state, workspace = root / "home", root / "state", root / "work"
    for path in (home, state, workspace):
        path.mkdir(mode=0o700)
    api.workspace = workspace
    env = {
        "HOME": str(home), "XDG_CONFIG_HOME": str(home / ".config"),
        "PATH": "/opt:/usr/local/bin:/usr/bin:/bin", "SHELL": "/bin/bash",
        "LANG": "C.UTF-8", "TERM": "xterm-256color", "COLORTERM": "truecolor",
        "BRIDGECTL_STATE_DIR": str(state), "BRIDGECTL_CLAUDE_EXACT_APPROVALS": "1",
        "ANTHROPIC_API_KEY": FIXTURE_KEY,
        "ANTHROPIC_BASE_URL": f"http://127.0.0.1:{api.server_port}",
        "CLAUDE_CODE_DISABLE_TERMINAL_TITLE": "1",
        "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1", "DISABLE_AUTOUPDATER": "1",
    }
    version = subprocess.check_output([agent, "--version"], cwd=root, env=env,
                                      text=True, timeout=15).strip()
    if version != CLAUDE_VERSION + " (Claude Code)":
        raise RuntimeError("unexpected Claude Code version")
    print("Claude native executable:", version, flush=True)
    (home / ".claude.json").write_text(json.dumps({
        "theme": "dark", "hasCompletedOnboarding": True,
        "lastOnboardingVersion": CLAUDE_VERSION,
        "customApiKeyResponses": {"approved": [FIXTURE_KEY[-20:]], "rejected": []},
    }))
    # JSON is a strict subset of YAML. Require a real native permission
    # request even if a Claude release considers printf intrinsically safe.
    cfg = {
        "providers": {"claude": {
            "binary": agent,
            "args": ["--model", MODEL, "--permission-mode", "default",
                     "--settings", json.dumps({"permissions": {"ask": ["Bash"]}})],
            "startup_timeout": "60s", "startup_probe": "output",
        }},
        "persistence": {"db_path": str(state / "sessions.db")},
        "allowed_paths": [str(workspace)],
    }
    config = state / "bridge.yaml"
    config.write_text(json.dumps(cfg))
    subprocess.run([daemon, "provider", "trust-claude-workspace", str(workspace)],
                   cwd=root, env=env, check=True, timeout=15)
    sock = state / "server.sock"
    with subprocess.Popen([daemon, "server", "start", "--direct", "--config", config],
                          cwd=root, env=env, stdin=subprocess.DEVNULL) as process:
        try:
            until = time.monotonic() + 25
            while not sock.is_socket():
                if process.poll() is not None or time.monotonic() > until:
                    raise RuntimeError("private Claude daemon did not start")
                time.sleep(0.1)
            subprocess.run([driver, "-root", str(root), "-socket", str(sock), "-provider", "claude",
                            "-workspace", str(workspace)], cwd=root, env=env,
                           check=True, timeout=240)
            if (workspace / "approve410").read_bytes() != b"x" * 220:
                raise RuntimeError("approved command did not execute as requested")
            if (workspace / "reject410").exists():
                raise RuntimeError("rejected tool created an artifact")
            print("Claude native Bash effects verified", flush=True)
        finally:
            process.terminate()
            try:
                process.wait(12)
            except subprocess.TimeoutExpired:
                process.kill()
                raise


if __name__ == "__main__":
    if os.geteuid() == 0 or {name for _, name in socket.if_nameindex()} != {"lo"}:
        raise SystemExit("requires a non-root offline container with only loopback")
    os.umask(0o077)
    with tempfile.TemporaryDirectory(prefix="cc410-", dir="/tmp") as scratch:
        with ThreadingHTTPServer(("127.0.0.1", 0), Messages) as server:
            worker = threading.Thread(target=server.serve_forever, daemon=True)
            worker.start()
            try:
                run(Path(scratch), server)
            finally:
                server.shutdown()
                worker.join()
