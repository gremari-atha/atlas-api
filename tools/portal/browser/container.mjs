import assert from "node:assert/strict";
import readline from "node:readline";
import { chromium } from "playwright";
import { navigate } from "./navigation.mjs";
const input = readline
  .createInterface({ input: process.stdin })
  [Symbol.asyncIterator]();
const config = JSON.parse((await input.next()).value);
const browser = await chromium.launch({ headless: true });
try {
  const context = await browser.newContext({ ignoreHTTPSErrors: true });
  const page = await context.newPage();
  const errors = [];
  page.on("pageerror", (error) => errors.push(error.message));
  await navigate(page, config.origin + "/capacity-shop");
  await page
    .getByRole("img", { name: "Logo Synthetic shop", exact: true })
    .waitFor();
  await page
    .getByRole("link", { name: "Pilih produk Synthetic listing", exact: true })
    .click();
  await page
    .getByLabel("Nama pelanggan", { exact: true })
    .fill("Synthetic container buyer");
  await page.getByRole("button", { name: "Bayar", exact: true }).click();
  await page.getByRole("img", { name: "QR pembayaran", exact: true }).waitFor();
  await page.getByText(/Total Notipay:.*7.037/).waitFor();
  console.log("PAYMENT");
  await input.next();
  await page
    .getByRole("heading", { name: "Simpan kode pembelian", exact: true })
    .waitFor();
  const ap = await page.getByText(/^AP[A-Z2-7]{26}$/).innerText();
  assert.equal(
    await page.getByText("Password: synthetic-only", { exact: true }).count(),
    0,
  );
  await page.getByRole("checkbox").check();
  await page.getByRole("button", { name: "Lihat akun", exact: true }).click();
  await page.getByText("Password: synthetic-only", { exact: true }).waitFor();
  await page
    .getByRole("heading", { name: /Synthetic container guide/ })
    .waitFor();
  const id = new URL(page.url()).pathname.split("/").at(-1);
  const first = await page.evaluate(
    async (id) =>
      (
        await (
          await fetch(
            "/_portal-api/v1/portals/capacity-shop/checkouts/" +
              id +
              "/account",
          )
        ).json()
      ).data,
    id,
  );
  console.log("OPENED");
  await input.next();
  await navigate(page, page.url());
  await page.getByText("Password: synthetic-only", { exact: true }).waitFor();
  const after = await page.evaluate(
    async (id) =>
      (
        await (
          await fetch(
            "/_portal-api/v1/portals/capacity-shop/checkouts/" +
              id +
              "/account",
          )
        ).json()
      ).data,
    id,
  );
  assert.equal(after.access_expires_at, first.access_expires_at);
  assert.equal(page.url().includes(ap), false);
  assert.equal(
    await page.evaluate(() =>
      localStorage.getItem("atlas.portal.customer-name"),
    ),
    "Synthetic container buyer",
  );
  assert.deepEqual(errors, []);
  console.log("RESTARTED");
  await input.next();
  await navigate(page, page.url());
  await page.getByText("Password: synthetic-only", { exact: true }).waitFor();
  await page
    .getByRole("img", { name: "Logo Synthetic shop", exact: true })
    .waitFor();
  const restored = await page.evaluate(
    async (id) =>
      (
        await (
          await fetch(
            "/_portal-api/v1/portals/capacity-shop/checkouts/" +
              id +
              "/account",
          )
        ).json()
      ).data,
    id,
  );
  assert.equal(restored.access_expires_at, first.access_expires_at);
  assert.deepEqual(errors, []);
  console.log(
    "PASS container browser: actual TLS proxy provider webhook worker account restart backup-restore original deadline",
  );
} finally {
  await browser.close();
  process.stdin.destroy();
}
