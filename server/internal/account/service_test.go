package account

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
)

type memStore struct {
	mu sync.Mutex
	m  map[string]string
	// failSet 让下一次 Set 失败；failDelete 让 Delete 一直失败
	failSet    bool
	failDelete bool
}

func newMemStore() *memStore { return &memStore{m: map[string]string{}} }

func (s *memStore) Get(k string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[k], nil
}
func (s *memStore) Set(k, v string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failSet {
		return errors.New("磁盘写失败")
	}
	s.m[k] = v
	return nil
}
func (s *memStore) Delete(k string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failDelete {
		return errors.New("磁盘删除失败")
	}
	delete(s.m, k)
	return nil
}

// stubCloud 是可编排的云端：LoginURL 用真实的 cloud.Client 拼（纯函数），Exchange 和 Me 由测试给。
type stubCloud struct {
	configured bool
	exchange   func(cloud.ExchangeRequest) (*cloud.Session, error)
	me         func() (*cloud.User, error)
	exchanges  atomic.Int32
	last       cloud.ExchangeRequest
}

func (c *stubCloud) Configured() bool { return c.configured }
func (c *stubCloud) LoginURL(redirectURI, state, challenge string) (string, error) {
	real, _ := cloud.NewClient(cloud.Options{Origin: "http://cloud.test"})
	if !c.configured {
		return "", cloud.ErrNotConfigured
	}
	return real.LoginURL(redirectURI, state, challenge)
}
func (c *stubCloud) Exchange(_ context.Context, req cloud.ExchangeRequest) (*cloud.Session, error) {
	c.exchanges.Add(1)
	c.last = req
	return c.exchange(req)
}
func (c *stubCloud) Me(context.Context) (*cloud.User, error) { return c.me() }

func okSession(req cloud.ExchangeRequest) (*cloud.Session, error) {
	return &cloud.Session{
		AccessToken: "desk_SECRET_TOKEN", TokenType: "Bearer", ExpiresAt: t0.Add(time.Hour), State: req.State,
		User: cloud.User{ID: "1001", Email: "user@example.test", BalanceCredits: 1000},
	}, nil
}

type fixture struct {
	svc   *Service
	store *memStore
	cloud *stubCloud
	now   *time.Time
	logs  *bytes.Buffer
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	now := t0
	f := &fixture{store: newMemStore(), now: &now, logs: &bytes.Buffer{}}
	f.cloud = &stubCloud{
		configured: true,
		exchange:   okSession,
		me: func() (*cloud.User, error) {
			return &cloud.User{ID: "1001", Email: "user@example.test", BalanceCredits: 1000}, nil
		},
	}
	f.svc = New(f.store, 5123, func() time.Time { return *f.now })
	f.svc.SetCloud(f.cloud)
	f.svc.SetOrigin(testOrigin)
	prev := log.Writer()
	log.SetOutput(f.logs)
	t.Cleanup(func() { log.SetOutput(prev) })
	return f
}

// start 发起登录，返回云端登录地址里的 state。
func (f *fixture) start(t *testing.T) string {
	t.Helper()
	ls, err := f.svc.StartLogin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(ls.URL)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query().Get("state")
}

func (f *fixture) login(t *testing.T) {
	t.Helper()
	if err := f.svc.CompleteLogin(context.Background(), "code-1", f.start(t)); err != nil {
		t.Fatal(err)
	}
}

func TestStartLoginBuildsCloudURL(t *testing.T) {
	f := newFixture(t)
	ls, err := f.svc.StartLogin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(ls.URL)
	q := u.Query()
	if got := q.Get("redirect_uri"); got != "http://127.0.0.1:5123/api/v1/account/login/callback" {
		t.Fatalf("redirect_uri = %q", got)
	}
	p := f.svc.current().(Pending)
	if q.Get("state") != p.State || q.Get("code_challenge") != cloud.CodeChallenge(p.CodeVerifier) || q.Get("code_challenge_method") != "S256" {
		t.Fatalf("登录地址与 Pending 不一致：%s", u.RawQuery)
	}
	if len(p.CodeVerifier) < 43 || len(p.State) < 32 || p.State == p.CodeVerifier {
		t.Fatalf("state/verifier 太短或相同：%d %d", len(p.State), len(p.CodeVerifier))
	}
	if strings.Contains(ls.URL, p.CodeVerifier) {
		t.Fatal("登录地址里不得出现 verifier")
	}
	if !ls.ExpiresAt.Equal(t0.Add(PendingTTL)) {
		t.Fatalf("expiresAt = %v", ls.ExpiresAt)
	}
}

func TestStartLoginNotConfigured(t *testing.T) {
	f := newFixture(t)
	f.cloud.configured = false
	if _, err := f.svc.StartLogin(context.Background()); !errors.Is(err, cloud.ErrNotConfigured) {
		t.Fatalf("err = %v", err)
	}
	if f.svc.current().Kind() != KindSignedOut {
		t.Fatal("未配置云端时不得留下 Pending")
	}
	if v := f.svc.View(context.Background()); v.Configured || v.Status != KindSignedOut {
		t.Fatalf("view = %+v", v)
	}
}

func TestLoginSuccessThenStateReplayRejected(t *testing.T) {
	f := newFixture(t)
	state := f.start(t)
	verifier := f.svc.current().(Pending).CodeVerifier

	if err := f.svc.CompleteLogin(context.Background(), "code-1", state); err != nil {
		t.Fatal(err)
	}
	if f.cloud.last.CodeVerifier != verifier || f.cloud.last.State != state || f.cloud.last.Code != "code-1" ||
		f.cloud.last.RedirectURI != "http://127.0.0.1:5123/api/v1/account/login/callback" {
		t.Fatalf("换令牌请求不对：%+v", f.cloud.last)
	}
	si, ok := f.svc.current().(SignedIn)
	if !ok || si.Email != "user@example.test" || si.UserID != "1001" {
		t.Fatalf("应已登录：%v", f.svc.current())
	}
	if tok, err := f.svc.Token(context.Background()); err != nil || tok != "desk_SECRET_TOKEN" {
		t.Fatalf("Token = %q, %v", tok, err)
	}

	// 重放：同一个 state，被拒，不再向云端换令牌，登录保持
	err := f.svc.CompleteLogin(context.Background(), "code-1", state)
	if !errors.Is(err, ErrNoPending) {
		t.Fatalf("重放应被拒：%v", err)
	}
	if f.cloud.exchanges.Load() != 1 || f.svc.current().Kind() != KindSignedIn {
		t.Fatalf("重放不得再换令牌或改状态：exchanges=%d state=%v", f.cloud.exchanges.Load(), f.svc.current())
	}
}

func TestCallbackBadParams(t *testing.T) {
	f := newFixture(t)
	state := f.start(t)
	for _, c := range []struct{ code, state string }{{"", state}, {"c", ""}, {"", ""}} {
		if err := f.svc.CompleteLogin(context.Background(), c.code, c.state); !errors.Is(err, ErrBadCallback) {
			t.Fatalf("%+v: err = %v", c, err)
		}
	}
	if f.cloud.exchanges.Load() != 0 || f.svc.current().Kind() != KindPending {
		t.Fatal("参数不全不得换令牌，也不得动进行中的登录")
	}
}

func TestCallbackWrongStateKeepsPending(t *testing.T) {
	f := newFixture(t)
	state := f.start(t)
	err := f.svc.CompleteLogin(context.Background(), "code-1", "forged-state")
	if !errors.Is(err, ErrStateMismatch) {
		t.Fatalf("err = %v", err)
	}
	if f.cloud.exchanges.Load() != 0 {
		t.Fatal("错的 state 不得换令牌")
	}
	// 进行中的登录还在，真正的回调仍可完成
	if err := f.svc.CompleteLogin(context.Background(), "code-1", state); err != nil {
		t.Fatalf("真 state 应仍可完成：%v", err)
	}
}

func TestCallbackStateExpired(t *testing.T) {
	f := newFixture(t)
	state := f.start(t)
	*f.now = t0.Add(PendingTTL + time.Second)
	err := f.svc.CompleteLogin(context.Background(), "code-1", state)
	if !errors.Is(err, ErrPendingExpired) {
		t.Fatalf("err = %v", err)
	}
	if f.cloud.exchanges.Load() != 0 || f.svc.current().Kind() != KindSignedOut {
		t.Fatal("过期的 state 不得换令牌，且 Pending 作废")
	}
	if v := f.svc.View(context.Background()); v.Notice == "" {
		t.Fatal("过期后设置页应有提示")
	}
}

func TestPendingExpiresOnRead(t *testing.T) {
	f := newFixture(t)
	f.start(t)
	*f.now = t0.Add(PendingTTL)
	v := f.svc.View(context.Background())
	if v.Status != KindSignedOut || v.Notice == "" {
		t.Fatalf("view = %+v", v)
	}
	if raw, _ := f.store.Get(SessionKey); raw != "" {
		t.Fatal("过期的 Pending 应从库里删掉")
	}
}

func TestExchangeFailures(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want error
	}{
		{"授权码被拒", &cloud.APIError{Status: 400, Code: cloud.CodeCodeInvalid}, ErrCodeRejected},
		{"缺字段", &cloud.APIError{Status: 400, Code: cloud.CodeInvalidRequest}, ErrCodeRejected},
		{"账号类型不允许", &cloud.APIError{Status: 403, Code: cloud.CodeAudienceDenied}, ErrAudienceDenied},
		{"云端 state 不一致", cloud.ErrStateMismatch, ErrBadSession},
		{"云端不可达", errors.New("请求云端失败：connection refused"), ErrCloudUnreachable},
		{"云端 5xx", &cloud.APIError{Status: 502, Code: cloud.CodeUpstreamFailed, Retryable: true}, ErrCloudUnreachable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.cloud.exchange = func(cloud.ExchangeRequest) (*cloud.Session, error) { return nil, c.err }
			state := f.start(t)
			err := f.svc.CompleteLogin(context.Background(), "code-1", state)
			if !errors.Is(err, c.want) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if f.svc.current().Kind() != KindSignedOut {
				t.Fatalf("失败后应回到未登录，得到 %v", f.svc.current())
			}
			if raw, _ := f.store.Get(SessionKey); raw != "" {
				t.Fatal("失败后库里不得留下任何会话")
			}
			if _, terr := f.svc.Token(context.Background()); terr == nil {
				t.Fatal("失败后不得有令牌")
			}
			if v := f.svc.View(context.Background()); v.Notice != Describe(c.want) {
				t.Fatalf("notice = %q", v.Notice)
			}
			// state 已作废：同一个回调再来一次不会再换令牌
			if err := f.svc.CompleteLogin(context.Background(), "code-1", state); !errors.Is(err, ErrNoPending) {
				t.Fatalf("重放：%v", err)
			}
			if f.cloud.exchanges.Load() != 1 {
				t.Fatalf("exchanges = %d", f.cloud.exchanges.Load())
			}
		})
	}
}

func TestExchangeUnusableSessions(t *testing.T) {
	for name, mut := range map[string]func(*cloud.Session){
		"令牌签发时已过期": func(s *cloud.Session) { s.ExpiresAt = t0 },
		"缺用户 ID":   func(s *cloud.Session) { s.User.ID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.cloud.exchange = func(r cloud.ExchangeRequest) (*cloud.Session, error) {
				s, _ := okSession(r)
				mut(s)
				return s, nil
			}
			if err := f.svc.CompleteLogin(context.Background(), "c", f.start(t)); !errors.Is(err, ErrBadSession) {
				t.Fatalf("err = %v", err)
			}
			if f.svc.current().Kind() != KindSignedOut {
				t.Fatal("应回到未登录")
			}
		})
	}
}

func TestSaveFailureDropsToken(t *testing.T) {
	f := newFixture(t)
	state := f.start(t)
	f.store.failSet = true
	err := f.svc.CompleteLogin(context.Background(), "c", state)
	if err == nil {
		t.Fatal("落盘失败应返回错误")
	}
	f.store.failSet = false
	if f.svc.current().Kind() == KindSignedIn {
		t.Fatal("落盘失败不得宣称已登录")
	}
	if _, terr := f.svc.Token(context.Background()); terr == nil {
		t.Fatal("落盘失败不得留下令牌")
	}
}

func TestStrangerCallbackWhileSignedInKeepsSession(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	before := f.cloud.exchanges.Load()
	for _, st := range []string{"forged", "", "x"} {
		err := f.svc.CompleteLogin(context.Background(), "evil-code", st)
		if err == nil {
			t.Fatalf("陌生回调（state=%q）应被拒绝", st)
		}
	}
	if f.cloud.exchanges.Load() != before {
		t.Fatal("已登录时陌生回调不得去换令牌")
	}
	if f.svc.current().Kind() != KindSignedIn {
		t.Fatal("陌生回调不得把人踢下线")
	}
}

func TestStartLoginWhileSignedInRejected(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	if _, err := f.svc.StartLogin(context.Background()); !errors.Is(err, ErrAlreadySignedIn) {
		t.Fatalf("err = %v", err)
	}
	if f.svc.current().Kind() != KindSignedIn {
		t.Fatal("拒绝发起登录不得改动已登录状态")
	}
	// 令牌过期后可以重新登录
	*f.now = t0.Add(2 * time.Hour)
	if _, err := f.svc.StartLogin(context.Background()); err != nil {
		t.Fatalf("过期后应能重新登录：%v", err)
	}
}

func TestRestartLoginReplacesPending(t *testing.T) {
	f := newFixture(t)
	old := f.start(t)
	fresh := f.start(t)
	if old == fresh {
		t.Fatal("每次登录都应是新的 state")
	}
	if err := f.svc.CompleteLogin(context.Background(), "c", old); !errors.Is(err, ErrStateMismatch) {
		t.Fatalf("旧 state 应作废：%v", err)
	}
	if err := f.svc.CompleteLogin(context.Background(), "c", fresh); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentCallbacksExchangeOnce(t *testing.T) {
	f := newFixture(t)
	state := f.start(t)
	gate := make(chan struct{})
	f.cloud.exchange = func(r cloud.ExchangeRequest) (*cloud.Session, error) {
		<-gate
		return okSession(r)
	}
	var wg sync.WaitGroup
	var okCount atomic.Int32
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if f.svc.CompleteLogin(context.Background(), "c", state) == nil {
				okCount.Add(1)
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(gate)
	wg.Wait()
	if okCount.Load() != 1 || f.cloud.exchanges.Load() != 1 {
		t.Fatalf("并发回调应只成功一次：ok=%d exchanges=%d", okCount.Load(), f.cloud.exchanges.Load())
	}
}

func TestViewShowsBalanceFromCloud(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	f.cloud.me = func() (*cloud.User, error) {
		return &cloud.User{ID: "1001", Email: "user@example.test", BalanceCredits: 777}, nil
	}
	v := f.svc.View(context.Background())
	if v.Status != KindSignedIn || v.Email != "user@example.test" || !v.BalanceAvailable || v.BalanceCredits != 777 {
		t.Fatalf("view = %+v", v)
	}
	// 余额不落库：库里没有余额
	raw, _ := f.store.Get(SessionKey)
	if strings.Contains(raw, "777") || strings.Contains(raw, "balance") {
		t.Fatalf("余额不该落库：%s", raw)
	}
}

func TestViewCloudAuthErrorSignsOut(t *testing.T) {
	for _, code := range []string{cloud.CodeTokenInvalid, cloud.CodeTokenExpired, cloud.CodeTokenRevoked} {
		t.Run(code, func(t *testing.T) {
			f := newFixture(t)
			f.login(t)
			f.cloud.me = func() (*cloud.User, error) { return nil, &cloud.APIError{Status: 401, Code: code} }
			v := f.svc.View(context.Background())
			if v.Status != KindSignedOut || v.Notice == "" || v.Email != "" {
				t.Fatalf("view = %+v", v)
			}
			if raw, _ := f.store.Get(SessionKey); raw != "" {
				t.Fatal("会话应被删除")
			}
			if _, err := f.svc.Token(context.Background()); err == nil {
				t.Fatal("不应再有令牌")
			}
		})
	}
}

func TestViewCloudUnreachableKeepsSignedIn(t *testing.T) {
	for name, err := range map[string]error{
		"网络错误":      errors.New("请求云端失败：connection refused"),
		"超时":        context.DeadlineExceeded,
		"云端 5xx":    &cloud.APIError{Status: 503, Code: cloud.CodeUpstreamUnavailable, Retryable: true},
		"别的 403":    &cloud.APIError{Status: 403, Code: cloud.CodeAudienceDenied},
		"响应不是 JSON": errors.New("云端响应不是预期的 JSON"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.login(t)
			f.cloud.me = func() (*cloud.User, error) { return nil, err }
			v := f.svc.View(context.Background())
			if v.Status != KindSignedIn || v.Email != "user@example.test" || v.BalanceAvailable {
				t.Fatalf("云端出问题应保持已登录、余额暂不可用：%+v", v)
			}
			if f.svc.current().Kind() != KindSignedIn {
				t.Fatal("网络抖动不得把人踢下线")
			}
		})
	}
}

func TestStaleTokenRejectionDoesNotKickNewSession(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	// 模拟迟到的旧请求：它用的是已被换掉的旧令牌
	if _, err := f.svc.apply(TokenRejected{AccessToken: "an-old-token"}); err != nil {
		t.Fatal(err)
	}
	if f.svc.current().Kind() != KindSignedIn {
		t.Fatal("旧令牌的 401 不得踢掉新会话")
	}
}

func TestLocalTokenExpiry(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	*f.now = t0.Add(time.Hour)
	if _, err := f.svc.Token(context.Background()); !errors.Is(err, cloud.ErrNoToken) {
		t.Fatalf("过期后不应给出令牌：%v", err)
	}
	v := f.svc.View(context.Background())
	if v.Status != KindSignedOut || v.Notice == "" {
		t.Fatalf("view = %+v", v)
	}
}

func TestLogout(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	if err := f.svc.Logout(); err != nil {
		t.Fatal(err)
	}
	if f.svc.current().Kind() != KindSignedOut {
		t.Fatal("应已退出")
	}
	if raw, _ := f.store.Get(SessionKey); raw != "" {
		t.Fatal("会话应被删除")
	}
	if v := f.svc.View(context.Background()); v.Notice != "" {
		t.Fatalf("主动退出不该有提示：%q", v.Notice)
	}
	// 幂等
	if err := f.svc.Logout(); err != nil {
		t.Fatal(err)
	}
}

// 令牌、授权码、state、verifier 不得出现在任何日志里。
func TestSecretsNeverReachLogs(t *testing.T) {
	f := newFixture(t)
	state := f.start(t)
	verifier := f.svc.current().(Pending).CodeVerifier
	secrets := []string{"desk_SECRET_TOKEN", "code-SECRET", state, verifier}

	_ = f.svc.CompleteLogin(context.Background(), "code-SECRET", "forged-"+state) // 错 state
	f.cloud.exchange = func(cloud.ExchangeRequest) (*cloud.Session, error) {
		return nil, &cloud.APIError{Status: 400, Code: cloud.CodeCodeInvalid, Message: "code-SECRET 无效"}
	}
	_ = f.svc.CompleteLogin(context.Background(), "code-SECRET", state) // 换令牌失败
	f.cloud.exchange = okSession
	f.login(t)
	f.cloud.me = func() (*cloud.User, error) { return nil, errors.New("请求云端失败：boom desk_SECRET_TOKEN") }
	_ = f.svc.View(context.Background())
	f.cloud.me = func() (*cloud.User, error) { return nil, &cloud.APIError{Status: 401, Code: cloud.CodeTokenExpired} }
	_ = f.svc.View(context.Background())

	// 构造的网络错误文本里故意带了令牌：日志只记错误类别，不回显原文
	out := f.logs.String()
	for _, s := range secrets {
		if strings.Contains(out, s) {
			t.Fatalf("日志泄露了 %q：\n%s", s, out)
		}
	}
	if strings.Contains(out, "boom") {
		t.Fatalf("日志不应回显云端或网络错误的原文：\n%s", out)
	}
}
