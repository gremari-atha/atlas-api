import assert from 'node:assert/strict';
import readline from 'node:readline';
import { chromium } from 'playwright';

const input = readline.createInterface({input: process.stdin})[Symbol.asyncIterator]();
const config = JSON.parse((await input.next()).value);
const origin = new URL(config.origin);
assert.equal(origin.protocol, 'https:');
assert.equal(origin.hostname, '127.0.0.1');
const browser = await chromium.launch({headless: true});
try {
  const context = await browser.newContext({ignoreHTTPSErrors: true});
  const a = await context.newPage();
  const b = await context.newPage();
  await Promise.all([a.goto(config.origin), b.goto(config.origin)]);
  const bootstrap = page => page.evaluate(async () => navigator.locks.request('atlas.portal.bootstrap', async () => {
    const r = await fetch('/_portal-api/v1/portals/capacity-shop/bootstrap', {method:'POST', headers:{'Content-Type':'application/json'}, body:'{}'});
    if (!r.ok) throw Error(`bootstrap ${r.status}`);
    window.csrf = (await r.json()).data.csrf_token;
    return window.csrf;
  }));
  const [tokenA, tokenB] = await Promise.all([bootstrap(a), bootstrap(b)]);
  assert.equal(tokenA, tokenB, 'Web Locks bootstrap tabs must share browser identity');
  // A lost bootstrap JSON response must not roll back the browser-installed
  // HttpOnly cookie or create a different identity on retry/another tab.
  const bootstrapContext = await browser.newContext({ignoreHTTPSErrors:true});
  const d = await bootstrapContext.newPage(); const e = await bootstrapContext.newPage();
  await Promise.all([d.goto(config.origin),e.goto(config.origin)]);
  await d.route('**/bootstrap',async route => {
    const response=await route.fetch();
    await route.fulfill({response,body:'{'});
    await d.unroute('**/bootstrap');
  });
  await assert.rejects(bootstrap(d));
  const survivingToken=await bootstrap(e);
  assert.equal(await bootstrap(d),survivingToken,'bootstrap response loss changed identity');
  await bootstrapContext.close();
  assert.equal(await a.evaluate(() => document.cookie.includes('__Host-atlas_portal_browser')), false);
  const cookie = (await context.cookies()).find(c => c.name === '__Host-atlas_portal_browser');
  assert.ok(cookie?.httpOnly && cookie.secure && cookie.sameSite === 'Lax');
  const call = (page, method, suffix, body) => page.evaluate(async ({method,suffix,body}) => {
    const r = await fetch('/_portal-api/v1/portals/capacity-shop'+suffix, {method, headers:{'Content-Type':'application/json','X-CSRF-Token':window.csrf}, body:body === undefined ? undefined : JSON.stringify(body)});
    return {status:r.status, data:await r.json(), cache:r.headers.get('cache-control')};
  }, {method,suffix,body});
  const base = '/checkouts/'+config.id;
  assert.equal((await call(a,'POST','/claims',{transaction_id:config.ap})).status,200);
  assert.equal((await call(a,'GET',base+'/account')).status,403);
  let original;
  await a.route('**'+base+'/open', async route => {
    const response = await route.fetch();
    original = (await response.json()).data;
    // The server committed but the response body was truncated/lost.
    await route.fulfill({response,body:'{'});
    await a.unroute('**'+base+'/open');
  });
  await assert.rejects(call(a,'POST',base+'/open',{accepted:true}));
  const reopened = await call(a,'POST',base+'/open',{accepted:true});
  assert.equal(reopened.status,200);
  assert.equal(reopened.data.data.access_expires_at,original.access_expires_at);
  await a.reload();
  assert.equal(await bootstrap(a),tokenA);
  const account = await call(a,'GET',base+'/account');
  assert.equal(account.data.data.password,'synthetic-only');
  assert.equal(account.data.data.access_expires_at,original.access_expires_at);
  assert.equal(account.cache,'no-store');
  // A truly different browser (not merely another tab) cannot recover ownership.
  const other = await browser.newContext({ignoreHTTPSErrors:true});
  const c = await other.newPage(); await c.goto(config.origin); await bootstrap(c);
  assert.equal((await call(c,'POST','/claims',{transaction_id:config.ap})).status,409);
  assert.equal((await call(c,'GET',base+'/account')).status,404);
  console.log('OPENED');
  const seeded = JSON.parse((await input.next()).value);
  await a.evaluate(url => {
    window.SYNTHETIC_RAW_CANARY='intact';
    const frame=document.createElement('iframe');frame.sandbox='';frame.src=url;document.body.append(frame);
  },config.origin+'/_portal-api/v1/portals/capacity-shop'+base+'/inbox/'+seeded.rawID);
  const frame = a.frameLocator('iframe');
  await frame.getByText('Synthetic RAW content',{exact:true}).waitFor();
  assert.equal(await a.evaluate(() => window.SYNTHETIC_RAW_CANARY),'intact');
  assert.equal(await a.evaluate(() => document.querySelector('iframe').contentDocument === null),true,'RAW must have opaque origin');
  await context.close(); await other.close();
  console.log('PASS browser bootstrap, lost-open response, cookie refresh, ownership and opaque RAW');
} finally {await browser.close();process.stdin.destroy();}
