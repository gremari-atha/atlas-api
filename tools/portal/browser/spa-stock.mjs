import assert from "node:assert/strict";
import { chromium } from "playwright";
let text = "";
for await (const chunk of process.stdin) text += chunk;
const config = JSON.parse(text);
const browser = await chromium.launch({ headless: true });
try {
	const context = await browser.newContext({ ignoreHTTPSErrors: true });
	const page = await context.newPage();
	await page.goto(config.origin + "/capacity-shop");
	await page.getByText("Stok habis", { exact: true }).waitFor();
	const item = page.getByText("Pilih produk Synthetic listing", {
		exact: true,
	});
	assert.equal(await item.getAttribute("aria-disabled"), "true");
	await page.goto(config.origin + "/capacity-shop/listings/1");
	await page
		.getByLabel("Nama pelanggan", { exact: true })
		.fill("Synthetic unavailable");
	await page.getByText(/Stok habis/).waitFor();
	assert.equal(
		await page.getByRole("button", { name: "Bayar", exact: true }).isDisabled(),
		true,
	);
	console.log(
		"PASS portal SPA stock: actual eligibility projection direct quote disabled",
	);
} finally {
	await browser.close();
}
