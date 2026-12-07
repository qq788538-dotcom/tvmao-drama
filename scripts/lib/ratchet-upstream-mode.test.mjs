// ratchet-upstream-mode.mjs：只在验证实例上、只在云端模式时写一个设置。
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createServer } from 'node:http';
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { ensureCustomMode, resolveTarget } from './ratchet-upstream-mode.mjs';

const TOKEN = 'a'.repeat(64);

/** 假 sidecar：mode 为 undefined 表示旧代码（没有 upstreamMode 字段），为 null 表示没有这个路由。 */
function fakeSidecar(initial) {
  const state = { mode: initial, seen: [], auth: [] };
  const server = createServer((req, res) => {
    state.seen.push(`${req.method} ${req.url}`);
    state.auth.push(req.headers.authorization);
    let body = '';
    req.on('data', (c) => (body += c));
    req.on('end', () => {
      if (req.url === '/api/v1/settings/general' && req.method === 'GET') {
        if (state.mode === null) {
          res.writeHead(404).end();
          return;
        }
        res.writeHead(200, { 'content-type': 'application/json' });
        res.end(JSON.stringify(state.mode === undefined ? { baseDomain: 'x' } : { baseDomain: 'x', upstreamMode: state.mode }));
        return;
      }
      if (req.url === '/api/v1/settings/upstream-mode' && req.method === 'PUT') {
        state.putBody = body;
        if (state.putStatus) {
          res.writeHead(state.putStatus).end('{}');
          return;
        }
        state.mode = JSON.parse(body).mode;
        res.writeHead(200, { 'content-type': 'application/json' });
        res.end(JSON.stringify({ upstreamMode: state.mode }));
        return;
      }
      res.writeHead(404).end();
    });
  });
  return new Promise((ok) =>
    server.listen(0, '127.0.0.1', () => ok({ state, port: server.address().port, close: () => server.close() })),
  );
}

function instance(port, over = {}) {
  const endpointDir = mkdtempSync(join(tmpdir(), 'ratchet-um-test-'));
  writeFileSync(join(endpointDir, 'cli-endpoint.json'), JSON.stringify({ version: 1, port, token: 'x', appVersion: 'ratchet-browser-mode', ...over.endpoint }));
  const st = { endpointDir, sidecarPort: port, url: `http://localhost:5173/?ratchet_port=${port}&ratchet_token=${TOKEN}`, ...over.state };
  return { st, env: { MIAOJU_ENDPOINT_DIR: endpointDir, ...over.env }, cleanup: () => rmSync(endpointDir, { recursive: true, force: true }) };
}

test('云端模式：只发一个 PUT {"mode":"custom"}，再读回确认', async () => {
  const s = await fakeSidecar('cloud');
  const inst = instance(s.port);
  try {
    const r = await ensureCustomMode(inst.st, { env: inst.env });
    assert.equal(r.action, 'switched');
    assert.deepEqual(s.state.seen, ['GET /api/v1/settings/general', 'PUT /api/v1/settings/upstream-mode', 'GET /api/v1/settings/general']);
    assert.equal(s.state.putBody, '{"mode":"custom"}');
    assert.ok(s.state.auth.every((a) => a === `Bearer ${TOKEN}`));
    assert.ok(!JSON.stringify(r).includes(TOKEN), '令牌不进输出');
  } finally {
    s.close();
    inst.cleanup();
  }
});

test('已是自填：一个写请求都不发', async () => {
  const s = await fakeSidecar('custom');
  const inst = instance(s.port);
  try {
    const r = await ensureCustomMode(inst.st, { env: inst.env });
    assert.equal(r.action, 'none');
    assert.deepEqual(s.state.seen, ['GET /api/v1/settings/general']);
  } finally {
    s.close();
    inst.cleanup();
  }
});

test('旧代码（没有 upstreamMode 字段，或没有这个路由）：跳过，不写', async () => {
  for (const mode of [undefined, null]) {
    const s = await fakeSidecar(mode);
    const inst = instance(s.port);
    try {
      const r = await ensureCustomMode(inst.st, { env: inst.env });
      assert.equal(r.action, 'skipped-no-upstream-mode');
      assert.deepEqual(s.state.seen, ['GET /api/v1/settings/general']);
    } finally {
      s.close();
      inst.cleanup();
    }
  }
});

test('切换失败要报错，不吞', async () => {
  const s = await fakeSidecar('cloud');
  s.state.putStatus = 500;
  const inst = instance(s.port);
  try {
    await assert.rejects(ensureCustomMode(inst.st, { env: inst.env }), /切到自填失败/);
  } finally {
    s.close();
    inst.cleanup();
  }
});

test('不设 MIAOJU_ENDPOINT_DIR：拒绝，且一个请求都不发（那时 miaoju 连的是用户正在用的喵剧）', async () => {
  const s = await fakeSidecar('cloud');
  const inst = instance(s.port, { env: { MIAOJU_ENDPOINT_DIR: '' } });
  try {
    await assert.rejects(ensureCustomMode(inst.st, { env: inst.env }), /没设 MIAOJU_ENDPOINT_DIR/);
    assert.deepEqual(s.state.seen, []);
  } finally {
    s.close();
    inst.cleanup();
  }
});

test('MIAOJU_ENDPOINT_DIR 指向别的目录、地址文件不是 browser-mode 写的、端口对不上：都拒绝且不发请求', async () => {
  const s = await fakeSidecar('cloud');
  const cases = [
    instance(s.port, { env: { MIAOJU_ENDPOINT_DIR: tmpdir() } }),
    instance(s.port, { endpoint: { appVersion: '1.2.3' } }),
    instance(s.port, { endpoint: { port: s.port + 1 } }),
    instance(s.port, { state: { endpointDir: undefined } }),
  ];
  try {
    for (const inst of cases) {
      await assert.rejects(ensureCustomMode(inst.st, { env: inst.env }), /拒绝|不是 browser-mode/);
    }
    assert.deepEqual(s.state.seen, []);
  } finally {
    s.close();
    for (const inst of cases) inst.cleanup();
  }
});

test('resolveTarget 只返回 127.0.0.1 上 state 里的端口和 url 里的令牌', () => {
  const inst = instance(4321);
  try {
    assert.deepEqual(resolveTarget(inst.st, inst.env), { port: 4321, token: TOKEN });
  } finally {
    inst.cleanup();
  }
});
