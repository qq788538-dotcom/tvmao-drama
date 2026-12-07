// 测试用的临时目录：必须落在仓库目录树之外。
// 否则 Node 从临时目录向上解析模块时，会找到仓库里真实装的 playwright 之类的包，测试结果就取决于机器上装了什么。
import { mkdtempSync, realpathSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { isAbsolute, join, relative } from 'node:path';

export function isInside(parent, child) {
  const rel = relative(parent, child);
  return rel === '' || (!rel.startsWith('..') && !isAbsolute(rel));
}

/** 返回仓库之外的临时目录的真实路径：先试 tmpdir()（TMPDIR），它落在仓库里就退到 /tmp、/var/tmp。 */
export function outsideRepoTmpBase(repo) {
  const realRepo = realpathSync(repo);
  for (const candidate of [tmpdir(), '/tmp', '/var/tmp']) {
    try {
      const real = realpathSync(candidate);
      if (!isInside(realRepo, real)) return real;
    } catch {
      // 这个位置不存在，试下一个
    }
  }
  throw new Error(`找不到仓库目录树（${realRepo}）之外的临时目录`);
}

/** 在仓库之外建一个本次运行唯一的目录，返回真实路径。 */
export function mkdtempOutsideRepo(repo, prefix) {
  return realpathSync(mkdtempSync(join(outsideRepoTmpBase(repo), prefix)));
}
