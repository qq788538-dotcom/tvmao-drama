import { useEffect, useRef } from 'react';
import { Alert, App as AntApp, Button, Card, Descriptions, Space, Typography } from 'antd';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { openExternal } from '@/shared/openExternal';
import { errorText } from '../api';
import { invalidateAfterSettingsChange } from '../invalidate';
import { getAccount, logout, startLogin, type AccountView } from '../accountApi';

/** 登录中每 0.5 秒问一次 sidecar（用户在系统浏览器里完成登录后，状态会变）；窗口重新获得焦点时另外立刻问一次。已登录时隔一分钟刷新余额，顺带发现令牌失效。 */
export const PENDING_POLL_MS = 500;
export function accountRefetchInterval(v: AccountView | undefined): number | false {
  if (v?.status === 'pending') return PENDING_POLL_MS;
  if (v?.status === 'signedIn') return 60_000;
  return false;
}

function formatTime(iso?: string): string {
  if (!iso) return '—';
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? '—' : d.toLocaleString();
}

/** 设置页的云端账号卡片：未登录、登录中、已登录、出错四种样子，另有「未配置云端」的说明。 */
export function AccountCard() {
  const { message } = AntApp.useApp();
  const qc = useQueryClient();
  // 退出和发起登录进行期间不发起账号查询；mutation 开始和结束时 epoch 各加一，期间启动的任何查询
  // （窗口焦点、别处触发的刷新）拿到的都是旧状态，迟到返回也不许写进缓存，否则退出后卡片会被盖回旧邮箱。
  const epoch = useRef(0);
  const mutating = useRef(0);
  const begin = () => {
    mutating.current += 1;
    epoch.current += 1;
    void qc.cancelQueries({ queryKey: ['account'] });
  };
  const end = () => {
    mutating.current -= 1;
    epoch.current += 1;
    void qc.cancelQueries({ queryKey: ['account'] });
  };
  const account = useQuery({
    queryKey: ['account'],
    queryFn: async ({ signal }) => {
      const mine = epoch.current;
      const v = await getAccount(signal);
      if (mine !== epoch.current) return qc.getQueryData<AccountView>(['account']) ?? v;
      return v;
    },
    refetchInterval: (q) => (mutating.current > 0 ? false : accountRefetchInterval(q.state.data)),
    refetchIntervalInBackground: true,
    retry: false,
    // 窗口焦点、页面可见由下面自己的监听处理（会检查 mutating）；库自带的自动刷新会绕过这个检查，所以关掉。
    // 重新联网的自动刷新同样绕过检查；请求只发往本机，联网状态与它无关，也一并关掉。
    refetchOnWindowFocus: false,
    refetchOnReconnect: false,
    // 请求发往本机 sidecar，不依赖外网：系统报告离线时也照常发，连不上云端由 sidecar 判断并回报。
    networkMode: 'always',
  });
  const refresh = () => qc.invalidateQueries({ queryKey: ['account'] });

  // 账号变化（退出、登录成功、换号）立即作废并重取上游状态和运行时模型列表：
  // 画布节点读的是它们，等 60 秒轮询会让退出后的节点继续显示旧账号的云端模型。首次读到状态不算变化。
  const identity = account.data ? `${account.data.status}:${account.data.status === 'signedIn' ? (account.data.userId ?? '') : ''}` : undefined;
  const lastIdentity = useRef<string | undefined>(undefined);
  useEffect(() => {
    if (identity === undefined) return;
    if (lastIdentity.current !== undefined && lastIdentity.current !== identity) invalidateAfterSettingsChange(qc);
    lastIdentity.current = identity;
  }, [identity, qc]);
  const fetchNow = () => {
    if (mutating.current === 0) void account.refetch();
  };

  // 回到喵剧（窗口获得焦点、页面变为可见）时立刻查一次：用户刚在浏览器里登录完，不用等下一次轮询。
  const refetchNow = useRef(fetchNow);
  refetchNow.current = fetchNow;
  useEffect(() => {
    const onFocus = () => refetchNow.current();
    const onVisible = () => {
      if (document.visibilityState === 'visible') onFocus();
    };
    window.addEventListener('focus', onFocus);
    document.addEventListener('visibilitychange', onVisible);
    return () => {
      window.removeEventListener('focus', onFocus);
      document.removeEventListener('visibilitychange', onVisible);
    };
  }, []);

  const login = useMutation({
    networkMode: 'always',
    onMutate: begin,
    mutationFn: async () => {
      const { loginUrl } = await startLogin();
      await openExternal(loginUrl);
    },
    onSuccess: () => {
      end();
      return refresh();
    },
    onError: () => {
      end();
      return refresh();
    },
  });
  const signOut = useMutation({
    networkMode: 'always',
    onMutate: begin,
    mutationFn: logout,
    onSuccess: (v) => {
      end();
      qc.setQueryData(['account'], v);
      invalidateAfterSettingsChange(qc);
    },
    onError: (e) => {
      end();
      message.error(errorText(e));
    },
  });

  const v = account.data;
  let body: React.ReactNode;
  if (account.isError) {
    body = (
      <Alert
        type="error"
        showIcon
        message="读取账号状态失败"
        description={errorText(account.error)}
        action={<Button size="small" onClick={fetchNow}>重试</Button>}
      />
    );
  } else if (!v) {
    body = <Typography.Text type="secondary">读取中…</Typography.Text>;
  } else if (!v.configured) {
    body = (
      <Typography.Paragraph type="secondary" style={{ marginBottom: 0 }}>
        未配置云端。配置云端地址后才能登录账号；没有账号，喵剧的其余功能也照常使用，数据一直保存在本机。
      </Typography.Paragraph>
    );
  } else if (v.status === 'signedIn') {
    body = (
      <Space direction="vertical" size={12} style={{ width: '100%' }}>
        <Descriptions column={1} size="small">
          <Descriptions.Item label="账号">{v.email || v.userId}</Descriptions.Item>
          <Descriptions.Item label="余额">
            {v.balanceAvailable && v.balanceCredits !== undefined ? `${v.balanceCredits} 积分` : '余额暂不可用'}
          </Descriptions.Item>
          <Descriptions.Item label="登录有效期至">{formatTime(v.expiresAt)}</Descriptions.Item>
        </Descriptions>
        <Button onClick={() => signOut.mutate()} loading={signOut.isPending}>
          退出登录
        </Button>
      </Space>
    );
  } else if (v.status === 'pending') {
    body = (
      <Space direction="vertical" size={12} style={{ width: '100%' }}>
        <Alert type="info" showIcon message="登录中" description="请在已打开的浏览器页面里完成登录，完成后这里会自动更新。" />
        <Button onClick={() => signOut.mutate()} loading={signOut.isPending}>
          取消登录
        </Button>
      </Space>
    );
  } else {
    body = (
      <Space direction="vertical" size={12} style={{ width: '100%' }}>
        {login.isError && <Alert type="error" showIcon message={errorText(login.error)} />}
        {v.notice && <Alert type="error" showIcon message={v.notice} />}
        <Typography.Paragraph type="secondary" style={{ marginBottom: 0 }}>
          登录云端账号后可以使用云端的模型。喵剧的项目和素材始终只保存在本机。
        </Typography.Paragraph>
        <Button type="primary" onClick={() => login.mutate()} loading={login.isPending}>
          登录
        </Button>
      </Space>
    );
  }

  return <Card title="云端账号">{body}</Card>;
}
