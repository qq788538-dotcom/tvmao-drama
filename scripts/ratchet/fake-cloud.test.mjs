import { test, before, after } from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { spawn } from 'node:child_process';
import { request as httpRequest } from 'node:http';
import { readFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { startFakeCloud, parseArgs } from './fake-cloud.mjs';

const ROOT = join(dirname(fileURLToPath(import.meta.url)), '..', '..');
const DOC = readFileSync(join(ROOT, 'docs', 'cloud-contract.md'), 'utf8');
const API = '/api/v1/desktop';

function loadExamples() {
  const out = new Map();
  const re = /<!-- example:([\w.-]+) -->\s*```(\w+)\n([\s\S]*?)```/g;
  for (const m of DOC.matchAll(re)) out.set(m[1], m[2] === 'json' ? JSON.parse(m[3]) : m[3]);
  return out;
}
const EX = loadExamples();
const ex = (id) => {
  assert.ok(EX.has(id), `契约文档缺少示例 ${id}`);
  return structuredClone(EX.get(id));
};

// 值也要一致的枚举型字段，其余只比键集合和类型
const EXACT_KEYS = new Set(['code', 'status', 'kind', 'type', 'tokenType', 'audience', 'object', 'role', 'finish_reason', 'retryable']);

function assertShape(actual, example, path = '$') {
  if (example === null) return assert.equal(actual, null, `${path} 应为 null`);
  if (Array.isArray(example)) {
    assert.ok(Array.isArray(actual), `${path} 应为数组`);
    if (example.length > 0) {
      assert.ok(actual.length > 0, `${path} 不应为空数组`);
      assertShape(actual[0], example[0], `${path}[0]`);
      for (const item of actual.slice(1)) {
        if (item !== null && typeof item === 'object') assert.deepEqual(Object.keys(item).sort(), Object.keys(example[0]).sort(), `${path} 其余元素的键应一致`);
      }
    }
    return undefined;
  }
  if (typeof example === 'object') {
    assert.equal(typeof actual, 'object', `${path} 应为对象`);
    assert.ok(actual !== null, `${path} 不应为 null`);
    const want = Object.keys(example).sort();
    const got = Object.keys(actual).sort();
    // uiSchema、inputLimits 是开放字典，只检查有示例的键存在
    if (/(uiSchema|inputLimits|params)$/.test(path)) {
      for (const k of want) assert.ok(got.includes(k), `${path}.${k} 缺失`);
      return undefined;
    }
    assert.deepEqual(got, want, `${path} 的键与契约示例不一致`);
    for (const k of want) assertShape(actual[k], example[k], `${path}.${k}`);
    return undefined;
  }
  assert.equal(typeof actual, typeof example, `${path} 类型应为 ${typeof example}`);
  if (EXACT_KEYS.has(path.split('.').at(-1))) assert.equal(actual, example, `${path} 应与契约示例相同`);
  return undefined;
}

let cloud;
let base;
before(async () => {
  cloud = await startFakeCloud({ maxUploadBytes: 4096 });
  base = cloud.origin + API;
});
after(async () => {
  await cloud.close();
});

async function call(method, path, { token, body, query = '', raw } = {}) {
  const headers = {};
  if (token) headers.authorization = `Bearer ${token}`;
  let payload = raw;
  if (body !== undefined) {
    headers['content-type'] = 'application/json';
    payload = JSON.stringify(body);
  }
  const res = await fetch(`${base}${path}${query}`, { method, headers, body: payload, redirect: 'manual' });
  return res;
}

async function login() {
  const body = ex('auth.exchange.request');
  const res = await call('POST', '/auth/exchange', { body });
  assert.equal(res.status, 200);
  return (await res.json()).token;
}

async function expectError(res, status, exampleId) {
  assert.equal(res.status, status);
  const body = await res.json();
  assertShape(body, ex(exampleId));
  return body;
}

test('契约文档里的示例都能被解析出来', () => {
  for (const id of [
    'auth.exchange.request', 'auth.exchange.response', 'me.response', 'models.response', 'estimate.request',
    'estimate.response', 'generations.submit.request', 'generations.submit.response', 'generations.get.response',
    'chat.request', 'chat.response', 'chat.stream', 'uploads.response', 'error.token_invalid', 'error.token_expired',
    'error.insufficient_credits', 'error.model_not_found', 'error.upstream_failed', 'error.file_too_large',
  ]) ex(id);
});

test('auth/exchange：对照契约示例，state 原样带回', async () => {
  const req = ex('auth.exchange.request');
  const res = await call('POST', '/auth/exchange', { body: req });
  assert.equal(res.status, 200);
  const body = await res.json();
  assertShape(body, ex('auth.exchange.response'));
  assert.equal(body.state, req.state);
  assert.equal(body.audience, 'desktop');
});

test('auth/login 自动放行并带回 state，PKCE 通过才换得到令牌', async () => {
  const verifier = 'v'.repeat(48);
  const challenge = createHash('sha256').update(verifier).digest('base64url');
  const redirect = 'http://127.0.0.1:53124/callback';
  const q = `?redirect_uri=${encodeURIComponent(redirect)}&state=st_abc&code_challenge=${challenge}&code_challenge_method=S256`;
  const loginCode = async () => {
    const res = await call('GET', `/auth/login${q}`);
    assert.equal(res.status, 302);
    const loc = new URL(res.headers.get('location'));
    assert.equal(`${loc.origin}${loc.pathname}`, redirect);
    assert.equal(loc.searchParams.get('state'), 'st_abc');
    const code = loc.searchParams.get('code');
    assert.ok(code);
    return code;
  };

  const bad = await call('POST', '/auth/exchange', { body: { code: await loginCode(), state: 'st_abc', redirectUri: redirect, codeVerifier: 'wrong' } });
  assert.equal(bad.status, 400);
  assert.equal((await bad.json()).error.code, 'CODE_INVALID');
  const code = await loginCode();
  const ok = await call('POST', '/auth/exchange', { body: { code, state: 'st_abc', redirectUri: redirect, codeVerifier: verifier } });
  assert.equal(ok.status, 200);
  assert.equal((await ok.json()).state, 'st_abc');
});

test('auth/login 只认本机回环回调', async () => {
  const res = await call('GET', `/auth/login?redirect_uri=${encodeURIComponent('https://evil.example/cb')}&state=s`);
  assert.equal(res.status, 400);
  assert.equal((await res.json()).error.code, 'INVALID_REQUEST');
});

test('me：对照示例；无令牌、伪造令牌、非 desktop 受众都是 TOKEN_INVALID', async () => {
  const token = await login();
  const res = await call('GET', '/me', { token });
  assert.equal(res.status, 200);
  assertShape(await res.json(), ex('me.response'));
  await expectError(await call('GET', '/me'), 401, 'error.token_invalid');
  await expectError(await call('GET', '/me', { token: 'web_sometoken' }), 401, 'error.token_invalid');
});

test('令牌过期故障：任何带令牌的接口返回 TOKEN_EXPIRED', async () => {
  const token = await login();
  await expectError(await call('GET', '/me', { token, query: '?fault=token_expired' }), 401, 'error.token_expired');
  await expectError(await call('GET', '/models', { token, query: '?fault=token_expired' }), 401, 'error.token_expired');
});

test('models：对照示例，且不含请求模板、上游路径、计价公式', async () => {
  const token = await login();
  const res = await call('GET', '/models', { token });
  assert.equal(res.status, 200);
  const text = await res.text();
  const body = JSON.parse(text);
  assertShape(body, ex('models.response'));
  const types = new Set(body.data.map((m) => m.type));
  for (const t of ['image', 'video', 'audio', 'text']) assert.ok(types.has(t), `缺少 ${t} 类型模型`);
  for (const forbidden of ['requestTemplate', 'pollingTemplate', 'basePath', 'upstream', 'billingConfig', 'genControl', 'apiKey', 'formula']) {
    assert.ok(!text.toLowerCase().includes(forbidden.toLowerCase()), `模型列表不应含 ${forbidden}`);
  }
  for (const m of body.data) assert.deepEqual(Object.keys(m).sort(), ['inputLimits', 'modelId', 'name', 'priceNote', 'type', 'uiSchema']);
});

test('estimate：对照示例；未知模型 MODEL_NOT_FOUND；不扣费', async () => {
  const token = await login();
  const before = (await (await call('GET', '/me', { token })).json()).credits;
  const res = await call('POST', '/models/estimate', { token, body: ex('estimate.request') });
  assert.equal(res.status, 200);
  assertShape(await res.json(), ex('estimate.response'));
  await expectError(await call('POST', '/models/estimate', { token, body: { modelId: 'nope', params: {} } }), 404, 'error.model_not_found');
  assert.equal((await (await call('GET', '/me', { token })).json()).credits, before);
});

async function submit(token, body, query = '') {
  return call('POST', '/generations', { token, body, query });
}

test('generations：提交、轮询、产物可取回，对照示例', async () => {
  const token = await login();
  const res = await submit(token, ex('generations.submit.request'));
  assert.equal(res.status, 200);
  const sub = await res.json();
  assertShape(sub, ex('generations.submit.response'));
  assert.equal(sub.status, 'processing');

  const first = await (await call('GET', `/generations/${sub.id}`, { token })).json();
  assert.equal(first.status, 'processing');
  const done = await (await call('GET', `/generations/${sub.id}`, { token })).json();
  assertShape(done, ex('generations.get.response'));
  assert.equal(done.status, 'succeeded');
  const asset = await fetch(done.outputs[0].url);
  assert.equal(asset.headers.get('content-type'), 'image/png');
  const bytes = Buffer.from(await asset.arrayBuffer());
  assert.deepEqual([...bytes.subarray(0, 8)], [0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);
  assert.ok(bytes.length < 200, '固定图片应是极小字节');
});

test('generations：视频、音频各返回自己托管的固定产物；inline 返回内联字节', async () => {
  const token = await login();
  for (const [modelId, ctype, magic] of [['fake-video', 'video/mp4', 'ftyp'], ['fake-audio', 'audio/wav', 'RIFF']]) {
    const sub = await (await submit(token, { modelId, params: {}, idempotencyKey: `kind-${modelId}` })).json();
    await call('GET', `/generations/${sub.id}`, { token });
    const done = await (await call('GET', `/generations/${sub.id}`, { token })).json();
    assert.equal(done.status, 'succeeded');
    assert.equal(done.outputs[0].contentType, ctype);
    const asset = await fetch(done.outputs[0].url);
    assert.equal(asset.headers.get('content-type'), ctype);
    const bytes = Buffer.from(await asset.arrayBuffer());
    assert.ok(bytes.toString('latin1').includes(magic));
    assert.ok(bytes.length < 2000);
  }
  const inline = await (await submit(token, { modelId: 'fake-image', params: { inline: true }, idempotencyKey: 'inline-1' })).json();
  await call('GET', `/generations/${inline.id}`, { token });
  const done = await (await call('GET', `/generations/${inline.id}`, { token })).json();
  assert.ok(done.outputs[0].dataBase64);
  assert.equal(done.outputs[0].url, undefined);
});

test('generations：同一幂等键返回同一任务，不重复扣费；参数不同则冲突', async () => {
  const token = await login();
  const balance = async () => (await (await call('GET', '/me', { token })).json()).credits;
  const b0 = await balance();
  const body = { modelId: 'fake-image', params: { prompt: 'a' }, idempotencyKey: 'idem-dup' };
  const r1 = await submit(token, body);
  const g1 = await r1.json();
  assert.equal(r1.headers.get('idempotent-replayed'), null);
  const r2 = await submit(token, body);
  const g2 = await r2.json();
  assert.equal(r2.status, 200);
  assert.equal(r2.headers.get('idempotent-replayed'), 'true');
  assert.equal(g2.id, g1.id);
  assert.equal(await balance(), b0 - 10, '只扣一次');
  const conflict = await submit(token, { ...body, params: { prompt: 'b' } });
  assert.equal(conflict.status, 409);
  assert.equal((await conflict.json()).error.code, 'IDEMPOTENCY_CONFLICT');
  assert.equal(await balance(), b0 - 10);
});

test('generations：缺幂等键、未知模型、文本模型都被拒绝', async () => {
  const token = await login();
  assert.equal((await submit(token, { modelId: 'fake-image', params: {} })).status, 400);
  await expectError(await submit(token, { modelId: 'nope', params: {}, idempotencyKey: 'k-nomodel' }), 404, 'error.model_not_found');
  assert.equal((await submit(token, { modelId: 'fake-chat', params: {}, idempotencyKey: 'k-text' })).status, 400);
  assert.equal((await call('GET', '/generations/gen_missing', { token })).status, 404);
});

test('故障：余额不足（注入）与余额不足（自然耗尽），都不扣费', async () => {
  const token = await login();
  const balance = async () => (await (await call('GET', '/me', { token })).json()).credits;
  const b0 = await balance();
  await expectError(await submit(token, { modelId: 'fake-image', params: {}, idempotencyKey: 'f-1' }, '?fault=insufficient_credits'), 402, 'error.insufficient_credits');
  assert.equal(await balance(), b0);

  const small = await startFakeCloud({ credits: 15 });
  try {
    const t = (await (await fetch(`${small.origin}${API}/auth/exchange`, {
      method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify(ex('auth.exchange.request')),
    })).json()).token;
    const post = (key, model) => fetch(`${small.origin}${API}/generations`, {
      method: 'POST', headers: { authorization: `Bearer ${t}`, 'content-type': 'application/json' },
      body: JSON.stringify({ modelId: model, params: {}, idempotencyKey: key }),
    });
    assert.equal((await post('n-1', 'fake-image')).status, 200);
    assert.equal((await post('n-2', 'fake-image')).status, 402);
    assert.equal((await post('n-3', 'fake-video')).status, 402);
  } finally {
    await small.close();
  }
});

test('故障：上游报错，提交时 502 不扣费，轮询时任务 failed 并退款', async () => {
  const token = await login();
  const balance = async () => (await (await call('GET', '/me', { token })).json()).credits;
  const b0 = await balance();
  await expectError(await submit(token, { modelId: 'fake-image', params: {}, idempotencyKey: 'u-1' }, '?fault=upstream_error'), 502, 'error.upstream_failed');
  assert.equal(await balance(), b0);

  const sub = await (await submit(token, { modelId: 'fake-image', params: {}, idempotencyKey: 'u-2' })).json();
  assert.equal(await balance(), b0 - 10);
  const failed = await (await call('GET', `/generations/${sub.id}`, { token, query: '?fault=upstream_error' })).json();
  assert.equal(failed.status, 'failed');
  assert.equal(failed.error.code, 'UPSTREAM_FAILED');
  assert.equal(failed.error.retryable, true);
  assert.equal(failed.creditsCharged, 0);
  assert.equal(await balance(), b0, '失败任务全额退回');
  const again = await (await call('GET', `/generations/${sub.id}`, { token })).json();
  assert.equal(again.status, 'failed', '失败是终态');
  assert.equal(await balance(), b0, '重复轮询不重复退款');
});

test('故障：任务一直处理中', async () => {
  const token = await login();
  const sub = await (await submit(token, { modelId: 'fake-image', params: {}, idempotencyKey: 's-1' }, '?fault=stuck')).json();
  for (let i = 0; i < 5; i++) {
    const g = await (await call('GET', `/generations/${sub.id}`, { token })).json();
    assert.equal(g.status, 'processing');
    assert.ok(g.pollAfterMs > 0);
  }
});

test('chat：非流式对照示例，带用量与扣费头', async () => {
  const token = await login();
  const res = await call('POST', '/v1/chat/completions', { token, body: ex('chat.request') });
  assert.equal(res.status, 200);
  assert.equal(res.headers.get('x-credits-charged'), '1');
  const body = await res.json();
  assertShape(body, ex('chat.response'));
  assert.equal(body.usage.total_tokens, body.usage.prompt_tokens + body.usage.completion_tokens);
  await expectError(await call('POST', '/v1/chat/completions', { token, body: { ...ex('chat.request'), model: 'fake-image' } }), 404, 'error.model_not_found');
  await expectError(await call('POST', '/v1/chat/completions', { token, body: ex('chat.request'), query: '?fault=insufficient_credits' }), 402, 'error.insufficient_credits');
});

function parseSse(text) {
  return text.split('\n\n').filter(Boolean).map((block) => {
    assert.ok(block.startsWith('data: '), `事件应以 data: 开头：${block}`);
    return block.slice('data: '.length);
  });
}

test('chat：流式对照示例，结尾带用量再 [DONE]', async () => {
  const token = await login();
  const res = await call('POST', '/v1/chat/completions', { token, body: { ...ex('chat.request'), stream: true } });
  assert.equal(res.status, 200);
  assert.match(res.headers.get('content-type'), /text\/event-stream/);
  const events = parseSse(await res.text());
  const exampleEvents = parseSse(ex('chat.stream').trim());
  assert.equal(events.at(-1), '[DONE]');
  assert.equal(exampleEvents.at(-1), '[DONE]');
  const chunks = events.slice(0, -1).map((e) => JSON.parse(e));
  const exChunks = exampleEvents.slice(0, -1).map((e) => JSON.parse(e));
  assertShape(chunks[0], exChunks[0]);
  assertShape(chunks.at(-1), exChunks.at(-1));
  assert.deepEqual(chunks.at(-1).choices, []);
  assert.ok(chunks.at(-1).usage.total_tokens > 0);
  assert.equal(chunks.at(-2).choices[0].finish_reason, 'stop');
  const text = chunks.flatMap((c) => c.choices.map((ch) => ch.delta?.content ?? '')).join('');
  assert.ok(text.length > 0);
});

function multipart(filename, bytes, type = 'image/png') {
  const form = new FormData();
  form.set('file', new Blob([bytes], { type }), filename);
  return form;
}

test('uploads：对照示例，地址免令牌可读，24 小时过期', async () => {
  const token = await login();
  const bytes = Buffer.from('hello-upload');
  const res = await call('POST', '/uploads', { token, raw: multipart('a.png', bytes) });
  assert.equal(res.status, 200);
  const body = await res.json();
  assertShape(body, ex('uploads.response'));
  assert.equal(body.size, bytes.length);
  const hours = (Date.parse(body.expiresAt) - Date.now()) / 3600e3;
  assert.ok(hours > 23.9 && hours <= 24.01, `过期应在约 24 小时后，实际 ${hours}`);
  const got = await fetch(body.url);
  assert.equal(got.status, 200);
  assert.equal(got.headers.get('content-type'), 'image/png');
  assert.deepEqual(Buffer.from(await got.arrayBuffer()), bytes);
});

test('uploads：超过上限 FILE_TOO_LARGE；没有 file 字段 INVALID_REQUEST', async () => {
  const token = await login();
  await expectError(await call('POST', '/uploads', { token, raw: multipart('big.bin', Buffer.alloc(5000), 'application/octet-stream') }), 413, 'error.file_too_large');
  const form = new FormData();
  form.set('other', 'x');
  assert.equal((await call('POST', '/uploads', { token, raw: form })).status, 400);
  await expectError(await call('POST', '/uploads', { raw: multipart('a.png', Buffer.from('x')) }), 401, 'error.token_invalid');
});

test('请求日志不含令牌、授权码、请求体和查询串', async () => {
  const secretBody = 'SECRET-PROMPT-DO-NOT-LOG';
  const token = await login();
  await call('POST', '/generations', { token, body: { modelId: 'fake-image', params: { prompt: secretBody }, idempotencyKey: 'log-1' }, query: '?fault=stuck' });
  await call('GET', '/me', { token });
  await call('GET', `/auth/login?redirect_uri=${encodeURIComponent('http://127.0.0.1:1/cb')}&state=SECRET-STATE`);
  await call('POST', '/v1/chat/completions', { token, body: { model: 'fake-chat', messages: [{ role: 'user', content: secretBody }] } });
  const log = readFileSync(cloud.logPath, 'utf8');
  assert.ok(log.length > 0);
  for (const needle of [token, 'desk_', 'Bearer', secretBody, 'SECRET-STATE', 'code_', 'authorization']) {
    assert.ok(!log.includes(needle), `日志里不应出现 ${needle}`);
  }
  for (const line of log.trim().split('\n')) {
    assert.deepEqual(Object.keys(JSON.parse(line)).filter((k) => !['ts', 'method', 'path', 'status', 'ms', 'fault'].includes(k)), []);
  }
  assert.ok(log.includes('"fault":"stuck"'));
});

test('命令行：打印监听地址和日志路径，只监听 127.0.0.1', async () => {
  const child = spawn(process.execPath, [join(ROOT, 'scripts', 'ratchet', 'fake-cloud.mjs')], { stdio: ['ignore', 'pipe', 'inherit'] });
  try {
    let out = '';
    await new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error('启动超时')), 10_000);
      child.stdout.on('data', (d) => {
        out += d;
        if (out.includes('request log: ')) {
          clearTimeout(timer);
          resolve();
        }
      });
      child.on('exit', () => reject(new Error('提前退出')));
    });
    assert.match(out, /^fake cloud listening on http:\/\/127\.0\.0\.1:\d+\n/);
    assert.match(out, /request log: \S+requests\.log\n/);
    const origin = /listening on (\S+)/.exec(out)[1];
    const me = await fetch(`${origin}${API}/me`);
    assert.equal(me.status, 401);
  } finally {
    child.kill('SIGTERM');
  }
});

test('参数解析拒绝未知参数', () => {
  assert.throws(() => parseArgs(['--nope', '1']));
  assert.equal(parseArgs(['--polls', '3']).polls, 3);
});

// ---- 缺陷复现（按旧契约字段名写，修复提交里随契约一起改名）----

async function issueCode(redirect = 'http://127.0.0.1:53124/callback', verifier = 'v'.repeat(48), state = 'st_x') {
  const challenge = createHash('sha256').update(verifier).digest('base64url');
  const q = `?redirect_uri=${encodeURIComponent(redirect)}&state=${state}&code_challenge=${challenge}&code_challenge_method=S256`;
  const res = await call('GET', `/auth/login${q}`);
  assert.equal(res.status, 302);
  return { code: new URL(res.headers.get('location')).searchParams.get('code'), redirect, verifier, state };
}
const exch = (c, over = {}) => call('POST', '/auth/exchange', { body: { code: c.code, state: c.state, redirectUri: c.redirect, codeVerifier: c.verifier, ...over } });

test('缺陷1：授权码只认登录页签发的，一次有效', async () => {
  const c = await issueCode();
  assert.equal((await exch(c)).status, 200);
  const again = await exch(c);
  assert.equal(again.status, 400);
  assert.equal((await again.json()).error.code, 'CODE_INVALID');

  const burned = await issueCode();
  assert.equal((await exch(burned, { codeVerifier: 'wrong' })).status, 400);
  const afterBurn = await exch(burned);
  assert.equal(afterBurn.status, 400, '错误 verifier 烧掉码后，正确 verifier 也不能再换');
  assert.equal((await afterBurn.json()).error.code, 'CODE_INVALID');

  const unknown = await call('POST', '/auth/exchange', { body: ex('auth.exchange.request') });
  assert.equal(unknown.status, 400, '没签发过的码一律 CODE_INVALID');
  assert.equal((await unknown.json()).error.code, 'CODE_INVALID');
});

test('缺陷2：令牌过了 expiresAt 返回 TOKEN_EXPIRED', async () => {
  const short = await startFakeCloud({ tokenTtlMs: 0 });
  try {
    const challenge = createHash('sha256').update('v').digest('base64url');
    const loginRes = await fetch(`${short.origin}${API}/auth/login?redirect_uri=${encodeURIComponent('http://127.0.0.1:1/cb')}&state=s&code_challenge=${challenge}&code_challenge_method=S256`, { redirect: 'manual' });
    const code = new URL(loginRes.headers.get('location')).searchParams.get('code');
    const ex1 = await fetch(`${short.origin}${API}/auth/exchange`, {
      method: 'POST', headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ code, state: 's', redirectUri: 'http://127.0.0.1:1/cb', codeVerifier: 'v' }),
    });
    const tok = (await ex1.json()).token;
    const me = await fetch(`${short.origin}${API}/me`, { headers: { authorization: `Bearer ${tok}` } });
    assert.equal(me.status, 401);
    assert.equal((await me.json()).error.code, 'TOKEN_EXPIRED');
  } finally {
    await short.close();
  }
});

test('缺陷3：幂等指纹与键顺序无关；同键换模型一律 409 冲突', async () => {
  const token = await login();
  const a = await submit(token, { modelId: 'fake-image', params: { prompt: 'cat', ratio: '1:1' }, idempotencyKey: 'order-1' });
  const ga = await a.json();
  const b = await submit(token, { idempotencyKey: 'order-1', params: { ratio: '1:1', prompt: 'cat' }, modelId: 'fake-image' });
  assert.equal(b.status, 200, '字段顺序不同的同一请求是重放');
  assert.equal((await b.json()).id, ga.id);
  const nested1 = await submit(token, { modelId: 'fake-image', params: { a: { x: 1, y: 2 }, b: [1, { p: 1, q: 2 }] }, idempotencyKey: 'order-2' });
  const nested2 = await submit(token, { modelId: 'fake-image', params: { b: [1, { q: 2, p: 1 }], a: { y: 2, x: 1 } }, idempotencyKey: 'order-2' });
  assert.equal(nested2.status, 200);
  assert.equal((await nested2.json()).id, (await nested1.json()).id);
  for (const modelId of ['fake-video', 'fake-chat', 'nope-model']) {
    const r = await submit(token, { modelId, params: { prompt: 'cat', ratio: '1:1' }, idempotencyKey: 'order-1' });
    assert.equal(r.status, 409, `同键换成 ${modelId} 应冲突`);
    assert.equal((await r.json()).error.code, 'IDEMPOTENCY_CONFLICT');
  }
});

test('缺陷4：回跳地址校验', async () => {
  const q = (u) => `?redirect_uri=${encodeURIComponent(u)}&state=s&code_challenge=abc&code_challenge_method=S256`;
  const ok = ['http://127.0.0.1:80/cb', 'http://127.0.0.1:53124/cb', 'http://localhost:8080/cb', 'http://[::1]:9000/cb'];
  const bad = [
    'http://evil.com@127.0.0.1:1/cb', 'http://127.0.0.1.evil.com:1/cb', 'http://127.0.0.1@evil.com/cb', 'http://localhost.evil.com:1/cb',
    'https://127.0.0.1:1/cb', 'javascript:alert(1)', 'http://127.0.0.1:80@evil.com/cb', 'http://user:pw@127.0.0.1:1/cb', 'http://evil.com/cb',
  ];
  for (const u of ok) assert.equal((await call('GET', `/auth/login${q(u)}`)).status, 302, `${u} 应放行`);
  for (const u of bad) assert.equal((await call('GET', `/auth/login${q(u)}`)).status, 400, `${u} 应拒绝`);
});

test('缺陷5：远超上限的上传得到 413 FILE_TOO_LARGE 而不是断连', async () => {
  const token = await login();
  // fetch 会吞掉早到的响应，这里用 node:http 逐块写，和 Go 客户端的流式上传一样
  for (let round = 0; round < 3; round++) {
    const result = await new Promise((resolve) => {
      const boundary = 'xxBOUNDARYxx';
      const req = httpRequest(`${base}/uploads`, {
        method: 'POST',
        headers: { authorization: `Bearer ${token}`, 'content-type': `multipart/form-data; boundary=${boundary}` },
      }, (res) => {
        let text = '';
        res.on('data', (d) => { text += d; });
        res.on('end', () => { out.status = res.statusCode; out.text = text; });
      });
      const out = {};
      req.on('error', (err) => { out.err = err.code ?? String(err); });
      req.on('close', () => resolve(out));
      req.write(`--${boundary}\r\nContent-Disposition: form-data; name="file"; filename="huge.bin"\r\nContent-Type: application/octet-stream\r\n\r\n`);
      const chunk = Buffer.alloc(1 << 20);
      let sent = 0;
      const pump = () => {
        while (sent < 60) {
          sent += 1;
          if (!req.write(chunk)) return void req.once('drain', pump);
        }
        req.end(`\r\n--${boundary}--\r\n`);
      };
      pump();
    });
    assert.equal(result.err, undefined, `上传不应被断连：${result.err}`);
    assert.equal(result.status, 413);
    assert.equal(JSON.parse(result.text).error.code, 'FILE_TOO_LARGE');
  }
});

test('缺陷6：请求日志不含上传文件的免鉴权下载路径', async () => {
  const token = await login();
  const up = await (await call('POST', '/uploads', { token, raw: multipart('a.png', Buffer.from('x')) })).json();
  const id = new URL(up.url).pathname.split('/').at(-1);
  assert.equal((await fetch(up.url)).status, 200);
  const log = readFileSync(cloud.logPath, 'utf8');
  assert.ok(!log.includes(id), `日志里不应出现上传路径 ${id}`);
  assert.ok(log.includes('/tmp/up_<redacted>'));
});
