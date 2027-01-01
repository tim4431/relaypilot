// Run against a fresh local ./relaypilot --demo instance.
'use strict';
const assert = require('node:assert/strict');
const { chromium } = require('playwright-core');
const origin = 'http://127.0.0.1:18787';
const desktop = {width: 1440, height: 900};
const phone = {width: 390, height: 844};

async function test(browser) {
  const context = await browser.newContext({
    viewport: desktop, locale: 'zh-CN', colorScheme: 'light', serviceWorkers: 'block',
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
  // Verify exactly what the copy button sends without changing the host clipboard.
  await context.addInitScript(() => {
    Object.defineProperty(navigator, 'clipboard', {
      value: {async writeText(text) { window.testClipboard = text; }},
    });
  });
  const page = await context.newPage();
  page.on('pageerror', err => failures.push(err.message));
  page.setDefaultTimeout(45000);
  const el = selector => page.locator(selector);
  const row = id => el('#routes tr[data-id="' + id + '"]');
  const action = (entry, name) => entry.locator('[data-action="' + name + '"]');
  const chosen = (entry, path) => entry.locator('.chosen[data-kind="' + path + '"]').waitFor();
  const visible = el('#routes tr[data-id]:visible');
  const state = page.waitForResponse(origin + '/api/state');
  await page.goto(origin + '/');
  assert.equal((await (await state).json()).demo, true, 'Refusing to test a live server');
  await el('#demo').waitFor();
  demo = true;

  async function screenshot(path, fullPage = false) {
    await page.mouse.move(0, 0);
    await page.evaluate(() => document.fonts.ready.then(() => window.scrollTo(0, 0)));
    await page.screenshot({path, fullPage, animations: 'disabled', caret: 'hide'});
  }
  async function checkWidth() {
    assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth),
      'Unexpected horizontal overflow at ' + page.viewportSize().width + 'px');
  }
  async function submit(button, method, path) {
    const [reply] = await Promise.all([
      page.waitForResponse(r => r.url() === origin + path && r.request().method() === method),
      button.click(),
    ]);
    assert.equal(reply.status(), 200, method + ' ' + path);
    return (await reply.json()).id;
  }

  // The initial sample can arrive before DERP warm-up is finished.
  await chosen(row('demo1'), 'peer-relay');
  await chosen(row('demo2'), 'direct');
  await chosen(row('demo3'), 'direct');
  const initial = await visible.count();
  assert.ok(initial >= 3);
  await checkWidth();
  await el('#routes .up').first().filter({hasText: /^0$/}).waitFor();
  await screenshot('demo.png');
  await el('#nodes').click();
  await el('#node-dialog').waitFor();
  assert.match(await el('#node-dialog').innerText(), /demo-relay/);
  await el('#close-nodes').click();
  await el('#help').click();
  await el('#guide').waitFor();
  assert.match(await el('#example').innerText(), /^tcp:\/\/127\.0\.0\.1:23001$/);
  await el('#dismiss').click();
  await el('#theme').click();
  assert.equal(await el('html').getAttribute('data-theme'), 'dark');
  await el('#theme').click();
  assert.equal(await el('html').getAttribute('data-theme'), 'light');

  const first = row('demo1');
  await action(first, 'expand').click();
  await first.locator('.details .relay').waitFor();
  await first.locator('.details .auto').waitFor();
  assert.equal(await el('#routes .details:visible').count(), 1);
  await checkWidth();
  await screenshot('detail.png', true);
  await action(first, 'expand').click();
  await first.locator('.details').waitFor({state: 'hidden'});

  await page.setViewportSize(phone);
  assert.equal(await first.evaluate(tr => getComputedStyle(tr).display), 'grid');
  await checkWidth();
  await el('#demo').waitFor();
  await screenshot('mobile.png', true);
  await action(first, 'speed').click();
  await el('#speed').waitFor();
  assert.equal(await el('#speed-command').innerText(), 'relaypilot --speed-server 100.80.0.21');
  assert.equal(await el('[data-speed]:disabled').count(), 2);
  await checkWidth();
  await screenshot('speed.png', true);
  await el('#close-speed').click();
  for (const width of [320, 768, 880, 1024]) {
    await page.setViewportSize({width, height: 800});
    await checkWidth();
  }
  await page.setViewportSize(phone);
  await action(first, 'expand').click();
  await first.locator('.details .auto').waitFor();
  await checkWidth();
  await action(first, 'expand').click();
  await first.locator('.details').waitFor({state: 'hidden'});
  await page.setViewportSize(desktop);

  const paths = await visible.locator('.chosen').evaluateAll(nodes => nodes.map(n => n.dataset.kind));
  assert.equal(paths.length, initial);
  for (const path of ['peer-relay', 'direct', 'derp', 'all']) {
    const filter = el('button[data-filter="' + path + '"]');
    const expected = path === 'all' ? initial : paths.filter(p => p === path).length;
    if (!expected && await filter.isDisabled()) continue;
    await filter.click();
    assert.equal(await visible.count(), expected, 'Filter count for ' + path);
    if (path !== 'all') {
      assert.equal(await visible.locator('.chosen[data-kind="' + path + '"]').count(), expected);
    }
  }

  await el('#add').click();
  await el('#name').fill('UI smoke');
  await el('#target').fill('100.80.0.45');
  await el('#listen').fill('25045');
  assert.equal(await el('#mode').inputValue(), 'prefer-relay');
  const id = await submit(el('#save'), 'POST', '/api/routes');
  assert.match(id, /^[a-zA-Z0-9_-]+$/);
  const entry = row(id);
  await chosen(entry, 'peer-relay');
  assert.equal(await entry.locator('.target').innerText(), '100.80.0.45:22000');
  assert.match(await entry.locator('.port').innerText(), /25045/);

  await el('#filter').fill('UI smoke');
  assert.equal(await visible.count(), 1);
  await action(entry, 'copy').click();
  assert.match(await page.evaluate(() => window.testClipboard), /^tcp:\/\/[^/]+:25045$/);
  assert.equal(await submit(action(entry, 'probe'), 'POST', '/api/routes/' + id + '/probe'), id);
  await entry.locator('[data-action=probe]:enabled').waitFor();
  await el('#filter').fill('');
  await action(entry, 'edit').click();
  await el('#name').fill('UI edited');
  await el('#mode').selectOption('latency');
  assert.equal(await submit(el('#save'), 'POST', '/api/routes'), id);
  await entry.locator('.name').filter({hasText: 'UI edited'}).waitFor();
  await chosen(entry, 'direct');

  await page.setViewportSize(phone);
  await el('#filter').fill('25045');
  assert.equal(await visible.count(), 1);
  await checkWidth();
  await action(entry, 'edit').click();
  await el('#remove').click();
  assert.equal(await submit(el('#delete'), 'DELETE', '/api/routes/' + id), id);
  await entry.waitFor({state: 'detached'});
  await el('#empty').waitFor();
  await el('#filter').fill('');
  assert.equal(await visible.count(), initial);
  // Exercise result rendering with a fully local fixture. No POST can reach a peer.
  await page.route(origin+'/api/routes/demo1/speed/relay', route=>route.fulfill({
    json: {uploadMbps:7.5,downloadMbps:24,uploadBytes:1e6,downloadBytes:3e6,before:'peer-relay',after:'derp'},
  }));
  await page.route(origin+'/api/state', async route=>{
    const response=await route.fetch();
    const state=await response.json();
    return route.fulfill({json:{...state,demo:false}});
  });
  await el('#refresh').click();
  await el('#demo').waitFor({state:'hidden'});
  await action(first,'speed').click();
  await el('[data-speed=relay]').click();
  await el('#result-relay').filter({hasText:'7.5'}).waitFor();
  assert.match(await el('#result-relay').innerText(), /24 Mbps/);
  assert.match(await el('#result-relay').innerText(), /Peer Relay → DERP/);
  await el('#close-speed').click();
  // Simulate two snapshots, fast redraw, counter reset, a long gap and a new process.
  const rates = await page.evaluate(() => {
    const point = (tx, rx, now, csrf='a') => {
      const sample={id:'synthetic',enabled:true,target:'100.80.0.21',port:22000,tx,rx};
      const state={csrf,routes:[sample]};
      sampleRates(state,now);
      data.csrf=csrf;
      const stats=samples.get('synthetic');
      return [rateText(stats.up),rateText(stats.down)];
    };
    return [point(0,0,1),point(3e6,6e6,3001),point(4e6,8e6,3002),point(0,0,6001),point(0,0,20000),point(1e5,2e5,23000,'b')];
  });
  assert.deepEqual(rates,[['–','–'],['8','16'],['8','16'],['–','–'],['–','–'],['–','–']]);
  assert.deepEqual(failures, []);
  console.log('Demo UI passed: path decisions, details, filters, create, copy, probe, edit, mobile, delete');
}

(async () => {
  const browser = await chromium.launch({
    ...(process.env.CHROME_BIN ? {executablePath: process.env.CHROME_BIN} : {channel: 'chrome'}),
    headless: true, timeout: 90000, args: ['--disable-background-networking'],
  });
  try { await test(browser); } finally { await browser.close(); }
})().catch(error => {
  console.error(error);
  process.exitCode = 1;
});
