// 上游模式在前端的样子：sidecar 的 /models 响应里带 upstream 字段，说明当前是云端还是自填网关、是否已登录、列表是否可能已过期。
// 画布上的生成节点和模型中心都读它；自填模式下一切照旧（不拦、不提示）。
import { useEffect } from 'react';
import { useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query';
import { api, listRuntimeModels, type ModelConfig } from '@/shared/api';
import { openSettings } from './settingsModalStore';

export interface UpstreamStatus {
  mode: 'cloud' | 'custom';
  /** 只在云端模式下有意义：是否已登录云端账号。 */
  signedIn: boolean;
  /** 云端暂时取不到，列表是上次的，可能已过期。 */
  stale: boolean;
  /** 给用户看的原因：列表为空或已过期时说明为什么。 */
  notice: string;
  /** 库里存着 cloud，但没有配置云端，已按自填网关处理。 */
  cloudMissing: boolean;
}

export interface UpstreamSnapshot {
  models: ModelConfig[];
  upstream: UpstreamStatus;
}

export const UPSTREAM_STATUS_KEY = ['upstream-status'] as const;

const CUSTOM: UpstreamStatus = { mode: 'custom', signedIn: false, stale: false, notice: '', cloudMissing: false };

/** 旧 sidecar 没有 upstream 字段：等同自填模式。 */
export function normalizeStatus(raw: Partial<UpstreamStatus> | undefined | null): UpstreamStatus {
  if (!raw || raw.mode !== 'cloud') return { ...CUSTOM, cloudMissing: raw?.cloudMissing === true };
  return {
    mode: 'cloud',
    signedIn: raw.signedIn === true,
    stale: raw.stale === true,
    notice: typeof raw.notice === 'string' ? raw.notice : '',
    cloudMissing: false,
  };
}

export async function fetchUpstreamSnapshot(): Promise<UpstreamSnapshot> {
  const { data } = await api.get<{ data?: ModelConfig[]; upstream?: Partial<UpstreamStatus> }>('/models');
  return { models: data.data ?? [], upstream: normalizeStatus(data.upstream) };
}

export const CLOUD_SIGN_IN_LABEL = '登录后使用';
export const CLOUD_SUBMIT_COMING_SOON = '云端生成即将支持，暂时不能提交';
export const CLOUD_SUBMIT_NEEDS_SIGN_IN = '请先登录云端账号';
/** 与 sidecar 的 ErrCloudModeUnsupported 同一句：云端模式下尚未支持的入口统一给这句，不让云端用户去模型中心配置。 */
export const CLOUD_MODE_UNSUPPORTED = '当前是云端模式，这项功能暂不支持云端，云端生成即将上线。要现在使用，请在「设置 → 模型中心 → 高级」里切换为自填网关';
export const UPSTREAM_STATUS_LOADING = '正在确认上游模式…';
export const UPSTREAM_STATUS_FAILED = '无法确认上游模式，正在自动重试';

/** 状态没取到时（加载中、取失败）每隔多久重取一次。 */
export const UPSTREAM_RETRY_MS = 3_000;
/** 云端已登录但目录为空或标了过期：与服务端对云端失败的 15 秒退避一致，云端一恢复就能尽快拿到列表。 */
export const UPSTREAM_CATALOG_RETRY_MS = 15_000;
/** 云端已登录且目录正常时的复查间隔。 */
export const UPSTREAM_STEADY_MS = 60_000;

export interface Gate {
  mode: 'cloud' | 'custom';
  /** 云端模式且未登录：模型选择处显示「登录后使用」，点了打开账号卡片。 */
  signInRequired: boolean;
  /** 提交按钮不可用：云端模式（本版本生成暂不可用），或上游模式还没确认（加载中、取失败）。原因在 submitHint。 */
  submitBlocked: boolean;
  submitHint: string;
  /** 云端列表可能已过期。 */
  stale: boolean;
  /** 列表为空或已过期时的说明。 */
  notice: string;
  /** 提交被拦时给用户看的说明：云端模式是与 sidecar 同一句的云端模式说明，状态未确认是「正在确认」或「无法确认」。没被拦时为空。 */
  blockedMessage: string;
}

/**
 * 状态 → 生成节点要怎么表现。纯函数。
 * 状态还没拿到（加载中，或取失败 failed）按「不可提交」处理：不知道是云端还是自填，就不能放行，更不能放行到云端。
 * 状态一返回，自填模式立刻和以前一样可以提交。
 */
export function gateOf(s: UpstreamStatus | undefined, failed = false): Gate {
  if (!s) {
    return {
      mode: 'custom', signInRequired: false, submitBlocked: true,
      submitHint: failed ? UPSTREAM_STATUS_FAILED : UPSTREAM_STATUS_LOADING, stale: false, notice: '',
      blockedMessage: failed ? UPSTREAM_STATUS_FAILED : UPSTREAM_STATUS_LOADING,
    };
  }
  if (s.mode !== 'cloud') {
    return { mode: 'custom', signInRequired: false, submitBlocked: false, submitHint: '', stale: false, notice: '', blockedMessage: '' };
  }
  return {
    mode: 'cloud',
    signInRequired: !s.signedIn,
    submitBlocked: true,
    submitHint: s.signedIn ? CLOUD_SUBMIT_COMING_SOON : CLOUD_SUBMIT_NEEDS_SIGN_IN,
    stale: s.stale,
    notice: s.notice,
    blockedMessage: CLOUD_MODE_UNSUPPORTED,
  };
}

/**
 * 切换模式的 PUT 响应 → 上游状态。切换成功就立刻用它更新缓存，不依赖随后那次刷新成功：
 * 已有 custom 缓存时切到 cloud 而刷新失败，按钮也得按 cloud 拦住，轮询也不能停。
 * 登录状态、列表这些响应里没有的，模式没变时沿用旧的，变了就按「还没取到」：云端先按未登录（拦着、3 秒一轮重取），列表清空。
 */
export function applyGeneralToSnapshot(old: UpstreamSnapshot | undefined, g: { upstreamMode?: string; cloudMissing?: boolean }): UpstreamSnapshot {
  const mode = g.upstreamMode === 'cloud' ? 'cloud' : 'custom';
  const same = old?.upstream.mode === mode;
  if (mode === 'cloud') {
    return {
      models: same ? old.models : [],
      upstream: same ? old.upstream : { mode: 'cloud', signedIn: false, stale: false, notice: '', cloudMissing: false },
    };
  }
  return { models: same ? old.models : [], upstream: { ...CUSTOM, cloudMissing: g.cloudMissing === true } };
}

/** 稳定序列化：对象键排序，键顺序不同的等价内容得到同一个串。 */
function stable(v: unknown): string {
  return JSON.stringify(v, (_k, x) =>
    x && typeof x === 'object' && !Array.isArray(x)
      ? Object.fromEntries(Object.entries(x as Record<string, unknown>).sort(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0)))
      : x,
  );
}

/** 会影响节点渲染的模型字段的摘要：类型、名称、参数表单（uiSchema）、输入限制（genControl）、价格说明、启用与排序。 */
export function modelDigest(m: ModelConfig): string {
  return stable([m.modelId, m.type, m.name, m.priceNote ?? '', m.uiSchema ?? null, m.genControl ?? null, m.enabled, m.hidden, m.sortOrder]);
}

/** 两次快照有没有变化：模式、登录、过期标记、说明文字、模型列表（含顺序、每个模型影响渲染的字段）任一不同都算变了。 */
export function snapshotChanged(a: UpstreamSnapshot, b: UpstreamSnapshot): boolean {
  const x = a.upstream;
  const y = b.upstream;
  if (x.mode !== y.mode || x.signedIn !== y.signedIn || x.stale !== y.stale || x.notice !== y.notice || x.cloudMissing !== y.cloudMissing) return true;
  if (a.models.length !== b.models.length) return true;
  return a.models.some((m, i) => modelDigest(m) !== modelDigest(b.models[i]));
}

const RUNTIME_MODELS_KEY = ['runtime-models'] as const;

/** 出错的查询：只重取有人在看、且当前没在请求的，已在途的不打断。 */
function refetchFailed(qc: QueryClient): void {
  for (const queryKey of [UPSTREAM_STATUS_KEY, RUNTIME_MODELS_KEY]) {
    void qc.refetchQueries(
      { queryKey: [...queryKey], type: 'active', predicate: (q) => q.state.status === 'error' && q.state.fetchStatus === 'idle' },
      { cancelRefetch: false },
    );
  }
}

const recoveryWatchers = new WeakMap<QueryClient, { count: number; stop: () => void }>();

/**
 * 上游状态和运行时模型查询出错后自己恢复，直到成功：每个 UPSTREAM_RETRY_MS 重取一次出错的查询，
 * 收到 online、窗口获得焦点、页面重新可见时立即重取一次。
 * 这两个查询都设了 networkMode 'always'，没有 React Query 默认的「重连后刷新」；自填模式成功后也不轮询，
 * 所以出错（例如本机 sidecar 暂时不可达）而重试耗尽之后，没有这一层就再也不会好。
 * 按 QueryClient 共享一个定时器和一组监听，最后一个使用者卸载时清理。成功后什么都不做，各模式回到原来的节奏。
 */
function watchRecovery(qc: QueryClient): () => void {
  if (typeof window === 'undefined') return () => {};
  let w = recoveryWatchers.get(qc);
  if (!w) {
    const run = () => refetchFailed(qc);
    const onVisible = () => {
      if (document.visibilityState !== 'hidden') run();
    };
    const timer = setInterval(run, UPSTREAM_RETRY_MS);
    window.addEventListener('online', run);
    window.addEventListener('focus', run);
    document.addEventListener('visibilitychange', onVisible);
    w = {
      count: 0,
      stop: () => {
        clearInterval(timer);
        window.removeEventListener('online', run);
        window.removeEventListener('focus', run);
        document.removeEventListener('visibilitychange', onVisible);
      },
    };
    recoveryWatchers.set(qc, w);
  }
  const shared = w;
  shared.count += 1;
  return () => {
    shared.count -= 1;
    if (shared.count === 0) {
      shared.stop();
      recoveryWatchers.delete(qc);
    }
  };
}

/**
 * 运行时模型目录（节点模型下拉、批量生视频、历史面板等）的唯一订阅入口，所有组件都用它，不要自己写 useQuery。
 * 自带 networkMode 'always'（发往本机 sidecar，系统离线不暂停）和出错自恢复：恢复监听挂在这里而不是 useUpstreamSnapshot，
 * 这样画布上只有剧本节点、没有任何上游状态订阅者时，批量生视频面板出错后同样能恢复。runtimeModels.entry.test.ts 盯着这一点。
 */
export function useRuntimeModels(staleTime = 60_000) {
  const qc = useQueryClient();
  useEffect(() => watchRecovery(qc), [qc]);
  return useQuery({ queryKey: [...RUNTIME_MODELS_KEY], queryFn: listRuntimeModels, networkMode: 'always', staleTime });
}

/** 当前上游状态和模型列表。云端模式下未登录时 3 秒查一次（用户在浏览器里登录完要尽快反映），已登录但目录为空或过期 15 秒一次，正常 1 分钟一次；状态还没拿到（首次加载慢、取失败）时也 3 秒重试，不会卡死。 */
export function useUpstreamSnapshot() {
  const qc = useQueryClient();
  useEffect(() => watchRecovery(qc), [qc]);
  return useQuery({
    queryKey: UPSTREAM_STATUS_KEY,
    queryFn: async ({ signal }) => {
      const prev = qc.getQueryData<UpstreamSnapshot>(UPSTREAM_STATUS_KEY);
      const next = await fetchUpstreamSnapshot();
      // 请求期间身份或模式变了、这次查询被取消：结果不会写进缓存，也不拿它去刷新别的查询。
      if (signal.aborted) return next;
      // 首次成功、登录、退出、切换模式、列表变过期、目录从空变为有：节点模型下拉用的 runtime-models 跟着刷新。
      // 首次成功也要刷：打开节点时 sidecar 短暂不可达，runtime-models 的首取和重试都失败了，之后恢复，它自己不会再取。
      // 已有快照且内容变了：先取消在途的旧请求再重取，否则会复用它，旧响应迟到时把旧状态下的模型留在界面上。
      if (prev && snapshotChanged(prev, next)) void qc.cancelQueries({ queryKey: [...RUNTIME_MODELS_KEY] });
      if (!prev || snapshotChanged(prev, next)) void qc.invalidateQueries({ queryKey: ['runtime-models'] });
      return next;
    },
    // 发往本机 sidecar 的查询：系统报告离线（没网、VPN 切换）不等于 sidecar 不可达，不能被暂停，否则自填用户的提交按钮会一直禁用。
    networkMode: 'always',
    staleTime: 10_000,
    retry: false,
    refetchOnWindowFocus: true,
    refetchInterval: (q) => {
      // 出错状态（不管有没有旧数据、什么模式）持续短间隔重试到成功；成功后回到各模式原来的节奏，自填模式不轮询。
      if (q.state.status === 'error') return UPSTREAM_RETRY_MS;
      const d = q.state.data;
      if (!d) return UPSTREAM_RETRY_MS;
      if (d.upstream.mode !== 'cloud') return false;
      if (!d.upstream.signedIn) return UPSTREAM_RETRY_MS;
      return d.upstream.stale || d.models.length === 0 ? UPSTREAM_CATALOG_RETRY_MS : UPSTREAM_STEADY_MS;
    },
  });
}

/** 生成节点用：当前模式下模型选择和提交按钮该怎么表现，以及「去登录」入口。 */
export function useUpstreamGate(): Gate & { openAccount: () => void } {
  const { data, isError } = useUpstreamSnapshot();
  return { ...gateOf(data?.upstream, isError), openAccount: () => openSettings('general') };
}
