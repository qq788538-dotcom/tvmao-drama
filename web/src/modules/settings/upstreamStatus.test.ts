import { describe, expect, it } from 'vitest';
import { gateOf, normalizeStatus, type UpstreamStatus } from './upstreamStatus';

const st = (over: Partial<UpstreamStatus>): UpstreamStatus => ({ mode: 'custom', signedIn: false, stale: false, notice: '', cloudMissing: false, ...over });

describe('gateOf', () => {
  it('没取到状态（加载中、取失败）和自填模式一样：不拦', () => {
    for (const s of [undefined, st({}), st({ signedIn: true }), st({ stale: true, notice: 'x' })]) {
      expect(gateOf(s)).toEqual({ mode: 'custom', signInRequired: false, submitBlocked: false, submitHint: '', stale: false, notice: '' });
    }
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
