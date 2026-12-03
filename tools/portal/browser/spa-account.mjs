import assert from "node:assert/strict";
import readline from "node:readline";
import { chromium } from "playwright";
const input = readline
	.createInterface({ input: process.stdin })
	[Symbol.asyncIterator]();
const config = JSON.parse((await input.next()).value);
const browser = await chromium.launch({ headless: true });
try {
	const context = await browser.newContext({ ignoreHTTPSErrors: true });
	await context.addInitScript(() =>
		Object.defineProperty(navigator, "clipboard", {
			value: {
				writeText: async () => {
					throw Error("synthetic clipboard denied");
				},
			},
		}),
	);
	const page = await context.newPage();
	const errors = [];
	page.on("pageerror", (e) => errors.push(e.message));
	const urls = [];
	page.on("request", (r) => urls.push(r.url()));
	await page.goto(config.origin + "/capacity-shop");
	await page
		.getByLabel("Kode transaksi AP", { exact: true })
		.fill(config.ap.toLowerCase());
	await page
		.getByRole("button", { name: "Lanjutkan dengan AP", exact: true })
		.click();
	await page
		.getByRole("heading", { name: "Simpan kode pembelian", exact: true })
		.waitFor();
	assert.equal(
		await page.getByText("synthetic-only", { exact: false }).count(),
		0,
	);
	assert.equal(
		await page
			.getByRole("button", { name: "Lihat akun", exact: true })
			.isDisabled(),
		true,
	);
	await page.getByRole("checkbox").check();
	let original;
	await page.route("**/open", async (route) => {
		const response = await route.fetch();
		original = (await response.json()).data;
		await route.fulfill({ response, body: "{" });
		await page.unroute("**/open");
	});
	await page.getByRole("button", { name: "Lihat akun", exact: true }).click();
	await page
		.getByRole("heading", { name: "Informasi akun", exact: true })
		.waitFor();
	await page.getByText("Password: synthetic-only", { exact: true }).waitFor();
	await page
		.getByText("Synthetic current instructions", { exact: true })
		.waitFor();
	await page.getByRole("heading", { name: "OTP", exact: true }).waitFor();
	await page.getByText("755224", { exact: true }).waitFor();
	await page.getByRole("button", { name: "Salin OTP", exact: true }).click();
	await page.getByText(/Clipboard gagal/).waitFor();
	await page.getByText("755224", { exact: true }).waitFor();
	await page
		.getByRole("button", { name: "Salin ulang operasi yang sama", exact: true })
		.click();
	await page.getByText(/Clipboard gagal/).waitFor();
	await page.getByText("755224", { exact: true }).waitFor();
	const current = await page.evaluate(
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
		config.id,
	);
	assert.equal(current.access_expires_at, original.access_expires_at);
	const tab = await context.newPage();
	await tab.goto(page.url());
	await tab.getByText("Password: synthetic-only", { exact: true }).waitFor();
	const tabWindow = await tab.evaluate(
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
		config.id,
	);
	assert.equal(tabWindow.access_expires_at, original.access_expires_at);
	await tab.close();
	await page.bringToFront();
	const lost = await browser.newContext({ ignoreHTTPSErrors: true });
	const other = await lost.newPage();
	await other.goto(config.origin + "/capacity-shop");
	await other.getByLabel("Kode transaksi AP", { exact: true }).fill(config.ap);
	await other
		.getByRole("button", { name: "Lanjutkan dengan AP", exact: true })
		.click();
	await other.getByRole("alert").waitFor();
	assert.equal(
		await other.getByText("Password: synthetic-only", { exact: true }).count(),
		0,
	);
	await page.bringToFront();
	await page.reload();
	await page.getByText("Password: synthetic-only", { exact: true }).waitFor();
	assert.equal(
		await page.evaluate(() =>
			Object.keys(localStorage).some((k) => /AP|password|otp|token/i.test(k)),
		),
		false,
	);
	assert.equal(
		urls.some((u) => u.includes(config.ap)),
		false,
	);
	console.log("OPENED");
	await input.next();
	await page
		.getByText("Synthetic extracted login code", { exact: true })
		.waitFor();
	assert.equal(
		await page.getByText(/OTHER-MAILBOX-CANARY|OTHER-SUBJECT-CANARY/).count(),
		0,
	);
	await page.getByRole("button", { name: "Salin pesan", exact: true }).click();
	await page
		.getByRole("alert")
		.filter({ hasText: /Salin pesan secara manual/ })
		.waitFor();
	await page
		.getByRole("button", { name: "Lihat RAW Synthetic login", exact: true })
		.click();
	await page
		.frameLocator("iframe")
		.getByText("Synthetic SPA RAW content", { exact: true })
		.waitFor();
	assert.equal(
		await page.evaluate(
			() => document.querySelector("iframe").contentDocument === null,
		),
		true,
	);
	assert.equal(
		await page.evaluate(() => window.SYNTHETIC_RAW_CANARY),
		undefined,
	);
	await page.getByRole("button", { name: "Tutup", exact: true }).focus();
	await page.keyboard.press("Escape");
	await page.getByRole("dialog").waitFor({ state: "hidden" });
	await page
		.getByRole("button", { name: "Lihat RAW Synthetic login", exact: true })
		.click();
	await page
		.frameLocator("iframe")
		.getByText("Synthetic SPA RAW content", { exact: true })
		.waitFor();
	await page.getByRole("button", { name: "Tutup", exact: true }).click();
	console.log("TOTP");
	await input.next();
	const otpResponse = page.waitForResponse(
		(r) => r.url().endsWith("/otp") && r.request().method() === "GET",
	);
	await page.reload();
	const timed = (await (await otpResponse).json()).data;
	assert.equal(timed.otp_type, "totp");
	await page.getByText(timed.code, { exact: true }).waitFor();
	await page.route("**/otp", (route) => route.abort("failed"));
	await page
		.getByText(timed.code, { exact: true })
		.waitFor({ state: "hidden", timeout: 10000 });
	await page.unroute("**/otp");
	console.log("OPTIONS");
	await input.next();
	await page
		.getByRole("heading", { name: "OTP", exact: true })
		.waitFor({ state: "hidden" });
	await page
		.getByRole("heading", { name: "Inbox", exact: true })
		.waitFor({ state: "hidden" });
	await page
		.getByText("Synthetic updated instructions", { exact: true })
		.waitFor();
	console.log("EXPIRE");
	await input.next();
	await page.reload();
	await page.getByText("Password: synthetic-only", { exact: true }).waitFor();
	await page
		.getByRole("alert")
		.filter({ hasText: /Waktu akses informasi akun|Akses tidak tersedia/ })
		.waitFor();
	assert.equal(
		await page.getByText("Password: synthetic-only", { exact: true }).count(),
		0,
	);
	assert.equal(
		await page.getByRole("heading", { name: "OTP", exact: true }).count(),
		0,
	);
	assert.equal(await page.locator("iframe").count(), 0);
	assert.deepEqual(errors, []);
	console.log(
		"PASS portal SPA account: claim consent lost-open original-deadline owner cookie-loss guide HOTP replay clipboard RAW expiry cleanup",
	);
} finally {
	await browser.close();
	process.stdin.destroy();
}
