package account

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
)

// restart 用同一个库、另一个云端地址重新构造服务，模拟换云端地址后重启。
func (f *fixture) restart(origin string) (*Service, *stubCloud) {
	c := &stubCloud{configured: origin != "", exchange: okSession, me: f.cloud.me}
	s := New(f.store, 5999, func() time.Time { return *f.now })
	s.SetCloud(c)
	s.SetOrigin(origin)
	return s, c
}

// 1：换云端后，旧云端的令牌不得交给新云端。
func TestOriginChangeNeverHandsTokenToNewCloud(t *testing.T) {
	f := newFixture(t)
	f.login(t)

	var meCalls atomic.Int32
	f.cloud.me = func() (*cloud.User, error) { meCalls.Add(1); return &cloud.User{ID: "1001"}, nil }
	svc, c := f.restart("http://other-cloud.test")
	c.me = func() (*cloud.User, error) { meCalls.Add(1); return nil, nil }

	if tok, err := svc.Token(context.Background()); err == nil || tok != "" {
		t.Fatalf("换云端后不得交出令牌：%q %v", tok, err)
	}
	v := svc.View(context.Background())
	if v.Status != KindSignedOut || v.Email != "" {
		t.Fatalf("换云端后应是未登录：%+v", v)
	}
	if meCalls.Load() != 0 {
		t.Fatal("换云端后不得向新云端发任何带令牌的请求")
	}
	if raw, _ := f.store.Get(SessionKey); raw != "" {
		t.Fatal("旧云端的会话应从库里删掉")
	}
	if v.Notice == "" {
		t.Fatal("应提示重新登录")
	}
}

// 1：origin 比较是规范化后的，大小写和末尾斜杠不算换云端。
func TestOriginComparisonIsNormalized(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	svc, _ := f.restart("HTTP://Cloud.Test/")
	if _, err := svc.Token(context.Background()); err != nil {
		t.Fatalf("同一个云端（写法不同）应保持登录：%v", err)
	}
}

// 1：没有 origin 字段的旧格式会话作废。
func TestLegacySessionWithoutOriginIsDropped(t *testing.T) {
	f := newFixture(t)
	_ = f.store.Set(SessionKey, `{"kind":"signedIn","accessToken":"desk_OLD","expiresAt":"2026-12-06T12:00:00Z","userId":"1001","email":"a@b.test"}`)
	svc, _ := f.restart(testOrigin)
	if tok, err := svc.Token(context.Background()); err == nil || tok != "" {
		t.Fatalf("旧格式会话不得交出令牌：%q %v", tok, err)
	}
	if raw, _ := f.store.Get(SessionKey); raw != "" {
		t.Fatal("旧格式会话应从库里删掉")
	}
}

// 2：取消云端配置后，账号接口不再返回旧身份。
func TestUnconfiguredIgnoresStoredSession(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	svc, _ := f.restart("")
	v := svc.View(context.Background())
	if v.Configured || v.Status != KindSignedOut || v.Email != "" || v.UserID != "" || !v.ExpiresAt.IsZero() || v.BalanceAvailable {
		t.Fatalf("未配置时应是未登录的样子：%+v", v)
	}
	if tok, err := svc.Token(context.Background()); err == nil || tok != "" {
		t.Fatalf("未配置时不得交出令牌：%q %v", tok, err)
	}
}

// 3：登录到一半重启，不恢复 pending；pending 也不落库。
func TestPendingNotPersistedNorRestored(t *testing.T) {
	f := newFixture(t)
	f.start(t)
	if raw, _ := f.store.Get(SessionKey); raw != "" {
		t.Fatalf("pending 不该落库：%s", raw)
	}
	svc, _ := f.restart(testOrigin)
	if svc.current().Kind() != KindSignedOut {
		t.Fatal("重启后应回到未登录")
	}
	// 旧版本落库的 pending 也丢弃并清掉
	_ = f.store.Set(SessionKey, `{"kind":"pending","state":"s","codeVerifier":"v","createdAt":"2026-12-06T08:00:00Z"}`)
	svc, _ = f.restart(testOrigin)
	if svc.current().Kind() != KindSignedOut {
		t.Fatal("旧版本落库的 pending 应丢弃")
	}
	if raw, _ := f.store.Get(SessionKey); raw != "" {
		t.Fatal("旧 pending 应从库里删掉")
	}
}

// 登录中发起新登录时，库里原有的已过期会话被覆盖删除。
func TestStartLoginAfterExpiredSessionClearsStore(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	*f.now = t0.Add(2 * time.Hour)
	f.start(t)
	if raw, _ := f.store.Get(SessionKey); raw != "" {
		t.Fatal("过期会话应已删除")
	}
}

// 4：已登录时一个等云端的 View，期间用户退出，迟到的 View 不得把已登录盖回来。
func TestViewRacingLogoutAnswersCurrentState(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	inMe, release := make(chan struct{}), make(chan struct{})
	f.cloud.me = func() (*cloud.User, error) {
		close(inMe)
		<-release
		return &cloud.User{ID: "1001", Email: "user@example.test", BalanceCredits: 1000}, nil
	}
	done := make(chan View, 1)
	go func() { done <- f.svc.View(context.Background()) }()
	<-inMe
	if err := f.svc.Logout(); err != nil {
		t.Fatal(err)
	}
	close(release)
	v := <-done
	if v.Status != KindSignedOut || v.Email != "" || v.BalanceAvailable {
		t.Fatalf("迟到的 View 应按当前状态（已退出）回答：%+v", v)
	}
}

// 4：期间换了账号重新登录，迟到的 View 不得用旧账号的邮箱。
func TestViewRacingRelogin(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	inMe, release := make(chan struct{}), make(chan struct{})
	f.cloud.me = func() (*cloud.User, error) {
		close(inMe)
		<-release
		return &cloud.User{ID: "1001", Email: "user@example.test", BalanceCredits: 1000}, nil
	}
	done := make(chan View, 1)
	go func() { done <- f.svc.View(context.Background()) }()
	<-inMe
	_ = f.svc.Logout()
	f.cloud.exchange = func(r cloud.ExchangeRequest) (*cloud.Session, error) {
		s, _ := okSession(r)
		s.AccessToken, s.User.Email = "desk_NEW", "new@example.test"
		return s, nil
	}
	f.login(t)
	close(release)
	if v := <-done; v.Email != "new@example.test" || v.BalanceAvailable {
		t.Fatalf("应按当前会话回答，且不用旧会话的余额：%+v", v)
	}
}

// 5：云端拒绝令牌而库删除失败时，内存里照样是未登录。
func TestRejectedTokenDroppedEvenWhenStoreDeleteFails(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	f.store.failDelete = true
	f.cloud.me = func() (*cloud.User, error) { return nil, &cloud.APIError{Status: 401, Code: cloud.CodeTokenRevoked} }

	v := f.svc.View(context.Background())
	if v.Status != KindSignedOut || v.Email != "" {
		t.Fatalf("应是未登录：%+v", v)
	}
	if tok, err := f.svc.Token(context.Background()); err == nil || tok != "" {
		t.Fatalf("Token 不得再交出令牌：%q %v", tok, err)
	}
	if !strings.Contains(f.logs.String(), "删除失败") {
		t.Fatalf("落库失败应记日志：%s", f.logs.String())
	}
	if strings.Contains(f.logs.String(), "desk_SECRET_TOKEN") {
		t.Fatal("日志里不得有令牌")
	}
	// 下次启动：云端地址变了就清掉
	f.store.failDelete = false
	svc, _ := f.restart("http://other.test")
	if _, err := svc.Token(context.Background()); err == nil {
		t.Fatal("库里的残留不得在换云端后复活")
	}
	if raw, _ := f.store.Get(SessionKey); raw != "" {
		t.Fatal("残留应被清掉")
	}
}

// 5：本地到期而库删除失败时同样。
func TestExpiredTokenDroppedEvenWhenStoreDeleteFails(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	f.store.failDelete = true
	*f.now = t0.Add(2 * time.Hour)
	if tok, err := f.svc.Token(context.Background()); err == nil || tok != "" {
		t.Fatalf("过期后不得交出令牌：%q %v", tok, err)
	}
	if v := f.svc.View(context.Background()); v.Status != KindSignedOut {
		t.Fatalf("view = %+v", v)
	}
	// 下次启动（库还是那条记录）按过期规则清掉
	f.store.failDelete = false
	svc, _ := f.restart(testOrigin)
	if _, err := svc.Token(context.Background()); err == nil {
		t.Fatal("过期残留不得复活")
	}
}

// 5：退出时删库失败要报错（用户该知道），但内存里已是未登录。
func TestLogoutDeleteFailureReportsButDropsToken(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	f.store.failDelete = true
	if err := f.svc.Logout(); err == nil {
		t.Fatal("删库失败应返回错误")
	}
	if _, err := f.svc.Token(context.Background()); err == nil {
		t.Fatal("退出后内存里不得再有令牌")
	}
}

// 7：云端连不上时不进入 pending。
func TestStartLoginUnreachableDoesNotEnterPending(t *testing.T) {
	f := newFixture(t)
	f.svc.SetProbe(func(context.Context) error { return errors.New("dial tcp: connection refused") })
	_, err := f.svc.StartLogin(context.Background())
	if !errors.Is(err, ErrCloudDown) {
		t.Fatalf("err = %v", err)
	}
	if f.svc.current().Kind() != KindSignedOut {
		t.Fatal("连不上云端不得留下 Pending")
	}
	if strings.Contains(f.logs.String(), "connection refused") {
		t.Fatal("日志只记类别，不回显错误原文")
	}
}

func TestStartLoginAlreadySignedInSkipsProbe(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	var probed atomic.Int32
	f.svc.SetProbe(func(context.Context) error { probed.Add(1); return nil })
	if _, err := f.svc.StartLogin(context.Background()); !errors.Is(err, ErrAlreadySignedIn) || probed.Load() != 0 {
		t.Fatalf("err = %v probed = %d", err, probed.Load())
	}
}

// 7：探测的真实行为。收到任何 HTTP 响应都算可达，不带令牌，不跟随重定向。
func TestHTTPProbe(t *testing.T) {
	var gotAuth, followed atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			gotAuth.Add(1)
		}
		switch r.URL.Query().Get("m") {
		case "":
			http.Redirect(w, r, "/followed", http.StatusFound)
		}
	})
	mux.HandleFunc("/followed", func(w http.ResponseWriter, r *http.Request) { followed.Add(1) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	if err := httpProbe(srv.URL)(context.Background()); err != nil {
		t.Fatalf("任何 HTTP 响应（含 3xx）都算可达：%v", err)
	}
	if gotAuth.Load() != 0 || followed.Load() != 0 {
		t.Fatalf("探测不得带令牌、不得跟随重定向：auth=%d followed=%d", gotAuth.Load(), followed.Load())
	}
	srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	defer srv500.Close()
	if err := httpProbe(srv500.URL)(context.Background()); err != nil {
		t.Fatalf("5xx 也算可达：%v", err)
	}

	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := ln.Addr().String()
	ln.Close()
	if err := httpProbe("http://" + addr)(context.Background()); err == nil {
		t.Fatal("端口没人听应不可达")
	}
}

func TestHTTPProbeTimesOutQuickly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	defer srv.Close()
	start := time.Now()
	err := httpProbe(srv.URL)(context.Background())
	if err == nil || time.Since(start) > 4*time.Second {
		t.Fatalf("应在 %v 内超时：err=%v 用时 %v", probeTimeout, err, time.Since(start))
	}
}

// 8：日志里能分出网络不可达、超时、云端错误码、非预期响应。
func TestDescribeCloudError(t *testing.T) {
	var ne net.Error = &net.OpError{Op: "dial", Err: errors.New("connection refused")}
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"网络不可达", fmt.Errorf("请求云端失败：%w", ne), "网络不可达"},
		{"字符串兜底的网络错误", errors.New("请求云端失败：boom"), "网络不可达"},
		{"超时", fmt.Errorf("请求云端超时：%w", context.DeadlineExceeded), "网络超时"},
		{"云端错误码", &cloud.APIError{Status: 502, Code: cloud.CodeUpstreamFailed}, "云端返回错误 UPSTREAM_FAILED（HTTP 502）"},
		{"重定向", fmt.Errorf("%w（HTTP 302）", cloud.ErrUnexpectedRedirect), "非预期的重定向"},
		{"响应不是 JSON", errors.New("云端响应不是预期的 JSON：invalid character"), "非预期的响应"},
		{"state 不一致", cloud.ErrStateMismatch, "state"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := describeCloudError(c.err)
			if !strings.Contains(got, c.want) {
				t.Fatalf("got %q, want 含 %q", got, c.want)
			}
			if strings.Contains(got, "非云端错误") || strings.Contains(got, "boom") {
				t.Fatalf("措辞不准或回显了原文：%q", got)
			}
		})
	}
	_ = io.EOF
}

func TestExchangeNetworkFailureLogsCategory(t *testing.T) {
	f := newFixture(t)
	f.cloud.exchange = func(cloud.ExchangeRequest) (*cloud.Session, error) {
		return nil, fmt.Errorf("请求云端失败：%w", &net.OpError{Op: "dial", Err: errors.New("connection refused")})
	}
	_ = f.svc.CompleteLogin(context.Background(), "c", f.start(t))
	out := f.logs.String()
	if !strings.Contains(out, "网络不可达") || strings.Contains(out, "非云端错误") {
		t.Fatalf("日志应说清是网络不可达：%s", out)
	}
}
