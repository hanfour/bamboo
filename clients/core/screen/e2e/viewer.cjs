// SPDX-License-Identifier: Apache-2.0
//
// End-to-end check of the browser viewer against a real X server.
//
//   go build -o /tmp/bamboo ./clients/cli/cmd/bamboo
//   node clients/core/screen/e2e/viewer.cjs /tmp/bamboo
//
// Needs: Xvfb, xterm, xdotool, xclip, and Playwright with Chromium.
// It starts its own X server and its own `bamboo screen serve` on
// loopback ports, drives the viewer in a headless browser, and compares
// what the canvas shows with what `bamboo screen capture` reads from the
// same server. It exits non-zero on the first failed check.

'use strict';

const { chromium } = require('playwright');
const { spawn, execFileSync } = require('child_process');
const fs = require('fs');
const os = require('os');
const path = require('path');

const bamboo = path.resolve(process.argv[2] || 'bamboo');
const display = ':' + (process.env.E2E_DISPLAY || '87');
const base = Number(process.env.E2E_PORT || 54180);
const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'bamboo-screens-e2e-'));
const env = { ...process.env, DISPLAY: display };
const children = [];
let failed = 0;

function start(cmd, args, opts = {}) {
  const log = fs.openSync(path.join(tmp, path.basename(cmd) + '-' + children.length + '.log'), 'w');
  const child = spawn(cmd, args, { env, stdio: ['ignore', log, log], ...opts });
  children.push(child);
  return child;
}
const x = (cmd, ...args) => execFileSync(cmd, args, { env, stdio: ['ignore', 'pipe', 'ignore'] }).toString();
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

function check(name, ok, detail = '') {
  console.log(`${ok ? 'ok  ' : 'FAIL'} ${name}${detail ? ' — ' + detail : ''}`);
  if (!ok) failed++;
}

async function until(what, fn, ms = 10000) {
  const end = Date.now() + ms;
  for (;;) {
    const v = await fn();
    if (v) return v;
    if (Date.now() > end) throw new Error('timed out waiting for ' + what);
    await sleep(100);
  }
}

// differing returns how many pixels of the canvas differ from what the
// Go client captures from the same server at this moment.
async function differing(page, port, passFile) {
  const out = path.join(tmp, 'truth.png');
  const args = ['screen', 'capture', '127.0.0.1:' + port, '-o', out];
  if (passFile) args.push('--password-file', passFile);
  execFileSync(bamboo, args, { stdio: 'ignore' });
  const png = fs.readFileSync(out).toString('base64');
  return page.evaluate(async (b64) => {
    const bytes = Uint8Array.from(atob(b64), (c) => c.charCodeAt(0));
    const bmp = await createImageBitmap(new Blob([bytes], { type: 'image/png' }));
    const canvas = document.getElementById('screen');
    if (bmp.width !== canvas.width || bmp.height !== canvas.height) return -1;
    const off = new OffscreenCanvas(bmp.width, bmp.height);
    const octx = off.getContext('2d');
    octx.drawImage(bmp, 0, 0);
    const a = octx.getImageData(0, 0, bmp.width, bmp.height).data;
    const b = canvas.getContext('2d').getImageData(0, 0, bmp.width, bmp.height).data;
    let n = 0;
    for (let i = 0; i < a.length; i += 4) {
      if (a[i] !== b[i] || a[i + 1] !== b[i + 1] || a[i + 2] !== b[i + 2]) n++;
    }
    return n;
  }, png);
}

async function exact(page, port, what, passFile) {
  let n = -2;
  try {
    await until(what, async () => (n = await differing(page, port, passFile)) === 0, 8000);
  } catch { /* reported below */ }
  check(what, n === 0, n === 0 ? '' : `${n} pixels differ`);
}

async function main() {
  const files = path.join(tmp, 'received');
  fs.mkdirSync(files);
  start('Xvfb', [display, '-screen', '0', '1024x768x24', '-nolisten', 'tcp']);
  await until('the X server', () => { try { x('xdotool', 'getmouselocation'); return true; } catch { return false; } });
  x('xsetroot', '-solid', '#224466');
  start('xterm', ['-geometry', '80x24+60+60', '-e', 'sh']);
  const win = await until('the terminal', () => { try { return x('xdotool', 'search', '--onlyvisible', '--class', 'xterm').trim().split('\n')[0]; } catch { return ''; } });

  const [rfbOpen, webOpen, rfbPass, webPass] = [base, base + 1, base + 2, base + 3];
  start(bamboo, ['screen', 'serve', '--display', display, '--listen', '127.0.0.1:' + rfbOpen, '--web', '127.0.0.1:' + webOpen, '--files', files]);
  const passFile = path.join(tmp, 'pass');
  fs.writeFileSync(passFile, 'correct horse\n', { mode: 0o600 });
  start(bamboo, ['screen', 'serve', '--display', display, '--listen', '127.0.0.1:' + rfbPass, '--web', '127.0.0.1:' + webPass, '--password-file', passFile, '--files', 'off']);
  for (const port of [webOpen, webPass]) {
    await until('the viewer on port ' + port, async () => { try { return (await fetch(`http://127.0.0.1:${port}/api/info`)).ok; } catch { return false; } });
  }

  // Without a UTF-8 locale Chromium cannot name a downloaded file
  // that has non-ASCII characters and calls it "download".
  const browser = await chromium.launch({ env: { ...process.env, LC_ALL: process.env.LC_ALL || 'C.UTF-8' } });
  const ctx = await browser.newContext({ viewport: { width: 1400, height: 900 }, deviceScaleFactor: 1, permissions: ['clipboard-read', 'clipboard-write'] });
  const page = await ctx.newPage();
  const errors = [];
  page.on('pageerror', (e) => errors.push(e.message));

  // --- picture -----------------------------------------------------
  await page.goto(`http://127.0.0.1:${webOpen}/`);
  await page.waitForFunction(() => window.__screens && window.__screens.connected, null, { timeout: 10000 });
  const state = (name) => page.evaluate((n) => document.documentElement.dataset[n], name);
  check('the page says the session is live', (await state('session')) === 'live');
  await page.click('#bar-view'); await page.click('#view-quality [data-q=lossless]'); await page.click('#bar-view');
  await exact(page, rfbOpen, 'first picture equals the screen');

  // --- pointer and keyboard ----------------------------------------
  const at = (rx, ry) => page.evaluate(([rx, ry]) => {
    const v = window.__screens.view;
    const r = document.getElementById('stage').getBoundingClientRect();
    return [r.left + v.tx + rx * v.scale, r.top + v.ty + ry * v.scale];
  }, [rx, ry]);
  const [px, py] = await at(300, 200);
  await page.mouse.click(px, py);
  await sleep(200);
  const loc = x('xdotool', 'getmouselocation');
  check('pointer lands where it was clicked', /x:300 y:200/.test(loc), loc.trim());

  const typed = path.join(tmp, 'typed.txt');
  await page.keyboard.type(`echo 'Hello_World-123 ~|{}' > ${typed}`);
  await page.keyboard.press('Enter');
  const text = await until('typed text', () => fs.existsSync(typed) && fs.readFileSync(typed, 'utf8').trim());
  check('typing arrives unchanged', text === 'Hello_World-123 ~|{}', text);

  // --- scrolling is sent as copies ---------------------------------
  await page.evaluate(() => {
    window.__copies = 0;
    const draw = window.__screens.rfb.draw.bind(window.__screens.rfb);
    window.__screens.rfb.draw = (ops) => { for (const o of ops) if (o.copy) window.__copies++; return draw(ops); };
  });
  await page.keyboard.type('for i in $(seq 120); do echo "line $i $((i*7919)) some text here"; sleep 0.02; done');
  await page.keyboard.press('Enter');
  await sleep(4500);
  const scrollCopies = await page.evaluate(() => window.__copies);
  check('scrolled lines arrive as copies', scrollCopies >= 60, `${scrollCopies} copies for 120 lines`);
  await exact(page, rfbOpen, 'picture after scrolling equals the screen');

  // --- a dragged window is sent as a copy --------------------------
  await page.evaluate(() => { window.__copies = 0; });
  for (const [wx, wy] of [[140, 110], [90, 200], [260, 150]]) {
    x('xdotool', 'windowmove', '--sync', win, String(wx), String(wy));
    await sleep(500);
  }
  const moveCopies = await page.evaluate(() => window.__copies);
  check('window moves arrive as copies', moveCopies >= 2, `${moveCopies} copies for 3 moves`);
  await exact(page, rfbOpen, 'picture after moving a window equals the screen');

  // --- clipboard ---------------------------------------------------
  const clip = spawn('xclip', ['-selection', 'clipboard', '-i'], { env, stdio: ['pipe', 'ignore', 'ignore'] });
  clip.stdin.end('from-device-漢');
  children.push(clip);
  const got = await until('the device clipboard in the browser', async () => {
    const t = await page.evaluate(() => navigator.clipboard.readText().catch(() => ''));
    return t === 'from-device-漢' && t;
  }).catch(() => '');
  check('device clipboard reaches the browser', got === 'from-device-漢');
  await page.evaluate(() => navigator.clipboard.writeText('to-device-€'));
  await page.evaluate(() => window.__screens.pullLocal());
  const back = await until('the browser clipboard on the device', () => {
    try { return x('timeout', '3', 'xclip', '-selection', 'clipboard', '-o') === 'to-device-€'; } catch { return false; }
  }).catch(() => false);
  check('browser clipboard reaches the device', back === true);

  // --- files -------------------------------------------------------
  const body = Buffer.alloc(3 * 1024 * 1024);
  for (let i = 0; i < body.length; i++) body[i] = (i * 31) & 0xff;
  await page.setInputFiles('#file-input', [{ name: 'up 檔案.bin', mimeType: 'application/octet-stream', buffer: body }]);
  const landed = path.join(files, 'up 檔案.bin');
  const same = await until('the sent file', () => fs.existsSync(landed) && fs.statSync(landed).size === body.length && fs.readFileSync(landed).equals(body)).catch(() => false);
  check('a sent file arrives identical', same === true, same === true ? '' : await page.textContent('#toast'));

  // --- files back from the device -----------------------------------
  fs.writeFileSync(path.join(files, 'from device 報告.txt'), 'made on the device');
  fs.symlinkSync('/etc/hostname', path.join(files, 'link.txt'));
  await page.click('#bar-file');
  await page.waitForSelector('#files-list button', { timeout: 5000 }).catch(() => {});
  const names = await page.$$eval('#files-list .name', (els) => els.map((e) => e.textContent));
  check('the files panel lists the folder, without links', names.includes('from device 報告.txt') && names.includes('up 檔案.bin') && !names.includes('link.txt'), names.join(', '));
  const [download] = await Promise.all([
    page.waitForEvent('download', { timeout: 10000 }).catch(() => null),
    page.click('#files-list button:has-text("from device")'),
  ]);
  let fetched = '';
  if (download) {
    const to = path.join(tmp, 'fetched.txt');
    await download.saveAs(to);
    fetched = fs.readFileSync(to, 'utf8');
  }
  check('a file is downloaded from the device', fetched === 'made on the device' && download.suggestedFilename() === 'from device 報告.txt', download ? download.suggestedFilename() : 'no download');
  await page.click('#bar-file');

  // --- password ----------------------------------------------------
  await page.goto(`http://127.0.0.1:${webPass}/`);
  await page.waitForSelector('#login:not([hidden])', { timeout: 10000 });
  await page.fill('#login-pass', 'wrong');
  await page.press('#login-pass', 'Enter');
  await sleep(1200);
  check('a wrong password is refused', !(await page.evaluate(() => window.__screens.connected)));
  check('the page says it waits for a password', (await state('session')) === 'login');
  await page.waitForSelector('#login:not([hidden])', { timeout: 10000 });
  await page.fill('#login-pass', 'correct horse');
  await page.press('#login-pass', 'Enter');
  await page.waitForFunction(() => window.__screens.connected, null, { timeout: 10000 }).catch(() => {});
  check('the right password is accepted', await page.evaluate(() => window.__screens.connected));
  await page.click('#bar-view'); await page.click('#view-quality [data-q=lossless]'); await page.click('#bar-view');
  await exact(page, rfbPass, 'picture behind the password equals the screen', passFile);
  check('the file button is hidden when files are off', !(await page.isVisible('#bar-file')));

  check('no script errors in the page', errors.length === 0, errors.join('; '));
  await browser.close();
}

main()
  .catch((e) => { console.error('FAIL', e.message); failed++; })
  .finally(() => {
    for (const c of children) { try { c.kill('SIGKILL'); } catch { /* gone */ } }
    if (failed) {
      console.error(`${failed} check(s) failed; logs are in ${tmp}`);
      process.exit(1);
    }
    fs.rmSync(tmp, { recursive: true, force: true });
    console.log('all checks passed');
  });
