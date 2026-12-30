// Run against a fresh local ./relaypilot --demo instance.
'use strict';
const assert = require('node:assert/strict');
const { chromium } = require('playwright-core');
const origin = 'http://127.0.0.1:18787';

async function test(browser) {
  const context = await browser.newContext({
    viewport: {width: 1440, height: 960}, locale: 'zh-CN', serviceWorkers: 'block',
  });
  const failures = [];
  let demo = false;
  await context.route('**/*', async route => {
    const request = route.request();
    const url = new URL(request.url());
    if (url.origin !== origin || (request.method() !== 'GET' && !demo)) {
      failures.push('Blocked a nonlocal request or a write outside demo mode');
      return route.abort();
    }
    return route.continue();
  });
  const page = await context.newPage();
  page.on('pageerror', err => failures.push(err.message));
  page.setDefaultTimeout(45000);
  const el = selector => page.locator(selector);
  const row = id => el('#routes tr[data-id="' + id + '"]');
  const state = page.waitForResponse(origin + '/api/state');
  await page.goto(origin + '/');
  assert.equal((await (await state).json()).demo, true, 'Refusing to test a live server');
  await el('#demo').waitFor();
  demo = true;

  // The first poll may arrive before DERP warm-up is finished. Wait for
  // actual rendered decisions rather than depending on a fixed sleep.
  await row('demo1').locator('.relay [data-kind="peer-relay"]').waitFor();
  await row('demo1').locator('.active').filter({hasText: '中继通道'}).waitFor();
  await row('demo2').locator('.relay [data-kind="derp"]').waitFor();
  await row('demo2').locator('.active').filter({hasText: '标准通道'}).waitFor();
  await row('demo3').locator('.active').filter({hasText: '标准通道'}).waitFor();
  assert.equal(await el('#routes tr:visible').count(), 3);
  await page.screenshot({path: 'demo.png', fullPage: true});

  async function submit(button, method, path) {
    const [reply] = await Promise.all([
      page.waitForResponse(r => r.url() === origin + path && r.request().method() === method),
      button.click(),
    ]);
    assert.equal(reply.status(), 200, method + ' ' + path);
    return (await reply.json()).id;
  }

  await el('#add').click();
  await el('#name').fill('UI smoke');
  await el('#target').fill('100.80.0.45');
  await el('#listen').fill('25045');
  assert.equal(await el('#mode').inputValue(), 'prefer-relay');
  const id = await submit(el('#save'), 'POST', '/api/routes');
  assert.match(id, /^[a-zA-Z0-9_-]+$/);
  const entry = row(id);
  await entry.locator('.active').filter({hasText: '中继通道'}).waitFor();
  assert.equal(await entry.locator('.target').innerText(), '100.80.0.45:22000');
  assert.match(await entry.locator('.port').innerText(), /:25045$/);

  await el('#filter').fill('UI smoke');
  assert.equal(await el('#routes tr:visible').count(), 1);
  assert.equal(await submit(entry.locator('[data-action=probe]'), 'POST', '/api/routes/' + id + '/probe'), id);
  await entry.locator('[data-action=probe]:enabled').waitFor();
  await el('#filter').fill('');
  await entry.locator('[data-action=edit]').click();
  await el('#name').fill('UI edited');
  await el('#mode').selectOption('latency');
  assert.equal(await submit(el('#save'), 'POST', '/api/routes'), id);
  await entry.locator('.name').filter({hasText: 'UI edited'}).waitFor();
  await entry.locator('.active').filter({hasText: '标准通道'}).waitFor();

  await page.setViewportSize({width: 390, height: 844});
  await el('#filter').fill('25045');
  assert.equal(await el('#routes tr:visible').count(), 1);
  assert.equal(await entry.evaluate(tr => getComputedStyle(tr).display), 'grid');
  assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth),
    'Unexpected horizontal overflow on mobile');
  await entry.locator('[data-action=edit]').click();
  await el('#remove').click();
  assert.equal(await submit(el('#delete'), 'DELETE', '/api/routes/' + id), id);
  await entry.waitFor({state: 'detached'});
  await el('#empty').waitFor();
  await el('#filter').fill('');
  assert.equal(await el('#routes tr:visible').count(), 3);
  assert.deepEqual(failures, []);
  console.log('Demo UI passed: path decisions, create, probe, edit, filter, mobile, delete');
}

(async () => {
  const browser = await chromium.launch({
    ...(process.env.CHROME_BIN ? {executablePath:process.env.CHROME_BIN} : {channel:'chrome'}), headless: true, timeout:90000, args: ['--disable-background-networking'],
  });
  try { await test(browser); } finally { await browser.close(); }
})().catch(error => {
  console.error(error);
  process.exitCode = 1;
});
