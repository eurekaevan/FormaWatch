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
    "maxRank": 10,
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
        payload = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        trade_fixture = root / "trade-fixture"
        routes = {
            "getMe": {"id": 987654321, "is_bot": True, "username": "acceptance_fixture_bot"},
            "getChat": {"id": 42},
            "getWebhookInfo": {"url": ""},
            "getUpdates": [],
            "setMyCommands": True,
            "sendMessage": {"message_id": 20000},
            "editMessageText": True,
            "editMessageReplyMarkup": True,
            "answerCallbackQuery": True,
        }
        if method not in routes:
            self.reply(404, {})
        else:
            if method == "getUpdates":
                try:
                    updates = json.loads((trade_fixture / "updates.json").read_text(encoding="utf-8"))
                except FileNotFoundError:
                    updates = []
                routes[method] = [update for update in updates if update["update_id"] >= payload["offset"]]
                if not routes[method]:
                    time.sleep(1)
            if method == "sendMessage" and not trade_fixture.is_dir():
                with (root / "sent").open("a", encoding="utf-8") as log:
                    log.write("sendMessage\n")
            if method in ("sendMessage", "editMessageText", "editMessageReplyMarkup") and trade_fixture.is_dir():
                message_id = payload.get("message_id", routes["sendMessage"]["message_id"])
                with (trade_fixture / "views.jsonl").open("a", encoding="utf-8") as log:
                    log.write(json.dumps({"message_id": message_id, "keyboard": payload.get("reply_markup", {})}, ensure_ascii=False) + "\n")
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
