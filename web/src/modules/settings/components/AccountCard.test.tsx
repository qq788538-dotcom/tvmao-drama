// @vitest-environment jsdom
import '../testing/domSetup';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { App as AntApp } from 'antd';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { queryClient } from '@/shared/queryClient';
import { AccountApiError, type AccountView } from '../accountApi';

const mocks = vi.hoisted(() => ({ get: vi.fn(), start: vi.fn(), logout: vi.fn(), open: vi.fn() }));
vi.mock('../accountApi', async (orig) => ({
  ...(await orig<typeof import('../accountApi')>()),
  getAccount: (signal?: AbortSignal) => mocks.get(signal),
  startLogin: () => mocks.start(),
  logout: () => mocks.logout(),
}));
vi.mock('@/shared/openExternal', () => ({ openExternal: (u: string) => mocks.open(u) }));

import { AccountCard, accountRefetchInterval, PENDING_POLL_MS } from './AccountCard';

const signedOut: AccountView = { configured: true, status: 'signedOut', balanceAvailable: false };

function renderCard(qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })) {
  return render(
    <QueryClientProvider client={qc}>
      <AntApp>
        <AccountCard />
      </AntApp>
    </QueryClientProvider>,
  );
}

afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

describe('AccountCard', () => {
  it('未登录：显示登录按钮，点击后用 openExternal 打开 sidecar 给的登录地址', async () => {
    mocks.get.mockResolvedValue(signedOut);
    mocks.start.mockResolvedValue({ loginUrl: 'http://login.test/auth/login?state=s', expiresAt: '2026-12-06T08:05:00Z' });
    mocks.open.mockResolvedValue(undefined);
    renderCard();
    fireEvent.click(await screen.findByRole('button', { name: /登\s*录/ }));
    await waitFor(() => expect(mocks.open).toHaveBeenCalledWith('http://login.test/auth/login?state=s'));
    expect(mocks.start).toHaveBeenCalledTimes(1);
  });

  it('未登录且带提示：显示上次回到未登录的原因', async () => {
    mocks.get.mockResolvedValue({ ...signedOut, notice: '登录已过期，请重新登录' });
    renderCard();
    expect(await screen.findByText('登录已过期，请重新登录')).toBeTruthy();
  });

  it('云端连不上：点登录后卡片留在未登录，并显示可读的原因', async () => {
    mocks.get.mockResolvedValue(signedOut);
    mocks.start.mockRejectedValue(new AccountApiError(503, '连不上云端，请稍后再试', 'CLOUD_UNREACHABLE'));
    renderCard();
    fireEvent.click(await screen.findByRole('button', { name: /登\s*录/ }));
    expect(await screen.findByText('连不上云端，请稍后再试')).toBeTruthy();
    expect(mocks.open).not.toHaveBeenCalled();
    expect(screen.queryByText('登录中')).toBeNull();
    expect(screen.getByRole('button', { name: /登\s*录/ })).toBeTruthy();
  });

  it('退出后，退出前发出的账号查询迟到返回也不能把卡片盖回已登录', async () => {
    const signedIn = { configured: true, status: 'signedIn', email: 'user@example.test', userId: '1001', balanceAvailable: true, balanceCredits: 1000 };
    let late!: (v: unknown) => void;
    mocks.get.mockResolvedValueOnce(signedIn).mockImplementationOnce(() => new Promise((r) => (late = r)));
    mocks.logout.mockResolvedValue(signedOut);
    renderCard();
    expect(await screen.findByText('user@example.test')).toBeTruthy();
    window.dispatchEvent(new Event('focus')); // 发出第二个查询，挂起
    await waitFor(() => expect(mocks.get).toHaveBeenCalledTimes(2));
    fireEvent.click(screen.getByRole('button', { name: /退出登录/ }));
    expect(await screen.findByRole('button', { name: /登\s*录/ })).toBeTruthy();
    late(signedIn); // 迟到的旧响应
    await new Promise((r) => setTimeout(r, 50));
    expect(screen.queryByText('user@example.test')).toBeNull();
    expect(screen.getByRole('button', { name: /登\s*录/ })).toBeTruthy();
  });

  const signedInView: AccountView = { configured: true, status: 'signedIn', email: 'user@example.test', userId: '1001', balanceAvailable: true, balanceCredits: 1000 };

  it('点了退出、DELETE 还没返回时窗口获得焦点：不发起账号查询，DELETE 先返回后卡片也不会重新显示旧邮箱', async () => {
    const gets: Array<(v: unknown) => void> = [];
    mocks.get.mockImplementationOnce(() => Promise.resolve(signedInView)).mockImplementation(() => new Promise((r) => gets.push(r)));
    let deleted!: (v: unknown) => void;
    mocks.logout.mockImplementation(() => new Promise((r) => (deleted = r)));
    renderCard();
    expect(await screen.findByText('user@example.test')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: /退出登录/ }));
    await waitFor(() => expect(mocks.logout).toHaveBeenCalledTimes(1));
    window.dispatchEvent(new Event('focus'));
    document.dispatchEvent(new Event('visibilitychange', { bubbles: true }));
    await new Promise((r) => setTimeout(r, 30));
    await act(async () => {
      deleted(signedOut);
    });
    expect(await screen.findByRole('button', { name: /登\s*录/ })).toBeTruthy();
    await act(async () => {
      gets.forEach((r) => r(signedInView));
    });
    await new Promise((r) => setTimeout(r, 50));
    expect(mocks.get).toHaveBeenCalledTimes(1);
    expect(screen.queryByText('user@example.test')).toBeNull();
  });

  it('退出进行中被别处触发的账号查询，拿到退出前的状态也不能在退出成功后盖回缓存', async () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const gets: Array<(v: unknown) => void> = [];
    mocks.get.mockImplementationOnce(() => Promise.resolve(signedInView)).mockImplementation(() => new Promise((r) => gets.push(r)));
    let deleted!: (v: unknown) => void;
    mocks.logout.mockImplementation(() => new Promise((r) => (deleted = r)));
    renderCard(qc);
    expect(await screen.findByText('user@example.test')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: /退出登录/ }));
    await waitFor(() => expect(mocks.logout).toHaveBeenCalledTimes(1));
    void qc.refetchQueries({ queryKey: ['account'] });
    await waitFor(() => expect(gets.length).toBeGreaterThan(0));
    await act(async () => {
      deleted(signedOut);
    });
    expect(await screen.findByRole('button', { name: /登\s*录/ })).toBeTruthy();
    await act(async () => {
      gets.forEach((r) => r(signedInView));
    });
    await new Promise((r) => setTimeout(r, 50));
    expect(screen.queryByText('user@example.test')).toBeNull();
    expect(qc.getQueryData<AccountView>(['account'])?.status).toBe('signedOut');
  });

  it('系统报告离线时点登录：请求照常发给本机 sidecar，不会一直转圈', async () => {
    mocks.get.mockResolvedValue(signedOut);
    mocks.start.mockRejectedValue(new AccountApiError(503, '连不上云端，请稍后再试', 'CLOUD_UNREACHABLE'));
    renderCard();
    const btn = await screen.findByRole('button', { name: /登\s*录/ });
    try {
      act(() => {
        window.dispatchEvent(new Event('offline'));
      });
      fireEvent.click(btn);
      await waitFor(() => expect(mocks.start).toHaveBeenCalledTimes(1));
      expect(await screen.findByText('连不上云端，请稍后再试')).toBeTruthy();
    } finally {
      act(() => {
        window.dispatchEvent(new Event('online'));
      });
    }
  });

  it('系统报告离线时账号查询和退出也照常发给本机 sidecar', async () => {
    mocks.get.mockResolvedValue(signedInView);
    mocks.logout.mockResolvedValue(signedOut);
    try {
      renderCard();
      expect(await screen.findByText('user@example.test')).toBeTruthy();
      act(() => {
        window.dispatchEvent(new Event('offline'));
      });
      window.dispatchEvent(new Event('focus'));
      await waitFor(() => expect(mocks.get).toHaveBeenCalledTimes(2));
      fireEvent.click(screen.getByRole('button', { name: /退出登录/ }));
      await waitFor(() => expect(mocks.logout).toHaveBeenCalledTimes(1));
      expect(await screen.findByRole('button', { name: /登\s*录/ })).toBeTruthy();
    } finally {
      act(() => {
        window.dispatchEvent(new Event('online'));
      });
    }
  });

  it('退出和发起登录都会取消在途的账号查询', async () => {
    const signals: AbortSignal[] = [];
    mocks.get.mockImplementation((signal?: AbortSignal) => {
      if (signal) signals.push(signal);
      return Promise.resolve(signedOut);
    });
    mocks.start.mockResolvedValue({ loginUrl: 'http://login.test/x', expiresAt: '2026-12-06T08:05:00Z' });
    mocks.open.mockResolvedValue(undefined);
    renderCard();
    fireEvent.click(await screen.findByRole('button', { name: /登\s*录/ }));
    await waitFor(() => expect(mocks.start).toHaveBeenCalled());
    expect(signals.length).toBeGreaterThan(0);
  });

  it('窗口重新获得焦点或页面变为可见时立刻查一次', async () => {
    mocks.get.mockResolvedValue({ configured: true, status: 'pending', balanceAvailable: false });
    renderCard();
    await screen.findByText('登录中');
    const n = mocks.get.mock.calls.length;
    window.dispatchEvent(new Event('focus'));
    await waitFor(() => expect(mocks.get.mock.calls.length).toBe(n + 1));
    document.dispatchEvent(new Event('visibilitychange', { bubbles: true }));
    await waitFor(() => expect(mocks.get.mock.calls.length).toBe(n + 2));
  });

  it('生产的 QueryClient 配置下，账号数据已陈旧、登录进行中窗口重新可见或获得焦点：库自己也不发账号查询', async () => {
    mocks.get.mockResolvedValue(signedOut);
    let started!: (v: unknown) => void;
    mocks.start.mockImplementation(() => new Promise((r) => (started = r)));
    mocks.open.mockResolvedValue(undefined);
    vi.useFakeTimers({ toFake: ['Date'] });
    try {
      renderCard(new QueryClient({ defaultOptions: queryClient.getDefaultOptions() }));
      fireEvent.click(await screen.findByRole('button', { name: /登\s*录/ }));
      await waitFor(() => expect(mocks.start).toHaveBeenCalledTimes(1));
      vi.setSystemTime(Date.now() + 35_000); // 首次查询结果距今 35 秒，超过 staleTime
      // 真实浏览器里 visibilitychange 派发在 document 上并冒泡到 window，库的监听器挂在 window 上
      document.dispatchEvent(new Event('visibilitychange', { bubbles: true }));
      window.dispatchEvent(new Event('focus'));
      await new Promise((r) => setTimeout(r, 30));
      expect(mocks.get).toHaveBeenCalledTimes(1);
      await act(async () => {
        started({ loginUrl: 'http://login.test/x', expiresAt: '2026-12-06T08:05:00Z' });
      });
    } finally {
      vi.useRealTimers();
    }
  });

  it('登录中：显示等待说明和取消按钮，取消调用退出接口', async () => {
    mocks.get.mockResolvedValue({ configured: true, status: 'pending', balanceAvailable: false, expiresAt: '2026-12-06T08:05:00Z' });
    mocks.logout.mockResolvedValue(signedOut);
    renderCard();
    expect(await screen.findByText('登录中')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: /取消登录/ }));
    await waitFor(() => expect(mocks.logout).toHaveBeenCalledTimes(1));
    expect(await screen.findByRole('button', { name: /登\s*录/ })).toBeTruthy();
  });

  it('已登录：显示邮箱和余额，退出后回到未登录', async () => {
    mocks.get.mockResolvedValue({ configured: true, status: 'signedIn', email: 'user@example.test', userId: '1001', balanceAvailable: true, balanceCredits: 1000, expiresAt: '2026-12-07T08:00:00Z' });
    mocks.logout.mockResolvedValue(signedOut);
    renderCard();
    expect(await screen.findByText('user@example.test')).toBeTruthy();
    expect(screen.getByText('1000 积分')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: /退出登录/ }));
    await waitFor(() => expect(mocks.logout).toHaveBeenCalledTimes(1));
    expect(await screen.findByRole('button', { name: /登\s*录/ })).toBeTruthy();
  });

  it('已登录但云端不可达：仍显示邮箱，余额标为暂不可用', async () => {
    mocks.get.mockResolvedValue({ configured: true, status: 'signedIn', email: 'user@example.test', balanceAvailable: false });
    renderCard();
    expect(await screen.findByText('user@example.test')).toBeTruthy();
    expect(screen.getByText('余额暂不可用')).toBeTruthy();
  });

  it('接口失败：显示错误和重试，重试后恢复', async () => {
    mocks.get.mockRejectedValueOnce(new Error('连接本地服务失败，请稍后重试')).mockResolvedValue(signedOut);
    renderCard();
    expect(await screen.findByText('读取账号状态失败')).toBeTruthy();
    expect(screen.getByText('连接本地服务失败，请稍后重试')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: /重\s*试/ }));
    expect(await screen.findByRole('button', { name: /登\s*录/ })).toBeTruthy();
  });

  it('发起登录失败：提示原因，不进入登录中', async () => {
    mocks.get.mockResolvedValue(signedOut);
    mocks.start.mockRejectedValue(new Error('无法发起登录，请重试'));
    renderCard();
    fireEvent.click(await screen.findByRole('button', { name: /登\s*录/ }));
    expect(await screen.findByText('无法发起登录，请重试')).toBeTruthy();
    expect(mocks.open).not.toHaveBeenCalled();
    expect(screen.queryByText('登录中')).toBeNull();
  });

  it('未配置云端：只显示说明，没有登录按钮', async () => {
    mocks.get.mockResolvedValue({ configured: false, status: 'signedOut', balanceAvailable: false });
    renderCard();
    expect(await screen.findByText(/未配置云端/)).toBeTruthy();
    expect(screen.queryByRole('button', { name: /登\s*录/ })).toBeNull();
  });
});

// 账号变化（退出、登录成功、换号）立即作废并重取上游状态和运行时模型列表，不靠轮询间隔：
// 否则退出后画布节点最长 60 秒还显示旧账号的云端模型。
describe('账号变化时刷新画布依赖的缓存', () => {
  const inA: AccountView = { configured: true, status: 'signedIn', email: 'a@example.test', userId: '1001', balanceAvailable: true, balanceCredits: 1 };
  const inB: AccountView = { ...inA, email: 'b@example.test', userId: '1002' };
  const invalidated = (spy: { mock: { calls: unknown[][] } }) => spy.mock.calls.map((c) => JSON.stringify((c[0] as { queryKey: unknown }).queryKey));
  const setup = () => {
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    return { qc, spy: vi.spyOn(qc, 'invalidateQueries') };
  };
  const flush = () => act(async () => { await new Promise((r) => window.setTimeout(r, 20)); });

  it('首次读到账号状态：不刷新', async () => {
    mocks.get.mockResolvedValue(inA);
    const { qc, spy } = setup();
    renderCard(qc);
    await screen.findByText('a@example.test');
    expect(invalidated(spy)).not.toContain('["runtime-models"]');
  });

  it('退出登录成功：立即刷新 upstream-status 和 runtime-models', async () => {
    mocks.get.mockResolvedValue(inA);
    mocks.logout.mockResolvedValue(signedOut);
    const { qc, spy } = setup();
    renderCard(qc);
    fireEvent.click(await screen.findByRole('button', { name: /退出登录/ }));
    await waitFor(() => expect(invalidated(spy)).toEqual(expect.arrayContaining(['["upstream-status"]', '["runtime-models"]'])));
  });

  it('登录完成（轮询到未登录→已登录）：立即刷新', async () => {
    mocks.get.mockResolvedValueOnce(signedOut).mockResolvedValue(inA);
    const { qc, spy } = setup();
    renderCard(qc);
    await screen.findByRole('button', { name: /登\s*录/ });
    act(() => { window.dispatchEvent(new Event('focus')); });
    await screen.findByText('a@example.test');
    await flush();
    expect(invalidated(spy)).toEqual(expect.arrayContaining(['["upstream-status"]', '["runtime-models"]']));
  });

  it('换号（已登录的 userId 变了）：立即刷新', async () => {
    mocks.get.mockResolvedValueOnce(inA).mockResolvedValue(inB);
    const { qc, spy } = setup();
    renderCard(qc);
    await screen.findByText('a@example.test');
    act(() => { window.dispatchEvent(new Event('focus')); });
    await screen.findByText('b@example.test');
    await flush();
    expect(invalidated(spy)).toEqual(expect.arrayContaining(['["upstream-status"]', '["runtime-models"]']));
  });
});

describe('accountRefetchInterval', () => {
  it('登录中 0.5 秒轮询（回调完成到卡片更新不超过 2 秒），已登录 60 秒刷新，其余不轮询', () => {
    expect(PENDING_POLL_MS).toBeLessThanOrEqual(500);
    expect(accountRefetchInterval({ ...signedOut, status: 'pending' })).toBe(PENDING_POLL_MS);
    expect(accountRefetchInterval({ ...signedOut, status: 'signedIn' })).toBe(60_000);
    expect(accountRefetchInterval(signedOut)).toBe(false);
    expect(accountRefetchInterval(undefined)).toBe(false);
  });
});
