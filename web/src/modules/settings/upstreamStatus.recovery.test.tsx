// @vitest-environment jsdom
// 上游状态与运行时模型查询出错后的自恢复，以及快照比较要认出同 ID 模型的配置变化。
import { QueryClient, QueryClientProvider, useQuery } from '@tanstack/react-query';
import { act, render, renderHook } from '@testing-library/react';
import type { ReactNode } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { api, listRuntimeModels, type ModelConfig } from '@/shared/api';
import { UPSTREAM_RETRY_MS, snapshotChanged, useUpstreamSnapshot, type UpstreamSnapshot } from './upstreamStatus';

vi.mock('@/shared/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/shared/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn() }, listRuntimeModels: vi.fn() };
});

const model = (id: string, over: Partial<ModelConfig> = {}): ModelConfig => ({
  id: 1, type: 'image', name: id, modelId: id, basePath: '', enabled: true, hidden: false, sortOrder: 1, requestTemplate: {}, ...over,
});
const custom = (models: ModelConfig[] = []) => ({
  data: { data: models, upstream: { mode: 'custom', signedIn: false, stale: false, notice: '', cloudMissing: false } },
});
const snap = (models: ModelConfig[]): UpstreamSnapshot => ({
  models,
  upstream: { mode: 'cloud', signedIn: true, stale: false, notice: '', cloudMissing: false },
});

function mount(extra?: () => void) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: 1, retryDelay: 0 } } });
  const wrapper = ({ children }: { children: ReactNode }) => <QueryClientProvider client={qc}>{children}</QueryClientProvider>;
  const hook = renderHook(
    () => {
      extra?.();
      return useUpstreamSnapshot();
    },
    { wrapper },
  );
  return { qc, wrapper, ...hook };
}

const tick = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms); });
const flush = () => tick(5);

describe('上游状态出错后自恢复', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.clearAllMocks();
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  const st = (qc: QueryClient, key = 'upstream-status') => qc.getQueryState([key]);
  const callsOf = () => vi.mocked(api.get).mock.calls.length;

  it('custom 模式已有旧数据时查询出错：按短间隔持续重试，成功后回到不轮询', async () => {
    vi.mocked(api.get).mockResolvedValueOnce(custom() as never).mockRejectedValueOnce(new Error('down')).mockRejectedValueOnce(new Error('down')).mockResolvedValue(custom() as never);
    const { result, qc } = mount();
    await flush();
    expect(st(qc)?.status).toBe('success');
    await act(async () => { await result.current.refetch(); });
    expect(st(qc)?.status).toBe('error');
    expect(st(qc)?.data).toBeDefined();
    const calls = callsOf();

    await tick(UPSTREAM_RETRY_MS + 10);
    expect(callsOf()).toBeGreaterThan(calls);
    expect(st(qc)?.status).toBe('error');
    await tick(UPSTREAM_RETRY_MS + 10);
    expect(st(qc)?.status).toBe('success');

    const after = callsOf();
    await tick(10 * 60_000);
    expect(callsOf()).toBe(after);
  });

  it('持续出错时不造成请求风暴：9 秒内最多 5 次', async () => {
    vi.mocked(api.get).mockRejectedValue(new Error('down'));
    mount();
    await tick(9_000);
    expect(callsOf()).toBeLessThanOrEqual(5);
  });

  it.each([
    ['online', () => window.dispatchEvent(new Event('online'))],
    ['focus', () => window.dispatchEvent(new Event('focus'))],
    ['visibilitychange', () => document.dispatchEvent(new Event('visibilitychange'))],
  ])('出错状态下收到 %s 立即重取一次，不等下一个间隔', async (_name, fire) => {
    vi.mocked(api.get).mockResolvedValueOnce(custom() as never).mockRejectedValue(new Error('down'));
    const { result, qc } = mount();
    await flush();
    await act(async () => { await result.current.refetch(); });
    expect(st(qc)?.status).toBe('error');
    const before = callsOf();
    vi.mocked(api.get).mockResolvedValue(custom() as never);
    await act(async () => { fire(); await vi.advanceTimersByTimeAsync(1); });
    expect(callsOf()).toBeGreaterThan(before);
    expect(st(qc)?.status).toBe('success');
  });

  it('卸载后清理：不再有定时重试，也不再响应 online', async () => {
    vi.mocked(api.get).mockRejectedValue(new Error('down'));
    const { unmount } = mount();
    await tick(100);
    unmount();
    await flush();
    const after = callsOf();
    await tick(60_000);
    act(() => { window.dispatchEvent(new Event('online')); });
    await flush();
    expect(callsOf()).toBe(after);
  });

  it('运行时模型查询耗尽重试后：自填状态缓存新鲜、不轮询，也会自己恢复', async () => {
    vi.mocked(api.get).mockResolvedValue(custom() as never);
    vi.mocked(listRuntimeModels).mockRejectedValueOnce(new Error('down')).mockRejectedValueOnce(new Error('down')).mockResolvedValue([model('local')]);
    function Probe() {
      useQuery({ queryKey: ['runtime-models'], queryFn: listRuntimeModels, networkMode: 'always', staleTime: 60_000 });
      useUpstreamSnapshot();
      return null;
    }
    const qc = new QueryClient({ defaultOptions: { queries: { retry: 1, retryDelay: 0 } } });
    render(<QueryClientProvider client={qc}><Probe /></QueryClientProvider>);
    await flush();
    expect(st(qc, 'runtime-models')?.status).toBe('error');
    await tick(UPSTREAM_RETRY_MS + 10);
    expect((qc.getQueryData(['runtime-models']) as ModelConfig[] | undefined)?.map((m) => m.modelId)).toEqual(['local']);
  });
});

describe('snapshotChanged 认出同 ID 同名模型的配置变化', () => {
  const base = model('m', { type: 'text', priceNote: '1 积分', uiSchema: { fields: [] } as never, genControl: { inputLimits: { maxImages: 1 } } as never });
  const clone = () => JSON.parse(JSON.stringify(base)) as ModelConfig;

  it('内容完全相同（含键顺序不同）：没变', () => {
    expect(snapshotChanged(snap([base]), snap([clone()]))).toBe(false);
    const reordered = { ...clone(), uiSchema: { fields: [] } as never };
    expect(snapshotChanged(snap([base]), snap([reordered]))).toBe(false);
  });

  it.each([
    ['类型', (m: ModelConfig) => ({ ...m, type: 'image' as const })],
    ['uiSchema', (m: ModelConfig) => ({ ...m, uiSchema: { fields: [{ key: 'size' }] } as never })],
    ['输入限制', (m: ModelConfig) => ({ ...m, genControl: { inputLimits: { maxImages: 4 } } as never })],
    ['价格说明', (m: ModelConfig) => ({ ...m, priceNote: '2 积分' })],
  ])('ID 与名称不变、只改%s：算变了', (_what, mutate) => {
    expect(snapshotChanged(snap([base]), snap([mutate(clone())]))).toBe(true);
  });
});
