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
const REDIRECT = 'http://127.0.0.1:53124/callback';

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
const EXACT_KEYS = new Set(['code', 'status', 'kind', 'type', 'tokenType', 'object', 'role', 'finish_reason', 'retryable']);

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
    if (/(uiSchema|inputLimits|inputs)$/.test(path)) {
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

// 一个假云端实例上的调用器。每个用到特殊启动参数的测试自己起一个。
function driver(origin) {
  const base = origin + API;
  const call = (method, path, { token, body, query = '', raw, headers: extra = {} } = {}) => {
    const headers = { ...extra };
    if (token) headers.authorization = `Bearer ${token}`;
    let payload = raw;
    if (body !== undefined) {
      headers['content-type'] = 'application/json';
      payload = JSON.stringify(body);
    }
    return fetch(`${base}${path}${query}`, { method, headers, body: payload, redirect: 'manual' });
  };

  // 走完整的登录流程：login 页 302 带回授权码，再 exchange。返回 exchange 响应体。
  async function issueCode({ redirect = REDIRECT, verifier = 'v'.repeat(48), state = 'st_0123456789abcdef' } = {}) {
    const challenge = createHash('sha256').update(verifier).digest('base64url');
    const q = `?redirect_uri=${encodeURIComponent(redirect)}&state=${state}&code_challenge=${challenge}&code_challenge_method=S256`;
    const res = await call('GET', `/auth/login${q}`);
    assert.equal(res.status, 302);
    const loc = new URL(res.headers.get('location'));
    assert.equal(loc.searchParams.get('state'), state);
    return { code: loc.searchParams.get('code'), redirectUri: redirect, codeVerifier: verifier, state };
  }
  const exchange = (c, over = {}) => call('POST', '/auth/exchange', { body: { ...c, ...over } });
  async function login() {
    const res = await exchange(await issueCode());
    assert.equal(res.status, 200);
    return (await res.json()).accessToken;
  }
  const balance = async (token) => (await (await call('GET', '/me', { token })).json()).balanceCredits;
  const submit = (token, body, { key = `k-${Math.random()}`, query = '', headers = {} } = {}) =>
    call('POST', '/generations', { token, body, query, headers: key === null ? headers : { 'idempotency-key': key, ...headers } });
  return { origin, base, call, issueCode, exchange, login, balance, submit };
}

let cloud;
let d;
before(async () => {
  cloud = await startFakeCloud({ maxUploadBytes: 4096 });
  d = driver(cloud.origin);
});
after(async () => {
  await cloud.close();
});

async function withCloud(opts, fn) {
  const c = await startFakeCloud(opts);
  try {
    return await fn(driver(c.origin), c);
  } finally {
    await c.close();
  }
}

async function expectError(res, status, exampleId) {
  assert.equal(res.status, status);
  const body = await res.json();
  const want = ex(exampleId);
  delete want.error.requestId;
  delete want.error.details;
  assertShape(body, want);
  return body;
}

const errCode = async (res, status, code) => {
  assert.equal(res.status, status);
  const body = await res.json();
  assert.equal(body.error.code, code);
  assert.equal(typeof body.error.retryable, 'boolean');
  return body;
};

test('契约文档里的示例都能被解析出来', () => {
  for (const id of [
    'auth.exchange.request', 'auth.exchange.response', 'me.response', 'models.response', 'estimate.request',
    'estimate.response', 'generations.submit.request', 'generations.submit.response', 'generations.get.response',
    'chat.request', 'chat.response', 'chat.stream', 'uploads.response', 'error.token_invalid', 'error.token_expired',
    'error.insufficient_balance', 'error.model_not_found', 'error.upstream_failed', 'error.file_too_large',
    'error.idempotency_key_reused', 'error.idempotency_in_progress',
  ]) ex(id);
});

test('契约里的错误码表与假云端一致', () => {
  const rows = [...DOC.matchAll(/^\| `([A-Z_]+)` \| (\d{3}) \| (true|false) \|/gm)].map((m) => [m[1], Number(m[2]), m[3] === 'true']);
  const table = Object.fromEntries(rows.map(([c, s, r]) => [c, [s, r]]));
  assert.deepEqual(Object.keys(table).sort(), [
    'AUDIENCE_DENIED', 'CODE_INVALID', 'FILE_TOO_LARGE', 'GENERATION_NOT_FOUND', 'IDEMPOTENCY_IN_PROGRESS', 'IDEMPOTENCY_KEY_REUSED',
    'INSUFFICIENT_BALANCE', 'INVALID_REQUEST', 'MODEL_NOT_FOUND', 'NOT_FOUND', 'RATE_LIMITED', 'TOKEN_EXPIRED', 'TOKEN_INVALID', 'TOKEN_REVOKED',
    'UPSTREAM_FAILED', 'UPSTREAM_UNAVAILABLE',
  ]);
  assert.deepEqual(table.NOT_FOUND, [404, false]);
  assert.deepEqual(table.INSUFFICIENT_BALANCE, [400, false]);
  assert.deepEqual(table.IDEMPOTENCY_IN_PROGRESS, [409, true]);
  assert.deepEqual(table.RATE_LIMITED, [429, true]);
});

test('auth/exchange：对照契约示例，state 原样带回，令牌不在 URL 里', async () => {
  const c = await d.issueCode();
  const reqExample = ex('auth.exchange.request');
  assert.deepEqual(Object.keys(c).sort(), Object.keys(reqExample).sort(), '请求字段与契约示例一致');
  const res = await d.exchange(c);
  assert.equal(res.status, 200);
  const body = await res.json();
  assertShape(body, ex('auth.exchange.response'));
  assert.equal(body.state, c.state);
  assert.match(body.accessToken, /^desk_/);
  assert.equal(typeof body.user.id, 'string', 'ID 是不透明字符串');
  assert.ok(Date.parse(body.expiresAt) > Date.now());
  assert.ok(!c.code.includes('desk_'), '登录回跳里只有授权码，没有令牌');
});

test('auth/login 自动放行并带回 state，PKCE 通过才换得到令牌', async () => {
  const bad = await d.issueCode();
  await errCode(await d.exchange(bad, { codeVerifier: 'wrong' }), 400, 'CODE_INVALID');
  const ok = await d.issueCode();
  assert.equal((await d.exchange(ok)).status, 200);
  await errCode(await d.exchange(await d.issueCode(), { redirectUri: 'http://127.0.0.1:1/other' }), 400, 'CODE_INVALID');
  await errCode(await d.exchange(await d.issueCode(), { code: '' }), 400, 'INVALID_REQUEST');
});

test('授权码只认登录页签发的，一次有效（兑换失败也作废）', async () => {
  const c = await d.issueCode();
  assert.equal((await d.exchange(c)).status, 200);
  await errCode(await d.exchange(c), 400, 'CODE_INVALID');

  const burned = await d.issueCode();
  await errCode(await d.exchange(burned, { codeVerifier: 'wrong' }), 400, 'CODE_INVALID');
  await errCode(await d.exchange(burned), 400, 'CODE_INVALID');

  await errCode(await d.call('POST', '/auth/exchange', { body: ex('auth.exchange.request') }), 400, 'CODE_INVALID');
  await errCode(await d.call('POST', '/auth/exchange', { body: { ...ex('auth.exchange.request'), code: 'anything-non-empty' } }), 400, 'CODE_INVALID');
});

test('授权码作废：带着已签发的码，字段校验失败（codeVerifier 为空等）也作废，补齐后不能再换', async () => {
  for (const missing of ['codeVerifier', 'state', 'redirectUri']) {
    const c = await d.issueCode();
    await errCode(await d.exchange(c, { [missing]: '' }), 400, 'INVALID_REQUEST');
    await errCode(await d.exchange(c), 400, 'CODE_INVALID');
  }
  const c = await d.issueCode();
  await errCode(await d.exchange(c, { codeVerifier: 123 }), 400, 'INVALID_REQUEST');
  await errCode(await d.exchange(c), 400, 'CODE_INVALID');
});

test('回跳地址：显式 :80 放行；userinfo、仿冒主机、https、javascript: 都拒绝', async () => {
  const q = (u) => `?redirect_uri=${encodeURIComponent(u)}&state=s&code_challenge=abc&code_challenge_method=S256`;
  const ok = ['http://127.0.0.1:80/cb', 'http://127.0.0.1:53124/cb', 'http://localhost:8080/cb', 'http://[::1]:9000/cb'];
  const bad = [
    'http://evil.com@127.0.0.1:1/cb', 'http://127.0.0.1.evil.com:1/cb', 'http://127.0.0.1@evil.com/cb', 'http://localhost.evil.com:1/cb',
    'https://127.0.0.1:1/cb', 'javascript:alert(1)', 'http://127.0.0.1:80@evil.com/cb', 'http://user:pw@127.0.0.1:1/cb', 'http://evil.com/cb',
    'http://127.0.0.1/cb', 'http://127.0.0.1:99999/cb', 'http://127.0.0.1:80\\@evil.com/cb', '',
  ];
  for (const u of ok) assert.equal((await d.call('GET', `/auth/login${q(u)}`)).status, 302, `${u} 应放行`);
  for (const u of bad) await errCode(await d.call('GET', `/auth/login${q(u)}`), 400, 'INVALID_REQUEST');
  const noChallenge = `?redirect_uri=${encodeURIComponent(REDIRECT)}&state=s`;
  await errCode(await d.call('GET', `/auth/login${noChallenge}`), 400, 'INVALID_REQUEST');
  const noState = `?redirect_uri=${encodeURIComponent(REDIRECT)}&code_challenge=abc&code_challenge_method=S256`;
  await errCode(await d.call('GET', `/auth/login${noState}`), 400, 'INVALID_REQUEST');
});

test('me：对照示例；无令牌、伪造令牌都是 TOKEN_INVALID', async () => {
  const token = await d.login();
  const res = await d.call('GET', '/me', { token });
  assert.equal(res.status, 200);
  const me = await res.json();
  assertShape(me, ex('me.response'));
  assert.equal(typeof me.id, 'string');
  await expectError(await d.call('GET', '/me'), 401, 'error.token_invalid');
  await expectError(await d.call('GET', '/me', { token: 'web_sometoken' }), 401, 'error.token_invalid');
});

test('令牌过期：?fault=token_expired、--fault token_expired、令牌真的过了 expiresAt 都返回 TOKEN_EXPIRED', async () => {
  const token = await d.login();
  await expectError(await d.call('GET', '/me', { token, query: '?fault=token_expired' }), 401, 'error.token_expired');
  await expectError(await d.call('GET', '/models', { token, query: '?fault=token_expired' }), 401, 'error.token_expired');
  assert.equal((await d.call('GET', '/me', { token })).status, 200, '查询参数只对这一个请求生效');

  await withCloud({ fault: 'token_expired' }, async (p) => {
    // 登录页和 exchange 不要令牌，不受影响
    const t = await p.login();
    await expectError(await p.call('GET', '/me', { token: t }), 401, 'error.token_expired');
  });

  await withCloud({ tokenTtlMs: 0 }, async (p) => {
    const res = await p.exchange(await p.issueCode());
    const body = await res.json();
    assert.ok(Date.parse(body.expiresAt) <= Date.now(), '过期时间已到');
    await expectError(await p.call('GET', '/me', { token: body.accessToken }), 401, 'error.token_expired');
  });

  await withCloud({ tokenTtlMs: 300 }, async (p) => {
    const t = await p.login();
    assert.equal((await p.call('GET', '/me', { token: t })).status, 200);
    await new Promise((r) => setTimeout(r, 400));
    await expectError(await p.call('GET', '/me', { token: t }), 401, 'error.token_expired');
  });
});

test('models：对照示例，且不含请求模板、上游路径、计价公式', async () => {
  const token = await d.login();
  const res = await d.call('GET', '/models', { token });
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

test('estimate：对照示例（入参叫 inputs，缺省等价于 {}）；未知模型 MODEL_NOT_FOUND；不扣费', async () => {
  const token = await d.login();
  const before0 = await d.balance(token);
  const res = await d.call('POST', '/models/estimate', { token, body: ex('estimate.request') });
  assert.equal(res.status, 200);
  assertShape(await res.json(), ex('estimate.response'));
  assert.equal((await d.call('POST', '/models/estimate', { token, body: { modelId: 'fake-image' } })).status, 200);
  await expectError(await d.call('POST', '/models/estimate', { token, body: { modelId: 'nope', inputs: {} } }), 404, 'error.model_not_found');
  await errCode(await d.call('POST', '/models/estimate', { token, body: { modelId: 'fake-image', inputs: [] } }), 400, 'INVALID_REQUEST');
  assert.equal(await d.balance(token), before0);
});

test('generations：提交（幂等键在请求头）、轮询、产物可取回，对照示例', async () => {
  const token = await d.login();
  const res = await d.submit(token, ex('generations.submit.request'), { key: 'idem-0001' });
  assert.equal(res.status, 200);
  assert.equal(res.headers.get('idempotent-replayed'), null);
  const sub = await res.json();
  assertShape(sub, ex('generations.submit.response'));
  assert.equal(sub.status, 'processing');
  assert.equal(typeof sub.id, 'string');

  const first = await (await d.call('GET', `/generations/${sub.id}`, { token })).json();
  assert.equal(first.status, 'processing');
  const done = await (await d.call('GET', `/generations/${sub.id}`, { token })).json();
  assertShape(done, ex('generations.get.response'));
  assert.equal(done.status, 'succeeded');
  const asset = await fetch(done.outputs[0].url);
  assert.equal(asset.headers.get('content-type'), 'image/png');
  const bytes = Buffer.from(await asset.arrayBuffer());
  assert.deepEqual([...bytes.subarray(0, 8)], [0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);
  assert.ok(bytes.length < 200, '固定图片应是极小字节');
});

test('generations：视频、音频各返回自己托管的固定产物；inline 返回内联字节', async () => {
  const token = await d.login();
  for (const [modelId, ctype, magic] of [['fake-video', 'video/mp4', 'ftyp'], ['fake-audio', 'audio/wav', 'RIFF']]) {
    const sub = await (await d.submit(token, { modelId, inputs: {} })).json();
    await d.call('GET', `/generations/${sub.id}`, { token });
    const done = await (await d.call('GET', `/generations/${sub.id}`, { token })).json();
    assert.equal(done.status, 'succeeded');
    assert.equal(done.outputs[0].contentType, ctype);
    const asset = await fetch(done.outputs[0].url);
    assert.equal(asset.headers.get('content-type'), ctype);
    const bytes = Buffer.from(await asset.arrayBuffer());
    assert.ok(bytes.toString('latin1').includes(magic));
    assert.ok(bytes.length < 2000);
  }
  const inline = await (await d.submit(token, { modelId: 'fake-image', inputs: { inline: true } })).json();
  await d.call('GET', `/generations/${inline.id}`, { token });
  const done = await (await d.call('GET', `/generations/${inline.id}`, { token })).json();
  assert.ok(done.outputs[0].dataBase64);
  assert.equal(done.outputs[0].url, undefined);
});

test('generations 幂等：同键同内容返回同一任务且不重复冻结；键顺序无关；同键换模型或内容一律 409', async () => {
  const token = await d.login();
  const b0 = await d.balance(token);
  const body = { modelId: 'fake-image', inputs: { prompt: 'cat', ratio: '1:1' } };
  const g1 = await (await d.submit(token, body, { key: 'idem-dup' })).json();
  const r2 = await d.submit(token, body, { key: 'idem-dup' });
  assert.equal(r2.status, 200);
  assert.equal(r2.headers.get('idempotent-replayed'), null, '契约里没有 Idempotent-Replayed 头');
  assert.equal((await r2.json()).id, g1.id);
  assert.equal(await d.balance(token), b0 - 10, '只冻结一次');

  const reordered = await d.submit(token, { inputs: { ratio: '1:1', prompt: 'cat' }, modelId: 'fake-image' }, { key: 'idem-dup' });
  assert.equal(reordered.status, 200, '字段顺序不同的同一请求是重放');
  assert.equal((await reordered.json()).id, g1.id);

  const n1 = await (await d.submit(token, { modelId: 'fake-image', inputs: { a: { x: 1, y: 2 }, b: [1, { p: 1, q: 2 }] } }, { key: 'idem-nested' })).json();
  const n2 = await d.submit(token, { modelId: 'fake-image', inputs: { b: [1, { q: 2, p: 1 }], a: { y: 2, x: 1 } } }, { key: 'idem-nested' });
  assert.equal(n2.status, 200);
  assert.equal((await n2.json()).id, n1.id);
  const b1 = await d.balance(token);

  const differentInputs = await d.submit(token, { modelId: 'fake-image', inputs: { prompt: 'dog', ratio: '1:1' } }, { key: 'idem-dup' });
  assert.deepEqual((await expectError(differentInputs, 409, 'error.idempotency_key_reused')).error.retryable, false);
  for (const modelId of ['fake-video', 'fake-chat', 'nope-model']) {
    const r = await d.submit(token, { modelId, inputs: body.inputs }, { key: 'idem-dup' });
    await errCode(r, 409, 'IDEMPOTENCY_KEY_REUSED');
  }
  assert.equal(await d.balance(token), b1, '冲突不扣费');
});

test('generations 幂等：同键内容已变且新内容本身不合法，仍先返回 409，不是 400', async () => {
  const token = await d.login();
  const first = await d.submit(token, { modelId: 'fake-image', inputs: { prompt: 'cat' } }, { key: 'idem-first' });
  assert.equal(first.status, 200);
  const b0 = await d.balance(token);
  const changed = [
    { modelId: 'fake-image', inputs: [] },
    { modelId: 'fake-image', inputs: null },
    { modelId: 'fake-image', inputs: 'x' },
    { modelId: '', inputs: { prompt: 'cat' } },
    { modelId: 7, inputs: { prompt: 'cat' } },
    { inputs: { prompt: 'cat' } },
  ];
  for (const body of changed) {
    await errCode(await d.submit(token, body, { key: 'idem-first' }), 409, 'IDEMPOTENCY_KEY_REUSED');
  }
  assert.equal(await d.balance(token), b0, '冲突不扣费');
  // 没有用过的键，同样的坏内容仍然是 400
  await errCode(await d.submit(token, { modelId: 'fake-image', inputs: [] }, { key: 'idem-fresh' }), 400, 'INVALID_REQUEST');
  await errCode(await d.submit(token, { modelId: '', inputs: {} }, { key: 'idem-fresh' }), 400, 'INVALID_REQUEST');
});

test('generations 幂等：缺请求头 400；放在请求体里不算；仍在处理返回可重试的 409', async () => {
  const token = await d.login();
  const body = { modelId: 'fake-image', inputs: {} };
  await errCode(await d.submit(token, body, { key: null }), 400, 'INVALID_REQUEST');
  await errCode(await d.submit(token, { ...body, idempotencyKey: 'in-body' }, { key: null }), 400, 'INVALID_REQUEST');
  const inProgress = await d.submit(token, body, { key: 'ip-1', query: '?fault=idempotency_in_progress' });
  const e = await expectError(inProgress, 409, 'error.idempotency_in_progress');
  assert.equal(e.error.retryable, true);
  await withCloud({ fault: 'idempotency_in_progress' }, async (p) => {
    await errCode(await p.submit(await p.login(), body, { key: 'ip-2' }), 409, 'IDEMPOTENCY_IN_PROGRESS');
  });
});

test('generations：未知模型、文本模型、坏 inputs 都被拒绝，任务不存在 404', async () => {
  const token = await d.login();
  await expectError(await d.submit(token, { modelId: 'nope', inputs: {} }), 404, 'error.model_not_found');
  await errCode(await d.submit(token, { modelId: 'fake-chat', inputs: {} }), 400, 'INVALID_REQUEST');
  await errCode(await d.submit(token, { modelId: 'fake-image', inputs: [] }), 400, 'INVALID_REQUEST');
  await errCode(await d.submit(token, { modelId: 'fake-image', inputs: null }), 400, 'INVALID_REQUEST');
  const noInputs = await d.submit(token, { modelId: 'fake-image' });
  assert.equal(noInputs.status, 200, 'inputs 缺省等价于 {}');
  await errCode(await d.call('GET', '/generations/missing', { token }), 404, 'GENERATION_NOT_FOUND');
});

test('未知路径：任何未匹配路径都是 404 NOT_FOUND；前缀内先鉴权（无令牌 401），前缀外不看令牌', async () => {
  const token = await d.login();
  await errCode(await d.call('GET', '/unknown', { token }), 404, 'NOT_FOUND');
  await errCode(await d.call('POST', '/generations/x/y', { token }), 404, 'NOT_FOUND');
  for (const url of ['/api/v1/desktop', '/unknown', '/', '/api/v1', '/api/v1/other/me']) {
    for (const headers of [{}, { authorization: `Bearer ${token}` }]) {
      await errCode(await fetch(d.origin + url, { headers, redirect: 'manual' }), 404, 'NOT_FOUND');
    }
  }
  await errCode(await d.call('GET', '/', { token }), 404, 'NOT_FOUND');
  await expectError(await d.call('GET', '/'), 401, 'error.token_invalid');
  await expectError(await d.call('GET', '/unknown'), 401, 'error.token_invalid');
  await expectError(await d.call('GET', '/unknown', { token: 'web_sometoken' }), 401, 'error.token_invalid');
});

test('故障：余额不足（注入与自然耗尽）返回 400 INSUFFICIENT_BALANCE，都不冻结', async () => {
  const token = await d.login();
  const b0 = await d.balance(token);
  await expectError(await d.submit(token, { modelId: 'fake-image', inputs: {} }, { query: '?fault=insufficient_balance' }), 400, 'error.insufficient_balance');
  assert.equal(await d.balance(token), b0);

  await withCloud({ credits: 15 }, async (p) => {
    const t = await p.login();
    assert.equal((await p.submit(t, { modelId: 'fake-image', inputs: {} })).status, 200);
    assert.equal(await p.balance(t), 5);
    await errCode(await p.submit(t, { modelId: 'fake-image', inputs: {} }), 400, 'INSUFFICIENT_BALANCE');
    await errCode(await p.submit(t, { modelId: 'fake-video', inputs: {} }), 400, 'INSUFFICIENT_BALANCE');
  });
  await withCloud({ fault: 'insufficient_balance' }, async (p) => {
    await errCode(await p.submit(await p.login(), { modelId: 'fake-image', inputs: {} }), 400, 'INSUFFICIENT_BALANCE');
  });
});

test('故障：上游报错，提交时 502 不冻结，轮询时任务 failed 并全额退回', async () => {
  const token = await d.login();
  const b0 = await d.balance(token);
  const e = await expectError(await d.submit(token, { modelId: 'fake-image', inputs: {} }, { query: '?fault=upstream_error' }), 502, 'error.upstream_failed');
  assert.equal(e.error.retryable, true);
  assert.equal(await d.balance(token), b0);

  const sub = await (await d.submit(token, { modelId: 'fake-image', inputs: {} })).json();
  assert.equal(await d.balance(token), b0 - 10);
  const failed = await (await d.call('GET', `/generations/${sub.id}`, { token, query: '?fault=upstream_error' })).json();
  assert.equal(failed.status, 'failed');
  assert.equal(failed.error.code, 'UPSTREAM_FAILED');
  assert.equal(failed.error.retryable, true);
  assert.equal(failed.creditsCharged, 0);
  assert.equal(await d.balance(token), b0, '失败任务全额退回');
  const again = await (await d.call('GET', `/generations/${sub.id}`, { token })).json();
  assert.equal(again.status, 'failed', '失败是终态');
  assert.equal(await d.balance(token), b0, '重复轮询不重复退款');
  // 同键重放只会得到同一个失败任务
  assert.equal((await (await d.submit(token, { modelId: 'fake-image', inputs: {} }, { key: 'redo-1' })).json()).status, 'processing');
});

test('故障：任务一直处理中（查询参数与 --fault 两种方式）', async () => {
  const token = await d.login();
  const sub = await (await d.submit(token, { modelId: 'fake-image', inputs: {} }, { query: '?fault=stuck' })).json();
  for (let i = 0; i < 5; i++) {
    const g = await (await d.call('GET', `/generations/${sub.id}`, { token })).json();
    assert.equal(g.status, 'processing');
    assert.ok(g.pollAfterMs > 0);
    assert.equal(g.creditsCharged, 10, 'processing 期 creditsCharged 是冻结额');
  }
  await withCloud({ fault: 'stuck' }, async (p) => {
    const t = await p.login();
    const s = await (await p.submit(t, { modelId: 'fake-image', inputs: {} })).json();
    for (let i = 0; i < 3; i++) assert.equal((await (await p.call('GET', `/generations/${s.id}`, { token: t })).json()).status, 'processing');
  });
});

test('chat：非流式对照示例，带用量；没有扣费响应头，响应结束后才扣费', async () => {
  const token = await d.login();
  const b0 = await d.balance(token);
  const res = await d.call('POST', '/v1/chat/completions', { token, body: ex('chat.request') });
  assert.equal(res.status, 200);
  assert.equal(res.headers.get('x-credits-charged'), null);
  const body = await res.json();
  assertShape(body, ex('chat.response'));
  assert.equal(body.usage.total_tokens, body.usage.prompt_tokens + body.usage.completion_tokens);
  assert.equal(await d.balance(token), b0 - 1);
  await expectError(await d.call('POST', '/v1/chat/completions', { token, body: { ...ex('chat.request'), model: 'fake-image' } }), 404, 'error.model_not_found');
  await expectError(await d.call('POST', '/v1/chat/completions', { token, body: { ...ex('chat.request'), model: 'nope' } }), 404, 'error.model_not_found');
  await expectError(await d.call('POST', '/v1/chat/completions', { token, body: ex('chat.request'), query: '?fault=insufficient_balance' }), 400, 'error.insufficient_balance');
  await expectError(await d.call('POST', '/v1/chat/completions', { token, body: ex('chat.request'), query: '?fault=upstream_error' }), 502, 'error.upstream_failed');
});

function parseSse(text) {
  return text.split('\n\n').filter(Boolean).map((block) => {
    assert.ok(block.startsWith('data: '), `事件应以 data: 开头：${block}`);
    return block.slice('data: '.length);
  });
}

test('chat：流式对照示例，结尾带用量再 [DONE]', async () => {
  const token = await d.login();
  const res = await d.call('POST', '/v1/chat/completions', { token, body: { ...ex('chat.request'), stream: true } });
  assert.equal(res.status, 200);
  assert.match(res.headers.get('content-type'), /text\/event-stream/);
  assert.equal(res.headers.get('x-credits-charged'), null);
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

test('chat：stream_abort 故障发完第一块就断开，按冻结额结算', async () => {
  await withCloud({ fault: 'stream_abort' }, async (p) => {
    const t = await p.login();
    const b0 = await p.balance(t);
    const res = await p.call('POST', '/v1/chat/completions', { token: t, body: { ...ex('chat.request'), stream: true } });
    assert.equal(res.status, 200);
    await assert.rejects(res.text(), '流应该被中途断开');
    assert.equal(await p.balance(t), b0 - 1);
  });
});

function multipart(filename, bytes, type = 'image/png') {
  const form = new FormData();
  form.set('file', new Blob([bytes], { type }), filename);
  return form;
}

test('uploads：对照示例，地址免令牌可读，24 小时过期', async () => {
  const token = await d.login();
  const bytes = Buffer.from('hello-upload');
  const res = await d.call('POST', '/uploads', { token, raw: multipart('a.png', bytes) });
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

test('uploads：略超上限 FILE_TOO_LARGE；没有 file 字段 INVALID_REQUEST；无令牌 401', async () => {
  const token = await d.login();
  await expectError(await d.call('POST', '/uploads', { token, raw: multipart('big.bin', Buffer.alloc(5000), 'application/octet-stream') }), 413, 'error.file_too_large');
  const form = new FormData();
  form.set('other', 'x');
  await errCode(await d.call('POST', '/uploads', { token, raw: form }), 400, 'INVALID_REQUEST');
  await expectError(await d.call('POST', '/uploads', { raw: multipart('a.png', Buffer.from('x')) }), 401, 'error.token_invalid');
});

test('uploads：远超上限（60 MiB）仍得到 413 FILE_TOO_LARGE，不断连', async () => {
  const token = await d.login();
  // fetch 会吞掉早到的响应，这里用 node:http 逐块写，和 Go 客户端的流式上传一样
  for (let round = 0; round < 3; round++) {
    const result = await new Promise((resolve) => {
      const boundary = 'xxBOUNDARYxx';
      const out = {};
      const req = httpRequest(`${d.base}/uploads`, {
        method: 'POST',
        headers: { authorization: `Bearer ${token}`, 'content-type': `multipart/form-data; boundary=${boundary}` },
      }, (res) => {
        let text = '';
        res.on('data', (c) => { text += c; });
        res.on('end', () => { out.status = res.statusCode; out.text = text; });
      });
      req.on('error', (err) => { out.err = err.code ?? String(err); });
      req.on('close', () => resolve(out));
      req.write(`--${boundary}\r\nContent-Disposition: form-data; name="file"; filename="huge.bin"\r\nContent-Type: application/octet-stream\r\n\r\n`);
      const chunk = Buffer.alloc(1 << 20);
      let sent = 0;
      const pump = () => {
        while (sent < 60) {
          sent += 1;
          if (!req.write(chunk)) {
            req.once('drain', pump);
            return;
          }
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

test('请求日志不含令牌、授权码、请求体、查询串，也不含上传文件的下载路径', async () => {
  const secretBody = 'SECRET-PROMPT-DO-NOT-LOG';
  const c = await d.issueCode({ state: 'SECRET-STATE' });
  const token = (await (await d.exchange(c)).json()).accessToken;
  await d.submit(token, { modelId: 'fake-image', inputs: { prompt: secretBody } }, { key: 'SECRET-IDEM-KEY', query: '?fault=stuck' });
  await d.call('GET', '/me', { token });
  await d.call('POST', '/v1/chat/completions', { token, body: { model: 'fake-chat', messages: [{ role: 'user', content: secretBody }] } });
  const up = await (await d.call('POST', '/uploads', { token, raw: multipart('a.png', Buffer.from('x')) })).json();
  const uploadId = new URL(up.url).pathname.split('/').at(-1);
  assert.equal((await fetch(up.url)).status, 200);
  assert.equal((await fetch(new URL(up.url).origin + new URL(up.url).pathname.replace(uploadId, 'up_00000000'))).status, 404);

  const log = readFileSync(cloud.logPath, 'utf8');
  assert.ok(log.length > 0);
  for (const needle of [token, 'desk_', 'Bearer', secretBody, 'SECRET-STATE', 'SECRET-IDEM-KEY', c.code, 'authorization', uploadId, 'up_00000000']) {
    assert.ok(!log.includes(needle), `日志里不应出现 ${needle}`);
  }
  assert.ok(log.includes('/tmp/up_<redacted>'));
  for (const line of log.trim().split('\n')) {
    assert.deepEqual(Object.keys(JSON.parse(line)).filter((k) => !['ts', 'method', 'path', 'status', 'ms', 'fault'].includes(k)), []);
  }
  assert.ok(log.includes('"fault":"stuck"'));
});

test('命令行：打印监听地址和日志路径，只监听 127.0.0.1，--fault 对之后所有请求生效', async () => {
  const child = spawn(process.execPath, [join(ROOT, 'scripts', 'ratchet', 'fake-cloud.mjs'), '--fault', 'insufficient_balance'], { stdio: ['ignore', 'pipe', 'inherit'] });
  try {
    let out = '';
    await new Promise((resolve, reject) => {
      const timer = setTimeout(() => reject(new Error('启动超时')), 10_000);
      child.stdout.on('data', (chunk) => {
        out += chunk;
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
    assert.equal((await fetch(`${origin}${API}/me`)).status, 401);
    const p = driver(origin);
    await errCode(await p.submit(await p.login(), { modelId: 'fake-image', inputs: {} }), 400, 'INSUFFICIENT_BALANCE');
  } finally {
    child.kill('SIGTERM');
  }
});

test('参数解析：拒绝未知参数和未知故障名', () => {
  assert.throws(() => parseArgs(['--nope', '1']));
  assert.equal(parseArgs(['--polls', '3']).polls, 3);
  assert.equal(parseArgs(['--fault', 'stuck']).fault, 'stuck');
  assert.equal(parseArgs(['--token-ttl-ms', '0']).tokenTtlMs, 0);
  assert.throws(() => parseArgs(['--fault', 'no_such_fault']), /不认识的故障名/);
  assert.throws(() => parseArgs(['--token-ttl-ms', '-1']));
  assert.throws(() => parseArgs(['--fault']));
});
