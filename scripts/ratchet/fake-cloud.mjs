#!/usr/bin/env node
// 本机假云端：按 docs/cloud-contract.md 实现全部桌面端接口，只监听 127.0.0.1，不连任何公网。
// 给验证用，不花钱：余额从 1000 起按固定价扣，产物是脚本里生成的极小字节。
//
// 用法：
//   node scripts/ratchet/fake-cloud.mjs [--port 0] [--log <文件>] [--polls 1] [--max-upload-bytes 20971520] [--credits 1000]
// 启动后打印两行：
//   fake cloud listening on http://127.0.0.1:<端口>
//   request log: <路径>
// 把 MIAOJU_CLOUD_ORIGIN 设成第一行的地址即可。Ctrl-C 或 SIGTERM 退出。
//
// 故障注入：任何请求加 ?fault=insufficient_credits|upstream_error|token_expired|stuck，语义见契约文档末节。
// 请求日志只记时间、方法、路径、状态码、耗时、故障名，不记令牌、请求头、请求体和查询串。
import { createHash, randomBytes } from 'node:crypto';
import { appendFileSync, mkdtempSync, writeFileSync } from 'node:fs';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

const API = '/api/v1/desktop';
const DAY_MS = 24 * 3600 * 1000;
const FAULTS = new Set(['insufficient_credits', 'upstream_error', 'token_expired', 'stuck']);

const MODELS = [
  {
    modelId: 'fake-image', type: 'image', name: '假图像模型', price: 10, priceNote: '10 积分/张',
    uiSchema: {
      ratio: { label: '比例', options: [{ value: '1:1', label: '1:1' }, { value: '16:9', label: '16:9' }], default: '1:1' },
    },
    inputLimits: { image: { min: 0, max: 4 } },
  },
  {
    modelId: 'fake-video', type: 'video', name: '假视频模型', price: 100, priceNote: '100 积分/条',
    uiSchema: {
      duration: { label: '时长', options: [{ value: 5, label: '5 秒' }, { value: 10, label: '10 秒' }], default: 5 },
    },
    inputLimits: { image: { min: 0, max: 2 }, video: { max: 0 } },
  },
  {
    modelId: 'fake-audio', type: 'audio', name: '假音频模型', price: 20, priceNote: '20 积分/条',
    uiSchema: {},
    inputLimits: {},
  },
  {
    modelId: 'fake-chat', type: 'text', name: '假对话模型', price: 1, priceNote: '1 积分/次',
    uiSchema: {},
    inputLimits: {},
  },
];

const ERRORS = {
  TOKEN_INVALID: [401, false, '令牌无效'],
  TOKEN_EXPIRED: [401, false, '令牌已过期，请重新登录'],
  INSUFFICIENT_CREDITS: [402, false, '积分不足'],
  MODEL_NOT_FOUND: [404, false, '模型不存在'],
  GENERATION_NOT_FOUND: [404, false, '任务不存在'],
  UPSTREAM_FAILED: [502, true, '上游模型服务出错'],
  FILE_TOO_LARGE: [413, false, '文件超过上限'],
  INVALID_REQUEST: [400, false, '请求参数有误'],
  CODE_INVALID: [400, false, '授权码无效'],
  IDEMPOTENCY_CONFLICT: [409, false, '同一个幂等键带了不同的模型或参数'],
};

class ApiError extends Error {
  constructor(code, message) {
    super(message ?? ERRORS[code][2]);
    this.code = code;
  }
}

function errorBody(code, message) {
  const [, retryable, dflt] = ERRORS[code];
  return { error: { code, message: message ?? dflt, retryable } };
}

// ---- 固定产物：全在脚本里生成，仓库里没有二进制文件 ----

function crc32(buf) {
  let c;
  let crc = 0xffffffff;
  for (const b of buf) {
    c = (crc ^ b) & 0xff;
    for (let k = 0; k < 8; k++) c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1;
    crc = (crc >>> 8) ^ c;
  }
  return (crc ^ 0xffffffff) >>> 0;
}

function pngChunk(type, data) {
  const len = Buffer.alloc(4);
  len.writeUInt32BE(data.length);
  const body = Buffer.concat([Buffer.from(type, 'ascii'), data]);
  const crc = Buffer.alloc(4);
  crc.writeUInt32BE(crc32(body));
  return Buffer.concat([len, body, crc]);
}

function makePng() {
  const ihdr = Buffer.alloc(13);
  ihdr.writeUInt32BE(1, 0);
  ihdr.writeUInt32BE(1, 4);
  ihdr.set([8, 6, 0, 0, 0], 8); // 8 位 RGBA
  const raw = Buffer.from([0, 0xff, 0x66, 0x99, 0xff]); // 过滤字节 + 一个像素
  // zlib 未压缩块：头 78 01，最终块标记 01，长度与反码，数据，adler32
  let a = 1;
  let b = 0;
  for (const v of raw) {
    a = (a + v) % 65521;
    b = (b + a) % 65521;
  }
  const adler = Buffer.alloc(4);
  adler.writeUInt32BE(((b << 16) | a) >>> 0);
  const len = Buffer.alloc(4);
  len.writeUInt16LE(raw.length, 0);
  len.writeUInt16LE(~raw.length & 0xffff, 2);
  const idat = Buffer.concat([Buffer.from([0x78, 0x01, 0x01]), len, raw, adler]);
  return Buffer.concat([
    Buffer.from([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]),
    pngChunk('IHDR', ihdr),
    pngChunk('IDAT', idat),
    pngChunk('IEND', Buffer.alloc(0)),
  ]);
}

function mp4Box(type, payload = Buffer.alloc(0)) {
  const head = Buffer.alloc(8);
  head.writeUInt32BE(8 + payload.length);
  head.write(type, 4, 'ascii');
  return Buffer.concat([head, payload]);
}

// 占位容器：只有 ftyp 与空 mdat，足以让按 Content-Type 与魔数识别的代码通过，不保证可播放。
function makeMp4() {
  const ftyp = Buffer.concat([Buffer.from('isom'), Buffer.from([0, 0, 2, 0]), Buffer.from('isomiso2mp41')]);
  return Buffer.concat([mp4Box('ftyp', ftyp), mp4Box('free'), mp4Box('mdat')]);
}

// 合法 WAV：8 kHz、单声道、8 位、0.1 秒静音。
function makeWav() {
  const samples = Buffer.alloc(800, 0x80);
  const h = Buffer.alloc(44);
  h.write('RIFF', 0, 'ascii');
  h.writeUInt32LE(36 + samples.length, 4);
  h.write('WAVEfmt ', 8, 'ascii');
  h.writeUInt32LE(16, 16);
  h.writeUInt16LE(1, 20);
  h.writeUInt16LE(1, 22);
  h.writeUInt32LE(8000, 24);
  h.writeUInt32LE(8000, 28);
  h.writeUInt16LE(1, 32);
  h.writeUInt16LE(8, 34);
  h.write('data', 36, 'ascii');
  h.writeUInt32LE(samples.length, 40);
  return Buffer.concat([h, samples]);
}

const FIXTURES = {
  image: { path: '/fixtures/sample.png', contentType: 'image/png', bytes: makePng() },
  video: { path: '/fixtures/sample.mp4', contentType: 'video/mp4', bytes: makeMp4() },
  audio: { path: '/fixtures/sample.wav', contentType: 'audio/wav', bytes: makeWav() },
};

// ---- 请求读取 ----

async function readBody(req, limit) {
  const declared = Number(req.headers['content-length'] ?? 0);
  if (declared > limit) throw new ApiError('FILE_TOO_LARGE');
  const chunks = [];
  let total = 0;
  for await (const chunk of req) {
    total += chunk.length;
    if (total > limit) throw new ApiError('FILE_TOO_LARGE');
    chunks.push(chunk);
  }
  return Buffer.concat(chunks);
}

async function readJson(req) {
  let buf;
  try {
    buf = await readBody(req, 1 << 20);
  } catch (e) {
    if (e instanceof ApiError) throw new ApiError('INVALID_REQUEST', '请求体过大');
    throw e;
  }
  try {
    const v = JSON.parse(buf.toString('utf8'));
    if (v === null || typeof v !== 'object' || Array.isArray(v)) throw new Error('not object');
    return v;
  } catch {
    throw new ApiError('INVALID_REQUEST', '请求体不是 JSON 对象');
  }
}

function isLoopbackRedirect(raw) {
  try {
    const u = new URL(raw);
    return u.protocol === 'http:' && ['127.0.0.1', 'localhost', '[::1]'].includes(u.hostname) && u.port !== '';
  } catch {
    return false;
  }
}

function sha256b64url(s) {
  return createHash('sha256').update(s).digest('base64url');
}

// ---- 假云端 ----

export function parseArgs(argv) {
  const opts = { port: 0, log: '', polls: 1, maxUploadBytes: 20 * 1024 * 1024, credits: 1000 };
  const num = (flag, v) => {
    const n = Number(v);
    if (!Number.isInteger(n) || n < 0) throw new Error(`${flag} 需要非负整数`);
    return n;
  };
  for (let i = 0; i < argv.length; i++) {
    const flag = argv[i];
    const val = argv[i + 1];
    if (flag === '--port') opts.port = num(flag, val);
    else if (flag === '--log') opts.log = val ?? '';
    else if (flag === '--polls') opts.polls = num(flag, val);
    else if (flag === '--max-upload-bytes') opts.maxUploadBytes = num(flag, val);
    else if (flag === '--credits') opts.credits = num(flag, val);
    else throw new Error(`未知参数 ${flag}`);
    i++;
  }
  return opts;
}

export async function startFakeCloud(options = {}) {
  const opts = { port: 0, log: '', polls: 1, maxUploadBytes: 20 * 1024 * 1024, credits: 1000, ...options };
  const logPath = opts.log || join(mkdtempSync(join(tmpdir(), 'fake-cloud-')), 'requests.log');
  writeFileSync(logPath, '');

  const user = { id: 'u_fake_1', email: 'fake@example.test', credits: opts.credits };
  const tokens = new Map(); // 令牌 -> 受众
  const codes = new Map(); // 授权码 -> { challenge, redirectUri }
  const generations = new Map();
  const idempotency = new Map(); // 幂等键 -> { fingerprint, id }
  const uploads = new Map();
  let genSeq = 0;
  let chatSeq = 0;
  let origin = '';

  const tokenExpiry = () => new Date(Date.now() + DAY_MS).toISOString();

  function authenticate(req, fault) {
    const m = /^Bearer (\S+)$/.exec(req.headers.authorization ?? '');
    if (!m || tokens.get(m[1]) !== 'desktop') throw new ApiError('TOKEN_INVALID');
    if (fault === 'token_expired') throw new ApiError('TOKEN_EXPIRED');
  }

  function findModel(id) {
    return MODELS.find((m) => m.modelId === id);
  }

  function generationView(g) {
    return {
      id: g.id,
      modelId: g.modelId,
      status: g.status,
      outputs: g.status === 'succeeded' ? g.outputs : [],
      creditsCharged: g.status === 'failed' ? 0 : g.price,
      error: g.error,
      pollAfterMs: g.status === 'processing' ? 200 : 0,
      createdAt: g.createdAt,
      updatedAt: g.updatedAt,
    };
  }

  function buildOutputs(model, params) {
    const f = FIXTURES[model.type];
    if (params?.inline === true) {
      return [{ kind: model.type, contentType: f.contentType, dataBase64: f.bytes.toString('base64') }];
    }
    return [{ kind: model.type, contentType: f.contentType, url: `${origin}${f.path}` }];
  }

  function advance(g, fault) {
    if (g.status !== 'processing') return;
    g.polled += 1;
    const now = new Date().toISOString();
    if (fault === 'upstream_error') {
      g.status = 'failed';
      g.error = errorBody('UPSTREAM_FAILED').error;
      user.credits += g.price;
      g.updatedAt = now;
    } else if (!g.stuck && g.polled > opts.polls) {
      g.status = 'succeeded';
      g.updatedAt = now;
    }
  }

  async function handleLogin(url, res) {
    const redirectUri = url.searchParams.get('redirect_uri') ?? '';
    const state = url.searchParams.get('state') ?? '';
    if (!isLoopbackRedirect(redirectUri) || !state) throw new ApiError('INVALID_REQUEST', 'redirect_uri 必须是本机回环地址且带 state');
    const code = `code_${randomBytes(8).toString('hex')}`;
    codes.set(code, { challenge: url.searchParams.get('code_challenge') ?? '', redirectUri });
    const back = new URL(redirectUri);
    back.searchParams.set('code', code);
    back.searchParams.set('state', state);
    res.writeHead(302, { location: back.toString() });
    res.end();
  }

  async function handleExchange(req) {
    const body = await readJson(req);
    const { code, state, redirectUri, codeVerifier } = body;
    if (typeof code !== 'string' || !code) throw new ApiError('INVALID_REQUEST', '缺少 code');
    if (typeof state !== 'string' || !state) throw new ApiError('INVALID_REQUEST', '缺少 state');
    const issued = codes.get(code);
    if (issued) {
      codes.delete(code);
      if (typeof redirectUri === 'string' && redirectUri && redirectUri !== issued.redirectUri) throw new ApiError('CODE_INVALID');
      if (issued.challenge && (typeof codeVerifier !== 'string' || sha256b64url(codeVerifier) !== issued.challenge)) {
        throw new ApiError('CODE_INVALID', 'PKCE 校验失败');
      }
    }
    const token = `desk_${randomBytes(16).toString('hex')}`;
    tokens.set(token, 'desktop');
    return {
      status: 200,
      body: {
        token,
        tokenType: 'Bearer',
        audience: 'desktop',
        expiresAt: tokenExpiry(),
        state,
        user: { id: user.id, email: user.email, credits: user.credits },
      },
    };
  }

  async function handleModelsEstimate(req) {
    const body = await readJson(req);
    if (typeof body.modelId !== 'string' || !body.modelId) throw new ApiError('INVALID_REQUEST', '缺少 modelId');
    const model = findModel(body.modelId);
    if (!model) throw new ApiError('MODEL_NOT_FOUND');
    return { status: 200, body: { modelId: model.modelId, credits: model.price } };
  }

  async function handleSubmit(req, fault) {
    const body = await readJson(req);
    const { modelId, params, idempotencyKey } = body;
    if (typeof modelId !== 'string' || !modelId) throw new ApiError('INVALID_REQUEST', '缺少 modelId');
    if (typeof idempotencyKey !== 'string' || !idempotencyKey) throw new ApiError('INVALID_REQUEST', '缺少 idempotencyKey');
    if (params !== undefined && (params === null || typeof params !== 'object' || Array.isArray(params))) {
      throw new ApiError('INVALID_REQUEST', 'params 必须是对象');
    }
    const model = findModel(modelId);
    if (!model) throw new ApiError('MODEL_NOT_FOUND');
    if (model.type === 'text') throw new ApiError('INVALID_REQUEST', '文本模型请用 /v1/chat/completions');

    const fingerprint = JSON.stringify([modelId, params ?? {}]);
    const prior = idempotency.get(idempotencyKey);
    if (prior) {
      if (prior.fingerprint !== fingerprint) throw new ApiError('IDEMPOTENCY_CONFLICT');
      return { status: 200, headers: { 'idempotent-replayed': 'true' }, body: generationView(generations.get(prior.id)) };
    }

    if (fault === 'upstream_error') throw new ApiError('UPSTREAM_FAILED');
    if (fault === 'insufficient_credits' || user.credits < model.price) throw new ApiError('INSUFFICIENT_CREDITS');

    user.credits -= model.price;
    const now = new Date().toISOString();
    const g = {
      id: `gen_${++genSeq}`,
      modelId,
      status: 'processing',
      price: model.price,
      outputs: buildOutputs(model, params),
      error: null,
      polled: 0,
      stuck: fault === 'stuck',
      createdAt: now,
      updatedAt: now,
    };
    generations.set(g.id, g);
    idempotency.set(idempotencyKey, { fingerprint, id: g.id });
    return { status: 200, body: generationView(g) };
  }

  function handleGetGeneration(id, fault) {
    const g = generations.get(id);
    if (!g) throw new ApiError('GENERATION_NOT_FOUND');
    advance(g, fault);
    return { status: 200, body: generationView(g) };
  }

  async function handleChat(req, res, fault) {
    const body = await readJson(req);
    if (typeof body.model !== 'string' || !body.model) throw new ApiError('INVALID_REQUEST', '缺少 model');
    if (!Array.isArray(body.messages) || body.messages.length === 0) throw new ApiError('INVALID_REQUEST', '缺少 messages');
    const model = findModel(body.model);
    if (!model || model.type !== 'text') throw new ApiError('MODEL_NOT_FOUND');
    if (fault === 'upstream_error') throw new ApiError('UPSTREAM_FAILED');
    if (fault === 'insufficient_credits' || user.credits < model.price) throw new ApiError('INSUFFICIENT_CREDITS');
    user.credits -= model.price;

    const reply = ['你好，', '这是假云端的', '固定回复。'];
    const promptChars = body.messages.reduce((n, m) => n + String(m?.content ?? '').length, 0);
    const promptTokens = Math.max(1, Math.ceil(promptChars / 4));
    const completionTokens = reply.length;
    const usage = { prompt_tokens: promptTokens, completion_tokens: completionTokens, total_tokens: promptTokens + completionTokens };
    const id = `chatcmpl-${++chatSeq}`;
    const created = Math.floor(Date.now() / 1000);
    const base = { id, created, model: model.modelId };
    const headers = { 'x-credits-charged': String(model.price) };

    if (body.stream === true) {
      res.writeHead(200, { 'content-type': 'text/event-stream', 'cache-control': 'no-cache', ...headers });
      const send = (obj) => res.write(`data: ${typeof obj === 'string' ? obj : JSON.stringify(obj)}\n\n`);
      const chunk = (delta, finish, extra = {}) => ({
        ...base, object: 'chat.completion.chunk', choices: [{ index: 0, delta, finish_reason: finish }], ...extra,
      });
      send(chunk({ role: 'assistant', content: reply[0] }, null));
      for (const part of reply.slice(1)) send(chunk({ content: part }, null));
      send(chunk({}, 'stop'));
      send({ ...base, object: 'chat.completion.chunk', choices: [], usage });
      send('[DONE]');
      res.end();
      return null;
    }
    return {
      status: 200,
      headers,
      body: {
        ...base,
        object: 'chat.completion',
        choices: [{ index: 0, message: { role: 'assistant', content: reply.join('') }, finish_reason: 'stop' }],
        usage,
      },
    };
  }

  async function handleUpload(req) {
    const ctype = req.headers['content-type'] ?? '';
    if (!ctype.startsWith('multipart/form-data')) throw new ApiError('INVALID_REQUEST', '需要 multipart/form-data');
    // 留 1 MiB 给 multipart 边界与表单头，文件本身的上限在解析后再卡一次
    const buf = await readBody(req, opts.maxUploadBytes + (1 << 20)).catch((e) => {
      if (e instanceof ApiError) throw new ApiError('FILE_TOO_LARGE', `文件超过 ${opts.maxUploadBytes} 字节上限`);
      throw e;
    });
    let form;
    try {
      form = await new Response(buf, { headers: { 'content-type': ctype } }).formData();
    } catch {
      throw new ApiError('INVALID_REQUEST', 'multipart 解析失败');
    }
    const file = form.get('file');
    if (!file || typeof file === 'string') throw new ApiError('INVALID_REQUEST', '缺少 file 字段');
    if (file.size > opts.maxUploadBytes) throw new ApiError('FILE_TOO_LARGE', `文件超过 ${opts.maxUploadBytes} 字节上限`);
    const bytes = Buffer.from(await file.arrayBuffer());
    const id = `up_${randomBytes(8).toString('hex')}`;
    const contentType = file.type || 'application/octet-stream';
    const expires = Date.now() + DAY_MS;
    uploads.set(id, { bytes, contentType, expires });
    return {
      status: 200,
      body: { url: `${origin}/tmp/${id}`, expiresAt: new Date(expires).toISOString(), size: bytes.length, contentType },
    };
  }

  function serveStatic(url, res) {
    for (const f of Object.values(FIXTURES)) {
      if (url.pathname === f.path) {
        res.writeHead(200, { 'content-type': f.contentType, 'content-length': f.bytes.length });
        res.end(f.bytes);
        return true;
      }
    }
    const m = /^\/tmp\/(up_[0-9a-f]+)$/.exec(url.pathname);
    if (m) {
      const up = uploads.get(m[1]);
      if (!up || up.expires < Date.now()) {
        res.writeHead(404, { 'content-type': 'text/plain' });
        res.end('not found');
      } else {
        res.writeHead(200, { 'content-type': up.contentType, 'content-length': up.bytes.length });
        res.end(up.bytes);
      }
      return true;
    }
    return false;
  }

  async function route(req, res, url, fault) {
    if (req.method === 'GET' && serveStatic(url, res)) return null;
    if (!url.pathname.startsWith(`${API}/`)) throw Object.assign(new ApiError('INVALID_REQUEST', '未知路径'), { http: 404 });
    const path = url.pathname.slice(API.length);
    const is = (method, p) => req.method === method && path === p;

    if (is('GET', '/auth/login')) {
      await handleLogin(url, res);
      return null;
    }
    if (is('POST', '/auth/exchange')) return handleExchange(req);

    authenticate(req, fault);
    if (is('GET', '/me')) return { status: 200, body: { id: user.id, email: user.email, credits: user.credits } };
    if (is('GET', '/models')) {
      const data = MODELS.map(({ modelId, type, name, priceNote, uiSchema, inputLimits }) => ({
        modelId, type, name, priceNote, uiSchema, inputLimits,
      }));
      return { status: 200, body: { data } };
    }
    if (is('POST', '/models/estimate')) return handleModelsEstimate(req);
    if (is('POST', '/generations')) return handleSubmit(req, fault);
    const gm = /^\/generations\/([^/]+)$/.exec(path);
    if (req.method === 'GET' && gm) return handleGetGeneration(decodeURIComponent(gm[1]), fault);
    if (is('POST', '/v1/chat/completions')) return handleChat(req, res, fault);
    if (is('POST', '/uploads')) return handleUpload(req);
    throw Object.assign(new ApiError('INVALID_REQUEST', '未知接口'), { http: 404 });
  }

  const server = createServer(async (req, res) => {
    const started = Date.now();
    const url = new URL(req.url ?? '/', 'http://127.0.0.1');
    const faultParam = url.searchParams.get('fault') ?? '';
    const fault = FAULTS.has(faultParam) ? faultParam : '';
    res.on('finish', () => {
      const line = { ts: new Date().toISOString(), method: req.method, path: url.pathname, status: res.statusCode, ms: Date.now() - started };
      if (fault) line.fault = fault;
      appendFileSync(logPath, `${JSON.stringify(line)}\n`);
    });
    try {
      const out = await route(req, res, url, fault);
      if (out === null) return;
      res.writeHead(out.status, { 'content-type': 'application/json; charset=utf-8', ...out.headers });
      res.end(JSON.stringify(out.body));
    } catch (e) {
      if (res.headersSent) {
        res.destroy();
        return;
      }
      if (!(e instanceof ApiError)) {
        res.writeHead(500, { 'content-type': 'application/json' });
        res.end(JSON.stringify({ error: { code: 'INTERNAL', message: '假云端内部错误', retryable: false } }));
        return;
      }
      res.writeHead(e.http ?? ERRORS[e.code][0], { 'content-type': 'application/json; charset=utf-8' });
      res.end(JSON.stringify(errorBody(e.code, e.message)));
    }
  });

  await new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(opts.port, '127.0.0.1', resolve);
  });
  origin = `http://127.0.0.1:${server.address().port}`;

  return {
    origin,
    logPath,
    models: MODELS.map((m) => m.modelId),
    close: () => new Promise((resolve) => {
      server.closeAllConnections?.();
      server.close(() => resolve());
    }),
  };
}

if (process.argv[1] && fileURLToPath(import.meta.url) === process.argv[1]) {
  let cloud;
  try {
    cloud = await startFakeCloud(parseArgs(process.argv.slice(2)));
  } catch (e) {
    process.stderr.write(`[fake-cloud] 启动失败：${e.message}\n`);
    process.exit(1);
  }
  process.stdout.write(`fake cloud listening on ${cloud.origin}\n`);
  process.stdout.write(`request log: ${cloud.logPath}\n`);
  const stop = async () => {
    await cloud.close();
    process.exit(0);
  };
  process.on('SIGINT', stop);
  process.on('SIGTERM', stop);
}
