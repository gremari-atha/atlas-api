"""Local-only Notipay contract subset. No provider traffic or real payment QR."""

from datetime import datetime, timedelta, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import re
import uuid


def representation(payment, code=200):
    return {
        "status_code": str(code), "status_message": "Synthetic fixture",
        "transaction_id": payment["id"], "order_id": payment["order_id"],
        "gross_amount": str(payment["total"]) + ".00", "currency": "IDR", "payment_type": "qris",
        "transaction_status": {"pending": "pending", "verifying": "pending", "success": "settlement", "expired": "expire"}[payment["status"]],
        "qr_string": payment["qris_payload"],
        "atlas": dict(payment, principal_amount=payment["amount"], service_fee=payment["fee"]),
    }


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass  # Never log auth, request bodies or checkout references.

    def reply(self, status, body):
        encoded = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Length", str(len(encoded)))
        self.end_headers()
        self.wfile.write(encoded)

    def error(self, status, code):
        self.reply(status, {"status_code": str(status), "status_message": code, "request_id": "fixture", "atlas": {"error_code": code}})

    def do_GET(self):
        if self.path == "/health":
            return self.reply(200, {"fixture": "atlas-portal-disposable"})
        if self.headers.get("Authorization") != "Bearer fixture-only":
            return self.error(401, "unauthenticated")
        for _, payment in self.server.ledger.values():
            if self.path in ("/api/v1/transactions/" + payment["id"], "/api/v1/orders/" + payment["order_id"] + "/status"):
                return self.reply(200, representation(payment))
        self.error(404, "not_found")

    def do_POST(self):
        if self.path != "/api/v1/transactions":
            return self.error(404, "not_found")
        if self.headers.get("Authorization") != "Bearer fixture-only":
            return self.error(401, "unauthenticated")
        key = self.headers.get("Idempotency-Key", "")
        try:
            length = int(self.headers.get("Content-Length", "0"))
            if not 0 < length <= 8192:
                raise ValueError()
            body = json.loads(self.rfile.read(length))
            amount = body["amount"]
            if (not key.strip() or len(key) > 128 or type(amount) is not int
                    or not 1 <= amount <= 9999963 or body["mode"] != "qris_payload"
                    or body["merchant_code"] != "fixture"
                    or not re.fullmatch(r"[A-Za-z0-9_.~-]{1,50}", body.get("order_id", ""))):
                raise ValueError()
        except (ValueError, KeyError, TypeError):
            return self.error(400, "validation_error")
        # Serialize HTTP requests so concurrent identical intents allocate once.
        with self.server.ledger_lock:
            if key in self.server.ledger:
                saved, payment = self.server.ledger[key]
                if saved != body:
                    return self.error(409, "idempotency_conflict")
                return self.reply(200, representation(payment))
            if any(p["order_id"] == body["order_id"] for _, p in self.server.ledger.values()):
                return self.error(409, "order_id_conflict")
            now = datetime.now(timezone.utc)
            stamp = lambda value: value.isoformat().replace("+00:00", "Z")
            payment = {
                "id": str(uuid.uuid4()), "order_id": body["order_id"], "kind": "payment", "merchant_code": "fixture",
                "merchant_name": "Synthetic merchant", "outlet_filter": "", "whatsapp": "",
                "mode": "qris_payload", "amount": amount, "unique_code": 37, "total": amount + 37,
                "rate_percent": "0", "fee": 0, "settings_version": 1, "payment_expiry_seconds": 300,
                "reference_id": body.get("reference_id", ""), "metadata": body.get("metadata", {}),
                "description": body.get("description", ""), "status": "pending", "status_version": 1,
                "created_at": stamp(now), "expires_at": stamp(now + timedelta(minutes=5)),
                "checking_ends_at": stamp(now + timedelta(minutes=7)), "server_now": stamp(now),
                "payment_url": "http://fixture.invalid/not-a-payment",
                "qris_payload": "SYNTHETIC-NOT-A-PAYABLE-QR",
            }
            self.server.ledger[key] = (body, payment)
            self.reply(201, representation(payment, 201))


def server(port=0):
    import threading
    http = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    http.ledger = {}
    http.ledger_lock = threading.Lock()
    return http


if __name__ == "__main__":
    with server() as http:
        print(f"http://127.0.0.1:{http.server_port}", flush=True)
        http.serve_forever()
