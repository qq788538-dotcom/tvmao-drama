package account

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"strconv"
	"sync"
	"time"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
)

// CallbackPath 是云端登录完成后跳回的 sidecar 路径（不走本地令牌鉴权，见 http 包的 account_handlers.go）。
const CallbackPath = "/api/v1/account/login/callback"

// meTimeout 是账号接口现取余额的时限，云端慢时不让设置页卡住。
const meTimeout = 5 * time.Second

// Cloud 是账号服务用到的云端接口，*cloud.Client 满足它。
type Cloud interface {
	Configured() bool
	LoginURL(redirectURI, state, codeChallenge string) (string, error)
	Exchange(ctx context.Context, req cloud.ExchangeRequest) (*cloud.Session, error)
	Me(ctx context.Context) (*cloud.User, error)
}

// Service 保管云端会话。方法都可并发调用。
type Service struct {
	store Store
	port  int
	now   func() time.Time
	cloud Cloud

	// callbackMu 让回调从校验到落盘串行，同一个 state 不会被两个并发回调同时换令牌。
	// 它不保护状态，也不挡别的接口。
	callbackMu sync.Mutex

	mu     sync.Mutex // 保护下面三个字段
	state  State
	stored string // 已落盘的编码，没变就不写库
	notice string // 最近一次回到未登录的原因（给设置页显示），不落盘，不含令牌
}

// New 构造服务并读出已存的会话。port 是 sidecar 的监听端口，用来拼回调地址。
// 读库失败或记录损坏时按未登录处理，只记原因（不记记录内容）。云端接口用 SetCloud 在开始服务前接入。
func New(store Store, port int, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	s := &Service{store: store, port: port, now: now, state: SignedOut{}}
	raw, err := store.Get(SessionKey)
	if err != nil {
		log.Printf("读取云端会话失败，按未登录处理: %v", err)
		return s
	}
	st, err := decode(raw)
	if err != nil {
		log.Printf("云端会话记录损坏，按未登录处理: %v", err)
		return s
	}
	s.state, s.stored = st, raw
	return s
}

// Wire 用 sidecar 的数据库、监听端口和环境变量 MIAOJU_CLOUD_ORIGIN 构造生产用的服务。
// 云端地址不合法时只记日志并按未配置处理，应用其余功能照常。
func Wire(conn *sql.DB, port int) *Service {
	s := New(NewSQLStore(conn), port, nil)
	c, err := cloud.NewClient(cloud.Options{Origin: cloud.OriginFromEnv(), Token: s.Token})
	if err != nil {
		log.Printf("云端地址不可用，按未配置处理: %v", err)
		c, _ = cloud.NewClient(cloud.Options{Token: s.Token})
	}
	s.SetCloud(c)
	return s
}

// SetCloud 接入云端接口。只在开始服务前调用。
func (s *Service) SetCloud(c Cloud) { s.cloud = c }

// Cloud 返回云端接口，给后面要访问云端的功能（模型、生成）共用同一个出口。
func (s *Service) Cloud() Cloud { return s.cloud }

// Configured 表示是否配置了云端地址。
func (s *Service) Configured() bool { return s.cloud != nil && s.cloud.Configured() }

// RedirectURI 是回调地址：回环地址加显式端口，云端只放行这种形状。
func (s *Service) RedirectURI() string {
	return "http://127.0.0.1:" + strconv.Itoa(s.port) + CallbackPath
}

// Token 是 cloud.Client 的 TokenFunc：只在已登录且令牌没过期时给出令牌。
func (s *Service) Token(context.Context) (string, error) {
	st := s.current()
	if si, ok := st.(SignedIn); ok {
		return si.AccessToken, nil
	}
	return "", cloud.ErrNoToken
}

// apply 应用一个事件：先算转移，再落盘，落盘成功才更新内存。落盘失败时状态不变并返回错误。
// 转移被拒绝时（err 来自 Transition）仍会落实 Transition 返回的状态（例如过期的 Pending 作废）。
func (s *Service) apply(ev Event) (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	prev := s.state
	next, rejected := Transition(prev, ev, s.now())
	enc, err := encode(next)
	if err != nil {
		return prev, fmt.Errorf("编码会话失败: %w", err)
	}
	if enc != s.stored {
		if enc == "" {
			err = s.store.Delete(SessionKey)
		} else {
			err = s.store.Set(SessionKey, enc)
		}
		if err != nil {
			return prev, fmt.Errorf("保存会话失败: %w", err)
		}
		s.stored = enc
	}
	s.state = next
	s.noteLocked(prev, next, ev)
	return next, rejected
}

// noteLocked 记下回到未登录的原因，给设置页显示；登录成功、发起新登录、主动退出时清掉。
// 换令牌失败的原因由 failCallback 单独写。
func (s *Service) noteLocked(prev, next State, ev Event) {
	switch ev.(type) {
	case LoginStarted, CallbackSucceeded, LoggedOut:
		s.notice = ""
	}
	if next.Kind() != KindSignedOut {
		return
	}
	switch prev.Kind() {
	case KindPending:
		switch ev.(type) {
		case Expire, CallbackArrived, CallbackSucceeded:
			s.notice = Describe(ErrPendingExpired)
		}
	case KindSignedIn:
		switch ev.(type) {
		case Expire:
			s.notice = "登录已过期，请重新登录"
		case TokenRejected:
			s.notice = "登录已失效，请重新登录"
		}
	}
}

// current 先让过期的状态失效，再返回当前状态。
func (s *Service) current() State {
	st, err := s.apply(Expire{})
	if err != nil {
		log.Printf("让过期会话失效时出错: %v", err)
	}
	return st
}

// LoginStart 是发起登录的结果。URL 让前端用系统浏览器打开，不含令牌。
type LoginStart struct {
	URL       string
	ExpiresAt time.Time
}

// StartLogin 生成一次性 state 和 PKCE verifier，记为 Pending，返回云端登录地址。
// 未配置云端返回 cloud.ErrNotConfigured，已登录返回 ErrAlreadySignedIn。
func (s *Service) StartLogin() (LoginStart, error) {
	if !s.Configured() {
		return LoginStart{}, cloud.ErrNotConfigured
	}
	state, err := randomToken()
	if err != nil {
		return LoginStart{}, err
	}
	verifier, err := randomToken()
	if err != nil {
		return LoginStart{}, err
	}
	// 先拼地址再改状态：地址拼不出来就不留下 Pending
	loginURL, err := s.cloud.LoginURL(s.RedirectURI(), state, cloud.CodeChallenge(verifier))
	if err != nil {
		return LoginStart{}, err
	}
	// 先过期一次，免得把已过期的登录当成「已登录」挡住
	s.current()
	next, err := s.apply(LoginStarted{State: state, CodeVerifier: verifier})
	if err != nil {
		return LoginStart{}, err
	}
	return LoginStart{URL: loginURL, ExpiresAt: next.(Pending).ExpiresAt()}, nil
}

// 回调失败的原因，对应登录完成页上给用户看的固定文案。
var (
	// ErrBadCallback 回调缺 code 或 state。不动任何状态。
	ErrBadCallback = errors.New("回调参数不全")
	// ErrCloudUnreachable 换令牌时连不上云端。
	ErrCloudUnreachable = errors.New("连不上云端")
	// ErrCodeRejected 云端不认这个授权码（未知、已用、回调地址或 PKCE 不符）。
	ErrCodeRejected = errors.New("授权码无效或已使用")
	// ErrAudienceDenied 账号类型不允许登录桌面端。
	ErrAudienceDenied = errors.New("该账号不能登录桌面端")
	// ErrBadSession 云端的换令牌响应不可用（state 不一致、令牌已过期、缺用户 ID）。
	ErrBadSession = errors.New("云端返回的登录结果不可用")
)

// CompleteLogin 处理登录回调：只认进行中、未过期、state 相符的 Pending，用其中的 verifier 换令牌。
// 任何失败都不留令牌；除对应的那个 Pending 外不改任何状态（已登录时收到陌生回调，登录保持不变）。
// 返回的错误都是上面的固定原因或 Transition 的拒绝原因，不含令牌、授权码和云端回显。
func (s *Service) CompleteLogin(ctx context.Context, code, state string) error {
	if code == "" || state == "" {
		return ErrBadCallback
	}
	s.callbackMu.Lock()
	defer s.callbackMu.Unlock()

	st, err := s.apply(CallbackArrived{State: state})
	if err != nil {
		return err
	}
	p := st.(Pending) // 校验通过时 Transition 保证是 Pending

	sess, err := s.cloud.Exchange(ctx, cloud.ExchangeRequest{
		Code: code, State: state, RedirectURI: s.RedirectURI(), CodeVerifier: p.CodeVerifier,
	})
	if err != nil {
		reason := classifyExchangeError(err)
		log.Printf("云端登录失败: %s（%s）", reason.Error(), errorCode(err))
		s.failCallback(state, reason)
		return reason
	}
	si := SignedIn{AccessToken: sess.AccessToken, ExpiresAt: sess.ExpiresAt, UserID: sess.User.ID, Email: sess.User.Email}
	if si.UserID == "" || !s.now().Before(si.ExpiresAt) {
		log.Printf("云端登录失败: %s", ErrBadSession.Error())
		s.failCallback(state, ErrBadSession)
		return ErrBadSession
	}
	if _, err := s.apply(CallbackSucceeded{State: state, Session: si}); err != nil {
		// 落盘失败，或 Pending 在换令牌期间被换掉：令牌丢弃
		log.Printf("保存云端登录结果失败: %v", err)
		s.failCallback(state, err)
		return err
	}
	return nil
}

// failCallback 作废这次登录请求并记下原因。只动 state 对应的那个 Pending，别的状态不变。
func (s *Service) failCallback(state string, reason error) {
	if _, err := s.apply(CallbackFailed{State: state}); err != nil {
		if !errors.Is(err, ErrStateMismatch) && !errors.Is(err, ErrNoPending) && !errors.Is(err, ErrPendingExpired) {
			log.Printf("作废登录请求失败: %v", err)
		}
		return
	}
	s.mu.Lock()
	s.notice = Describe(reason)
	s.mu.Unlock()
}

// Describe 把回调的失败原因翻成给用户看的固定文案。只按错误类别选文案，不回显任何来自请求或云端的内容。
func Describe(err error) string {
	switch {
	case errors.Is(err, ErrPendingExpired):
		return "登录超时，请回到喵剧重新登录"
	case errors.Is(err, ErrCloudUnreachable):
		return "连不上云端，请检查网络后重新登录"
	case errors.Is(err, ErrCodeRejected):
		return "授权码无效或已使用，请回到喵剧重新登录"
	case errors.Is(err, ErrAudienceDenied):
		return "该账号不能登录桌面端"
	case errors.Is(err, ErrBadSession):
		return "云端返回的登录结果不可用，请重新登录"
	case errors.Is(err, ErrBadCallback):
		return "登录没有完成：回调参数不全"
	case errors.Is(err, ErrNoPending), errors.Is(err, ErrStateMismatch):
		return "这个登录请求无效或已经使用过，请回到喵剧重新登录"
	}
	return "登录没有完成，请回到喵剧重新登录"
}

func classifyExchangeError(err error) error {
	switch {
	case errors.Is(err, cloud.ErrStateMismatch):
		return ErrBadSession
	case cloud.IsCode(err, cloud.CodeCodeInvalid), cloud.IsCode(err, cloud.CodeInvalidRequest):
		return ErrCodeRejected
	case cloud.IsCode(err, cloud.CodeAudienceDenied):
		return ErrAudienceDenied
	}
	return ErrCloudUnreachable
}

// errorCode 给日志用：云端错误码（契约保证只含大写字母数字下划线），或「网络」。
func errorCode(err error) string {
	var ae *cloud.APIError
	if errors.As(err, &ae) {
		return ae.Code
	}
	return "非云端错误"
}

// Logout 退出：删掉会话。云端没有退出接口，令牌在云端到期前仍有效，所以只能是本地删除。
func (s *Service) Logout() error {
	_, err := s.apply(LoggedOut{})
	return err
}

// View 是账号接口给前端的视图。没有令牌，也没有 state 和 verifier。
type View struct {
	Configured bool
	Status     Kind
	UserID     string
	Email      string
	// ExpiresAt：已登录时是令牌过期时间，登录中时是这次登录请求的截止时间。
	ExpiresAt time.Time
	// BalanceCredits 只在 BalanceAvailable 为 true 时有意义。余额不落库，每次从云端现取。
	BalanceCredits   int64
	BalanceAvailable bool
	// Notice 是最近一次回到未登录的原因，没有则为空。
	Notice string
}

// View 返回当前账号视图。已登录时现取余额：云端报 TOKEN_ 错误就转为未登录，
// 云端不可达、超时、报别的错只让余额暂不可用，保持已登录。
func (s *Service) View(ctx context.Context) View {
	v := View{Configured: s.Configured()}
	switch cur := s.current().(type) {
	case SignedIn:
		v.Status, v.UserID, v.Email, v.ExpiresAt = KindSignedIn, cur.UserID, cur.Email, cur.ExpiresAt
		if v.Configured {
			mctx, cancel := context.WithTimeout(ctx, meTimeout)
			me, err := s.cloud.Me(mctx)
			cancel()
			switch {
			case err == nil:
				v.BalanceCredits, v.BalanceAvailable = me.BalanceCredits, true
			case cloud.IsAuthError(err):
				if _, aerr := s.apply(TokenRejected{AccessToken: cur.AccessToken}); aerr != nil {
					log.Printf("云端拒绝了令牌，转为未登录时出错: %v", aerr)
				} else {
					v = View{Configured: true, Status: KindSignedOut}
				}
			default:
				log.Printf("现取余额失败，余额暂不可用: %s", errorCode(err))
			}
		}
	case Pending:
		v.Status, v.ExpiresAt = KindPending, cur.ExpiresAt()
	default:
		v.Status = KindSignedOut
	}
	s.mu.Lock()
	v.Notice = s.notice
	s.mu.Unlock()
	return v
}

// randomToken 是 32 字节随机数的 base64url（43 个字符，满足 PKCE 对 verifier 长度的要求）。
func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("生成随机数失败: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
