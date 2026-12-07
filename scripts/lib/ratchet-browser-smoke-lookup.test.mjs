// browser-smoke.mjs 找 Playwright：全局安装路径（npm root -g）也要看，找不到时提示里写出找过哪里。
// 用假的 npm（PATH 里只放它）和假的 playwright 包，不启动浏览器、不连网络。
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { chmodSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '..', '..');
const SMOKE = join(ROOT, 'scripts', 'ratchet', 'browser-smoke.mjs');
const TASK = 'T-9991';

function setup(globalRoot, withFakePlaywright) {
  const dir = mkdtempSync(join(tmpdir(), 'ratchet-smoke-lookup-'));
  const bin = join(dir, 'bin');
  mkdirSync(bin);
  writeFileSync(join(bin, 'npm'), `#!/bin/sh\necho "${globalRoot}"\n`);
  chmodSync(join(bin, 'npm'), 0o755);
  mkdirSync(globalRoot, { recursive: true });
  if (withFakePlaywright) {
    mkdirSync(join(globalRoot, 'playwright'));
    writeFileSync(join(globalRoot, 'playwright', 'index.js'), "exports.chromium = { launch: async () => { throw new Error('FAKE_LAUNCH_REACHED'); } };\n");
  }
  const state = join(dir, 'state.json');
  writeFileSync(state, JSON.stringify({ url: 'http://localhost:1/?ratchet_port=1&ratchet_token=t', sidecarPort: 1, cliToken: 'c' }));
  return { dir, bin, state };
}

function run({ bin, state }) {
  return spawnSync(process.execPath, [SMOKE, '--task', TASK, '--state', state], {
    env: { PATH: bin, HOME: tmpdir() },
    encoding: 'utf8',
  });
}

function cleanup(dir) {
  rmSync(dir, { recursive: true, force: true });
  rmSync(join(ROOT, '.ratchet', 'evidence', TASK), { recursive: true, force: true });
}

test('Playwright 只装在 npm 全局目录：能找到（不用手工设 NODE_PATH）', () => {
  const s = setup(join(mkdtempSync(join(tmpdir(), 'ratchet-global-')), 'node_modules'), true);
  try {
    const r = run(s);
    assert.match(r.stderr, /FAKE_LAUNCH_REACHED/, r.stderr);
  } finally {
    cleanup(s.dir);
  }
});

test('哪里都找不到：提示写出找过的全局目录和安装命令', () => {
  const g = join(mkdtempSync(join(tmpdir(), 'ratchet-global-')), 'node_modules');
  const s = setup(g, false);
  try {
    const r = run(s);
    assert.notEqual(r.status, 0);
    assert.match(r.stderr, /找不到 playwright/);
    assert.ok(r.stderr.includes(g), r.stderr);
    assert.match(r.stderr, /npm i -g playwright/);
  } finally {
    cleanup(s.dir);
  }
});
