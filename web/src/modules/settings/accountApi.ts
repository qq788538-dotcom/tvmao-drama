// 云端账号接口（sidecar 的 /api/v1/account）。令牌只在 sidecar 里，前端永远拿不到；
// 登录地址也由 sidecar 返回，这里只负责转交给系统浏览器。
import { authHeaders, buildHttpUrl, getServerInfo } from '@/shared/server';

export type AccountStatus = 'signedOut' | 'pending' | 'signedIn';

export interface AccountView {
  /** 是否配置了云端地址；没配时其余字段都是未登录的样子。 */
  configured: boolean;
  status: AccountStatus;
  email?: string;
  userId?: string;
  /** 已登录：令牌过期时间；登录中：这次登录请求的截止时间（RFC 3339）。 */
  expiresAt?: string;
  /** 可用余额，每次现取自云端；balanceAvailable 为 false 时没有。 */
  balanceCredits?: number;
  /** 云端不可达等原因取不到余额时为 false，此时仍是已登录。 */
  balanceAvailable: boolean;
  /** 最近一次回到未登录的原因（登录失败、超时、令牌失效）。 */
  notice?: string;
}

export interface LoginStart {
  loginUrl: string;
  expiresAt: string;
}

export class AccountApiError extends Error {
  constructor(public status: number, message: string, public code?: string) {
    super(message);
    this.name = 'AccountApiError';
  }
}

async function request<T>(method: 'GET' | 'POST' | 'DELETE', path: string, signal?: AbortSignal): Promise<T> {
  const info = await getServerInfo();
  let resp: Response;
  try {
    resp = await fetch(buildHttpUrl(info, `/api/v1/account${path}`), { method, headers: { ...authHeaders(info) }, signal });
  } catch (e) {
    if (signal?.aborted) throw e; // 被取消的请求不是「连接失败」
    throw new Error('连接本地服务失败，请稍后重试');
  }
  const text = await resp.text();
  let data: any = null;
  try {
    data = text ? JSON.parse(text) : null;
  } catch {
    data = null;
  }
  if (!resp.ok) {
    throw new AccountApiError(resp.status, data?.error ?? `请求失败（HTTP ${resp.status}）`, data?.code);
  }
  return data as T;
}

export const getAccount = (signal?: AbortSignal) => request<AccountView>('GET', '', signal);
export const startLogin = () => request<LoginStart>('POST', '/login/start');
/** 退出；登录中时等于取消登录。返回退出后的账号状态。 */
export const logout = () => request<AccountView>('DELETE', '');
