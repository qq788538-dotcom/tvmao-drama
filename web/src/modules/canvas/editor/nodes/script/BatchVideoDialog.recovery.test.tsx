// @vitest-environment jsdom
// 画布上只有剧本节点（没有任何 useUpstreamSnapshot 订阅者）时，批量生视频面板自己订阅运行时模型查询：
// 自填模式下 sidecar 暂时不可达、重试耗尽后，恢复联网必须能自己取回模型，确认按钮随之可用。
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { useCanvasStore } from '../../store';

vi.mock('@/shared/api', async (importOriginal) => ({
  ...(await importOriginal<object>()),
  listRuntimeModels: vi.fn(),
  currentProjectId: () => 42,
}));
import { listRuntimeModels } from '@/shared/api';
import { UPSTREAM_RETRY_MS } from '@/modules/settings/upstreamStatus';
import { BatchVideoDialog } from './BatchVideoDialog';

const tick = (ms: number) => act(async () => { await vi.advanceTimersByTimeAsync(ms); });
const calls = () => vi.mocked(listRuntimeModels).mock.calls.length;
const video = { id: 1, type: 'video', name: 'Seedance', modelId: 'seedance-1', basePath: '', enabled: true, hidden: false, sortOrder: 1, requestTemplate: {} };

function mount() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: 1, retryDelay: 0 } } });
  const view = render(<QueryClientProvider client={qc}><BatchVideoDialog nodeId="s1" onClose={() => {}} /></QueryClientProvider>);
  return { qc, ...view };
}

describe('批量生视频面板：运行时模型查询出错后自恢复（没有 useUpstreamSnapshot 订阅者）', () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.clearAllMocks();
    useCanvasStore.setState({
      nodes: [{ id: 's1', type: 'script', x: 0, y: 0, width: 300, height: 220,
        settings: { rows: [{ id: 'r1', shotNumber: 1, name: '开场', duration: 5, colorMark: '', prompt: '镜头1：开场。' }], assets: { characters: [], scenes: [], props: [] } } }],
      connections: [], readOnly: false,
    });
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it('重试耗尽后恢复联网：不等任何别的组件，模型自己取回，确认按钮可用', async () => {
    vi.mocked(listRuntimeModels).mockRejectedValue(new Error('down'));
    const { qc } = mount();
    await tick(5);
    expect(qc.getQueryState(['runtime-models'])?.status).toBe('error');
    expect(screen.getByText('暂无可用视频模型')).toBeInTheDocument();
    expect(screen.getByTestId('batch-video-confirm')).toBeDisabled();

    vi.mocked(listRuntimeModels).mockResolvedValue([video] as never);
    await act(async () => { window.dispatchEvent(new Event('online')); await vi.advanceTimersByTimeAsync(5); });
    expect(qc.getQueryState(['runtime-models'])?.status).toBe('success');
    expect(screen.queryByText('暂无可用视频模型')).toBeNull();
    expect(screen.getByTestId('batch-video-confirm')).toBeEnabled();
  });

  it('没有 online 事件也会按间隔自己恢复', async () => {
    vi.mocked(listRuntimeModels).mockRejectedValue(new Error('down'));
    const { qc } = mount();
    await tick(5);
    vi.mocked(listRuntimeModels).mockResolvedValue([video] as never);
    await tick(UPSTREAM_RETRY_MS + 10);
    expect(qc.getQueryState(['runtime-models'])?.status).toBe('success');
    expect(screen.getByTestId('batch-video-confirm')).toBeEnabled();
  });

  it('持续出错不造成请求风暴：9 秒内（含内建重试）不超过 8 次', async () => {
    vi.mocked(listRuntimeModels).mockRejectedValue(new Error('down'));
    mount();
    await tick(9_000);
    expect(calls()).toBeLessThanOrEqual(8);
  });

  it('成功后不轮询；卸载后不再响应 online', async () => {
    vi.mocked(listRuntimeModels).mockResolvedValue([video] as never);
    const { unmount } = mount();
    await tick(5);
    const n = calls();
    await tick(10 * 60_000);
    expect(calls()).toBe(n);

    unmount();
    vi.mocked(listRuntimeModels).mockRejectedValue(new Error('down'));
    await act(async () => { window.dispatchEvent(new Event('online')); await vi.advanceTimersByTimeAsync(60_000); });
    expect(calls()).toBe(n);
  });
});
