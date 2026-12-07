// 测试预加载：让所有 net.Server.listen 都以 EPERM 失败，模拟沙箱里不许监听端口。
import net from 'node:net';

net.Server.prototype.listen = function listen() {
  process.nextTick(() => this.emit('error', Object.assign(new Error('listen EPERM: operation not permitted 127.0.0.1'), { code: 'EPERM' })));
  return this;
};
