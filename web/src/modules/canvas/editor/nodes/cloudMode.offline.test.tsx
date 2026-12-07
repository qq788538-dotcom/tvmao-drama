// 系统报告离线时，发往本机 sidecar 的查询不能被暂停：自填用户的四个生成入口在上游状态返回后照常可提交（base 上就是可提交的）。
import { QueryClient, QueryClientProvider, onlineManager } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { GenImageNode } from './GenImageNode';
import { GenVideoNode } from './GenVideoNode';
import { GenAudioNode } from './GenAudioNode';
import { TextGenPanel } from './text/TextGenPanel';
import { useCanvasStore } from '../store';
import { api, listRuntimeModels, type ModelConfig } from '@/shared/api';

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
const custom = { mode: 'custom', signedIn: false, stale: false, notice: '', cloudMissing: false };

const node = (type: string, settings: Record<string, unknown>) => ({ id: 'n1', type, x: 0, y: 0, width: 300, height: 200, status: 'idle', settings });

const CASES = [
  { name: 'GenImageNode', type: 'gen-image', model: imageModel, settings: { ratio: '1:1', n: 1, prompt: '一只猫', modelId: 'fake-image' }, el: () => <GenImageNode id="n1" /> },
  { name: 'GenVideoNode', type: 'gen-video', model: videoModel, settings: { ratio: '16:9', duration: 5, videoPrompt: '一只猫', modelId: 'fake-video' }, el: () => <GenVideoNode id="n1" /> },
  { name: 'GenAudioNode', type: 'gen-audio', model: audioModel, settings: { prompt: '一段口播', modelId: 'fake-audio' }, el: () => <GenAudioNode id="n1" /> },
  { name: 'TextGenPanel', type: 'text', model: textModel, settings: { genPrompt: '写一段分镜', modelId: 'fake-chat' }, el: () => <TextGenPanel nodeId="n1" /> },
];

describe.each(CASES)('$name 系统报告离线', (c) => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(listRuntimeModels).mockResolvedValue([c.model]);
    vi.mocked(api.post).mockResolvedValue({ data: { thumbs: {} } });
    vi.mocked(api.get).mockResolvedValue({ data: { data: [c.model], upstream: custom } } as never);
    useCanvasStore.setState({
      nodes: [node(c.type, c.settings)] as never, connections: [], selectedIds: new Set(['n1']), view: { x: 0, y: 0, zoom: 1 }, lightbox: null,
    });
    onlineManager.setOnline(false);
  });
  afterEach(() => onlineManager.setOnline(true));

  const submit = () => (c.name === 'TextGenPanel' ? (document.querySelector('button[title]') as HTMLButtonElement) : screen.getByRole('button', { name: '生成' }));

  it('自填模式：上游状态请求照样发出，状态返回后提交按钮可用', async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(<QueryClientProvider client={qc}>{c.el()}</QueryClientProvider>);
    await waitFor(() => expect(vi.mocked(api.get)).toHaveBeenCalled());
    expect(await screen.findByText(c.model.name)).toBeInTheDocument();
    await waitFor(() => expect(submit()).toBeEnabled());
  });
});
