// The connection: webterm's transports, fallback and reconnect, driven by
// sip's client against a running sip server.
//
// The connection code moved out of terminal.js and into webterm. These checks
// stay here because the policy is still sip's: how many times to retry, what
// the status line says, and that a session the server ended does not come
// back on its own.
//
// Every test declares its transport and fails on the other one, for the reason
// keyboard.spec.mjs gives: a silent fallback turns a WebTransport test into a
// second WebSocket test. Firefox is the only engine that reaches WebTransport
// against a loopback server.

import { test, expect } from '@playwright/test';

const TRANSPORT_SUPPORT = {
  chromium: { websocket: true, webtransport: false },
  firefox: { websocket: true, webtransport: true },
};

function pinTransport(page, transport, renderer = 'canvas') {
  return page.addInitScript(([t, r]) => {
    localStorage.setItem('sip-web-settings', JSON.stringify({
      transport: t, fontSize: 14, copyOnSelect: false, cursorBlink: false, renderer: r,
    }));
  }, [transport, renderer]);
}

/**
 * Count the page's connect events, and keep every WebTransport session the
 * page opens, so a test can close one from the browser side.
 */
function instrument(page) {
  return page.addInitScript(() => {
    window.__connects = [];
    window.__sessions = [];
    const Real = window.WebTransport;
    if (Real) {
      window.WebTransport = function (...args) {
        const wt = new Real(...args);
        window.__sessions.push(wt);
        return wt;
      };
      window.WebTransport.prototype = Real.prototype;
    }
    const hook = () => {
      if (!window.sip) return setTimeout(hook, 0);
      window.sip.on('connect', (d) => window.__connects.push(d.transport));
    };
    hook();
  });
}

function liveTransport(page) {
  return page.evaluate(() => {
    const conn = window.sipTerm.connection;
    if (!conn) return 'unknown';
    if (conn.useWebTransport && conn.wtWriter) return 'webtransport';
    if (conn.ws) return 'websocket';
    return 'unknown';
  });
}

async function boot(page, transport) {
  await pinTransport(page, transport);
  await instrument(page);
  await page.goto('/');
  await page.waitForFunction(() => window.sipTerm?.connected, null, { timeout: 30_000 });
  const live = await liveTransport(page);
  expect(live, `asked for ${transport} but got ${live}`).toBe(transport);
}

for (const transport of ['websocket', 'webtransport']) {
  test.describe(`over ${transport}`, () => {
    test.beforeEach(({}, testInfo) => {
      test.skip(
        !TRANSPORT_SUPPORT[testInfo.project.name]?.[transport],
        `${testInfo.project.name} cannot reach ${transport} against a loopback server`,
      );
    });

    test('the standalone transport receives options before output', async ({ page }) => {
      await boot(page, transport);
      const first = await page.evaluate(async kind => {
        const { openTransport } = await import('/static/engine/transport.js');
        const client = window.sipTerm;
        const options = kind === 'webtransport' ? await client.connection.certOptions() : undefined;
        const url = options ? client.connection.wtUrl : client.urls.wsUrl;
        return new Promise((resolve, reject) => {
          const connection = openTransport({ kind, url, options, protocol: 'sip' }, {
            open: () => connection.resize(80, 24, 640, 432),
            options: value => { resolve(value); connection.close(); },
            output: () => { reject(new Error('Output arrived before options.')); connection.close(); },
            closed: reject,
          });
          connection.ready.catch(reject);
        });
      }, transport);
      expect(first.readOnly).toBe(false);
      expect(first.maxCols).toBeGreaterThan(0);
    });

    test('a dropped connection comes back once, as one new session', async ({ page }) => {
      await boot(page, transport);
      const first = await page.evaluate(() => window.sipTerm.connection.live());

      // Drop the connection from the browser side, the way a network drop
      // looks to the client. For WebTransport this closes the session, which
      // ends the stream read and settles `closed` at the same time: the
      // double report that used to open two replacement connections.
      await page.evaluate(() => {
        const conn = window.sipTerm.connection;
        if (conn.useWebTransport) window.__sessions.at(-1).close();
        else conn.ws.close();
      });
      await page.waitForFunction(() => window.sipTerm.connected === false, null, { timeout: 15_000 });
      await page.waitForFunction(() => window.sipTerm.connected === true, null, { timeout: 30_000 });
      // Long enough for a second, duplicate retry (1 s backoff) to show up.
      await page.waitForTimeout(3000);

      const connects = await page.evaluate(() => window.__connects.slice());
      expect(connects.length, `connect events: ${JSON.stringify(connects)}`).toBe(2);
      expect(await liveTransport(page)).toBe(transport);
      expect(await page.evaluate((f) => window.sipTerm.connection.live() !== f, first)).toBe(true);

      // Input reaches the new session.
      await page.evaluate(() => window.sipTerm.sendInput("printf 'BACK''AGAIN\\n'\r"));
      await page.waitForFunction(() => {
        const b = window.sipTerm.term.buffer.active;
        for (let i = 0; i < b.length; i++) {
          if (b.getLine(i)?.translateToString(true).includes('BACKAGAIN')) return true;
        }
        return false;
      }, null, { timeout: 10_000 });
    });

    test('a session the program ended stays ended', async ({ page }) => {
      await boot(page, transport);
      await page.evaluate(() => window.sipTerm.sendInput('exit\r'));
      await page.waitForFunction(() => window.sipTerm.connected === false, null, { timeout: 15_000 });
      await page.waitForTimeout(3000);

      expect(await page.evaluate(() => window.__connects.length)).toBe(1);
      expect(await page.locator('#status-text').textContent()).toBe('Session ended');
    });
  });
}

test.describe('the vtgl renderer', () => {
  test.beforeEach(({}, testInfo) => {
    test.skip(testInfo.project.name !== 'chromium', 'the renderer checks run on Chromium');
  });

  test('a default page never downloads the vtgl file', async ({ page }) => {
    const requested = [];
    page.on('request', (r) => requested.push(new URL(r.url()).pathname));
    await pinTransport(page, 'websocket', 'auto');
    await page.goto('/');
    await page.waitForFunction(() => window.sipTerm?.connected, null, { timeout: 30_000 });
    expect(requested).toContain('/static/webterm.js');
    expect(requested).not.toContain('/static/webterm-vtgl.js');
    expect(await page.evaluate(() => typeof window.WebTermVtgl)).toBe('undefined');
  });

  test('choosing vtgl loads its file and draws through it', async ({ page }) => {
    const requested = [];
    page.on('request', (r) => requested.push(new URL(r.url()).pathname));
    await pinTransport(page, 'websocket', 'vtgl');
    await page.goto('/');
    await page.waitForFunction(() => window.sipTerm?.connected, null, { timeout: 30_000 });
    expect(requested).toContain('/static/webterm-vtgl.js');
    expect(await page.evaluate(() => window.sipTerm.currentRenderer)).toBe('vtgl');
  });
});

// A failed first connect and a close during a connect. These run on the
// main-thread client, where the page owns the socket, so an init script can
// see every socket the page makes.
test.describe('connecting', () => {
  test.beforeEach(({}, testInfo) => {
    test.skip(testInfo.project.name !== 'chromium', 'the socket hooks need the page to own the socket');
  });

  /**
   * Keep every WebSocket the page makes. The first `fail` sockets go to a
   * port nothing listens on, so they fail to open the way a server that is
   * down does. The first socket waits `holdMs` after it opens before the
   * page hears of it, which keeps a connect in flight for that long.
   */
  function hookSockets(page, { fail = 0, holdMs = 0 } = {}) {
    return page.addInitScript(([failN, hold]) => {
      window.__sockets = [];
      let failLeft = failN;
      let holdNext = hold;
      const Real = window.WebSocket;
      class Hooked extends Real {
        constructor(url, protocols) {
          const dead = failLeft > 0;
          if (dead) failLeft--;
          super(dead ? 'ws://127.0.0.1:9/' : url, protocols);
          window.__sockets.push(this);
          if (!dead && holdNext > 0) {
            const ms = holdNext;
            holdNext = 0;
            let handler = null;
            Object.defineProperty(this, 'onopen', {
              configurable: true,
              get: () => handler,
              set: (fn) => { handler = fn; },
            });
            this.addEventListener('open', (e) => setTimeout(() => handler?.call(this, e), ms));
          }
        }
      }
      window.WebSocket = Hooked;
    }, [fail, holdMs]);
  }

  const openSockets = (page) => page.evaluate(() => window.__sockets.filter((s) => s.readyState === WebSocket.OPEN).length);

  test('a server that is down at page load is tried again, and the page says so', async ({ page }) => {
    await pinTransport(page, 'websocket');
    await instrument(page);
    await hookSockets(page, { fail: 2 });
    await page.goto('/');
    await expect(page.locator('#status-text')).toHaveText(/^Cannot connect\. Trying again in \d+s$/, { timeout: 10_000 });
    await page.waitForFunction(() => window.sipTerm?.connected, null, { timeout: 15_000 });
    expect(await page.evaluate(() => window.__sockets.length)).toBe(3);
    expect(await page.evaluate(() => window.__connects.length)).toBe(1);
    expect(await openSockets(page)).toBe(1);
  });

  test('a reconnect while the first connect is in flight leaves one socket open', async ({ page }) => {
    await pinTransport(page, 'websocket');
    await instrument(page);
    await hookSockets(page, { holdMs: 2000 });
    await page.goto('/');
    await page.waitForFunction(() => window.__sockets?.length === 1 && window.sipTerm?.connection);
    // What the settings panel's Apply does.
    await page.evaluate(() => { void window.sipTerm.reconnect(); });
    await page.waitForFunction(() => window.sipTerm.connected, null, { timeout: 15_000 });
    // Past the hold, so the first socket has opened and told the page.
    await page.waitForTimeout(3000);
    expect(await page.evaluate(() => window.__sockets.length)).toBe(2);
    expect(await openSockets(page), 'a socket from the old connect is still open').toBe(1);
    expect(await page.evaluate(() => window.__connects.length)).toBe(1);
  });
});
