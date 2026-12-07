import { Alert, App as AntApp, Button, Card, Collapse, Space, Tag, Typography } from 'antd';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { errorText, getGeneral, setUpstreamMode, type GeneralSettings, type UpstreamMode } from '../api';
import { invalidateAfterSettingsChange } from '../invalidate';
import { UPSTREAM_STATUS_KEY, applyGeneralToSnapshot, type UpstreamSnapshot } from '../upstreamStatus';

/** 没有配置云端、也没有残留的云端选择时没有可选的模式，整张卡片不出现，自填用户看到的页面和以前一样。 */
export function showsModeCard(g: GeneralSettings | undefined): boolean {
  return !!g && (g.cloudConfigured === true || g.cloudMissing === true);
}

/** 模型中心顶部：当前上游模式。切换入口放在「高级」里；切换只改模式，不动已填的 API Key。 */
export function UpstreamModeCard() {
  const { message, modal } = AntApp.useApp();
  const qc = useQueryClient();
  // 发往本机 sidecar 的查询和修改：系统报告离线时也不暂停。
  const general = useQuery({ queryKey: ['settings-general'], queryFn: getGeneral, networkMode: 'always' });
  const g = general.data;

  const switchMode = useMutation({
    mutationFn: (mode: UpstreamMode) => setUpstreamMode(mode),
    networkMode: 'always',
    onSuccess: (next) => {
      qc.setQueryData(['settings-general'], next);
      // 马上按 PUT 的响应更新上游状态，不依赖随后那次刷新成功：刷新失败时节点的提交按钮也已按新模式拦住。
      qc.setQueryData<UpstreamSnapshot>(UPSTREAM_STATUS_KEY, (old) => applyGeneralToSnapshot(old, next));
      invalidateAfterSettingsChange(qc);
      message.success(next.upstreamMode === 'cloud' ? '已切换到云端模式' : '已切换到自填网关');
    },
    onError: (e) => message.error(errorText(e)),
  });

  if (!showsModeCard(g)) return null;
  const mode: UpstreamMode = g?.upstreamMode === 'cloud' ? 'cloud' : 'custom';

  const toCustom = () =>
    modal.confirm({
      title: '切换为自填网关？',
      content: '之后使用你自己填写的网关地址和 API Key，已填的 Key 会保留。云端账号不会退出。',
      okText: '切换',
      cancelText: '取消',
      onOk: () => switchMode.mutateAsync('custom'),
    });
  const toCloud = () =>
    modal.confirm({
      title: '切换到云端模式？',
      content: '之后模型列表来自云端，需要登录云端账号。你填写的网关地址和 API Key 会保留，随时可以切回来。',
      okText: '切换',
      cancelText: '取消',
      onOk: () => switchMode.mutateAsync('cloud'),
    });

  return (
    <Card title="上游模式">
      <Space direction="vertical" size={12} style={{ width: '100%' }}>
        {g?.cloudMissing && (
          <Alert
            type="warning"
            showIcon
            message="之前选择的是云端模式，但现在没有配置云端，已按自填网关处理。配置云端地址后可以重新切换到云端模式。"
          />
        )}
        <div>
          <Tag color={mode === 'cloud' ? 'blue' : 'default'}>{mode === 'cloud' ? '云端' : '自填网关'}</Tag>
          <Typography.Text type="secondary">
            {mode === 'cloud'
              ? '模型列表和价格来自云端，需要登录云端账号。云端生成即将支持。'
              : '使用你自己填写的网关地址和 API Key。'}
          </Typography.Text>
        </div>
        <Collapse
          ghost
          items={[
            {
              key: 'advanced',
              label: '高级',
              children:
                mode === 'cloud' ? (
                  <Button onClick={toCustom} loading={switchMode.isPending}>
                    切换为自填网关
                  </Button>
                ) : g?.cloudConfigured ? (
                  <Button onClick={toCloud} loading={switchMode.isPending}>
                    切换到云端模式
                  </Button>
                ) : (
                  <Typography.Text type="secondary">没有配置云端地址，不能切换到云端模式。</Typography.Text>
                ),
            },
          ]}
        />
      </Space>
    </Card>
  );
}
