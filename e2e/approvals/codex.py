"""Exercise the native Codex app-server with a synthetic loopback Responses API.

Only use in a disposable non-root Linux amd64 container with --network none.
The driver decides exclusively the known fixture commands. Codex owns the
Unix endpoint, tool execution, approval RPCs and serverRequest/resolved.
"""

import hashlib
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import os
from pathlib import Path
import socket
import subprocess
import tempfile
import threading
import time


CODEX_174_SHA256 = "3ad531ae35b6619a9a6545d8d337aefb6efe9a63c7595da813a2c1e837944c1f"
ACTIONS = {"SHORT410": "short410", "APPROVE410": "approve410", "REJECT410": "reject410"}


def assistant(text):
    return {"type": "message", "id": "msg_fixture", "role": "assistant", "phase": "final_answer",
            "content": [{"type": "output_text", "text": text}]}


def next_item(items, workspace):
    """Follow only the most recent fixture turn, even with prior tool history."""
    for item in reversed(items):
        if item.get("type") == "function_call_output":
            if item.get("call_id") in ACTIONS.values():
                return assistant("DONE410")
            break
        if item.get("role") != "user":
            continue
        content = item.get("content", [])
        if isinstance(content, str):
            content = [{"text": content}]
        for part in reversed(content):
            text = part.get("text", "").strip()
            if text == "MARKER410":
                return assistant("READY410")
            if text in ACTIONS:
                name = ACTIONS[text]
                value = "short" if text == "SHORT410" else "x" * 220
                command = f"printf '%s' '{value}' > {workspace}/{name}"
                args = {"cmd": command, "sandbox_permissions": "require_escalated",
                        "justification": "Write the disposable acceptance marker?"}
                return {"type": "function_call", "call_id": name,
                        "name": "exec_command", "arguments": json.dumps(args)}
        break
    raise ValueError("unexpected fixture input")


class Responses(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass  # Never log HTTP bodies, headers or query params.

    def do_POST(self):
        if self.path != "/v1/responses":
            self.send_error(404)
            return
        try:
            size = int(self.headers.get("Content-Length", 0))
            if not 0 < size <= 4 << 20:
                raise ValueError("invalid request size")
            payload = json.loads(self.rfile.read(size))
            item = next_item(payload["input"], self.server.workspace)
        except (ValueError, AttributeError, TypeError, KeyError):
            print("Unexpected Responses API request", flush=True)
            self.send_error(400)
            return
        self.server.sequence += 1
        seq = self.server.sequence
        print(f"Responses API fixture {seq}: {item['type']}", flush=True)
        response = {"id": f"resp_{seq}"}
        events = [
            {"type": "response.created", "response": response},
            {"type": "response.output_item.done", "item": item},
            {"type": "response.completed", "response": response},
        ]
        body = "".join(f"event: {event['type']}\ndata: {json.dumps(event)}\n\n"
                       for event in events).encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


def run(root, port, codex, binary, driver):
    home = root / "home"
    state = root / "state"
    workspace = root / "workspace"
    code_home = home / ".codex"
    for directory in (home, code_home, state, workspace):
        directory.mkdir(mode=0o700)
    # No account, local MCP, hosts or inherited systemd environment.
    (code_home / "config.toml").write_text(f"""
model = "gpt-5.5"
model_provider = "fixture"
approval_policy = "on-request"
sandbox_mode = "read-only"
check_for_update_on_startup = false
[model_providers.fixture]
name = "Fixture"
base_url = "http://127.0.0.1:{port}/v1"
wire_api = "responses"
supports_websockets = false
requires_openai_auth = false
request_max_retries = 0
stream_max_retries = 0
""", encoding="utf-8")
    config = state / "bridge.yaml"
    # JSON is valid YAML and preserves quoted launcher arguments verbatim.
    config.write_text(json.dumps({
        "providers": {"codex": {
            "binary": str(codex),
            "args": ["--sandbox", "read-only", "--ask-for-approval", "on-request"],
            "startup_timeout": "60s", "startup_probe": "none",
        }},
        "allowed_paths": [str(workspace)],
        "persistence": {"db_path": str(state / "sessions.db")},
    }), encoding="utf-8")
    env = {
        "PATH": "/opt:/usr/local/bin:/usr/bin:/bin", "HOME": str(home),
        "LANG": "C.UTF-8", "TERM": "xterm-256color", "SHELL": "/bin/bash",
        "XDG_CONFIG_HOME": str(home / ".config"), "CODEX_HOME": str(code_home),
        "BRIDGECTL_STATE_DIR": str(state), "BRIDGECTL_VERIFIED_CODEX_APPROVALS": "1",
        "OPENAI_API_KEY": "offline-synthetic-placeholder",
    }
    with subprocess.Popen([binary, "server", "start", "--direct", "--config", config],
                          env=env, cwd=home, stdin=subprocess.DEVNULL) as daemon:
        try:
            endpoint = state / "server.sock"
            deadline = time.monotonic() + 20
            while not endpoint.is_socket():
                if daemon.poll() is not None or time.monotonic() > deadline:
                    raise RuntimeError("isolated daemon unavailable")
                time.sleep(0.1)
            subprocess.run([driver, "-root", root, "-socket", endpoint, "-provider", "codex",
                            "-workspace", workspace, "-mode", "structured"],
                           env=env, cwd=home, timeout=180, check=True)
        finally:
            daemon.terminate()
            try:
                daemon.wait(timeout=12)
            except subprocess.TimeoutExpired:
                daemon.kill()
                raise


def main():
    if os.getuid() == 0 or {name for _, name in socket.if_nameindex()} != {"lo"}:
        raise RuntimeError("requires a non-root, network-isolated container")
    os.umask(0o077)
    codex = Path(os.environ["CODEX_E2E_BINARY"]).resolve(strict=True)
    binary = Path(os.environ["BRIDGECTL_E2E_BINARY"]).resolve(strict=True)
    driver = Path(os.environ["BRIDGECTL_E2E_DRIVER"]).resolve(strict=True)
    with codex.open("rb") as source:
        if hashlib.file_digest(source, "sha256").hexdigest() != CODEX_174_SHA256:
            raise RuntimeError("expected the verified native Codex 0.174.0 executable")
    with tempfile.TemporaryDirectory(dir="/tmp", prefix="codex410-") as directory:
        root = Path(directory)
        with HTTPServer(("127.0.0.1", 0), Responses) as server:
            server.workspace = root / "workspace"
            server.sequence = 0
            worker = threading.Thread(target=server.serve_forever, daemon=True)
            worker.start()
            try:
                run(root, server.server_port, codex, binary, driver)
            finally:
                server.shutdown()
                worker.join()


if __name__ == "__main__":
    main()
