// @vitest-environment jsdom
import '../testing/domSetup';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { App as AntApp } from 'antd';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';

const mocks = vi.hoisted(() => ({
  general: {} as Record<string, unknown>,
  setMode: vi.fn(),
  snapshot: { models: [] as any[], upstream: { mode: 'cloud', signedIn: true, stale: false, notice: '', cloudMissing: false } as any },
}));

vi.mock('../api', async (orig) => ({
  ...(await orig<typeof import('../api')>()),
  getGeneral: async () => mocks.general,
  listModels: async () => [
    { id: 1, type: 'image', name: '本地图像', modelId: 'local-img', enabled: true, hidden: false, sortOrder: 1, basePath: '/v1/x', imageInputFormat: 'url', imageRequestMode: 'json', requestTemplate: {}, pollingTemplate: null, uiSchema: null, genControl: null, modifiedFields: [], references: [], upstream: { configured: false, baseUrl: '', apiKeyMasked: '' } },
  ],
  setUpstreamMode: (m: string) => mocks.setMode(m),
}));
// 云端模型和状态来自 /models 响应：直接给 axios 实例一个假的 get。
vi.mock('@/shared/api', async (orig) => ({
  ...(await orig<typeof import('@/shared/api')>()),
  api: { get: async () => ({ data: { data: mocks.snapshot.models, upstream: mocks.snapshot.upstream } }) },
}));

import { ModelCenterPage } from './ModelCenterPage';
import { useSettingsModal } from '../settingsModalStore';

const general = (over: Record<string, unknown> = {}) => ({
  version: '1', dataDir: '/d', baseDomain: 'http://gw:3000', baseDomainModified: false, apiKeySet: true, apiKeyMasked: 'sk-••••••••WXYZ',
  upstreamMode: 'custom', upstreamModeExplicit: false, cloudConfigured: true, cloudMissing: false, ...over,
});

function renderPage() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={qc}>
      <AntApp>
        <ModelCenterPage />
      </AntApp>
    </QueryClientProvider>,
  );
}

async function openAdvanced() {
  fireEvent.click(await screen.findByText('高级'));
}

beforeEach(() => {
  mocks.setMode.mockReset();
  mocks.snapshot = {
    models: [{ id: 7, type: 'image', name: '假图像模型', modelId: 'fake-image', priceNote: '10 积分/张', enabled: true, hidden: false, sortOrder: 0, basePath: '', requestTemplate: {} }],
    upstream: { mode: 'cloud', signedIn: true, stale: false, notice: '', cloudMissing: false },
  };
  useSettingsModal.setState({ open: true, tab: 'models' });
});

describe('模型中心：自填模式', () => {
  it('配了云端：顶部显示当前模式，全局上游和模型表照旧；高级里可切到云端', async () => {
    mocks.general = general();
    renderPage();
    expect(await screen.findByText('自填网关')).toBeTruthy();
    expect(screen.getByText(/上游服务（全局）/)).toBeTruthy();
    expect(await screen.findByText('本地图像')).toBeTruthy();
    expect(screen.queryByText('云端模型')).toBeNull();
    await openAdvanced();
    expect(screen.getByRole('button', { name: /切换到云端模式/ })).toBeTruthy();
    expect(screen.queryByRole('button', { name: /切换为自填网关/ })).toBeNull();
  });

  it('没配云端：没有模式卡片，页面和以前一样', async () => {
    mocks.general = general({ cloudConfigured: false });
    renderPage();
    expect(await screen.findByText(/上游服务（全局）/)).toBeTruthy();
    expect(screen.queryByText('上游模式')).toBeNull();
    expect(screen.queryByText('高级')).toBeNull();
  });

  it('库里存着 cloud 但没配云端：按自填处理，并说明原因；不给切到云端的按钮', async () => {
    mocks.general = general({ cloudConfigured: false, cloudMissing: true, upstreamModeExplicit: true });
    renderPage();
    expect(await screen.findByText(/没有配置云端，已按自填网关处理/)).toBeTruthy();
    expect(screen.getByText(/上游服务（全局）/)).toBeTruthy();
    await openAdvanced();
    expect(screen.queryByRole('button', { name: /切换到云端模式/ })).toBeNull();
  });

  it('切到云端：确认后只调 setUpstreamMode("cloud")', async () => {
    mocks.general = general();
    mocks.setMode.mockResolvedValue(general({ upstreamMode: 'cloud', upstreamModeExplicit: true }));
    renderPage();
    await openAdvanced();
    fireEvent.click(screen.getByRole('button', { name: /切换到云端模式/ }));
    fireEvent.click(await screen.findByRole('button', { name: /^切\s*换$/ }));
    await waitFor(() => expect(mocks.setMode).toHaveBeenCalledWith('cloud'));
    expect(mocks.setMode).toHaveBeenCalledTimes(1);
  });
});

describe('模型中心：云端模式', () => {
  beforeEach(() => {
    mocks.general = general({ upstreamMode: 'cloud', upstreamModeExplicit: true });
  });

  it('顶部显示云端模式；网关地址、API Key、模型独立上游的输入都不出现；显示云端模型', async () => {
    renderPage();
    expect(await screen.findByText('云端')).toBeTruthy();
    expect(await screen.findByText('假图像模型')).toBeTruthy();
    expect(screen.getByText('10 积分/张')).toBeTruthy();
    expect(screen.queryByText(/上游服务（全局）/)).toBeNull();
    expect(screen.queryByText('API Key')).toBeNull();
    expect(screen.queryByText('上游地址')).toBeNull();
    expect(screen.queryByPlaceholderText(/your-gateway/)).toBeNull();
    expect(document.querySelector('input[type=password]')).toBeNull();
    expect(screen.queryByText('本地图像')).toBeNull();
    expect(screen.queryByRole('button', { name: /测试连接/ })).toBeNull();
    expect(screen.queryByText('独立上游')).toBeNull();
  });

  it('高级里能切为自填网关，切换不动 API Key（只发 setUpstreamMode("custom")）', async () => {
    mocks.setMode.mockResolvedValue(general({ upstreamMode: 'custom', upstreamModeExplicit: true }));
    renderPage();
    await openAdvanced();
    fireEvent.click(screen.getByRole('button', { name: /切换为自填网关/ }));
    fireEvent.click(await screen.findByRole('button', { name: /^切\s*换$/ }));
    await waitFor(() => expect(mocks.setMode).toHaveBeenCalledWith('custom'));
    expect(mocks.setMode).toHaveBeenCalledTimes(1);
  });

  it('未登录：提示登录，点「去登录」打开设置里的账号卡片所在页', async () => {
    mocks.snapshot = { models: [], upstream: { mode: 'cloud', signedIn: false, stale: false, notice: '请先登录云端账号，登录后可使用云端模型', cloudMissing: false } };
    renderPage();
    fireEvent.click(await screen.findByRole('button', { name: /去登录/ }, { timeout: 8000 }));
    expect(useSettingsModal.getState().tab).toBe('general');
  }, 20000);

  it('云端列表过期：显示可能已过期的提示，列表仍在', async () => {
    mocks.snapshot.upstream = { mode: 'cloud', signedIn: true, stale: true, notice: '云端暂时连不上，显示的是上次获取的模型列表，可能已过期', cloudMissing: false };
    renderPage();
    expect(await screen.findByText(/可能已过期/)).toBeTruthy();
    expect(screen.getByText('假图像模型')).toBeTruthy();
  });
});
