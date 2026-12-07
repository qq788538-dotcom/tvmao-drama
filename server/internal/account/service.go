package account

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
)

// CallbackPath 是云端登录完成后跳回的 sidecar 路径（不走本地令牌鉴权，见 http 包的 account_handlers.go）。
const CallbackPath = "/api/v1/account/login/callback"

// meTimeout 是账号接口现取余额的时限，云端慢时不让设置页卡住。
const meTimeout = 5 * time.Second

// probeTimeout 是发起登录前探测云端是否可达的时限。
const probeTimeout = 2500 * time.Millisecond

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
	// origin 是当前配置的云端地址（规范化后），未配置为空。已登录的会话只在它与签发地址一致时有效。
	origin string
	// probe 在发起登录前探测云端是否可达；nil 表示不探测（单测）。
	probe func(ctx context.Context) error

	// callbackMu 让回调从校验到落盘串行，同一个 state 不会被两个并发回调同时换令牌。
	// 它不保护状态，也不挡别的接口。
	callbackMu sync.Mutex

	mu     sync.Mutex // 保护下面几个字段
	state  State
	epoch  uint64 // 登录身份的世代号，见 setStateLocked
	stored string // 已落盘的编码，没变就不写库
	notice string // 最近一次回到未登录的原因（给设置页显示），不落盘，不含令牌

	dropFailLogged bool // 作废会话但落库失败的日志只记一次，免得轮询刷屏
}

// New 构造服务并读出已存的会话。port 是 sidecar 的监听端口，用来拼回调地址。
// 读库失败、记录损坏或是旧版本留下的记录时按未登录处理，只记原因（不记记录内容），库里的残留在第一次读状态时删掉。
// 云端接口和云端地址用 SetCloud、SetOrigin 在开始服务前接入。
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
		log.Printf("云端会话记录不可用，按未登录处理并清掉: %v", err)
		s.stored = raw // 与未登录的编码（空）不同，第一次读状态时会把残留删掉
		return s
	}
	s.state, s.stored = st, raw
	return s
}

// NormalizeOrigin 是云端地址唯一的规范化：会话绑定的比较、登录前的探测、传给 cloud.NewClient 的地址都用它的结果，
// 所以「比较时认为相同」就是「实际连到同一个主机和端口」。
// 规则：用 net/url 解析；scheme 和主机小写；去掉与 scheme 对应的默认端口（http 80、https 443）；去尾斜杠；
// IPv6 字面量保留方括号。主机名只接受 ASCII，不做国际化域名转换，含非 ASCII 字符（包括百分号编码）的一律不合法，
// 否则两个不同的写法可能小写后相同、实际连接时却是不同的主机。
// 不能带路径、查询串、片段、用户名密码（与 cloud 包一致）。不合法返回空串。
func NormalizeOrigin(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.ContainsAny(raw, "?#") {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" || u.User != nil {
		return ""
	}
	if strings.Trim(u.Path, "/") != "" {
		return ""
	}
	host := u.Hostname() // 先校验再小写：strings.ToLower 会把 İ 变成 i，校验必须看原文
	if host == "" || strings.ContainsRune(host, '%') {
		return ""
	}
	for i := 0; i < len(host); i++ {
		if c := host[i]; c < 0x21 || c > 0x7e {
			return ""
		}
	}
	host = strings.ToLower(host)
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	out := u.Scheme + "://" + host
	if ps := u.Port(); ps != "" {
		port, err := strconv.Atoi(ps)
		if err != nil || port < 1 || port > 65535 {
			return ""
		}
		if !(u.Scheme == "http" && port == 80) && !(u.Scheme == "https" && port == 443) {
			out += ":" + strconv.Itoa(port)
		}
	}
	return out
}

// Wire 用 sidecar 的数据库、监听端口和环境变量 MIAOJU_CLOUD_ORIGIN 构造生产用的服务。
// 云端地址不合法时只记日志并按未配置处理，应用其余功能照常。
func Wire(conn *sql.DB, port int) *Service {
	s := New(NewSQLStore(conn), port, nil)
	// 先规范化，再用同一个结果构造云端客户端、做会话比较、做探测。
	raw := cloud.OriginFromEnv()
	origin := NormalizeOrigin(raw)
	if raw != "" && origin == "" {
		log.Printf("云端地址不可用（需要 ASCII 主机名的 http(s) 地址，不带路径、查询串、用户名密码），按未配置处理")
	}
	c, err := cloud.NewClient(cloud.Options{Origin: origin, Token: s.Token})
	if err != nil {
		log.Printf("云端地址不可用，按未配置处理: %v", err)
		origin = ""
		c, _ = cloud.NewClient(cloud.Options{Token: s.Token})
	}
	s.SetCloud(c)
	s.SetOrigin(origin)
	if s.origin != "" {
		s.probe = httpProbe(s.origin)
	}
	return s
}

// SetCloud 接入云端接口。只在开始服务前调用。
func (s *Service) SetCloud(c Cloud) { s.cloud = c }

// SetOrigin 告诉服务当前配置的云端地址，并立刻清掉不属于这个地址的已存会话（含旧格式、未配置时的会话）。
// 只在开始服务前调用。
func (s *Service) SetOrigin(origin string) {
	s.origin = NormalizeOrigin(origin)
	s.current()
}

// SetProbe 设置发起登录前的可达性探测；nil 表示不探测。只在开始服务前调用。
func (s *Service) SetProbe(p func(ctx context.Context) error) { s.probe = p }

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

// Identity 给出当前已登录会话的云端用户 ID 和签发它的云端地址（规范化后）；未登录、已过期或会话属于别的云端时 ok 为 false。
// 不含令牌，不访问云端，可以在每次解析上游时调用。
func (s *Service) Identity() (userID, origin string, ok bool) {
	si, signedIn := s.current().(SignedIn)
	if !signedIn {
		return "", "", false
	}
	return si.UserID, si.Origin, true
}

// RejectToken 在云端拒绝了 token 之后调用：只有 token 仍是当前会话用的令牌时才回到未登录，
// 迟到的旧请求不会踢掉刚重新登录的会话。
func (s *Service) RejectToken(token string) {
	if token == "" {
		return
	}
	if _, err := s.apply(TokenRejected{AccessToken: token}); err != nil {
		log.Printf("云端拒绝了令牌，转为未登录时出错: %v", err)
	}
}

// RejectOnAuthError 在调用云端失败后调用：err 是 TOKEN_ 类错误（无效、过期、被撤销）时按 RejectToken 处理，返回 true。
// token 是发起这次调用之前取到的令牌（Token），不是调用之后再取的。
func (s *Service) RejectOnAuthError(token string, err error) bool {
	if err == nil || !cloud.IsAuthError(err) {
		return false
	}
	s.RejectToken(token)
	return true
}

// foreignLocked 判断已登录的会话是不是别的云端（或旧格式、未配置云端时）签发的：
// 这种会话的令牌绝不能交出去，也不能展示。
func (s *Service) foreignLocked(st State) bool {
	si, ok := st.(SignedIn)
	if !ok {
		return false
	}
	return s.origin == "" || si.Origin == "" || NormalizeOrigin(si.Origin) != s.origin
}

// identityOf 是「谁在登录」的标识：已登录是用户、签发地址和令牌，其余状态一律是空。令牌也算：重新登录换了令牌就是新身份。
func identityOf(st State) string {
	si, ok := st.(SignedIn)
	if !ok {
		return ""
	}
	return si.UserID + "\x00" + si.Origin + "\x00" + si.AccessToken
}

// setStateLocked 是写 s.state 的唯一入口：登录身份发生任何变化（登录成功、退出、令牌被拒、过期、云端地址变化）都让世代号加一。
// 依赖登录身份的缓存（模型目录）把世代号放进键里，世代一变自然失效，不用每条路径各自记得去清。
func (s *Service) setStateLocked(old, next State) {
	s.state = next
	if identityOf(old) != identityOf(next) {
		s.epoch++
	}
}

// IdentityEpoch 在同一次加锁里给出当前登录身份和身份世代号，二者是一致的快照。未登录（含会话属于别的云端）时 ok 为 false，
// 世代号仍然有效：未登录期间发生的变化也会让它变。
func (s *Service) IdentityEpoch() (userID, origin string, epoch uint64, ok bool) {
	s.current()
	s.mu.Lock()
	defer s.mu.Unlock()
	si, signedIn := s.state.(SignedIn)
	if !signedIn || s.foreignLocked(si) {
		return "", "", s.epoch, false
	}
	return si.UserID, si.Origin, s.epoch, true
}

// apply 应用一个事件：先算转移，再落盘，落盘成功才更新内存。落盘失败时状态不变并返回错误。
// 转移被拒绝时（err 来自 Transition）仍会落实 Transition 返回的状态（例如过期的 Pending 作废）。
// 例外是转到未登录：落盘（删库）失败时内存里照样转为未登录，令牌不再交出；库里的残留下次启动时
// 会按云端地址和过期规则再清一次，下一次 apply 也会重试删除。
func (s *Service) apply(ev Event) (State, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.state
	prev := old
	if s.foreignLocked(prev) {
		prev = SignedOut{}
		s.notice = "云端地址已变更或登录记录已过时，请重新登录"
	}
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
			if next.Kind() != KindSignedOut {
				s.setStateLocked(old, prev)
				return prev, fmt.Errorf("保存会话失败: %w", err)
			}
			if !s.dropFailLogged {
				s.dropFailLogged = true
				log.Printf("会话已在内存中作废，但从库里删除失败。库里的记录会留到下一次成功删除；若重启时它未到期且云端地址相同，会被恢复成已登录: %v", err)
			}
			s.setStateLocked(old, next)
			s.noteLocked(prev, next, ev)
			if rejected == nil {
				rejected = fmt.Errorf("保存会话失败: %w", err)
			}
			return next, rejected
		}
		s.stored = enc
		s.dropFailLogged = false
	}
	s.setStateLocked(old, next)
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
// 未配置云端返回 cloud.ErrNotConfigured，已登录返回 ErrAlreadySignedIn，云端连不上返回 ErrCloudDown
// （此时不进入 Pending，免得用户对着浏览器的连接错误页干等）。
func (s *Service) StartLogin(ctx context.Context) (LoginStart, error) {
	if !s.Configured() {
		return LoginStart{}, cloud.ErrNotConfigured
	}
	if _, signedIn := s.current().(SignedIn); signedIn {
		return LoginStart{}, ErrAlreadySignedIn
	}
	if s.probe != nil {
		if err := s.probe(ctx); err != nil {
			log.Printf("发起登录前探测云端失败: %s", describeProbeError(err))
			return LoginStart{}, ErrCloudDown
		}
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
	// ErrCloudDown 发起登录前探测不到云端。
	ErrCloudDown = errors.New("连不上云端，请稍后再试")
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
		log.Printf("云端登录失败: %s（%s）", reason.Error(), describeCloudError(err))
		s.failCallback(state, reason)
		return reason
	}
	si := SignedIn{AccessToken: sess.AccessToken, ExpiresAt: sess.ExpiresAt, UserID: sess.User.ID, Email: sess.User.Email, Origin: s.origin}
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

// describeCloudError 给日志用：说清是云端返回了错误码、网络不可达或超时，还是云端回了非预期的响应。
// 只输出固定类别和云端错误码（契约保证只含大写字母数字下划线），不回显错误原文（里面可能有令牌或云端回显）。
func describeCloudError(err error) string {
	var ae *cloud.APIError
	var syn *json.SyntaxError
	var typ *json.UnmarshalTypeError
	var ne net.Error
	switch {
	case errors.As(err, &ae):
		return fmt.Sprintf("云端返回错误 %s（HTTP %d）", ae.Code, ae.Status)
	case errors.Is(err, cloud.ErrUnexpectedRedirect):
		return "云端返回了非预期的重定向"
	case errors.Is(err, cloud.ErrStateMismatch):
		return "云端返回的 state 与请求的不一致"
	case errors.Is(err, context.DeadlineExceeded):
		return "网络超时，云端没有在时限内响应"
	case errors.As(err, &ne), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.ECONNRESET):
		return "网络不可达，没能连上云端"
	case errors.As(err, &syn), errors.As(err, &typ):
		return "云端返回了非预期的响应（不是约定的 JSON）"
	case strings.HasPrefix(err.Error(), "请求云端失败"), strings.HasPrefix(err.Error(), "请求云端超时"):
		return "网络不可达，没能连上云端"
	}
	return "云端返回了非预期的响应"
}

func describeProbeError(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "网络超时，云端没有在时限内响应"
	}
	return "网络不可达，没能连上云端"
}

// httpProbe 探测云端是否可达：对云端地址发一个不带令牌、不跟随重定向的 GET，收到任何 HTTP 响应都算可达。
func httpProbe(origin string) func(ctx context.Context) error {
	hc := &http.Client{
		Timeout:       probeTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/", nil)
		if err != nil {
			return err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return resp.Body.Close()
	}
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

// viewOf 按给定状态组出视图（不含余额）。未配置云端时一律是未登录的样子，不带提示。
func (s *Service) viewOf(cur State) View {
	if !s.Configured() {
		return View{Status: KindSignedOut}
	}
	v := View{Configured: true}
	switch c := cur.(type) {
	case SignedIn:
		v.Status, v.UserID, v.Email, v.ExpiresAt = KindSignedIn, c.UserID, c.Email, c.ExpiresAt
	case Pending:
		v.Status, v.ExpiresAt = KindPending, c.ExpiresAt()
	default:
		v.Status = KindSignedOut
	}
	s.mu.Lock()
	v.Notice = s.notice
	s.mu.Unlock()
	return v
}

// View 返回当前账号视图。已登录时现取余额：云端报 TOKEN_ 错误就转为未登录，
// 云端不可达、超时、报别的错只让余额暂不可用，保持已登录。
// 云端调用可能很慢：返回后重新核对当前会话，会话已变（退出、换号、作废）就按当前状态回答，
// 不用旧会话的邮箱和余额盖住新状态。
func (s *Service) View(ctx context.Context) View {
	cur := s.current()
	v := s.viewOf(cur)
	si, ok := cur.(SignedIn)
	if !ok || !v.Configured {
		return v
	}
	mctx, cancel := context.WithTimeout(ctx, meTimeout)
	me, err := s.cloud.Me(mctx)
	cancel()
	if err != nil && cloud.IsAuthError(err) {
		if _, aerr := s.apply(TokenRejected{AccessToken: si.AccessToken}); aerr != nil {
			log.Printf("云端拒绝了令牌，转为未登录时出错: %v", aerr)
		}
		return s.viewOf(s.current())
	}
	if now, same := s.current().(SignedIn); !same || now.AccessToken != si.AccessToken {
		return s.viewOf(s.current())
	}
	if err != nil {
		log.Printf("现取余额失败，余额暂不可用: %s", describeCloudError(err))
		return v
	}
	v.BalanceCredits, v.BalanceAvailable = me.BalanceCredits, true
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
