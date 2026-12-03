import assert from "node:assert/strict";
import readline from "node:readline";
import { chromium } from "playwright";
const lines = readline
	.createInterface({ input: process.stdin })
	[Symbol.asyncIterator]();
const config = JSON.parse((await lines.next()).value);
const browser = await chromium.launch({ headless: true });
try {
	const context = await browser.newContext({ ignoreHTTPSErrors: true });
	const page = await context.newPage();
	await page.goto(config.origin + "/capacity-shop");
	await page
		.getByRole("status")
		.filter({ hasText: "Browser siap" })
		.waitFor({ state: "attached" });
	console.log("BOOTSTRAPPED");
	await lines.next();
	await page.goto(config.origin + "/capacity-shop/checkouts/" + config.id);
	await page
		.getByRole("heading", { name: "Bantuan pembelian", exact: true })
		.waitFor();
	await page.getByText("Pembayaran: succeeded", { exact: true }).waitFor();
	await page
		.getByText("Pemberian akun: " + config.mode, { exact: true })
		.waitFor();
	await page.getByRole("alert").waitFor();
	await page
		.getByRole("link", { name: "Bantuan WhatsApp", exact: true })
		.waitFor();
	assert.equal(
		await page
			.getByRole("button", { name: /Bayar|Lihat akun|Coba buat|Buat ulang/ })
			.count(),
		0,
	);
	assert.equal(
		await page.getByRole("img", { name: "QR pembayaran", exact: true }).count(),
		0,
	);
	assert.equal(await page.getByText(/^AP[A-Z2-7]{26}$/).count(), 0);
	assert.equal(await page.getByText(/Referensi bantuan:/).count(), 1);
	await page.reload();
	await page
		.getByText("Pemberian akun: " + config.mode, { exact: true })
		.waitFor();
	console.log(
		"PASS portal SPA failure " +
			config.mode +
			": paid separate no recreation support refresh",
	);
} finally {
	await browser.close();
	process.stdin.destroy();
}
