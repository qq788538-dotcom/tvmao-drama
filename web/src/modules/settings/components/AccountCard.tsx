import { useEffect, useRef } from 'react';
import { Alert, App as AntApp, Button, Card, Descriptions, Space, Typography } from 'antd';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { openExternal } from '@/shared/openExternal';
import { errorText } from '../api';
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
  // 退出和发起登录会让所有在途的账号查询作废：epoch 变了，迟到的旧响应就不许写进缓存，
  // 否则退出后卡片会被一个更早发出的查询盖回「已登录」。
  const epoch = useRef(0);
  const invalidateInFlight = () => {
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
    refetchInterval: (q) => accountRefetchInterval(q.state.data),
    refetchIntervalInBackground: true,
    retry: false,
  });
  const refresh = () => qc.invalidateQueries({ queryKey: ['account'] });

  // 回到喵剧（窗口获得焦点、页面变为可见）时立刻查一次：用户刚在浏览器里登录完，不用等下一次轮询。
  const refetchNow = useRef(account.refetch);
  refetchNow.current = account.refetch;
  useEffect(() => {
    const onFocus = () => void refetchNow.current();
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
    onMutate: invalidateInFlight,
    mutationFn: async () => {
      const { loginUrl } = await startLogin();
      await openExternal(loginUrl);
    },
    onSuccess: refresh,
    onError: () => void refresh(),
  });
  const signOut = useMutation({
    onMutate: invalidateInFlight,
    mutationFn: logout,
    onSuccess: (v) => qc.setQueryData(['account'], v),
    onError: (e) => message.error(errorText(e)),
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
        action={<Button size="small" onClick={() => void account.refetch()}>重试</Button>}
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
