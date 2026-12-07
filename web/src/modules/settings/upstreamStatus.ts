// 上游模式在前端的样子：sidecar 的 /models 响应里带 upstream 字段，说明当前是云端还是自填网关、是否已登录、列表是否可能已过期。
// 画布上的生成节点和模型中心都读它；自填模式下一切照旧（不拦、不提示）。
import { useQuery, useQueryClient } from '@tanstack/react-query';
import { api, type ModelConfig } from '@/shared/api';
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

export interface Gate {
  mode: 'cloud' | 'custom';
  /** 云端模式且未登录：模型选择处显示「登录后使用」，点了打开账号卡片。 */
  signInRequired: boolean;
  /** 云端模式：本版本生成按钮不可用（登录与否都一样），原因在 submitHint。 */
  submitBlocked: boolean;
  submitHint: string;
  /** 云端列表可能已过期。 */
  stale: boolean;
  /** 列表为空或已过期时的说明。 */
  notice: string;
}

/** 状态 → 生成节点要怎么表现。纯函数；没取到状态（加载中、取失败）和自填模式一样：不拦。 */
export function gateOf(s: UpstreamStatus | undefined): Gate {
  if (!s || s.mode !== 'cloud') {
    return { mode: 'custom', signInRequired: false, submitBlocked: false, submitHint: '', stale: false, notice: '' };
  }
  return {
    mode: 'cloud',
    signInRequired: !s.signedIn,
    submitBlocked: true,
    submitHint: s.signedIn ? CLOUD_SUBMIT_COMING_SOON : CLOUD_SUBMIT_NEEDS_SIGN_IN,
    stale: s.stale,
    notice: s.notice,
  };
}

function sameStatus(a: UpstreamStatus, b: UpstreamStatus): boolean {
  return a.mode === b.mode && a.signedIn === b.signedIn && a.stale === b.stale;
}

/** 当前上游状态和模型列表。云端模式下未登录时 3 秒查一次（用户在浏览器里登录完要尽快反映），已登录 1 分钟一次。 */
export function useUpstreamSnapshot() {
  const qc = useQueryClient();
  return useQuery({
    queryKey: UPSTREAM_STATUS_KEY,
    queryFn: async () => {
      const prev = qc.getQueryData<UpstreamSnapshot>(UPSTREAM_STATUS_KEY);
      const next = await fetchUpstreamSnapshot();
      // 登录、退出、切换模式、列表变过期：节点模型下拉用的 runtime-models 跟着刷新。
      if (prev && !sameStatus(prev.upstream, next.upstream)) void qc.invalidateQueries({ queryKey: ['runtime-models'] });
      return next;
    },
    staleTime: 10_000,
    retry: false,
    refetchOnWindowFocus: true,
    refetchInterval: (q) => {
      const u = q.state.data?.upstream;
      if (u?.mode !== 'cloud') return false;
      return u.signedIn ? 60_000 : 3_000;
    },
  });
}

/** 生成节点用：当前模式下模型选择和提交按钮该怎么表现，以及「去登录」入口。 */
export function useUpstreamGate(): Gate & { openAccount: () => void } {
  const { data } = useUpstreamSnapshot();
  return { ...gateOf(data?.upstream), openAccount: () => openSettings('general') };
}
