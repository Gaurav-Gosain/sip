import { test, expect } from '@playwright/test';
import { CTRLV_URL } from './playwright.config.mjs';

async function openEngine(page, program) {
  await page.goto((program ? CTRLV_URL : '') + '/?renderer=engine');
  await page.waitForFunction(() => window.sipTerm?.connected);
  expect(await page.evaluate(() => window.sipTerm.webterm.isEngine)).toBe(true);
  await page.evaluate(() => window.sipTerm.sendInput("printf '\\033[?2004h\\033]2;paste-ready\\007'; exec cat\r"));
  await expect(page).toHaveTitle('paste-ready');
  await page.evaluate(() => {
    const client = window.sipTerm;
    client.webterm.focus();
    window.sent = '';
    client.connection.send = bytes => { window.sent += new TextDecoder().decode(bytes); };
  });
}

for (const program of [false, true]) {
  test(`engine handles native paste with ctrlV=${program ? 'program' : 'paste'}`, async ({ page }) => {
    await openEngine(page, program);
    await page.evaluate(() => navigator.clipboard.writeText('clipboard-text'));
    for (const chord of ['Control+v', 'Control+Shift+V', 'Shift+Insert']) {
      await page.evaluate(() => { window.sent = ''; });
      await page.keyboard.press(chord);
      const want = program && chord === 'Control+v' ? '\x16' : '\x1b[200~clipboard-text\x1b[201~';
      await expect.poll(() => page.evaluate(() => window.sent), { message: chord }).toBe(want);
    }
  });

  test(`engine handles a missing key code with ctrlV=${program ? 'program' : 'paste'}`, async ({ page }) => {
    await openEngine(page, program);
    const result = await page.evaluate(async () => {
      const t = window.sipTerm.webterm.term;
      const press = (key, code, shiftKey = false) => {
        const opts = { key, code, shiftKey, ctrlKey: true, cancelable: true, bubbles: true };
        const allowed = t.textarea.dispatchEvent(new KeyboardEvent('keydown', opts));
        t.textarea.dispatchEvent(new KeyboardEvent('keyup', opts));
        return allowed;
      };
      const plain = press('v', '');
      const shifted = press('V', '', true);
      const nonLatin = press('м', 'KeyV', true);
      await t.flush();
      return { plain, shifted, nonLatin, sent: window.sent };
    });
    expect(result).toEqual({ plain: !program, shifted: true, nonLatin: true, sent: program ? '\x16' : '' });
  });
}

test('on a Mac, Cmd+V pastes and Ctrl+V reaches the program', async ({ page }) => {
  await page.addInitScript(() => Object.defineProperty(navigator, 'platform', { value: 'MacIntel' }));
  await openEngine(page, false);
  const allowed = await page.evaluate(async () => {
    const t = window.sipTerm.webterm.term;
    const cmd = t.textarea.dispatchEvent(new KeyboardEvent('keydown', { key: 'v', metaKey: true, cancelable: true }));
    const ctrl = t.textarea.dispatchEvent(new KeyboardEvent('keydown', { key: 'v', ctrlKey: true, cancelable: true }));
    await t.flush();
    return { cmd, ctrl, sent: window.sent };
  });
  expect(allowed).toEqual({ cmd: true, ctrl: false, sent: '\x16' });
});
