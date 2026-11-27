"""Loopback OpenAI-compatible client for Airlock's native model-service webhook.

Use only inside a trusted local application/container. The independent
webhook bearer is read from a protected file. Never use the Airlock runtime
credential or a user's login token. No dependencies besides Python stdlib.
"""
from __future__ import annotations
import base64
import hmac
import json
import threading
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import urlsplit

MAX_BODY = 3 << 20
MAX_RESPONSE = 4 << 20
MAX_WIRE = 8 << 20
ROUTES = {
    ("GET", "/v1/models"),
    ("POST", "/v1/chat/completions"),
    ("POST", "/v1/embeddings"),
    ("POST", "/v1/audio/transcriptions"),
}

class ServiceFailure(RuntimeError):
    def __init__(self, status, code):
        self.status, self.code = status, code
        super().__init__(code)

class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None

class ModelService:
    def __init__(self, webhook_url, token_file, local_token, *, timeout=165):
        target = urlsplit(webhook_url)
        if (target.scheme not in ("http", "https") or not target.hostname
            or target.username or target.password or target.query or target.fragment
            or not target.path.startswith("/webhooks/") or not local_token):
            raise ValueError("invalid model service configuration")
        self.url, self.token_file, self.local_token = webhook_url, Path(token_file), local_token
        self.timeout = timeout
        self.opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
        self.slots = threading.BoundedSemaphore(4)

    def call(self, method, path, content_type, body):
        if (method, path) not in ROUTES:
            raise ServiceFailure(404, "endpoint_not_found")
        if len(body) > MAX_BODY:
            raise ServiceFailure(413, "request_too_large")
        try:
            token = self.token_file.read_text().strip()
        except OSError:
            raise ServiceFailure(503, "model_service_not_configured") from None
        if len(token) != 64 or any(c not in "0123456789abcdef" for c in token):
            raise ServiceFailure(503, "model_service_not_configured")
        payload = json.dumps({"version": 1, "method": method, "path": path,
                              "content_type": content_type,
                              "body": base64.b64encode(body).decode("ascii")}).encode()
        req = urllib.request.Request(self.url, data=payload, method="POST",
                headers={"Authorization": "Bearer "+token, "Content-Type": "application/json",
                         "Accept": "application/x-ndjson"})
        if not self.slots.acquire(blocking=False):
            raise ServiceFailure(429, "model_service_busy")
        try:
            try:
                with self.opener.open(req, timeout=self.timeout) as response:
                    if response.status != 200:
                        raise ServiceFailure(502, "model_service_rejected")
                    raw = response.read(MAX_WIRE + 1)
            except urllib.error.HTTPError as exc:
                raise ServiceFailure(exc.code if exc.code in (401,403,429,503,504) else 502,
                                     "model_service_rejected") from None
            except (OSError, TimeoutError):
                raise ServiceFailure(502, "model_service_unavailable") from None
            return decode_response(raw)
        finally:
            self.slots.release()

def decode_response(raw):
    if len(raw) > MAX_WIRE:
        raise ServiceFailure(502, "model_response_too_large")
    try:
        result = None
        for line in raw.splitlines():
            if not line.strip(): continue
            event = json.loads(line)
            kind = event.get("type")
            if kind == "error":
                raise ValueError("upstream error")
            if kind == "text-delta":
                if result is not None: raise ValueError("duplicate response")
                result = json.loads(event["data"]["text"])
            elif kind not in ("start", "finish", "progress", "step-start", "step-finish"):
                raise ValueError("unexpected event")
        if not isinstance(result, dict) or result.get("version") != 1:
            raise ValueError("missing response")
        status, media = result["status"], result["content_type"]
        if type(status) is not int or not 200 <= status <= 599:
            raise ValueError("invalid status")
        if not isinstance(media, str) or media.split(";")[0] not in (
                "application/json", "text/plain", "text/event-stream"):
            raise ValueError("invalid content type")
        body = base64.b64decode(result["body"], validate=True)
        if len(body) > MAX_RESPONSE: raise ValueError("oversize")
        if media.startswith("text/event-stream") and not body.endswith(b"data: [DONE]\n\n"):
            raise ValueError("incomplete stream")
        return status, media, body
    except (ValueError, TypeError, KeyError, AttributeError):
        raise ServiceFailure(502, "invalid_model_service_response") from None

def start_loopback(service, port=18094):
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass
        def do_GET(self):
            self.handle_model()
        def do_POST(self):
            self.handle_model()
        def reply(self, status, media, body):
            self.send_response(status)
            self.send_header("Content-Type", media)
            self.send_header("Content-Length", str(len(body)))
            self.send_header("Cache-Control", "no-store")
            self.end_headers()
            self.wfile.write(body)
        def handle_model(self):
            try:
                headers = self.headers.get_all("Authorization") or []
                if len(headers) != 1 or not hmac.compare_digest(headers[0], "Bearer "+service.local_token):
                    raise ServiceFailure(401, "invalid_api_key")
                if (self.command, self.path) not in ROUTES:
                    raise ServiceFailure(404, "endpoint_not_found")
                if self.headers.get("Transfer-Encoding"):
                    raise ServiceFailure(400, "invalid_request")
                lengths = self.headers.get_all("Content-Length") or []
                if len(lengths) > 1: raise ServiceFailure(400, "invalid_request")
                try: n = int(lengths[0]) if lengths else 0
                except ValueError: raise ServiceFailure(400, "invalid_request") from None
                if n < 0 or n > MAX_BODY: raise ServiceFailure(413, "request_too_large")
                if self.command == "GET" and n: raise ServiceFailure(400, "invalid_request")
                body = self.rfile.read(n)
                if len(body) != n: raise ServiceFailure(400, "invalid_request")
                self.reply(*service.call(self.command, self.path, self.headers.get("Content-Type",""), body))
            except ServiceFailure as exc:
                self.reply(exc.status,"application/json",
                           json.dumps({"error":{"message":"Airlock model service request failed",
                                               "code":exc.code,"type":"server_error" if exc.status>=500 else "invalid_request_error"}}).encode())
    server = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    server.daemon_threads = True
    threading.Thread(target=server.serve_forever, name="airlock-model-loopback", daemon=True).start()
    return server
