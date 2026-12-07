// 切换上游模式或模型目录刷新，会让节点能选的模型列表整个变掉。这不是用户换了模型：
// 节点已保存的 promptPreset / presetParams 不能因此被清掉，切回去也得还在。
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render, screen, waitFor } from '@testing-library/react';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { GenImageNode } from './GenImageNode';
import { useCanvasStore } from '../store';
import { api, fetchGenImagePresets, listRuntimeModels, type GenImagePresetsConfig, type ModelConfig } from '@/shared/api';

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

const mk = (id: number, modelId: string, name: string): ModelConfig => ({
  id, type: 'image', name, modelId, basePath: '', enabled: true, hidden: false, sortOrder: id, requestTemplate: {},
  uiSchema: { ratio: { default: '1:1', options: [{ value: '1:1', label: '1:1' }] } },
});
const customFirst = mk(1, 'gpt-image-2', '自填图片');
const cloudFirst = mk(2, 'fake-image', '云端图片');

const presets: GenImagePresetsConfig = {
  models: ['gpt-image-2'],
  presets: [{ key: 'portrait_tune', value: { name: '人像质感调节', category: '画质', sort: 1, params: [{ key: 'skin', name: '皮肤', options: [{ key: 'real', name: '真实' }] }] } }],
};

function setNode(settings: Record<string, unknown>) {
  useCanvasStore.setState({
    nodes: [{ id: 'n1', type: 'gen-image', x: 0, y: 0, width: 280, height: 280, status: 'idle' as const, settings: { ratio: '1:1', n: 1, ...settings } }] as never,
    connections: [],
    selectedIds: new Set(['n1']),
    view: { x: 0, y: 0, zoom: 1 },
    lightbox: null,
    readOnly: false,
  });
}
const settingsOf = () => useCanvasStore.getState().nodes.find((n) => n.id === 'n1')!.settings!;

async function mountAndSwitch(settings: Record<string, unknown>, firstList: ModelConfig[], nextList: ModelConfig[], firstPill: string, nextPill: string) {
  setNode(settings);
  vi.mocked(listRuntimeModels).mockResolvedValue(firstList);
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(<QueryClientProvider client={qc}><GenImageNode id="n1" /></QueryClientProvider>);
  await waitFor(() => expect(screen.getByRole('button', { name: firstPill })).toBeInTheDocument());
  await waitFor(() => expect(vi.mocked(fetchGenImagePresets)).toHaveBeenCalled());
  vi.mocked(listRuntimeModels).mockResolvedValue(nextList);
  await qc.invalidateQueries({ queryKey: ['runtime-models'] });
  await waitFor(() => expect(screen.getByRole('button', { name: nextPill })).toBeInTheDocument());
  await new Promise((r) => window.setTimeout(r, 50));
}

describe('GenImageNode 模型目录变化不改写节点', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    vi.mocked(fetchGenImagePresets).mockResolvedValue(presets);
    vi.mocked(api.post).mockResolvedValue({ data: { thumbs: {} } });
  });

  it('沿用默认模型（没存 modelId）的节点：目录首个模型换了，promptPreset 和 presetParams 原样保留', async () => {
    await mountAndSwitch(
      { promptPreset: 'portrait_tune', presetParams: { skin: 'real' } },
      [customFirst],
      [cloudFirst],
      '自填图片',
      '云端图片',
    );
    expect(settingsOf().promptPreset).toBe('portrait_tune');
    expect(settingsOf().presetParams).toEqual({ skin: 'real' });
  });

  it('存了 modelId、新目录里没有这个模型（切到云端）：模型和预设都原样保留，切回去还在', async () => {
    await mountAndSwitch(
      { modelId: 'gpt-image-2', promptPreset: 'portrait_tune', presetParams: { skin: 'real' } },
      [customFirst],
      [cloudFirst],
      '自填图片',
      '选择模型',
    );
    expect(settingsOf().modelId).toBe('gpt-image-2');
    expect(settingsOf().promptPreset).toBe('portrait_tune');
    expect(settingsOf().presetParams).toEqual({ skin: 'real' });
  });
});
