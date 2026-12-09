"""Loopback-only HTTPS fixtures for the actual release binaries."""

import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import ssl
import sys
import time
from urllib.parse import urlsplit


root = Path(sys.argv[1])
item = {
    "id": "acceptance-item",
    "slug": "rolling_guard",
    "i18n": {"en": {"name": "Rolling Guard"}, "zh-hans": {"name": "翻滚防护"}},
}
order = {
    "id": "acceptance-order",
    "type": "sell",
    "platinum": 26,
    "quantity": 1,
    "updatedAt": "2025-01-01T00:00:00Z",
    "user": {"ingameName": "AcceptanceSeller", "status": "ingame"},
}


class Provider(BaseHTTPRequestHandler):
    def do_GET(self):
        self.record_request()
        path = urlsplit(self.path).path
        if path == "/socket":
            with (root / "websocket-requests").open("a", encoding="utf-8") as log:
                if self.headers.get("Upgrade", "").lower() == "websocket" and self.headers.get("Sec-WebSocket-Protocol") == "wfm":
                    log.write("wfm handshake\n")
                else:
                    log.write("invalid handshake\n")
            self.reply(503, {})
            return
        if path.startswith("/v2/orders/"):
            with (root / "order-requests").open("a", encoding="utf-8") as log:
                log.write("orders\n")
        routes = {
            "/v2/items": [item],
            "/v2/item/rolling_guard": item,
            "/v2/orders/item/rolling_guard": [order],
            "/v2/orders/item/rolling_guard/top": {"sell": [order], "buy": []},
        }
        if path not in routes:
            self.reply(404, {})
        else:
            self.reply(200, {"apiVersion": "acceptance", "data": routes[path]})

    def do_POST(self):
        self.record_request()
        method = urlsplit(self.path).path.rsplit("/", 1)[-1]
        routes = {
            "getMe": {"id": 987654321, "is_bot": True, "username": "acceptance_fixture_bot"},
            "getChat": {"id": 42},
            "getWebhookInfo": {"url": ""},
            "getUpdates": [],
            "setMyCommands": True,
            "sendMessage": {"message_id": 20000},
        }
        if method not in routes:
            self.reply(404, {})
        else:
            if method == "getUpdates":
                time.sleep(1)
            if method == "sendMessage":
                with (root / "sent").open("a", encoding="utf-8") as log:
                    log.write("sendMessage\n")
            self.reply(200, {"ok": True, "result": routes[method]})

    def record_request(self):
        with (root / "requests").open("ab") as log:
            log.write(b".")

    def reply(self, status, payload):
        if (root / "providers-down").exists():
            status, payload = 503, {}
        encoded = json.dumps(payload).encode()
        try:
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(encoded)))
            self.end_headers()
            self.wfile.write(encoded)
        except (BrokenPipeError, ConnectionResetError, ssl.SSLEOFError):
            pass

    def log_message(self, _format, *_args):
        # Request paths include the synthetic bot credential.
        pass


server = ThreadingHTTPServer(("127.0.0.1", 443), Provider)
tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
tls.load_cert_chain(root / "fixture.crt", root / "fixture.key")
server.socket = tls.wrap_socket(server.socket, server_side=True)
(root / "providers-ready").touch()
server.serve_forever()
