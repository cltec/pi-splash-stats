#!/usr/bin/env python3
"""Synthetic Splash-compatible HTTP child for the managed e2e journey.

Stands in at the Splash server boundary only (fixture mode): it never touches
a real Splash install, model store, or network beyond loopback. Requests are
recorded as sanitized metadata (paths, methods, model ids, credential/fingerprint
header PRESENCE only — never values).

Contract used by the journey:
  GET  /health, /ready        -> 200 {"status":"ready"}
  GET  /status                -> actual Splash shape: model id + active_requests
  GET  /v1/models             -> OpenAI list owned by "splash"
  POST /v1/chat/completions   -> paced SSE with prompt_progress/timings/usage
"""
import argparse
import json
import os
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

RECORD_PATH = os.environ.get("SPLASH_FIXTURE_RECORD")
MODEL_ID = "splash-fixture-planner"
PACE_MS = int(os.environ.get("SPLASH_FIXTURE_PACE_MS", "120"))
# Upstream-reported capability fields the manager verifies and fingerprints.
CONTEXT_LENGTH = 65536
MODALITIES = ["text"]
REASONING = {"thinks": None, "efforts": [], "default": None}


def record(entry):
    if not RECORD_PATH:
        return
    entry["t_ns"] = time.time_ns()
    with open(RECORD_PATH, "a") as f:
        f.write(json.dumps(entry) + "\n")


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def _record_request(self, body_len):
        record({
            "method": self.command,
            "path": self.path.split("?")[0],
            "model": getattr(self, "_model", None),
            "has_authorization": bool(self.headers.get("Authorization")),
            "has_fingerprint": bool(self.headers.get("X-Splash-Man-Model-Fingerprint")),
            "content_length": body_len,
        })

    def _send_json(self, code, payload):
        raw = json.dumps(payload).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self):
        path = self.path.split("?")[0]
        self._record_request(0)
        if path in ("/health", "/ready"):
            self._send_json(200, {"status": "ready"})
        elif path == "/status":
            # Actual Splash status shape (controller ruling): instance model id
            # and native active_requests.
            self._send_json(200, {
                "model": MODEL_ID,
                "active_requests": 0,
                "transport": {"status_stale": False},
                "chat_template": {"later_system": "unsupported"},
            })
        elif path == "/v1/models":
            self._send_json(200, {"object": "list", "data": [
                {"id": MODEL_ID, "object": "model", "owned_by": "splash",
                 "context_length": CONTEXT_LENGTH, "input_modalities": MODALITIES,
                 "reasoning": REASONING}]})
        else:
            self._send_json(404, {"error": {"code": "not_found", "message": "no route"}})

    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0"))
        raw = self.rfile.read(length) if length else b""
        model = None
        try:
            model = json.loads(raw).get("model")
        except Exception:
            pass
        self._model = model if isinstance(model, str) else None
        self._record_request(length)
        path = self.path.split("?")[0]
        if path != "/v1/chat/completions":
            self._send_json(404, {"error": {"code": "not_found", "message": "no route"}})
            return
        # Paced SSE so the TUI has a window to render stats; the custom
        # prompt_progress field must survive every hop byte-for-byte.
        frames = [
            {"prompt_progress": {"total": 64, "processed": 8, "cache": 0, "time_ms": 0}},
            {"prompt_progress": {"total": 64, "processed": 32, "cache": 8, "time_ms": 10}},
            {"choices": [{"delta": {"content": "pong"}, "finish_reason": None}]},
            {"prompt_progress": {"total": 64, "processed": 64, "cache": 8, "time_ms": 20}},
            {"choices": [{"delta": {}, "finish_reason": "stop"}],
             "timings": {"prompt_n": 64, "predicted_n": 1},
             "usage": {"prompt_tokens": 64, "completion_tokens": 1}},
        ]
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.send_header("Transfer-Encoding", "chunked")
        self.end_headers()
        try:
            for frame in frames:
                chunk = b"data: " + json.dumps(frame).encode() + b"\n\n"
                self.wfile.write(b"%x\r\n%s\r\n" % (len(chunk), chunk))
                self.wfile.flush()
                if PACE_MS:
                    time.sleep(PACE_MS / 1000.0)
            done = b"data: [DONE]\n\n"
            self.wfile.write(b"%x\r\n%s\r\n" % (len(done), done))
            self.wfile.write(b"0\r\n\r\n")
            self.wfile.flush()
        except (BrokenPipeError, ConnectionResetError):
            pass  # client cancellation propagates as a broken pipe upstream


def main():
    global MODEL_ID
    parser = argparse.ArgumentParser()
    parser.add_argument("--port", type=int, default=None)
    parser.add_argument("port_positional", nargs="?", type=int, default=None)
    parser.add_argument("--model-id", default=MODEL_ID)
    parser.add_argument("--record", default=None)
    parser.add_argument("--pace-ms", type=int, default=None)
    args = parser.parse_args()
    global RECORD_PATH, PACE_MS
    if args.record:
        RECORD_PATH = args.record
    if args.pace_ms is not None:
        PACE_MS = args.pace_ms
    port = args.port if args.port is not None else args.port_positional
    if port is None:
        parser.error("a port is required (--port N or positional N)")
    MODEL_ID = args.model_id
    server = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()
    return 0


if __name__ == "__main__":
    sys.exit(main())
