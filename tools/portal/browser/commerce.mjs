import { chromium } from "playwright";
import assert from "node:assert/strict";
import { readFile, mkdir } from "node:fs/promises";
import path from "node:path";
import jsQR from "jsqr";
import { PNG } from "pngjs";
import readline from "node:readline";
const messages = readline
	.createInterface({ input: process.stdin })
	[Symbol.asyncIterator]();
const input = JSON.parse((await messages.next()).value);
const browser = await chromium.launch({ headless: true });
try {
	const context = await browser.newContext({
		ignoreHTTPSErrors: true,
		acceptDownloads: true,
	});
	const page = await context.newPage();
	const errors = [];
	page.on("pageerror", (e) => errors.push(e.message));
	await page.goto(input.origin + "/capacity-shop");
	await page
		.getByRole("link", { name: "Pilih produk Synthetic listing", exact: true })
		.click();
	assert.equal(
		await page.evaluate(() =>
			document.documentElement.classList.contains("dark"),
		),
		true,
	);
	await page
		.getByRole("heading", { name: "Rincian pembelian", exact: true })
		.waitFor();
	await page
		.getByLabel("Nama pelanggan", { exact: true })
		.fill("Synthetic SPA buyer");
	await page.getByLabel("Kode promo", { exact: true }).fill("save15");
	await page
		.getByRole("button", { name: "Terapkan Promo", exact: true })
		.click();
	await page.getByText("Promo aktif: SAVE15", { exact: true }).waitFor();
	await page.getByText(/Harga setelah promo:.*5.900/).waitFor();
	await page.getByLabel("Kode promo", { exact: true }).fill("CHANGED");
	assert.equal(
		await page.getByRole("button", { name: "Bayar", exact: true }).isDisabled(),
		true,
	);
	await page.getByRole("button", { name: "Hapus promo", exact: true }).click();
	await page.getByText("Tanpa promo", { exact: true }).waitFor();
	await page.getByLabel("Kode promo", { exact: true }).fill("save15");
	await page
		.getByRole("button", { name: "Terapkan Promo", exact: true })
		.click();
	await page.getByText("Promo aktif: SAVE15", { exact: true }).waitFor();
	console.log("CHANGE");
	await messages.next();
	await page.getByRole("button", { name: "Bayar", exact: true }).click();
	await page
		.getByRole("alert")
		.filter({ hasText: /Harga atau aturan berubah/ })
		.waitFor();
	await page.getByText("Synthetic changed rule", { exact: true }).waitFor();
	let dropped = false;
	await page.route("**/checkouts", async (route) => {
		if (dropped || route.request().method() !== "POST") {
			await route.continue();
			return;
		}
		dropped = true;
		const response = await route.fetch();
		await route.fulfill({ response, body: "{" });
		await page.unroute("**/checkouts");
	});
	await page.getByRole("button", { name: "Bayar", exact: true }).click();
	await page
		.getByRole("button", { name: "Periksa pembelian berjalan", exact: true })
		.click();
	await page.getByRole("img", { name: "QR pembayaran", exact: true }).waitFor();
	await page.getByText(/Total Notipay:.*5.937/).waitFor();
	const paymentURL = page.url();
	assert.equal(paymentURL.includes("AP"), false);
	for (const width of [320, 375, 1280]) {
		await page.setViewportSize({ width, height: 800 });
		assert.equal(
			await page.evaluate(
				() => document.documentElement.scrollWidth <= innerWidth,
			),
			true,
		);
		if (input.artifacts) {
			await mkdir(input.artifacts, { recursive: true });
			await page.screenshot({
				path: path.join(input.artifacts, `portal-dark-payment-${width}.png`),
				fullPage: true,
			});
		}
	}
	const download = page.waitForEvent("download");
	await page.getByRole("button", { name: "Unduh QR", exact: true }).click();
	const file = await download;
	const png = PNG.sync.read(await readFile(await file.path()));
	const code = jsQR(new Uint8ClampedArray(png.data), png.width, png.height);
	assert.equal(code?.data, "SYNTHETIC-SPA-QR-NOT-PAYABLE");
	await page.reload();
	await page.getByRole("img", { name: "QR pembayaran", exact: true }).waitFor();
	assert.equal(page.url(), paymentURL);
	assert.equal(
		await page.evaluate(() =>
			localStorage.getItem("atlas.portal.customer-name"),
		),
		null,
		"name must not persist before Atlas success",
	);
	await page.goto(input.origin + "/capacity-shop");
	await page
		.getByRole("link", { name: "Lanjutkan pembelian", exact: true })
		.click();
	await page.getByRole("img", { name: "QR pembayaran", exact: true }).waitFor();
	assert.equal(page.url(), paymentURL);
	console.log("DEADLINE");
	await messages.next();
	await page.reload();
	await page
		.getByText("Pembayaran: sedang memverifikasi", { exact: true })
		.waitFor();
	assert.equal(
		await page.getByRole("img", { name: "QR pembayaran", exact: true }).count(),
		0,
	);
	assert.equal(
		await page.getByRole("button", { name: "Unduh QR", exact: true }).count(),
		0,
	);
	console.log("PAID");
	await messages.next();
	await page
		.getByRole("heading", { name: "Simpan kode pembelian", exact: true })
		.waitFor();
	await page.getByText(/^AP[A-Z2-7]{26}$/).waitFor();
	assert.equal(
		await page.getByText("Password: synthetic-only", { exact: true }).count(),
		0,
	);
	assert.equal(
		await page.evaluate(() =>
			localStorage.getItem("atlas.portal.customer-name"),
		),
		"Synthetic SPA buyer",
	);
	page.once("dialog", (d) => d.dismiss());
	await page
		.getByRole("link", { name: "Kembali ke katalog", exact: true })
		.click();
	assert.equal(page.url(), paymentURL);
	assert.equal(await page.getByRole("checkbox").isChecked(), false);
	await page
		.getByRole("button", { name: "Salin kode AP", exact: true })
		.click();
	console.log("DISABLE");
	await messages.next();
	await page.goto(input.origin + "/capacity-shop");
	await page
		.getByText("Saat ini tidak ada produk yang bisa dibeli.", { exact: true })
		.waitFor();
	await page.getByLabel("Kode transaksi AP", { exact: true }).waitFor();
	await page
		.getByRole("link", { name: "Lanjutkan pembelian", exact: true })
		.click();
	await page
		.getByRole("heading", { name: "Simpan kode pembelian", exact: true })
		.waitFor();
	assert.deepEqual(errors, []);
	console.log(
		"PASS portal SPA commerce: catalog quote SAVE15 payment one-create decoded PNG refresh active-resume signed-webhook fulfillment AP-preview",
	);
} finally {
	await browser.close();
	process.stdin.destroy();
}
