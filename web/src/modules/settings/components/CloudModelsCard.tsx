import { Alert, Button, Card, Space, Table, Tag, Typography } from 'antd';
import type { ModelConfig } from '@/shared/api';
import { openSettings } from '../settingsModalStore';
import { useUpstreamSnapshot } from '../upstreamStatus';

const TYPE_LABEL: Record<string, string> = { text: '文本', image: '图片', video: '视频', audio: '音频' };

/** 云端模式下的模型中心：云端给的模型列表，只读。网关地址、API Key、单个模型的独立上游在云端模式下都不出现。 */
export function CloudModelsCard() {
  const snap = useUpstreamSnapshot();
  const status = snap.data?.upstream;
  const models = snap.data?.models ?? [];
  return (
    <Card title="云端模型">
      <Space direction="vertical" size={12} style={{ width: '100%' }}>
        <Typography.Paragraph type="secondary" style={{ marginBottom: 0 }}>
          模型由云端提供，这里只读；调用云端的网关地址和密钥都在云端，喵剧不保存。
        </Typography.Paragraph>
        {status && !status.signedIn && (
          <Alert
            type="info"
            showIcon
            message="请先登录云端账号，登录后可使用云端模型"
            action={
              <Button size="small" onClick={() => openSettings('general')}>
                去登录
              </Button>
            }
          />
        )}
        {status?.signedIn && status.stale && <Alert type="warning" showIcon message={status.notice || '列表可能已过期'} />}
        {status?.signedIn && !status.stale && models.length === 0 && status.notice && <Alert type="warning" showIcon message={status.notice} />}
        <Table<ModelConfig>
          rowKey="modelId"
          loading={snap.isLoading}
          dataSource={models}
          pagination={false}
          size="middle"
          columns={[
            {
              title: '名称',
              render: (_, m) => (
                <Space direction="vertical" size={0}>
                  <span>{m.name}</span>
                  <Typography.Text type="secondary" style={{ fontSize: 12 }}>
                    {m.modelId}
                  </Typography.Text>
                </Space>
              ),
            },
            { title: '类型', width: 80, render: (_, m) => <Tag>{TYPE_LABEL[m.type] ?? m.type}</Tag> },
            { title: '价格', dataIndex: 'priceNote', render: (v?: string) => v || '—' },
          ]}
        />
      </Space>
    </Card>
  );
}
