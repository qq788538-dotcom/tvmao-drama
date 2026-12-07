// 查找测试的临时根不能依赖 TMPDIR 在哪：TMPDIR 指进仓库、并且仓库目录树里有 playwright 时，查找测试仍要全部通过。
// 做法：在仓库里建一个唯一的临时子目录，里面放一个假的 node_modules/playwright，再把 TMPDIR 设到它下面的 t/，
// 用子进程跑整个查找测试。目录由本测试自己创建，结束时只清理它自己。
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const REPO = resolve(dirname(fileURLToPath(import.meta.url)), '..', '..');
const LOOKUP_TEST = join(REPO, 'scripts', 'lib', 'ratchet-browser-smoke-lookup.test.mjs');

test('TMPDIR 在仓库内、且仓库目录树里有 playwright：查找测试仍全部通过', () => {
  const inRepo = mkdtempSync(join(REPO, '.tmp-lookup-meta-'));
  try {
    const pkg = join(inRepo, 'node_modules', 'playwright');
    mkdirSync(pkg, { recursive: true });
    writeFileSync(join(pkg, 'index.js'), "exports.chromium = { launch: async () => { throw new Error('FAKE_LAUNCH_REACHED:repo-tree'); } };\n");
    const tmpInRepo = join(inRepo, 't');
    mkdirSync(tmpInRepo);
    // 显式指定 tap 报告格式：默认格式随终端/Node 版本变化（终端是 spec 的 "ℹ fail 0"，CI 非终端是 tap 的 "# fail 0"）。
    const r = spawnSync(process.execPath, ['--test-reporter=tap', LOOKUP_TEST], {
      env: { PATH: process.env.PATH, HOME: process.env.HOME, TMPDIR: tmpInRepo },
      encoding: 'utf8',
    });
    assert.equal(r.status, 0, r.stdout + r.stderr);
    assert.match(r.stdout, /^# fail 0$/m, r.stdout);
    const pass = /^# pass (\d+)$/m.exec(r.stdout);
    assert.ok(pass && Number(pass[1]) > 0, `没有跑到任何用例：${r.stdout}`);
  } finally {
    rmSync(inRepo, { recursive: true, force: true });
  }
});
