import { test, expect } from '@playwright/test';

for (const dpr of [1, 2.625]) {
  test.describe(`engine at DPR ${dpr}`, () => {
    test.use({ deviceScaleFactor: dpr, viewport: { width: 344, height: 882 } });

    test('the grid, cell and resize report CSS pixels', async ({ page }) => {
      await page.goto('/?renderer=engine&mobile=0');
      await page.waitForFunction(() => window.sipTerm?.connected);
      expect(await page.evaluate(() => window.sipTerm.webterm.isEngine)).toBe(true);
      await page.evaluate(() => {
        const client = window.sipTerm;
        window.framesSent = [];
        client.connection.inner.send = bytes => window.framesSent.push(new TextDecoder().decode(bytes));
      });

      for (const width of [385, 344]) {
        await page.evaluate(() => { window.framesSent.length = 0; });
        await page.setViewportSize({ width, height: 882 });
        await page.waitForFunction(() => window.framesSent.some(f => f.startsWith('2')));
        const { resize, grid, cell, input } = await page.evaluate(async () => {
          const t = window.sipTerm.webterm.term;
          const rect = t.canvas.getBoundingClientRect();
          const resize = JSON.parse(window.framesSent.findLast(f => f.startsWith('2')).slice(1));
          const grid = [Math.round(rect.height), Math.round(rect.width)];
          const cell = [Math.round(rect.height / t.rows), Math.round(rect.width / t.cols)];
          await t.write('\x1b[1');
          await t.write('4t\x1b[16t\x1b[18t');
          await t.flush();
          const input = window.framesSent.filter(f => f.startsWith('0')).map(f => f.slice(1)).join('');
          return { resize, grid, cell, input };
        });
        expect([resize.heightPx, resize.widthPx]).toEqual(grid);
        expect(input).toBe(`\x1b[4;${grid.join(';')}t\x1b[6;${cell.join(';')}t\x1b[8;${resize.rows};${resize.cols}t`);
      }

      const raw = await page.evaluate(async () => {
        const t = window.sipTerm.webterm.term;
        const data = `\x1b[6;${t.ch};${t.cw}t`;
        window.framesSent.length = 0;
        t.textarea.dispatchEvent(new InputEvent('input', { data }));
        await t.flush();
        return { data, frames: window.framesSent };
      });
      expect(raw.frames).toEqual(['0' + raw.data]);
    });
  });
}

for (const dpr of [2, 2.625]) {
  test.describe(`in-band resize at DPR ${dpr}`, () => {
    test.use({ deviceScaleFactor: dpr, viewport: { width: 344, height: 882 } });

    for (const renderer of ['engine', 'canvas']) {
      test(`${renderer} reports its support for mode 2048 and uses CSS pixels`, async ({ page }) => {
        await page.goto('/?mobile=0&renderer=' + renderer);
        await page.waitForFunction(() => window.sipTerm?.connected);
        const engine = renderer === 'engine';
        const first = await page.evaluate(async () => {
          const client = window.sipTerm;
          const wt = client.webterm;
          window.wire = [];
          client.connection.inner.send = b => wire.push(new TextDecoder().decode(b));
          window.measure = async request => {
            if (request) wt.write(request);
            if (wt.isEngine) await wt.term.flush();
            else await wt.flush();
            const { height, width } = wt.pixelSize;
            const grid = `${wt.rows};${wt.cols};${height};${width}`;
            const replies = wire.splice(0).filter(f => f[0] === '0').map(f => f.slice(1)).join('');
            return { renderer: wt.renderer, grid, area: `${height};${width}`, replies };
          };
          return measure('\x1b[?2048h\x1b[14t\x1b[?2048$p');
        });
        expect(first.renderer).toBe(renderer);
        const report = grid => engine ? `\x1b[48;${grid}t` : '';
        expect.soft(first.replies).toBe(report(first.grid) + `\x1b[4;${first.area}t\x1b[?2048;${engine ? 1 : 0}$y`);

        await page.setViewportSize({ width: 412, height: 812 });
        await page.waitForFunction(() => wire.some(f => f[0] === '2'));
        const next = await page.evaluate(() => measure());
        expect(next.grid).not.toBe(first.grid);
        expect.soft(next.replies).toBe(report(next.grid));
        const query = await page.evaluate(() => measure('\x1b[14t\x1b[?2048l'));
        expect.soft(query.replies).toBe(`\x1b[4;${next.area}t`);

        await page.setViewportSize({ width: 344, height: 882 });
        await page.waitForFunction(() => wire.some(f => f[0] === '2'));
        expect((await page.evaluate(() => measure())).replies).toBe('');
      });
    }
  });
}
