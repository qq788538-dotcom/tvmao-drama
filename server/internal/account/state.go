// Package account 管理喵剧桌面端的云端账号会话：登录（授权码 + PKCE）、退出、令牌的保管。
//
// 令牌只存在 sidecar：存进加密库 settings 表的 cloud_session，永远不进发给前端的响应、日志和错误文本。
// 本地用户仍是 id=1，云端账号只是挂在它上面的一份凭据，本地项目不按云端账号隔离。
//
// 登录状态是带标签的类型（SignedOut / Pending / SignedIn），所有转移都收在 Transition 这一个纯函数里，
// 不依赖时钟以外的任何东西，表在 state_test.go 里逐条覆盖。
package account

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"time"
)

// PendingTTL 是登录请求（state）的有效期，超时就作废。
const PendingTTL = 5 * time.Minute

// Kind 是状态的标签，也是对前端和存储用的名字。
type Kind string

const (
	KindSignedOut Kind = "signedOut"
	KindPending   Kind = "pending"
	KindSignedIn  Kind = "signedIn"
)

// State 是登录状态，只有下面三种实现。
type State interface {
	Kind() Kind
}

// SignedOut 没有登录，也没有进行中的登录。
type SignedOut struct{}

// Pending 已经打开了登录页，在等回调。State 是一次性的，CodeVerifier 是 PKCE 的原文。
type Pending struct {
	State        string
	CodeVerifier string
	CreatedAt    time.Time
}

// SignedIn 已登录。AccessToken 是凭据，String/GoString 会把它隐去。
// Origin 是签发这个令牌的云端地址（规范化后），令牌只能交给这个地址；与当前配置的云端不一致就作废。
type SignedIn struct {
	AccessToken string
	ExpiresAt   time.Time
	UserID      string // 云端的不透明 ID，不要解析
	Email       string
	Origin      string
}

func (SignedOut) Kind() Kind { return KindSignedOut }
func (Pending) Kind() Kind   { return KindPending }
func (SignedIn) Kind() Kind  { return KindSignedIn }

// ExpiresAt 是这次登录请求的截止时间。
func (p Pending) ExpiresAt() time.Time { return p.CreatedAt.Add(PendingTTL) }

func (p Pending) String() string {
	return fmt.Sprintf("Pending{createdAt=%s state=<redacted> verifier=<redacted>}", p.CreatedAt.Format(time.RFC3339))
}
func (p Pending) GoString() string { return p.String() }

func (s SignedIn) String() string {
	return fmt.Sprintf("SignedIn{user=%s expiresAt=%s token=<redacted>}", s.UserID, s.ExpiresAt.Format(time.RFC3339))
}
func (s SignedIn) GoString() string { return s.String() }

// Event 是引起状态转移的事件，只有下面几种。
type Event interface{ event() }

// Expire 让过期的状态失效：过期的 Pending、过期的 SignedIn 都回到 SignedOut。每次读状态前先应用它。
type Expire struct{}

// LoginStarted 用户点了登录，State 和 CodeVerifier 是新生成的。
type LoginStarted struct{ State, CodeVerifier string }

// CallbackArrived 回调到了（还没换令牌）。通过校验时状态不变，调用方从 Pending 里取 CodeVerifier 去换令牌。
type CallbackArrived struct{ State string }

// CallbackSucceeded 换令牌成功。
type CallbackSucceeded struct {
	State   string
	Session SignedIn
}

// CallbackFailed 换令牌失败。对应的 Pending 作废（授权码一次有效，要重新登录）。
type CallbackFailed struct{ State string }

// TokenRejected 云端对这个令牌返回了 TOKEN_ 错误码。只有当前登录用的就是这个令牌时才生效，
// 免得一个迟到的旧请求把刚重新登录的会话踢掉。
type TokenRejected struct{ AccessToken string }

// LoggedOut 用户主动退出，任何状态都回到 SignedOut。
type LoggedOut struct{}

func (Expire) event()            {}
func (LoginStarted) event()      {}
func (CallbackArrived) event()   {}
func (CallbackSucceeded) event() {}
func (CallbackFailed) event()    {}
func (TokenRejected) event()     {}
func (LoggedOut) event()         {}

// 事件被拒绝的原因。被拒绝时状态不变（除非转移表里另有说明）。
var (
	// ErrAlreadySignedIn 已登录时不能再发起登录，要先退出。
	ErrAlreadySignedIn = errors.New("已经登录，请先退出再登录")
	// ErrNoPending 当前没有进行中的登录（未知的、已用过的 state 也落到这里，不区分，免得回调成为探测接口）。
	ErrNoPending = errors.New("没有进行中的登录请求")
	// ErrStateMismatch 回调带的 state 与进行中的登录不一致。进行中的登录原样保留。
	ErrStateMismatch = errors.New("state 不一致")
	// ErrPendingExpired 登录请求超过 PendingTTL，已作废。
	ErrPendingExpired = errors.New("登录请求已过期")
)

func stateEqual(a, b string) bool {
	return a != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func expired(s State, now time.Time) bool {
	switch v := s.(type) {
	case Pending:
		return !now.Before(v.ExpiresAt())
	case SignedIn:
		return !now.Before(v.ExpiresAt)
	}
	return false
}

// Transition 是唯一的转移函数：返回新状态和拒绝原因。err != nil 表示事件被拒绝，
// 此时 next 就是该保留的状态（通常等于 cur，唯一的例外是下表里写明「作废」的行）。
//
//	当前状态 \ 事件        LoginStarted     CallbackArrived(s)     CallbackSucceeded(s)   CallbackFailed(s)   TokenRejected(t)     LoggedOut   Expire
//	SignedOut              → Pending        拒 NoPending           拒 NoPending           拒 NoPending        不变                 → SignedOut 不变
//	Pending, s 相符且未过期  → Pending(新)    不变（放行）            → SignedIn             → SignedOut         不变                 → SignedOut 不变
//	Pending, s 相符但已过期  → Pending(新)    → SignedOut，拒 Expired → SignedOut，拒 Expired → SignedOut，拒 Expired 不变            → SignedOut → SignedOut
//	Pending, s 不符         → Pending(新)    拒 StateMismatch       拒 StateMismatch       拒 StateMismatch    不变                 → SignedOut 过期则 → SignedOut
//	SignedIn（未过期）       拒 AlreadySignedIn 拒 NoPending          拒 NoPending           拒 NoPending        令牌相符 → SignedOut  → SignedOut 不变
//	SignedIn（已过期）       → Pending(新)    拒 NoPending           拒 NoPending           拒 NoPending        令牌相符 → SignedOut  → SignedOut → SignedOut
//
// 不属于 Pending 的状态永远不会被回调改动：已登录时收到陌生的回调，登录保持不变。
func Transition(cur State, ev Event, now time.Time) (next State, err error) {
	if cur == nil {
		cur = SignedOut{}
	}
	switch e := ev.(type) {
	case Expire:
		if expired(cur, now) {
			return SignedOut{}, nil
		}
		return cur, nil

	case LoggedOut:
		return SignedOut{}, nil

	case LoginStarted:
		if si, ok := cur.(SignedIn); ok && !expired(si, now) {
			return cur, ErrAlreadySignedIn
		}
		return Pending{State: e.State, CodeVerifier: e.CodeVerifier, CreatedAt: now}, nil

	case CallbackArrived:
		return callback(cur, e.State, now, func(Pending) State { return cur })

	case CallbackSucceeded:
		return callback(cur, e.State, now, func(Pending) State { return e.Session })

	case CallbackFailed:
		return callback(cur, e.State, now, func(Pending) State { return SignedOut{} })

	case TokenRejected:
		if si, ok := cur.(SignedIn); ok && stateEqual(si.AccessToken, e.AccessToken) {
			return SignedOut{}, nil
		}
		return cur, nil
	}
	return cur, fmt.Errorf("未知事件 %T", ev)
}

// callback 是三个回调事件共用的校验：只有 Pending、state 相符、未过期才执行 ok，别的状态一律不动。
func callback(cur State, state string, now time.Time, ok func(Pending) State) (State, error) {
	p, isPending := cur.(Pending)
	if !isPending {
		return cur, ErrNoPending
	}
	if !stateEqual(p.State, state) {
		return cur, ErrStateMismatch
	}
	if expired(p, now) {
		return SignedOut{}, ErrPendingExpired
	}
	return ok(p), nil
}
