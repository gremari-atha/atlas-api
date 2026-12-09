import json
import threading
import unittest
from urllib.error import HTTPError
from urllib.request import Request, urlopen

from notipay_fixture import server as fixture_server


class NotipayFixtureTest(unittest.TestCase):
    def test_same_intent_resumes_and_changed_intent_conflicts(self):
        server = fixture_server()
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        origin = f"http://127.0.0.1:{server.server_port}"
        body = {"merchant_code": "fixture", "amount": 5900, "mode": "qris_payload",
                "reference_id": "checkout-synthetic", "order_id": "synthetic-order"}

        def create(body):
            request = Request(origin + "/api/v1/transactions", json.dumps(body).encode(), {
                "Content-Type": "application/json", "Authorization": "Bearer fixture-only",
                "Idempotency-Key": "intent-synthetic",
            })
            try:
                response = urlopen(request, timeout=3)
            except HTTPError as error:
                response = error
            with response:
                return response.status, json.load(response)

        status, first = create(body)
        self.assertEqual(status, 201)
        self.assertEqual(first["gross_amount"], "5937.00")
        self.assertEqual(first["atlas"]["principal_amount"], 5900)
        self.assertEqual(first["order_id"], "synthetic-order")
        self.assertNotIn("data", first)
        status, retry = create(body)
        self.assertEqual(status, 200)
        self.assertEqual(retry["transaction_id"], first["transaction_id"])
        status, conflict = create(dict(body, amount=6000))
        self.assertEqual(status, 409)
        self.assertEqual(conflict["atlas"]["error_code"], "idempotency_conflict")


if __name__ == "__main__":
    unittest.main()
