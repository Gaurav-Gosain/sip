// Config.ClientTransport: a deployment's own transport module, tried before
// WebTransport and WebSocket.
//
// TRANSPORT_URL is examples/transport. Its module is a fake server in the page
// that echoes what is typed, so what comes back on the screen names the
// transport that carried it. BASE_URL configures no module and proves that a
// deployment that sets nothing loads nothing.
//
// The worker engine test is the one that matters most. The engine's network
// worker holds the socket on its own, so a module that the engine path ignores
// still loads and still looks configured, and the session goes over WebSocket
// to the shell instead. The test asserts that the input reached the module.

import { test, expect } from '@playwright/test';
import { BASE_URL, TRANSPORT_URL } from './playwright.config.mjs';

function pinSettings(page, renderer = 'canvas') {
  return page.addInitScript((r) => {
    localStorage.setItem('sip-web-settings', JSON.stringify({
      transport: 'auto', fontSize: 14, copyOnSelect: false, cursorBlink: false, renderer: r,
    }));
  }, renderer);
}

/** Count the WebSockets the page opens. */
function countSockets(page) {
  return page.addInitScript(() => {
    window.__sockets = 0;
    const Real = window.WebSocket;
    window.WebSocket = function (...args) {
      window.__sockets++;
      return new Real(...args);
    };
    window.WebSocket.prototype = Real.prototype;
    Object.assign(window.WebSocket, { CONNECTING: 0, OPEN: 1, CLOSING: 2, CLOSED: 3 });
  });
}

async function boot(page, url) {
  await page.goto(url);
  await page.waitForFunction(() => window.sipTerm?.connected, null, { timeout: 30_000 });
}

async function waitForScreen(page, marker) {
  await expect
    .poll(
      () => page.evaluate((m) => {
        const b = window.sipTerm.term.buffer.active;
        for (let i = 0; i < b.length; i++) {
          if (b.getLine(i).translateToString(true).includes(m)) return true;
        }
        return false;
      }, marker),
      { message: `${marker} never reached the screen`, timeout: 15_000 },
    )
    .toBe(true);
}

const echo = (page) => page.evaluate(() => {
  const s = window.__echoTransport;
  return s && { starts: s.starts, types: s.types.join(''), resizes: s.resizes, ctx: s.ctx, line: s.line };
});

test.describe('client transport', () => {
  test.skip(({ browserName }) => browserName !== 'chromium', 'the module is the same in every browser');

  test('the module carries the session and sip opens no socket', async ({ page }) => {
    await pinSettings(page);
    await countSockets(page);
    await boot(page, TRANSPORT_URL);

    await waitForScreen(page, 'echo transport 1');
    await page.locator('.xterm-helper-textarea').focus();
    await page.keyboard.type('hello');
    await page.keyboard.press('Enter');
    await waitForScreen(page, 'got hello');

    const s = await echo(page);
    expect(s.starts).toBe(1);
    expect(s.types).toContain('0');
    expect(s.types).toContain('2');
    const size = await page.evaluate(() => ({ cols: window.sipTerm.term.cols, rows: window.sipTerm.term.rows }));
    expect(s.resizes.at(-1)).toMatchObject(size);
    expect(s.ctx.keys).toEqual(['baseURI', 'size', 'urls']);
    expect(s.ctx.wsUrl).toMatch(/\/ws$/);
    expect(await page.evaluate(() => window.__sockets)).toBe(0);
    expect(await page.evaluate(() => window.sipTerm.currentTransport)).toBe('echo');
    expect(await page.evaluate(() => document.getElementById('status-text').textContent)).toBe('Connected (echo)');
  });

  test('a drop starts the module again', async ({ page }) => {
    await pinSettings(page);
    await boot(page, TRANSPORT_URL);
    await waitForScreen(page, 'echo transport 1');

    await page.evaluate(() => window.__echoTransport.drop());
    await waitForScreen(page, 'echo transport 2');
    await page.waitForFunction(() => window.sipTerm?.connected, null, { timeout: 15_000 });
    await page.locator('.xterm-helper-textarea').focus();
    await page.keyboard.type('again');
    await page.keyboard.press('Enter');
    await waitForScreen(page, 'got again');
    expect((await echo(page)).starts).toBe(2);
  });

  test('a module that fails to start falls back to WebSocket', async ({ page }) => {
    await pinSettings(page);
    await boot(page, TRANSPORT_URL + '/?fail');

    expect((await echo(page)).starts).toBeGreaterThanOrEqual(1);
    expect(await page.evaluate(() => window.sipTerm.currentTransport)).toMatch(/^WebSocket/);
    await page.locator('.xterm-helper-textarea').focus();
    await page.keyboard.type('echo fell-back-$((6*7))');
    await page.keyboard.press('Enter');
    await waitForScreen(page, 'fell-back-42');
  });

  test('the worker engine uses the module too', async ({ page }) => {
    await pinSettings(page, 'engine');
    await countSockets(page);
    await boot(page, TRANSPORT_URL);
    expect(await page.evaluate(() => !!window.sipTerm.webterm.isEngine), 'the engine did not open in this browser').toBe(true);

    await page.evaluate(() => window.sip.send('typed-in-engine\r'));
    await expect
      .poll(async () => (await echo(page))?.types ?? '', { message: 'the input never reached the module', timeout: 15_000 })
      .toContain('0');
    const s = await echo(page);
    expect(s.starts).toBe(1);
    expect(s.types).toContain('2');
    expect(await page.evaluate(() => window.__sockets)).toBe(0);
    expect(await page.evaluate(() => window.sipTerm.currentTransport)).toBe('echo');
  });

  test('a deployment that sets no module loads none', async ({ page }) => {
    const modules = [];
    page.on('request', (r) => { if (r.url().includes('transport')) modules.push(r.url()); });
    await pinSettings(page);
    await boot(page, BASE_URL);

    expect(await page.evaluate(() => 'clientTransport' in (window.__sipConfig || {}))).toBe(false);
    expect(await page.evaluate(() => window.sip.capabilities())).not.toContain('transport');
    expect(await page.evaluate(() => window.__echoTransport)).toBeUndefined();
    expect(modules).toEqual([]);
    expect(await page.evaluate(() => window.sipTerm.currentTransport)).toMatch(/^WebSocket/);
  });
});
