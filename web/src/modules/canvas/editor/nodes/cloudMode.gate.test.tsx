// 云端模式下生成节点的表现：未登录时模型处显示「登录后使用」，点了打开设置里的账号卡片；
// 提交按钮在本版本里不可用并写明原因；云端列表过期时在模型下拉里标出。自填模式下一切照旧。
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { GenImageNode } from './GenImageNode';
import { GenVideoNode } from './GenVideoNode';
import { GenAudioNode } from './GenAudioNode';
import { TextGenPanel } from './text/TextGenPanel';
import { useCanvasStore } from '../store';
import { useSettingsModal } from '@/modules/settings/settingsModalStore';
import { api, listRuntimeModels, submitCanvasTask, type ModelConfig } from '@/shared/api';

vi.mock('@/shared/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/shared/api')>();
  return {
    ...actual,
    api: { post: vi.fn(), get: vi.fn() },
    listRuntimeModels: vi.fn().mockResolvedValue([]),
    fetchGenImagePresets: vi.fn().mockResolvedValue({ models: [], presets: [] }),
    submitCanvasTask: vi.fn(),
    pollCanvasTaskUntilDone: vi.fn(),
    uploadAsset: vi.fn(),
  };
});
vi.mock('../batchQueries', () => ({ loadSeedanceStatus: vi.fn().mockResolvedValue(undefined) }));

const base = { basePath: '', enabled: true, hidden: false, sortOrder: 1, requestTemplate: {} };
const imageModel: ModelConfig = { ...base, id: 1, type: 'image', name: '假图像模型', modelId: 'fake-image' };
const videoModel: ModelConfig = { ...base, id: 2, type: 'video', name: '假视频模型', modelId: 'fake-video' };
const audioModel: ModelConfig = { ...base, id: 3, type: 'audio', name: '假音频模型', modelId: 'fake-audio' };
const textModel: ModelConfig = { ...base, id: 4, type: 'text', name: '假对话模型', modelId: 'fake-chat' };

type Upstream = { mode: 'cloud' | 'custom'; signedIn: boolean; stale: boolean; notice: string; cloudMissing: boolean };
const custom: Upstream = { mode: 'custom', signedIn: false, stale: false, notice: '', cloudMissing: false };
const cloudOut: Upstream = { mode: 'cloud', signedIn: false, stale: false, notice: '请先登录云端账号，登录后可使用云端模型', cloudMissing: false };
const cloudIn: Upstream = { mode: 'cloud', signedIn: true, stale: false, notice: '', cloudMissing: false };
const cloudStale: Upstream = { ...cloudIn, stale: true, notice: '云端暂时连不上，显示的是上次获取的模型列表，可能已过期' };

function serve(upstream: Upstream) {
  vi.mocked(api.get).mockResolvedValue({ data: { data: [imageModel, videoModel, audioModel, textModel], upstream } } as never);
}

function wrap(el: React.ReactElement) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(<QueryClientProvider client={qc}>{el}</QueryClientProvider>);
}

const node = (id: string, type: string, settings: Record<string, unknown>) => ({
  id, type, x: 0, y: 0, width: 300, height: 200, status: 'idle', settings,
});

const CASES = [
  { name: 'GenImageNode', id: 'n1', type: 'gen-image', model: imageModel, settings: { ratio: '1:1', n: 1, prompt: '一只猫', modelId: 'fake-image' }, el: () => <GenImageNode id="n1" /> },
  { name: 'GenVideoNode', id: 'n1', type: 'gen-video', model: videoModel, settings: { ratio: '16:9', duration: 5, videoPrompt: '一只猫', modelId: 'fake-video' }, el: () => <GenVideoNode id="n1" /> },
  { name: 'GenAudioNode', id: 'n1', type: 'gen-audio', model: audioModel, settings: { prompt: '一段口播', modelId: 'fake-audio' }, el: () => <GenAudioNode id="n1" /> },
  { name: 'TextGenPanel', id: 'n1', type: 'text', model: textModel, settings: { genPrompt: '写一段分镜', modelId: 'fake-chat' }, el: () => <TextGenPanel nodeId="n1" /> },
];

describe.each(CASES)('$name 云端模式', (c) => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(listRuntimeModels).mockResolvedValue([c.model]);
    vi.mocked(api.post).mockResolvedValue({ data: { thumbs: {} } });
    useSettingsModal.setState({ open: false, tab: 'models' });
    useCanvasStore.setState({
      nodes: [node(c.id, c.type, c.settings)] as never,
      connections: [],
      selectedIds: new Set([c.id]),
      view: { x: 0, y: 0, zoom: 1 },
      lightbox: null,
    });
  });

  const submit = () => (c.name === 'TextGenPanel' ? (document.querySelector('button[title]') as HTMLButtonElement) : screen.getByRole('button', { name: '生成' }));

  it('自填模式：和以前一样，提交按钮可用、模型名照常显示', async () => {
    serve(custom);
    wrap(c.el());
    expect(await screen.findByText(c.model.name)).toBeInTheDocument();
    await waitFor(() => expect(submit()).toBeEnabled());
    expect(screen.queryByText('登录后使用')).toBeNull();
  });

  it('云端模式未登录：模型处显示「登录后使用」，点了打开设置里的账号卡片，提交不可用', async () => {
    serve(cloudOut);
    wrap(c.el());
    const label = await screen.findByText('登录后使用');
    await waitFor(() => expect(submit()).toBeDisabled());
    await userEvent.click(label);
    expect(useSettingsModal.getState()).toMatchObject({ open: true, tab: 'general' });
    expect(vi.mocked(submitCanvasTask)).not.toHaveBeenCalled();
  });

  it('云端模式已登录：模型照常显示，提交按钮不可用并写明云端生成即将支持', async () => {
    serve(cloudIn);
    wrap(c.el());
    expect(await screen.findByText(c.model.name)).toBeInTheDocument();
    await waitFor(() => expect(submit()).toBeDisabled());
    expect(screen.queryByText('登录后使用')).toBeNull();
    if (c.name === 'TextGenPanel') {
      expect(submit()).toHaveAttribute('title', '云端生成即将支持，暂时不能提交');
    } else {
      await userEvent.hover(submit().parentElement as HTMLElement);
      expect(await screen.findByText('云端生成即将支持，暂时不能提交')).toBeInTheDocument();
    }
    expect(vi.mocked(submitCanvasTask)).not.toHaveBeenCalled();
  });

  it('上游状态还没返回：提交按钮不可用（不放行）', async () => {
    vi.mocked(api.get).mockReturnValue(new Promise(() => {}) as never);
    wrap(c.el());
    expect(await screen.findByText(c.model.name)).toBeInTheDocument();
    await waitFor(() => expect(submit()).toBeDisabled());
    expect(vi.mocked(submitCanvasTask)).not.toHaveBeenCalled();
  });

  it('上游状态加载失败：提交按钮不可用，说明会自动重试', async () => {
    vi.mocked(api.get).mockRejectedValue(new Error('network'));
    wrap(c.el());
    expect(await screen.findByText(c.model.name)).toBeInTheDocument();
    await waitFor(() => expect(vi.mocked(api.get)).toHaveBeenCalled());
    await act(async () => {
      await new Promise((r) => window.setTimeout(r, 50));
    });
    expect(submit()).toBeDisabled();
    if (c.name === 'TextGenPanel') expect(submit()).toHaveAttribute('title', expect.stringContaining('重试'));
    expect(vi.mocked(submitCanvasTask)).not.toHaveBeenCalled();
  });

  it('云端列表过期：模型下拉里标出可能已过期', async () => {
    serve(cloudStale);
    wrap(c.el());
    const pill = await screen.findByText(c.model.name);
    await waitFor(() => expect(vi.mocked(api.get)).toHaveBeenCalled());
    await act(async () => {
      await new Promise((r) => window.setTimeout(r, 50));
    });
    await userEvent.click(pill);
    expect(await screen.findByText(/可能已过期/)).toBeInTheDocument();
  });
});
