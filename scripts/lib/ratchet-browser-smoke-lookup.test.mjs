// browser-smoke.mjs 找 Playwright：NODE_PATH 和 npm 全局目录也要看，找不到时提示里写出找过哪里。
// 被测脚本复制进每次运行唯一的临时仓库根里跑：那里没有 node_modules，所以结果不取决于真实仓库或机器上有没有装 Playwright，
// 证据目录也落在临时目录，不碰仓库的 .ratchet。假 npm 在 PATH 里，假 playwright 包只会抛出标记，不开浏览器、不连网络。
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { chmodSync, copyFileSync, mkdirSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { mkdtempOutsideRepo } from './ratchet-test-tmp.mjs';

const REPO = resolve(dirname(fileURLToPath(import.meta.url)), '..', '..');
const made = [];

// 临时目录不能落在仓库目录树里（TMPDIR 指进仓库时会退到系统临时目录），否则 Node 向上解析会找到仓库里真实的 playwright。
function tmp(prefix) {
  const d = mkdtempOutsideRepo(REPO, prefix);
  made.push(d);
  return d;
}

test.after(() => {
  for (const d of made) rmSync(d, { recursive: true, force: true });
});

function fakeRoot() {
  const root = tmp('ratchet-smoke-root-');
  mkdirSync(join(root, 'scripts', 'ratchet'), { recursive: true });
  mkdirSync(join(root, 'scripts', 'lib'), { recursive: true });
  copyFileSync(join(REPO, 'scripts', 'ratchet', 'browser-smoke.mjs'), join(root, 'scripts', 'ratchet', 'browser-smoke.mjs'));
  copyFileSync(join(REPO, 'scripts', 'lib', 'ratchet-browser.mjs'), join(root, 'scripts', 'lib', 'ratchet-browser.mjs'));
  const state = join(root, 'state.json');
  writeFileSync(state, JSON.stringify({ url: 'http://localhost:1/?ratchet_port=1&ratchet_token=t', sidecarPort: 1, cliToken: 'c' }));
  return { root, state };
}

function fakePlaywright(dir, tag) {
  mkdirSync(dir, { recursive: true });
  writeFileSync(join(dir, 'index.js'), `exports.chromium = { launch: async () => { throw new Error('FAKE_LAUNCH_REACHED:${tag}'); } };\n`);
}

/** npm：'' 表示 PATH 里没有 npm；否则是假 npm 的脚本正文。 */
function fakeBin(npmBody) {
  const bin = tmp('ratchet-smoke-bin-');
  if (npmBody) {
    writeFileSync(join(bin, 'npm'), `#!/bin/sh\n${npmBody}\n`);
    chmodSync(join(bin, 'npm'), 0o755);
  }
  return bin;
}

function run(f, { bin, nodePath }) {
  const env = { PATH: bin, HOME: tmpdir() };
  if (nodePath) env.NODE_PATH = nodePath;
  const t0 = Date.now();
  const r = spawnSync(process.execPath, [join(f.root, 'scripts', 'ratchet', 'browser-smoke.mjs'), '--task', 'T-9991', '--state', f.state], {
    cwd: f.root,
    env,
    encoding: 'utf8',
  });
  return { ...r, ms: Date.now() - t0 };
}

test('Playwright 只装在 npm 全局目录：能找到（不用手工设 NODE_PATH）', () => {
  const f = fakeRoot();
  const g = join(tmp('ratchet-global-'), 'node_modules');
  fakePlaywright(join(g, 'playwright'), 'npm-global');
  const r = run(f, { bin: fakeBin(`echo "${g}"`) });
  assert.match(r.stderr, /FAKE_LAUNCH_REACHED:npm-global/, r.stderr);
});

test('NODE_PATH 指向 /deps、Playwright 装在 /deps/node_modules/playwright：能找到', () => {
  const f = fakeRoot();
  const deps = tmp('ratchet-deps-');
  fakePlaywright(join(deps, 'node_modules', 'playwright'), 'nested');
  const r = run(f, { bin: fakeBin('exit 1'), nodePath: deps });
  assert.match(r.stderr, /FAKE_LAUNCH_REACHED:nested/, r.stderr);
});

test('NODE_PATH 指向的目录里直接有 playwright：能找到', () => {
  const f = fakeRoot();
  const nm = join(tmp('ratchet-deps-'), 'node_modules');
  fakePlaywright(join(nm, 'playwright'), 'direct');
  const r = run(f, { bin: fakeBin('exit 1'), nodePath: nm });
  assert.match(r.stderr, /FAKE_LAUNCH_REACHED:direct/, r.stderr);
});

test('布局：NODE_PATH 是相对路径（./tools），包在 tools/node_modules/playwright', () => {
  const f = fakeRoot();
  fakePlaywright(join(f.root, 'tools', 'node_modules', 'playwright'), 'relative');
  const r = run(f, { bin: fakeBin('exit 1'), nodePath: './tools' });
  assert.match(r.stderr, /FAKE_LAUNCH_REACHED:relative/, r.stderr);
});

test('布局：NODE_PATH 指向工作区子目录，包被提升到工作区根的 node_modules，从工作区外运行', () => {
  const f = fakeRoot();
  const ws = tmp('ratchet-ws-');
  mkdirSync(join(ws, 'packages', 'qa'), { recursive: true });
  fakePlaywright(join(ws, 'node_modules', 'playwright'), 'hoisted');
  const r = run(f, { bin: fakeBin('exit 1'), nodePath: join(ws, 'packages', 'qa') });
  assert.match(r.stderr, /FAKE_LAUNCH_REACHED:hoisted/, r.stderr);
});

test('顺序：当前目录的包优先于 NODE_PATH 里的包（base 的第一顺位不变）', () => {
  const f = fakeRoot();
  fakePlaywright(join(f.root, 'node_modules', 'playwright'), 'cwd');
  const nm = join(tmp('ratchet-deps-'), 'node_modules');
  fakePlaywright(join(nm, 'playwright'), 'np');
  const r = run(f, { bin: fakeBin('exit 1'), nodePath: nm });
  assert.match(r.stderr, /FAKE_LAUNCH_REACHED:cwd/, r.stderr);
});

test('顺序：NODE_PATH 里的包优先于 npm root -g 的包（base 能找到的，找到的是同一个包）', () => {
  const f = fakeRoot();
  const nm = join(tmp('ratchet-deps-'), 'node_modules');
  fakePlaywright(join(nm, 'playwright'), 'np');
  const g = join(tmp('ratchet-global-'), 'node_modules');
  fakePlaywright(join(g, 'playwright'), 'npm-global');
  const r = run(f, { bin: fakeBin(`echo "${g}"`), nodePath: nm });
  assert.match(r.stderr, /FAKE_LAUNCH_REACHED:np/, r.stderr);
});

test('顺序：NODE_PATH 子目录自己有包时，比提升到上层的包优先（最近的优先，和 base 一致）', () => {
  const f = fakeRoot();
  const ws = tmp('ratchet-ws-');
  fakePlaywright(join(ws, 'packages', 'qa', 'node_modules', 'playwright'), 'nearest');
  fakePlaywright(join(ws, 'node_modules', 'playwright'), 'hoisted');
  const r = run(f, { bin: fakeBin('exit 1'), nodePath: join(ws, 'packages', 'qa') });
  assert.match(r.stderr, /FAKE_LAUNCH_REACHED:nearest/, r.stderr);
});

test('仓库本地和全局都有：仓库本地优先（base 的解析仍是第一顺位）', () => {
  const f = fakeRoot();
  fakePlaywright(join(f.root, 'node_modules', 'playwright'), 'local');
  const nm = join(tmp('ratchet-deps-'), 'node_modules');
  fakePlaywright(join(nm, 'playwright'), 'global');
  const r = run(f, { bin: fakeBin('exit 1'), nodePath: nm });
  assert.match(r.stderr, /FAKE_LAUNCH_REACHED:local/, r.stderr);
});

test('哪里都找不到：提示写出找过的全局目录和安装命令', () => {
  const f = fakeRoot();
  const g = join(tmp('ratchet-global-'), 'node_modules');
  mkdirSync(g, { recursive: true });
  const r = run(f, { bin: fakeBin(`echo "${g}"`) });
  assert.notEqual(r.status, 0);
  assert.match(r.stderr, /找不到 playwright/);
  assert.ok(r.stderr.includes(g), r.stderr);
  assert.match(r.stderr, /npm i -g playwright/);
});

test('没有收集到任何全局目录（没有 NODE_PATH、npm 不可用）：提示说明这一点，并给安装命令', () => {
  const f = fakeRoot();
  const r = run(f, { bin: fakeBin('') });
  assert.notEqual(r.status, 0);
  assert.match(r.stderr, /找不到 playwright/);
  assert.match(r.stderr, /没有可查的全局目录/);
  assert.match(r.stderr, /npm i -g playwright/);
});

test('npm root -g 卡住：超时后跳过这一来源，不会一直等', () => {
  const f = fakeRoot();
  const r = run(f, { bin: fakeBin('exec /bin/sleep 9') });
  assert.notEqual(r.status, 0);
  assert.match(r.stderr, /找不到 playwright/);
  assert.ok(r.ms < 7000, `等了 ${r.ms} 毫秒`);
});
