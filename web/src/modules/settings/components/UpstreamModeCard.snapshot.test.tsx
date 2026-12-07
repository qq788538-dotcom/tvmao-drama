// @vitest-environment jsdom
// 切换模式成功后，前端的上游状态马上按 PUT 的响应更新，不依赖随后那次刷新成功：
// 已有 custom 缓存时切到 cloud 而刷新失败，按钮必须按 cloud 拦住，轮询也不能停。
import '../testing/domSetup';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { App as AntApp } from 'antd';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';

const mocks = vi.hoisted(() => ({ setMode: vi.fn(), get: vi.fn() }));

const general = (over: Record<string, unknown> = {}) => ({
  version: '1', dataDir: '/d', baseDomain: 'http://gw:3000', baseDomainModified: false, apiKeySet: true, apiKeyMasked: 'sk-••••••••WXYZ',
  upstreamMode: 'custom', upstreamModeExplicit: true, cloudConfigured: true, cloudMissing: false, ...over,
});

vi.mock('../api', async (orig) => ({
  ...(await orig<typeof import('../api')>()),
  getGeneral: async () => general(),
  setUpstreamMode: (m: string) => mocks.setMode(m),
}));
vi.mock('@/shared/api', async (orig) => ({
  ...(await orig<typeof import('@/shared/api')>()),
  api: { get: (...a: unknown[]) => mocks.get(...a) },
}));

import { UpstreamModeCard } from './UpstreamModeCard';
import { useUpstreamGate } from '../upstreamStatus';

function Probe() {
  const g = useUpstreamGate();
  return <div data-testid="probe">{g.submitBlocked ? 'blocked' : 'open'}:{g.mode}</div>;
}

describe('切换模式后立即更新上游状态', () => {
  beforeEach(() => {
    mocks.setMode.mockReset();
    mocks.get.mockReset();
  });

  it('custom → cloud，随后的状态刷新失败：按钮按 cloud 拦住，轮询继续', async () => {
    mocks.get.mockResolvedValueOnce({ data: { data: [], upstream: { mode: 'custom', signedIn: false, stale: false, notice: '', cloudMissing: false } } });
    mocks.get.mockRejectedValue(new Error('network'));
    mocks.setMode.mockResolvedValue(general({ upstreamMode: 'cloud' }));
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={qc}>
        <AntApp>
          <UpstreamModeCard />
          <Probe />
        </AntApp>
      </QueryClientProvider>,
    );
    await waitFor(() => expect(screen.getByTestId('probe').textContent).toBe('open:custom'));

    fireEvent.click(await screen.findByText('高级'));
    fireEvent.click(screen.getByRole('button', { name: /切换到云端模式/ }));
    fireEvent.click(await screen.findByRole('button', { name: /^切\s*换$/ }));
    await waitFor(() => expect(mocks.setMode).toHaveBeenCalledWith('cloud'));

    await waitFor(() => expect(screen.getByTestId('probe').textContent).toBe('blocked:cloud'));
    const q = qc.getQueryCache().find({ queryKey: ['upstream-status'] })!;
    const fn = q.observers[0].options.refetchInterval as (q: unknown) => number | false;
    expect(fn(q)).not.toBe(false);
  });
});
