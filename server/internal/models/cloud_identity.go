package models

import (
	"context"
	"errors"
	"strconv"
)

// CloudIdentity 是发起一次云端请求时的账号快照：云端用户 ID 和签发会话的云端地址。
// 模型目录按它分缓存的键，请求也按它校验（见 WithCloudIdentity）。
type CloudIdentity struct {
	UserID string
	Origin string
	// Epoch 是账号服务的身份世代号（见 ModeState.CloudEpoch）：同一个用户退出再登录也是新的世代，旧缓存不能沿用。
	Epoch uint64
}

func (id CloudIdentity) key() string {
	return id.UserID + "\x00" + id.Origin + "\x00" + strconv.FormatUint(id.Epoch, 10)
}

type cloudIdentityCtxKey struct{}

// WithCloudIdentity 把身份快照放进 ctx 交给 CloudAPI：实现方在取令牌前后核对账号还是不是这个身份，
// 不是就返回 ErrCloudIdentityChanged、不发请求，免得 B 的令牌取回 A 的目录、再被缓存到 A 的键下。
func WithCloudIdentity(ctx context.Context, id CloudIdentity) context.Context {
	return context.WithValue(ctx, cloudIdentityCtxKey{}, id)
}

// CloudIdentityFrom 取出 WithCloudIdentity 放进去的身份快照。
func CloudIdentityFrom(ctx context.Context) (CloudIdentity, bool) {
	id, ok := ctx.Value(cloudIdentityCtxKey{}).(CloudIdentity)
	return id, ok
}

// ErrCloudIdentityChanged：请求发出之前账号已经换了（退出、换号）。这次请求没有发出，调用方不缓存、不清缓存。
var ErrCloudIdentityChanged = errors.New("云端账号在请求期间发生了变化")

// ModePinner 是设置仓库的可选能力：只在 upstream_mode 还没有合法值时把它写成 mode（原子的“没有才写”），
// 已有合法值（比如用户刚好在这一刻显式选了）一律不动。模式来源用它把推断结果一次性落成显式值。
type ModePinner interface {
	PinUpstreamModeIfUnset(mode UpstreamMode) error
}
