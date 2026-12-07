// verify-f1.sh 建图前的守卫：切模式这一步失败（或没产出）时必须立刻非零退出，绝不去建图。
// 在临时目录里拼一个假仓库根（复制脚本、假 miaoju），证据也落在这个临时目录，不碰仓库的 .ratchet。
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { chmodSync, copyFileSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '..', '..');
const TOKEN = 'b'.repeat(64);
const HINT = '数据目录不是 browser-mode 新建的临时目录，脚本不会改它的上游模式，请手工确认后自己切换';

/** helper：'real' 复制真实辅助脚本；'noop' 换成一个什么都不输出、退出码 0 的脚本。 */
function fakeRoot({ helper, ownDataDir, appVersion = 'ratchet-browser-mode' }) {
  const root = mkdtempSync(join(tmpdir(), 'ratchet-f1-root-'));
  for (const d of ['scripts/ratchet', 'scripts/lib', '.ratchet/state', 'bin', 'endpoint']) mkdirSync(join(root, d), { recursive: true });
  copyFileSync(join(ROOT, 'scripts/ratchet/verify-f1.sh'), join(root, 'scripts/ratchet/verify-f1.sh'));
  chmodSync(join(root, 'scripts/ratchet/verify-f1.sh'), 0o755);
  const helperPath = join(root, 'scripts/lib/ratchet-upstream-mode.mjs');
  if (helper === 'real') copyFileSync(join(ROOT, 'scripts/lib/ratchet-upstream-mode.mjs'), helperPath);
  else writeFileSync(helperPath, 'process.exit(0);\n');
  const calls = join(root, 'miaoju-calls.txt');
  writeFileSync(join(root, 'bin/miaoju'), `#!/bin/sh\necho "$@" >> "${calls}"\nexit 0\n`);
  chmodSync(join(root, 'bin/miaoju'), 0o755);
  const endpointDir = join(root, 'endpoint');
  writeFileSync(join(endpointDir, 'cli-endpoint.json'), JSON.stringify({ version: 1, port: 1, token: 'x', appVersion }));
  const state = { ready: true, endpointDir, sidecarPort: 1, url: `http://localhost:5173/?ratchet_port=1&ratchet_token=${TOKEN}`, pid: process.pid, ownDataDir, cliToken: 'c' };
  if (ownDataDir === undefined) delete state.ownDataDir;
  writeFileSync(join(root, '.ratchet/state/browser-mode.json'), JSON.stringify(state));
  return { root, calls, miaoju: join(root, 'bin/miaoju') };
}

function runF1(base, miaoju) {
  return spawnSync('bash', [join(base, 'scripts/ratchet/verify-f1.sh'), 'T-9991'], {
    env: { PATH: process.env.PATH, HOME: tmpdir(), MIAOJU_BIN: miaoju },
    encoding: 'utf8',
  });
}

test('数据目录不是 browser-mode 自建的（ownDataDir 为 false 或缺失）：F1 非零退出、给出提示、不建图', () => {
  for (const ownDataDir of [false, undefined]) {
    const f = fakeRoot({ helper: 'real', ownDataDir });
    try {
      const r = runF1(f.root, f.miaoju);
      assert.notEqual(r.status, 0, r.stdout + r.stderr);
      assert.ok(r.stderr.includes(HINT), r.stderr);
      assert.ok(!existsSync(f.calls), '不该调用 miaoju');
      assert.ok(!(r.stdout + r.stderr).includes(TOKEN), '令牌不进输出');
    } finally {
      rmSync(f.root, { recursive: true, force: true });
    }
  }
});

test('辅助脚本退出码 0 但没有输出：F1 非零退出、不建图', () => {
  const f = fakeRoot({ helper: 'noop', ownDataDir: true });
  try {
    const r = runF1(f.root, f.miaoju);
    assert.notEqual(r.status, 0, r.stdout + r.stderr);
    assert.ok(!existsSync(f.calls), '不该调用 miaoju');
  } finally {
    rmSync(f.root, { recursive: true, force: true });
  }
});

test('通过符号链接的仓库路径运行 F1：守卫照样生效（地址文件不对时非零退出，不建图）', () => {
  const f = fakeRoot({ helper: 'real', ownDataDir: true, appVersion: '1.2.3' });
  const linkDir = mkdtempSync(join(tmpdir(), 'ratchet-f1-link-'));
  const link = join(linkDir, 'repo');
  symlinkSync(f.root, link);
  try {
    const direct = runF1(f.root, f.miaoju);
    const linked = runF1(link, f.miaoju);
    assert.notEqual(direct.status, 0);
    assert.notEqual(linked.status, 0, linked.stdout + linked.stderr);
    assert.ok(!existsSync(f.calls), '不该调用 miaoju');
    assert.match(readFileSync(join(f.root, '.ratchet/evidence/T-9991/f1/upstream-mode.json.stderr'), 'utf8'), /不是 browser-mode 写的/);
  } finally {
    rmSync(f.root, { recursive: true, force: true });
    rmSync(linkDir, { recursive: true, force: true });
  }
});
