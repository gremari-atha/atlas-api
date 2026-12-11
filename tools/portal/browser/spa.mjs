import { chromium } from "playwright";
import assert from "node:assert/strict";
import { mkdir } from "node:fs/promises";
import path from "node:path";
import { navigate } from "./navigation.mjs";
let raw = "";
for await (const chunk of process.stdin) raw += chunk;
const input = JSON.parse(raw);
const browser = await chromium.launch({ headless: true });
try {
	const context = await browser.newContext({ ignoreHTTPSErrors: true });
	const a = await context.newPage(),
		b = await context.newPage();
	const errors = [];
	for (const page of [a, b])
		page.on("pageerror", (e) => errors.push(e.message));
	await Promise.all([
		navigate(a, input.origin + "/capacity-shop"),
		navigate(b, input.origin + "/capacity-shop"),
	]);
	for (const page of [a, b]) {
		await page
			.getByRole("status")
			.filter({ hasText: "Browser siap" })
			.waitFor({ state: "attached" });
		await page
			.getByText("Saat ini tidak ada produk yang bisa dibeli.", { exact: true })
			.waitFor();
	}
	const cookies = await context.cookies();
	const cookie = cookies.find((c) => c.name === "__Host-atlas_portal_browser");
	assert.ok(cookie);
	assert.equal(cookie.httpOnly, true);
	assert.equal(cookie.secure, true);
	assert.equal(cookie.sameSite, "Lax");
	for (const width of [320, 375, 1280]) {
		await a.setViewportSize({ width, height: 800 });
		assert.equal(
			await a.evaluate(
				() => document.documentElement.scrollWidth <= innerWidth,
			),
			true,
		);
		if (input.artifacts) {
			await mkdir(input.artifacts, { recursive: true });
			await a.screenshot({
				path: path.join(input.artifacts, `portal-light-${width}.png`),
				fullPage: true,
			});
		}
	}
	await a.getByLabel("Kode transaksi AP", { exact: true }).focus();
	await a.keyboard.type("AP");
	assert.equal(
		await a.getByLabel("Kode transaksi AP", { exact: true }).inputValue(),
		"AP",
	);
	await a.getByLabel("Kode transaksi AP", { exact: true }).fill("");
	const missing = await navigate(b, input.origin + "/unknown-synthetic");
	if (input.true404) {
		assert.equal(missing.status(), 404);
	} else {
		await b
			.getByRole("alert")
			.filter({ hasText: "Portal tidak ditemukan." })
			.waitFor();
	}
	await navigate(b, input.origin + "/capacity-shop");
	await b
		.getByRole("status")
		.filter({ hasText: "Browser siap" })
		.waitFor({ state: "attached" });
	for (const page of [a, b]) {
		assert.equal(
			await page.evaluate(() => document.cookie.includes("atlas_portal")),
			false,
		);
		assert.equal(await page.evaluate(() => localStorage.length), 0);
	}
	const csrf = await Promise.all(
		[a, b].map((page) =>
			page.evaluate(async () => {
				const r = await fetch(
					"/_portal-api/v1/portals/capacity-shop/bootstrap",
					{
						method: "POST",
						headers: { "Content-Type": "application/json" },
						body: "{}",
					},
				);
				return (await r.json()).data.csrf_token;
			}),
		),
	);
	assert.equal(csrf[0], csrf[1]);
	await navigate(a, a.url());
	await a
		.getByRole("status")
		.filter({ hasText: "Browser siap" })
		.waitFor({ state: "attached" });
	assert.equal(
		(await context.cookies()).find((c) => c.name === cookie.name).value,
		cookie.value,
	);
	const unsupported = await browser.newContext({ ignoreHTTPSErrors: true });
	await unsupported.addInitScript(() =>
		Object.defineProperty(navigator, "locks", { value: undefined }),
	);
	const c = await unsupported.newPage();
	await navigate(c, input.origin + "/capacity-shop");
	await c.getByText(/Browser ini tidak mendukung pembelian/).waitFor();
	await c.getByRole("heading", { name: "Katalog produk", exact: true }).waitFor();
	const loss = await browser.newContext({ ignoreHTTPSErrors: true });
	const d = await loss.newPage();
	let dropped = false;
	await d.route("**/bootstrap", async (route) => {
		if (dropped) {
			await route.continue();
			return;
		}
		dropped = true;
		await route.fetch();
		await route.abort("failed");
	});
	await navigate(d, input.origin + "/capacity-shop");
	await d
		.getByText("Sesi belum siap. Coba inisialisasi ulang.", { exact: true })
		.waitFor();
	await d
		.getByRole("button", { name: "Inisialisasi browser", exact: true })
		.click();
	await d
		.getByRole("status")
		.filter({ hasText: "Browser siap" })
		.waitFor({ state: "attached" });
	const blocked = await browser.newContext({ ignoreHTTPSErrors: true });
	const noCookies = await blocked.newPage();
	await noCookies.route("**/checkouts/active", async (route) => {
		const headers = route.request().headers();
		headers.cookie = "";
		await route.fulfill({ response: await route.fetch({ headers }) });
	});
	await navigate(noCookies, input.origin + "/capacity-shop");
	await noCookies.getByText(/Cookie browser tidak tersedia/).waitFor();
	assert.equal(
		await noCookies
			.getByRole("button", { name: "Lanjutkan dengan AP", exact: true })
			.isDisabled(),
		true,
	);
	assert.deepEqual(errors, []);
	console.log(
		"PASS portal SPA bootstrap: real HTTPS two-tabs cookie refresh lost-response unsupported read-only",
	);
} finally {
	await browser.close();
}
