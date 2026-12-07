import { describe, expect, it } from 'vitest';
import { gateOf, normalizeStatus, snapshotChanged, type UpstreamSnapshot, type UpstreamStatus } from './upstreamStatus';

const st = (over: Partial<UpstreamStatus>): UpstreamStatus => ({ mode: 'custom', signedIn: false, stale: false, notice: '', cloudMissing: false, ...over });

describe('gateOf', () => {
  it('自填模式状态已返回：不拦', () => {
    for (const s of [st({}), st({ signedIn: true }), st({ stale: true, notice: 'x' })]) {
      expect(gateOf(s)).toMatchObject({ mode: 'custom', signInRequired: false, submitBlocked: false, submitHint: '', stale: false, notice: '' });
    }
  });

  it('状态还没返回：按不可提交处理，说明是在确认上游模式', () => {
    const g = gateOf(undefined);
    expect(g.submitBlocked).toBe(true);
    expect(g.submitHint).toContain('确认');
    expect(g.signInRequired).toBe(false);
  });

  it('状态加载失败：同样不可提交（不放行），说明会自动重试', () => {
    const g = gateOf(undefined, true);
    expect(g.submitBlocked).toBe(true);
    expect(g.submitHint).toContain('重试');
  });

  it('云端模式未登录：要登录，提交不可用', () => {
    expect(gateOf(st({ mode: 'cloud', notice: '请先登录' }))).toEqual({
      mode: 'cloud', signInRequired: true, submitBlocked: true, submitHint: '请先登录云端账号', stale: false, notice: '请先登录',
    });
  });

  it('云端模式已登录：不用再登录，提交仍不可用并写明云端生成即将支持', () => {
    const g = gateOf(st({ mode: 'cloud', signedIn: true }));
    expect(g).toMatchObject({ signInRequired: false, submitBlocked: true });
    expect(g.submitHint).toContain('云端生成即将支持');
  });

  it('云端列表过期时带上标记和原因', () => {
    expect(gateOf(st({ mode: 'cloud', signedIn: true, stale: true, notice: '可能已过期' }))).toMatchObject({ stale: true, notice: '可能已过期' });
  });
});

describe('normalizeStatus', () => {
  it('旧 sidecar 没有 upstream 字段：自填', () => {
    expect(normalizeStatus(undefined)).toEqual(st({}));
    expect(normalizeStatus(null)).toEqual(st({}));
    expect(normalizeStatus({})).toEqual(st({}));
  });
  it('只认 cloud 为云端，其余都是自填；cloudMissing 保留', () => {
    expect(normalizeStatus({ mode: 'custom', cloudMissing: true })).toEqual(st({ cloudMissing: true }));
    expect(normalizeStatus({ mode: 'cloud', signedIn: true, stale: true, notice: 'n' })).toEqual(st({ mode: 'cloud', signedIn: true, stale: true, notice: 'n' }));
    expect(normalizeStatus({ mode: 'cloud' })).toEqual(st({ mode: 'cloud' }));
  });
});

describe('snapshotChanged', () => {
  const snap = (models: string[], over: Partial<UpstreamStatus> = {}): UpstreamSnapshot => ({
    models: models.map((m, i) => ({ id: i + 1, type: 'image', name: m, modelId: m, basePath: '', enabled: true, hidden: false, sortOrder: i, requestTemplate: {} })),
    upstream: st({ mode: 'cloud', signedIn: true, ...over }),
  });

  it('状态完全一样：没变', () => {
    expect(snapshotChanged(snap(['a']), snap(['a']))).toBe(false);
  });
  it('目录从空变为有（首次取云端失败、下一轮成功）：变了', () => {
    expect(snapshotChanged(snap([], { notice: '暂时连不上云端' }), snap(['a']))).toBe(true);
  });
  it('目录内容变了、顺序变了：变了', () => {
    expect(snapshotChanged(snap(['a']), snap(['a', 'b']))).toBe(true);
    expect(snapshotChanged(snap(['a', 'b']), snap(['b', 'a']))).toBe(true);
  });
  it('只有说明文字变了：变了', () => {
    expect(snapshotChanged(snap([], { notice: 'x' }), snap([], { notice: 'y' }))).toBe(true);
  });
  it('模式、登录、过期标记变了：变了', () => {
    expect(snapshotChanged(snap(['a']), snap(['a'], { signedIn: false }))).toBe(true);
    expect(snapshotChanged(snap(['a']), snap(['a'], { stale: true }))).toBe(true);
    expect(snapshotChanged(snap(['a']), { ...snap(['a']), upstream: st({}) })).toBe(true);
  });
});
