import assert from "node:assert/strict";
import { test } from "node:test";
import { navigate } from "./navigation.mjs";

for (const failure of [
  "net::ERR_NETWORK_CHANGED",
  'interrupted by another navigation to "chrome-error://chromewebdata/"',
]) {
  test(`settles error document before retrying safe GET: ${failure}`, async () => {
    const calls = [];
    const page = {
      async waitForURL(url, options) {
        calls.push(url);
        assert.equal(options.waitUntil, "load");
      },
      async goto(url) {
        calls.push(url);
        if (calls.length === 1) throw new Error(failure);
        return "loaded";
      },
    };
    assert.equal(
      await navigate(page, "https://synthetic.invalid/shop"),
      "loaded",
    );
    assert.deepEqual(calls, [
      "https://synthetic.invalid/shop",
      "chrome-error://chromewebdata/",
      "https://synthetic.invalid/shop",
    ]);
  });
}
test("does not retry unrelated navigation failures", async () => {
  let calls = 0;
  await assert.rejects(
    navigate(
      {
        async goto() {
          calls++;
          throw new Error("net::ERR_CERT_INVALID");
        },
      },
      "https://synthetic.invalid/shop",
    ),
    /ERR_CERT_INVALID/,
  );
  assert.equal(calls, 1);
});
test("network GET retry is bounded", async () => {
  let calls = 0;
  const page = {
    async waitForURL() {},
    async goto(url) {
      if (url === "about:blank") return;
      calls++;
      throw new Error("net::ERR_NETWORK_CHANGED");
    },
  };
  await assert.rejects(
    navigate(page, "https://synthetic.invalid/shop"),
    /ERR_NETWORK_CHANGED/,
  );
  assert.equal(calls, 3);
});

test("pending browser error document can also interrupt about:blank", async () => {
  let attempts = 0;
  const page = {
    async goto(url) {
      if (url === "about:blank")
        throw new Error(
          'interrupted by another navigation to "chrome-error://chromewebdata/"',
        );
      attempts++;
      if (attempts === 1) throw new Error("net::ERR_NETWORK_CHANGED");
      return "loaded";
    },
    async waitForURL(url, options) {
      assert.equal(url, "chrome-error://chromewebdata/");
      assert.equal(options.waitUntil, "load");
    },
  };
  assert.equal(
    await navigate(page, "https://synthetic.invalid/shop"),
    "loaded",
  );
  assert.equal(attempts, 2);
});
