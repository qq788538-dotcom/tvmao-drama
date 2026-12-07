// 运行时模型查询（networkMode always）必须全部走 useRuntimeModels 这一个入口：
// 出错恢复监听挂在入口里，任何组件无论单独挂载与否都能恢复。以后新增订阅点绕过入口，这里会报错。
import { describe, expect, it } from 'vitest';

const sources = import.meta.glob('/src/**/*.{ts,tsx}', { query: '?raw', import: 'default', eager: true }) as Record<string, string>;
const prod = Object.entries(sources).filter(([p]) => !/\.test\.tsx?$/.test(p));

const ENTRY = '/src/modules/settings/upstreamStatus.ts';
const API = '/src/shared/api.ts';

describe('运行时模型查询只有一个入口', () => {
  it('除入口和 API 定义外，没有文件直接引用 listRuntimeModels 或自己写 runtime-models 的 queryKey', () => {
    const offenders = prod
      .filter(([p]) => p !== ENTRY && p !== API)
      .filter(([, s]) => /\blistRuntimeModels\b/.test(s) || /queryKey:\s*\[\s*['"]runtime-models['"]/.test(s))
      .map(([p]) => p);
    expect(offenders).toEqual([]);
  });

  it('订阅点都改用 useRuntimeModels（至少覆盖已知的 13 个组件）', () => {
    const users = prod.filter(([p, s]) => p !== ENTRY && /\buseRuntimeModels\b/.test(s)).map(([p]) => p.split('/').pop());
    for (const name of [
      'CanvasEditorPage.tsx', 'HistoryPanel.tsx', 'VideoActionsBar.tsx', 'GenVideoNode.tsx', 'GenAudioNode.tsx', 'GenImageNode.tsx',
      'BatchVideoDialog.tsx', 'AddAssetDialog.tsx', 'VideoContinuationBar.tsx', 'TextGenPanel.tsx', 'SegmentReshootBar.tsx',
      'MultiAnglePanel.tsx', 'LightPanel.tsx',
    ]) expect(users).toContain(name);
  });

  it('入口自己带恢复监听，并设 networkMode always', () => {
    const src = sources[ENTRY];
    const body = src.slice(src.indexOf('export function useRuntimeModels'));
    expect(body).toMatch(/watchRecovery\(/);
    expect(body).toMatch(/networkMode:\s*'always'/);
  });
});
