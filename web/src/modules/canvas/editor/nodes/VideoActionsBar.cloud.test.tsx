// 云端模式下片段重拍、智能续写的入口：提示必须是云端模式的说明，不能让云端用户去模型中心配置模型。
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { App as AntApp } from 'antd';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { VideoActionsBar } from './VideoActionsBar';
import { useCanvasStore } from '../store';
import { api } from '@/shared/api';

vi.mock('./trim/VideoTrimBar', () => ({ VideoTrimBar: () => <div /> }));
vi.mock('./crop/VideoCropOverlay', () => ({ VideoCropOverlay: () => <div /> }));
vi.mock('./reshoot/SegmentReshootBar', () => ({ SegmentReshootBar: () => <div data-testid="reshoot-bar" /> }));
vi.mock('./continuation/VideoContinuationBar', () => ({ VideoContinuationBar: () => <div data-testid="continuation-bar" /> }));
vi.mock('./audiosep/executeAudioSeparate', () => ({ executeAudioSeparate: vi.fn() }));
vi.mock('@/shared/api', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/shared/api')>()),
  api: { get: vi.fn(), post: vi.fn() },
  listRuntimeModels: vi.fn().mockResolvedValue([{ modelId: 'fake-video' }]),
}));

function renderBar() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={qc}>
      <AntApp>
        <VideoActionsBar nodeId="src-1" visible url="http://x.mp4" />
      </AntApp>
    </QueryClientProvider>,
  );
}

const status = (mode: 'cloud' | 'custom') => ({ data: { data: [], upstream: { mode, signedIn: true, stale: false, notice: '', cloudMissing: false } } });

describe('云端模式下的片段重拍与智能续写入口', () => {
  beforeEach(() => {
    vi.stubGlobal('VideoEncoder', class {});
    useCanvasStore.setState({
      nodes: [{ id: 'src-1', type: 'gen-video', x: 0, y: 0, width: 320, height: 200, status: 'succeeded', content: 'http://x.mp4', settings: {} }] as never,
      connections: [], selectedIds: new Set(['src-1']), view: { x: 0, y: 0, zoom: 1 }, lightbox: null,
      reshootNodeId: null, continuationNodeId: null, readOnly: false,
    } as never);
  });

  it.each(['片段重拍', '智能续写'])('云端模式点「%s」：给云端模式说明，不提模型中心，不打开面板', async (label) => {
    vi.mocked(api.get).mockResolvedValue(status('cloud') as never);
    renderBar();
    await vi.waitFor(() => expect(vi.mocked(api.get)).toHaveBeenCalled());
    await new Promise((r) => window.setTimeout(r, 50));
    await userEvent.click(screen.getByText(label));
    expect(await screen.findByText(/云端模式/)).toBeInTheDocument();
    expect(screen.queryByText(/模型中心未/)).toBeNull();
    expect(useCanvasStore.getState().reshootNodeId).toBeNull();
    expect(useCanvasStore.getState().continuationNodeId).toBeNull();
  });

  it('自填模式没配模型时仍是原来的提示', async () => {
    vi.mocked(api.get).mockResolvedValue(status('custom') as never);
    renderBar();
    await vi.waitFor(() => expect(vi.mocked(api.get)).toHaveBeenCalled());
    await new Promise((r) => window.setTimeout(r, 50));
    await userEvent.click(screen.getByText('片段重拍'));
    expect(await screen.findByText(/模型中心未配置/)).toBeInTheDocument();
  });
});
