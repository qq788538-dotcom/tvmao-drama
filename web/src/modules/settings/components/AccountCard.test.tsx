// @vitest-environment jsdom
import '../testing/domSetup';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { App as AntApp } from 'antd';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import type { AccountView } from '../accountApi';

const mocks = vi.hoisted(() => ({ get: vi.fn(), start: vi.fn(), logout: vi.fn(), open: vi.fn() }));
vi.mock('../accountApi', () => ({
  getAccount: () => mocks.get(),
  startLogin: () => mocks.start(),
  logout: () => mocks.logout(),
}));
vi.mock('@/shared/openExternal', () => ({ openExternal: (u: string) => mocks.open(u) }));

import { AccountCard, accountRefetchInterval } from './AccountCard';

const signedOut: AccountView = { configured: true, status: 'signedOut', balanceAvailable: false };

function renderCard() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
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

describe('accountRefetchInterval', () => {
  it('登录中 2 秒轮询，已登录 60 秒刷新，其余不轮询', () => {
    expect(accountRefetchInterval({ ...signedOut, status: 'pending' })).toBe(2000);
    expect(accountRefetchInterval({ ...signedOut, status: 'signedIn' })).toBe(60_000);
    expect(accountRefetchInterval(signedOut)).toBe(false);
    expect(accountRefetchInterval(undefined)).toBe(false);
  });
});
