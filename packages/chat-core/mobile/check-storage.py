"""Exercise the same storage failures through both SDKs, using only loopback."""

import subprocess
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from tempfile import TemporaryDirectory
from threading import Thread


class Peer(BaseHTTPRequestHandler):
    def do_POST(self):
        self.rfile.read(int(self.headers.get("Content-Length", "0")))
        method = self.path.rsplit("/", 1)[-1]
        self.server.calls.append(method)
        if method in ("Logout", "GetSiteMeta"):
            self.server.observed_cookie = self.headers.get("Cookie")
        if method == "GetSiteMeta":
            return self.reply(200, "{}")
        if method == "LoginWithPassword":
            return self.reply(200, '{"outcome":1,"user":{"id":"a"}}', "new", 600)
        if method == "GetMe":
            return self.reply(200, '{"user":{"id":"a"}}')
        if method == "ListMyTenants":
            return self.reply(200, '{"items":[{"tenant":{"id":"t"}}]}')
        if self.server.mode == "denied":
            return self.reply(403, '{"code":"permission_denied"}')
        if self.server.mode == "expired-cookie":
            return self.reply(401, '{"code":"unauthenticated"}', "", 0)
        if self.server.mode in ("expired", "logout"):
            return self.reply(401, '{"code":"unauthenticated"}')
        if self.server.mode == "failed-logout":
            return self.reply(500, '{"code":"internal"}')
        if self.server.mode in ("cookie", "saved"):
            return self.reply(200, "{}", "new", 600)
        if self.server.mode in ("delete", "locked", "ok-logout"):
            return self.reply(200, "{}", "", 0)
        self.reply(200, "{}")

    def reply(self, status, body, cookie=None, age=0):
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        if cookie is not None:
            self.send_header("Set-Cookie", f"memoh_sid={cookie}; Path=/; HttpOnly; Max-Age={age}")
        self.end_headers()
        self.wfile.write(body.encode())


cases = {
    "delete": "DeleteMyAccount",
    "denied": "DeleteMyAccount",
    "locked": "DeleteMyAccount",
    "expired": "ListSessions",
    "expired-cookie": "ListSessions",
    "login": "LoginWithPassword",
    "cookie": "ListSessions",
    "saved": "ListSessions",
    "checkpoint": "DeleteConversation",
    "logout": "Logout",
    "ok-logout": "Logout",
    "failed-logout": "Logout",
}

with HTTPServer(("127.0.0.1", 0), Peer) as server, TemporaryDirectory() as tmp:
    origin = f"http://127.0.0.1:{server.server_port}"
    worker = Thread(target=server.serve_forever, daemon=True)
    worker.start()
    try:
        for mode, method in cases.items():
            server.mode, server.calls, server.observed_cookie = mode, [], None
            marker = Path(tmp) / mode
            expected = [] if mode == "login" else ["GetMe", "ListMyTenants"]
            expected.append(method)
            if mode in ("login", "cookie", "saved", "expired-cookie"):
                expected.append("GetSiteMeta")
            if mode in ("cookie", "expired-cookie") or method == "Logout":
                marker.write_text("present")
            subprocess.run([*sys.argv[1:], origin, "--store-" + mode, marker], check=True, timeout=20)
            if server.calls != expected:
                raise RuntimeError(f"{mode}: unexpected requests {server.calls}")
            expected_cookie = "memoh_sid=local" if mode == "cookie" or method == "Logout" else None
            if mode == "saved":
                if marker.read_text() != "present":
                    raise RuntimeError("Missing session after a successful save")
                expected_cookie = "memoh_sid=new"
            if server.observed_cookie != expected_cookie:
                raise RuntimeError(f"{mode}: unexpected session cookie")
    finally:
        server.shutdown()
        worker.join()
