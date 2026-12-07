// 上游状态的轮询与失效：首次取失败后要能自己重试；目录从空变为有时节点用的 runtime-models 要跟着刷新。
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { renderHook, waitFor } from '@testing-library/react';
import type { ReactNode } from 'react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { api } from '@/shared/api';
import { useUpstreamSnapshot } from './upstreamStatus';

vi.mock('@/shared/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/shared/api')>();
  return { ...actual, api: { get: vi.fn(), post: vi.fn() } };
});

const model = (id: string) => ({ id: 1, type: 'image', name: id, modelId: id, basePath: '', enabled: true, hidden: false, sortOrder: 1, requestTemplate: {} });
const cloud = (models: unknown[], notice = '') => ({
  data: { data: models, upstream: { mode: 'cloud', signedIn: true, stale: false, notice, cloudMissing: false } },
});

function setup() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const spy = vi.spyOn(qc, 'invalidateQueries');
  const wrapper = ({ children }: { children: ReactNode }) => <QueryClientProvider client={qc}>{children}</QueryClientProvider>;
  return { qc, spy, ...renderHook(() => useUpstreamSnapshot(), { wrapper }) };
}

describe('useUpstreamSnapshot', () => {
  beforeEach(() => vi.clearAllMocks());

  it('已登录但第一次云端目录为空、下一轮有了模型：runtime-models 被刷新（画布下拉不再一直为空）', async () => {
    vi.mocked(api.get)
      .mockResolvedValueOnce(cloud([], '暂时连不上云端，没有可用的模型列表') as never)
      .mockResolvedValueOnce(cloud([model('fake-image')]) as never);
    const { result, spy } = setup();
    await waitFor(() => expect(result.current.data?.models).toEqual([]));
    await result.current.refetch();
    await waitFor(() => expect(result.current.data?.models).toHaveLength(1));
    expect(spy).toHaveBeenCalledWith({ queryKey: ['runtime-models'] });
  });

  it('什么都没变：不刷新', async () => {
    vi.mocked(api.get).mockResolvedValue(cloud([model('fake-image')]) as never);
    const { result, spy } = setup();
    await waitFor(() => expect(result.current.data?.models).toHaveLength(1));
    await result.current.refetch();
    expect(spy).not.toHaveBeenCalled();
  });

  it('首次状态加载失败：自己重试，不会永远卡在失败上', async () => {
    vi.mocked(api.get).mockRejectedValueOnce(new Error('network')).mockResolvedValue(cloud([model('fake-image')]) as never);
    const { result } = setup();
    await waitFor(() => expect(result.current.isError).toBe(true));
    await waitFor(() => expect(result.current.data?.upstream.mode).toBe('cloud'), { timeout: 6000 });
  }, 10000);
});
