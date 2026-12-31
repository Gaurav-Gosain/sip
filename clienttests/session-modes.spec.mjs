import { test, expect } from '@playwright/test';

// Both paths use real sockets. Replace the new shell's greeting so its own
// bracketed paste setting cannot hide a leaked mode. Sip always creates a
// fresh PTY, so emulate a resuming server by changing the handshake flag.
async function drop(page, owner, mode = 'fresh') {
  await owner.evaluate(mode => {
    const original = WebSocket.prototype;
    const send = original.send;
    original.send = function (bytes) {
      if (bytes[0] !== 0x33) return send.call(this, bytes);
      original.send = send;
      this.close();
    };
    self.sentKeys = '';
    self.WebSocket = class extends WebSocket {
      send(bytes) {
        if (bytes[0] === 0x30) self.sentKeys += new TextDecoder().decode(bytes.subarray(1));
        return super.send(bytes);
      }
      constructor(...args) {
        super(...args);
        this.addEventListener('message', ev => {
          const type = new Uint8Array(ev.data)[0];
          if (mode === 'silent' || (type === 0x36 && mode === 'legacy')) {
            ev.stopImmediatePropagation();
            return;
          }
          if (type === 0x31) {
            const data = new TextEncoder().encode('1\x1b[?1h\x1b]2;next-session\x07');
            Object.defineProperty(ev, 'data', { value: data.buffer });
          }
          if (mode !== 'resumed' || type !== 0x36) return;
          const options = JSON.parse(new TextDecoder().decode(ev.data.slice(1)));
          const data = new TextEncoder().encode('6' + JSON.stringify({ ...options, resumed: true }));
          Object.defineProperty(ev, 'data', { value: data.buffer });
        });
      }
    };
  }, mode);
  await page.evaluate(() => window.sipTerm.connection.sendMessage(0x33));
  await page.waitForFunction(() => !window.sipTerm.connected);
  if (mode !== 'silent') await expect(page).toHaveTitle('next-session');
}

async function boot(page, renderer) {
  await page.addInitScript(() => localStorage.setItem('sip-web-settings', JSON.stringify({ transport: 'websocket' })));
  if (renderer === 'engine-canvas2d') {
    await page.addInitScript(() => {
      const post = Worker.prototype.postMessage;
      Worker.prototype.postMessage = function (msg, ...args) {
        if (msg.type === 'init') msg.debugNoWebGL2 = true;
        return post.call(this, msg, ...args);
      };
    });
  }
  await page.goto('/?renderer=' + (renderer.startsWith('engine') ? 'engine' : renderer));
  await page.waitForFunction(() => window.sipTerm?.connected);
  const actual = await page.evaluate(() => window.sipTerm.webterm.renderer);
  if (renderer === 'engine') expect(actual).toMatch(/^engine/);
  else if (renderer !== 'auto') expect(actual).toBe(renderer);
  await page.evaluate(() => window.sipTerm.sendInput(
    "printf '\\033[?1049h\\033[?1003h\\033[?1006h\\033[?1004h\\033[?2004h\\033[>1u\\033[?7l\\033]2;old-modes\\007'\r"));
  await expect(page).toHaveTitle('old-modes');
  return renderer.startsWith('engine') ? page.workers().find(w => w.url().endsWith('/net-worker.js')) : page;
}

async function reports(page) {
  await page.evaluate(() => {
    const client = window.sipTerm;
    window.sent = '';
    client.connection.send = bytes => { window.sent += new TextDecoder().decode(bytes); };
    client.webterm.blur();
    client.webterm.focus();
    client.webterm.paste('probe');
  });
  await page.mouse.move(70, 60);
  await page.keyboard.press('Escape');
  await page.keyboard.press('ArrowUp');
  return page.evaluate(async () => {
    const wt = window.sipTerm.webterm;
    if (wt.isEngine) await wt.term.flush();
    else await wt.flush();
    return window.sent;
  });
}

for (const renderer of ['auto', 'webgl', 'canvas', 'dom', 'vtgl', 'engine', 'engine-canvas2d']) {
  test(`${renderer} clears modes for a new shell`, async ({ page }) => {
    const socketOwner = await boot(page, renderer);
    const before = await reports(page);
    expect(before).toContain('\x1b[200~probe\x1b[201~');
    expect(before).toContain('\x1b[27u');
    expect(before).toContain('\x1b[<35;');
    await drop(page, socketOwner);
    await page.mouse.move(10, 10);
    expect(await reports(page)).toBe('probe\x1b\x1bOA');
    if (!renderer.startsWith('engine')) {
      expect(await page.evaluate(() => window.sipTerm.term.buffer.active.type)).toBe('normal');
    }
  });
}

for (const renderer of ['canvas', 'engine']) {
  test(`${renderer} keeps modes when the server resumes the session`, async ({ page }) => {
    const socketOwner = await boot(page, renderer);
    await drop(page, socketOwner, 'resumed');
    const after = await reports(page);
    expect(after).toContain('\x1b[200~probe\x1b[201~');
    expect(after).toContain('\x1b[27u');
    expect(after).toContain('\x1b[<35;');
  });
}

test('the client sends resizes and blocks input while it waits for options', async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem('sip-web-settings', JSON.stringify({ transport: 'websocket' }));
    window.WebSocket = class extends WebSocket {
      constructor(...args) {
        super(...args);
        this.addEventListener('message', ev => {
          if (new Uint8Array(ev.data)[0] !== 0x36) return;
          const client = window.sipTerm;
          const transport = client.connection.inner;
          const send = transport.send;
          window.pendingFrames = [];
          transport.send = bytes => window.pendingFrames.push(new TextDecoder().decode(bytes));
          client.sendInput('x');
          client.term.resize(50, 20);
          transport.send = send;
        });
      }
    };
  });
  await page.goto('/?renderer=canvas');
  await page.waitForFunction(() => window.sipTerm?.connected && window.pendingFrames);
  const frames = await page.evaluate(() => window.pendingFrames);
  expect(frames.map(f => f[0])).toEqual(['2']);
  expect(JSON.parse(frames[0].slice(1))).toMatchObject({ cols: 50, rows: 20 });
});

for (const renderer of ['canvas', 'engine']) {
  for (const mode of ['legacy', 'silent']) {
    test(`${renderer} accepts keys from a ${mode} server without options`, async ({ page }) => {
      const owner = await boot(page, renderer);
      await drop(page, owner, mode);
      await expect.poll(() => page.evaluate(() => window.sipTerm.connected), { timeout: 7000 }).toBe(true);
      expect(await page.evaluate(() => document.getElementById('status-text').textContent)).toContain('without session options');
      await page.keyboard.press('x');
      await expect.poll(() => owner.evaluate(() => self.sentKeys)).toBe('x');
      await page.mouse.move(10, 10);
      expect(await reports(page)).toBe(mode === 'silent' ? 'probe\x1b\x1b[A' : 'probe\x1b\x1bOA');
      await page.evaluate(() => window.sipTerm.handleMessage(new TextEncoder().encode('6{"readOnly":true}')));
      expect(await page.evaluate(() => window.sipTerm.readOnly)).toBe(true);
    });
  }
}
