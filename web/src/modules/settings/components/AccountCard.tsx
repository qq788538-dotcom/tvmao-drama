import { Alert, App as AntApp, Button, Card, Descriptions, Space, Typography } from 'antd';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { openExternal } from '@/shared/openExternal';
import { errorText } from '../api';
import { getAccount, logout, startLogin, type AccountView } from '../accountApi';

/** 登录中每 2 秒问一次 sidecar（用户在系统浏览器里完成登录后，状态会变）。已登录时隔一分钟刷新余额，顺带发现令牌失效。 */
export function accountRefetchInterval(v: AccountView | undefined): number | false {
  if (v?.status === 'pending') return 2000;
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
  const account = useQuery({
    queryKey: ['account'],
    queryFn: getAccount,
    refetchInterval: (q) => accountRefetchInterval(q.state.data),
    retry: false,
  });
  const refresh = () => qc.invalidateQueries({ queryKey: ['account'] });

  const login = useMutation({
    mutationFn: async () => {
      const { loginUrl } = await startLogin();
      await openExternal(loginUrl);
    },
    onSuccess: refresh,
    onError: (e) => {
      message.error(errorText(e));
      void refresh();
    },
  });
  const signOut = useMutation({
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
