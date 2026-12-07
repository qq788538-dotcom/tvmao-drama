// @vitest-environment jsdom
// 片段重拍、智能续写面板已经打开的情况下切到云端模式：点执行不能再在画布上建节点，要给云端模式的说明。
import '@/modules/settings/testing/domSetup';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { App as AntApp } from 'antd';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { SegmentReshootBar } from './reshoot/SegmentReshootBar';
import { VideoContinuationBar } from './continuation/VideoContinuationBar';
import { RESHOOT_MODEL_ID } from './reshoot/segmentReshoot';
import { CONTINUATION_MODEL_ID } from './continuation/videoContinuation';
import { useCanvasStore } from '../store';
import { api, uploadAsset } from '@/shared/api';
import { CLOUD_MODE_UNSUPPORTED, UPSTREAM_STATUS_KEY } from '@/modules/settings/upstreamStatus';
import { trimVideo } from './trim/videoTrim';

vi.mock('./trim/videoTrim', () => ({
  extractFilmstrip: vi.fn().mockResolvedValue({ duration: 20, frames: [] }),
  trimVideo: vi.fn().mockResolvedValue(new Blob(['x'])),
}));
vi.mock('./seedanceVerify', () => ({ verifySeedanceAndRefresh: vi.fn().mockResolvedValue(undefined) }));
vi.mock('../persistence/canvasMutations', () => ({ persistNodeById: vi.fn() }));
vi.mock('@/shared/api', async (importOriginal) => ({
  ...(await importOriginal<typeof import('@/shared/api')>()),
  api: { get: vi.fn(), post: vi.fn() },
  listRuntimeModels: vi.fn().mockResolvedValue([{ modelId: 'doubao-seedance-2-5-260628-edit' }, { modelId: 'doubao-seedance-2-5-260628-extend' }]),
  uploadAsset: vi.fn().mockResolvedValue({ url: 'http://x/clip.mp4' }),
  currentProjectId: () => 1,
}));

const upstream = (mode: 'cloud' | 'custom') => ({ mode, signedIn: true, stale: false, notice: '', cloudMissing: false });
const src = { id: 'src-1', type: 'gen-video', x: 0, y: 0, width: 320, height: 200, status: 'succeeded', content: 'http://x.mp4', settings: {} };

function setup(el: React.ReactElement) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  vi.mocked(api.get).mockResolvedValue({ data: { data: [], upstream: upstream('custom') } } as never);
  render(
    <QueryClientProvider client={qc}>
      <AntApp>{el}</AntApp>
    </QueryClientProvider>,
  );
  return qc;
}

const CASES = [
  {
    name: '片段重拍',
    open: () => useCanvasStore.setState({ reshootNodeId: 'src-1', continuationNodeId: null } as never),
    el: <SegmentReshootBar nodeId="src-1" url="http://x.mp4" />,
    title: '提交:切片并铺出重拍节点',
    modelId: RESHOOT_MODEL_ID,
  },
  {
    name: '智能续写',
    open: () => useCanvasStore.setState({ reshootNodeId: null, continuationNodeId: 'src-1' } as never),
    el: <VideoContinuationBar nodeId="src-1" url="http://x.mp4" />,
    title: '确认:切出前置片段并铺续写节点',
    modelId: CONTINUATION_MODEL_ID,
  },
];

describe.each(CASES)('$name 面板已打开时切到云端模式', (c) => {
  beforeEach(() => {
    vi.clearAllMocks();
    useCanvasStore.setState({
      nodes: [src] as never, connections: [], selectedIds: new Set(['src-1']), view: { x: 0, y: 0, zoom: 1 }, lightbox: null, readOnly: false,
    } as never);
    c.open();
  });

  const button = () => screen.getByTitle(c.title).querySelector('button') as HTMLButtonElement;

  it('自填模式：点执行照旧铺节点', async () => {
    setup(c.el);
    await waitFor(() => expect(button()).toBeEnabled());
    await waitFor(() => expect(vi.mocked(api.get)).toHaveBeenCalled());
    await new Promise((r) => window.setTimeout(r, 50));
    await userEvent.click(button());
    await waitFor(() => expect(useCanvasStore.getState().nodes.length).toBeGreaterThan(1));
  });

  it('切到云端后点执行：不建节点、不切片不上传，显示云端模式说明', async () => {
    const qc = setup(c.el);
    await waitFor(() => expect(button()).toBeEnabled());
    await waitFor(() => expect(vi.mocked(api.get)).toHaveBeenCalled());
    await new Promise((r) => window.setTimeout(r, 50));

    qc.setQueryData(UPSTREAM_STATUS_KEY, { models: [], upstream: upstream('cloud') });
    await userEvent.click(button());

    expect(await screen.findByText(CLOUD_MODE_UNSUPPORTED)).toBeInTheDocument();
    expect(useCanvasStore.getState().nodes).toHaveLength(1);
    expect(vi.mocked(trimVideo)).not.toHaveBeenCalled();
    expect(vi.mocked(uploadAsset)).not.toHaveBeenCalled();
    expect(useCanvasStore.getState().nodes.some((n) => (n.settings as { modelId?: string } | undefined)?.modelId === c.modelId)).toBe(false);
  });
});
