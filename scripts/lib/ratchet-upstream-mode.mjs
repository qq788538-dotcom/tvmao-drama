#!/usr/bin/env node
// 验证实例的上游模式钉成「自填」（custom）。verify-f1.sh 建图前调用。
//
// 为什么：配了云端地址的全新数据目录默认是云端模式，没有本地模型可选，F1 在选模型处失败。
// 验证规则又要求验证实例必须配本机假云端地址，所以建图前要先把模式切到自填。
//
// 做什么：GET /api/v1/settings/general 读 upstreamMode。
//   - 是 custom：什么都不写。
//   - 是 cloud：PUT /api/v1/settings/upstream-mode {"mode":"custom"}（只写这一个设置，不建任何任务），再读回确认。
//   - 响应里没有 upstreamMode（旧代码没有这个概念，例如 main）：什么都不写，视为本来就是自填。
//
// 写操作只落到验证实例：端口和令牌只从 browser-mode.mjs 写的 state 文件取，并且要同时满足
//   0. state 里 ownDataDir 为 true：数据目录是 browser-mode 自己新建的临时目录（没传 --data-dir）。
//      传了 --data-dir（可能指到日常数据目录）时 ownDataDir 为 false，缺失也按 false：不写，报错退出，让人手工确认后自己切换；
//   1. 环境变量 MIAOJU_ENDPOINT_DIR 已设置且等于 state 里的 endpointDir（没设时 miaoju 连的是用户正在用的喵剧，拒绝）；
//   2. 该目录下的 cli-endpoint.json 是 browser-mode 写的（appVersion 为 ratchet-browser-mode）且端口等于 state 里的 sidecarPort；
//   3. 只连 127.0.0.1。
// 任何一条不满足都在发出第一个请求之前报错退出，什么都不改。令牌不进输出。
//
// 用法：MIAOJU_ENDPOINT_DIR=<endpointDir> node scripts/lib/ratchet-upstream-mode.mjs [--state .ratchet/state/browser-mode.json]
// 输出一行 JSON：{"action":"none|switched|skipped-no-upstream-mode","before":…,"after":…,"requests":["GET …","PUT …"]}。
// 退出码：0 = 实例处于自填（或没有上游模式概念）；1 = 失败。
import { readFileSync, realpathSync } from 'node:fs';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';

const ROOT = resolve(dirname(fileURLToPath(import.meta.url)), '..', '..');
const GENERAL = '/api/v1/settings/general';
const MODE = '/api/v1/settings/upstream-mode';
const BROWSER_MODE_APP = 'ratchet-browser-mode';

/** 确认 state 描述的是本次 browser-mode 起的验证实例，否则抛错。返回 {port, token}。 */
export function resolveTarget(state, env, readJson = (p) => JSON.parse(readFileSync(p, 'utf8'))) {
  if (!state || state.ownDataDir !== true) {
    throw new Error('数据目录不是 browser-mode 新建的临时目录，脚本不会改它的上游模式，请手工确认后自己切换');
  }
  const dir = state && state.endpointDir;
  if (!dir) throw new Error('state 里没有 endpointDir：不是 browser-mode 写的状态文件');
  if (!env.MIAOJU_ENDPOINT_DIR) {
    throw new Error('没设 MIAOJU_ENDPOINT_DIR：不设时 miaoju 连的是用户正在用的喵剧，拒绝对它写任何设置');
  }
  if (resolve(env.MIAOJU_ENDPOINT_DIR) !== resolve(dir)) {
    throw new Error('MIAOJU_ENDPOINT_DIR 和 state 里的 endpointDir 不是同一个目录：拒绝写设置');
  }
  const ep = readJson(join(dir, 'cli-endpoint.json'));
  if (ep.appVersion !== BROWSER_MODE_APP) throw new Error('endpointDir 里的地址文件不是 browser-mode 写的：拒绝写设置');
  if (!Number.isInteger(state.sidecarPort) || ep.port !== state.sidecarPort) {
    throw new Error('state 的 sidecarPort 和地址文件里的端口对不上：拒绝写设置');
  }
  const token = new URL(state.url).searchParams.get('ratchet_token');
  if (!token) throw new Error('state 的 url 里没有 ratchet_token');
  return { port: state.sidecarPort, token };
}

/**
 * 把验证实例钉成自填模式。fetchFn 可注入（测试用）。
 * 读到非 2xx（旧代码上没有 settings/general 的 404 除外）一律抛错，不吞。
 */
export async function ensureCustomMode(state, { env = process.env, fetchFn = fetch, readJson } = {}) {
  const { port, token } = resolveTarget(state, env, readJson);
  const base = `http://127.0.0.1:${port}`;
  const requests = [];
  const call = async (method, path, body) => {
    requests.push(`${method} ${path}`);
    const res = await fetchFn(base + path, {
      method,
      headers: { Authorization: `Bearer ${token}`, ...(body ? { 'Content-Type': 'application/json' } : {}) },
      body: body ? JSON.stringify(body) : undefined,
    });
    const text = await res.text();
    let json = null;
    try {
      json = text ? JSON.parse(text) : null;
    } catch {
      // 非 JSON：交给下面按状态码处理
    }
    return { status: res.status, json };
  };

  const first = await call('GET', GENERAL);
  if (first.status === 404) return { action: 'skipped-no-upstream-mode', before: null, after: null, requests };
  if (first.status !== 200 || !first.json) throw new Error(`读 ${GENERAL} 失败（HTTP ${first.status}）`);
  const before = first.json.upstreamMode;
  if (before === undefined) return { action: 'skipped-no-upstream-mode', before: null, after: null, requests };
  if (before === 'custom') return { action: 'none', before, after: before, requests };
  if (before !== 'cloud') throw new Error(`读到不认识的上游模式：${JSON.stringify(before)}`);

  const put = await call('PUT', MODE, { mode: 'custom' });
  if (put.status !== 200) throw new Error(`切到自填失败（HTTP ${put.status}）`);
  const again = await call('GET', GENERAL);
  const after = again.json && again.json.upstreamMode;
  if (again.status !== 200 || after !== 'custom') throw new Error(`切换后读回的模式不是 custom：${JSON.stringify(after)}`);
  return { action: 'switched', before, after, requests };
}

async function main() {
  const argv = process.argv.slice(2);
  const i = argv.indexOf('--state');
  const statePath = resolve(ROOT, i >= 0 && argv[i + 1] ? argv[i + 1] : '.ratchet/state/browser-mode.json');
  const state = JSON.parse(readFileSync(statePath, 'utf8'));
  const result = await ensureCustomMode(state);
  process.stdout.write(JSON.stringify(result) + '\n');
}

// 入口判断按真实路径比较：通过符号链接运行时 argv[1] 保留链接路径，import.meta.url 是物理路径，字符串比较会让 main 不执行。
function isEntry() {
  if (!process.argv[1]) return false;
  try {
    return realpathSync(process.argv[1]) === realpathSync(fileURLToPath(import.meta.url));
  } catch {
    return false;
  }
}

if (isEntry()) {
  main().catch((e) => {
    process.stderr.write(`[upstream-mode] ${e instanceof Error ? e.message : e}\n`);
    process.exit(1);
  });
}
