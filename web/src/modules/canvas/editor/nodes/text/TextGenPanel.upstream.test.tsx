// @vitest-environment jsdom
// 文本面板与上游状态的两类时序问题：
// 1) 自填用户：系统离线且本机 sidecar 暂时不可达，运行时模型查询重试耗尽；恢复后要自己好起来，提交按钮不能一直禁用。
// 2) 切换模式时在途的旧请求迟到：不能把旧模式的模型留在面板上（两个方向都测）。
import '@/modules/settings/testing/domSetup';
import { App as AntApp } from 'antd';
import { QueryClient, QueryClientProvider, onlineManager } from '@tanstack/react-query';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ModelConfig } from '@/shared/api';
import { useCanvasStore } from '../../store';

const mocks = vi.hoisted(() => ({ get: vi.fn(), list: vi.fn(), setMode: vi.fn(), general: vi.fn() }));

vi.mock('@/shared/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/shared/api')>();
  return {
    ...actual,
    api: { post: vi.fn(), get: (...a: unknown[]) => mocks.get(...a) },
    listRuntimeModels: () => mocks.list(),
    submitCanvasTask: vi.fn(),
  };
});
vi.mock('@/modules/settings/api', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/modules/settings/api')>();
  return { ...actual, getGeneral: () => mocks.general(), setUpstreamMode: (m: string) => mocks.setMode(m) };
});

import { TextGenPanel } from './TextGenPanel';
import { UpstreamModeCard } from '@/modules/settings/components/UpstreamModeCard';
import { UPSTREAM_STATUS_KEY, type UpstreamSnapshot } from '@/modules/settings/upstreamStatus';

const tm = (id: string, name: string): ModelConfig => ({ id: 1, type: 'text', name, modelId: id, basePath: '', enabled: true, hidden: false, sortOrder: 1, requestTemplate: {} });
const LOCAL = tm('local', '本机文本');
const REMOTE = tm('remote', '云端独有文本');
const status = (mode: 'cloud' | 'custom') => ({
  mode, signedIn: mode === 'cloud', stale: false, notice: '', cloudMissing: false,
});
const general = (mode: string) => ({
  version: '1', dataDir: '/d', baseDomain: 'http://gw:3000', baseDomainModified: false, apiKeySet: true, apiKeyMasked: 'sk-••••WXYZ',
  upstreamMode: mode, upstreamModeExplicit: true, cloudConfigured: true, cloudMissing: false,
});

function seed() {
  useCanvasStore.setState({
    nodes: [{ id: 'n1', type: 'text-node', x: 0, y: 0, width: 260, height: 200, status: 'idle', settings: { genPrompt: '写一段分镜' } }] as never,
    connections: [], selectedIds: new Set(['n1']), view: { x: 0, y: 0, zoom: 1 }, lightbox: null,
  });
}
const submitBtn = () => document.querySelector('button[title]') as HTMLButtonElement;

describe('自填用户：本机查询出错后恢复', () => {
  beforeEach(() => {
    vi.clearAllMocks();
    seed();
  });
  afterEach(() => onlineManager.setOnline(true));

  const setup = () => {
    onlineManager.setOnline(false);
    mocks.get.mockResolvedValue({ data: { data: [LOCAL], upstream: status('custom') } });
    mocks.list.mockRejectedValueOnce(new Error('sidecar down')).mockRejectedValueOnce(new Error('sidecar down')).mockResolvedValue([LOCAL]);
    const qc = new QueryClient({ defaultOptions: { queries: { staleTime: 30_000, retry: 1, retryDelay: 0 } } });
    const snap: UpstreamSnapshot = { models: [LOCAL], upstream: status('custom') };
    qc.setQueryData(UPSTREAM_STATUS_KEY, snap);
    render(<QueryClientProvider client={qc}><TextGenPanel nodeId="n1" /></QueryClientProvider>);
    return qc;
  };

  it('重试耗尽后恢复联网：自己取到模型，提交按钮可用', async () => {
    setup();
    await waitFor(() => expect(mocks.list).toHaveBeenCalledTimes(2));
    expect(await screen.findByText('无可用模型')).toBeInTheDocument();
    expect(submitBtn()).toBeDisabled();

    onlineManager.setOnline(true);
    window.dispatchEvent(new Event('online'));
    expect(await screen.findByText('本机文本')).toBeInTheDocument();
    await waitFor(() => expect(submitBtn()).toBeEnabled());
  });

  it('什么事件都没有：按短间隔也会自己好起来', async () => {
    setup();
    await waitFor(() => expect(mocks.list).toHaveBeenCalledTimes(2));
    expect(await screen.findByText('本机文本', {}, { timeout: 6_000 })).toBeInTheDocument();
  }, 10_000);
});

describe('切换模式时在途的旧请求迟到', () => {
  let serverMode: 'cloud' | 'custom';
  let release: (models: ModelConfig[]) => void;

  beforeEach(() => {
    vi.clearAllMocks();
    seed();
    mocks.get.mockImplementation(async () => ({ data: { data: serverMode === 'cloud' ? [REMOTE] : [LOCAL], upstream: status(serverMode) } }));
    mocks.general.mockImplementation(async () => general(serverMode));
    mocks.setMode.mockImplementation(async (m: 'cloud' | 'custom') => {
      serverMode = m;
      return general(m);
    });
  });

  async function run(from: 'cloud' | 'custom', to: 'cloud' | 'custom', lateModel: ModelConfig, wantName: string, goneName: string) {
    serverMode = from;
    mocks.list
      .mockImplementationOnce(() => new Promise<ModelConfig[]>((r) => { release = r; }))
      .mockImplementation(async () => (serverMode === 'cloud' ? [REMOTE] : [LOCAL]));
    const qc = new QueryClient({ defaultOptions: { queries: { staleTime: 30_000, retry: false } } });
    render(
      <QueryClientProvider client={qc}>
        <AntApp>
          <UpstreamModeCard />
          <TextGenPanel nodeId="n1" />
        </AntApp>
      </QueryClientProvider>,
    );
    await waitFor(() => expect(mocks.list).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(qc.getQueryData(UPSTREAM_STATUS_KEY)).toBeDefined());

    fireEvent.click(await screen.findByText('高级'));
    fireEvent.click(await screen.findByRole('button', { name: to === 'custom' ? /切换为自填网关/ : /切换到云端模式/ }));
    fireEvent.click(await screen.findByRole('button', { name: /^切\s*换$/ }));
    await waitFor(() => expect(mocks.setMode).toHaveBeenCalledWith(to));
    await waitFor(() => expect(mocks.list.mock.calls.length).toBeGreaterThanOrEqual(2));
    expect(await screen.findByText(wantName)).toBeInTheDocument();

    release([lateModel]);
    await new Promise((r) => setTimeout(r, 50));
    expect(screen.queryByText(goneName)).toBeNull();
    expect(screen.getByText(wantName)).toBeInTheDocument();
  }

  it('云端 → 自填：迟到的云端响应不能把云端独有模型留在面板上', async () => {
    await run('cloud', 'custom', REMOTE, '本机文本', '云端独有文本');
  });

  it('自填 → 云端：迟到的自填响应不能盖掉云端模型', async () => {
    await run('custom', 'cloud', LOCAL, '云端独有文本', '本机文本');
  });
});
