package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/account"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/assets"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/builtin"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/db/dbtest"
	apphttp "github.com/qq788538-dotcom/tvmao-drama/server/internal/http"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/localauth"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/models"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/settings"
)

const (
	upWebToken = "wwwwwwwwwwwwwwwwwwwwwwwwwwwwwwww"
	upCLIToken = "cccccccccccccccccccccccccccccccc"
	upOrigin   = "http://cloud.test"
)

// upCloud 是编排好的云端：既是 account.Cloud，又提供模型和估价。
type upCloud struct {
	models     []cloud.Model
	modelsErr  atomic.Value // error
	modelCalls atomic.Int32
	estCredits int64
	token      atomic.Value // string；空则用默认令牌
	estErr     atomic.Value // errBox：非空错误则估价返回它
	meErr      atomic.Value // errBox：非空错误则查余额（/me）返回它
}

type errBox struct{ err error }

func (c *upCloud) setEstimateErr(err error) { c.estErr.Store(errBox{err}) }

func (c *upCloud) setToken(tok string) { c.token.Store(tok) }

func (c *upCloud) Configured() bool { return true }
func (c *upCloud) LoginURL(redirectURI, state, challenge string) (string, error) {
	real, _ := cloud.NewClient(cloud.Options{Origin: upOrigin})
	return real.LoginURL(redirectURI, state, challenge)
}
func (c *upCloud) Exchange(_ context.Context, req cloud.ExchangeRequest) (*cloud.Session, error) {
	tok, _ := c.token.Load().(string)
	if tok == "" {
		tok = "desk_SECRET_TOKEN"
	}
	return &cloud.Session{AccessToken: tok, TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour), State: req.State,
		User: cloud.User{ID: "1001", Email: "user@example.test", BalanceCredits: 1000}}, nil
}
func (c *upCloud) Me(context.Context) (*cloud.User, error) {
	if b, ok := c.meErr.Load().(errBox); ok && b.err != nil {
		return nil, b.err
	}
	return &cloud.User{ID: "1001", Email: "user@example.test", BalanceCredits: 1000}, nil
}
func (c *upCloud) Models(context.Context) ([]cloud.Model, error) {
	c.modelCalls.Add(1)
	if e, _ := c.modelsErr.Load().(error); e != nil {
		return nil, e
	}
	return c.models, nil
}
func (c *upCloud) Estimate(_ context.Context, req cloud.EstimateRequest) (*cloud.Estimate, error) {
	if b, ok := c.estErr.Load().(errBox); ok && b.err != nil {
		return nil, b.err
	}
	return &cloud.Estimate{ModelID: req.ModelID, Credits: c.estCredits}, nil
}

func newUpCloud() *upCloud {
	c := &upCloud{estCredits: 10, models: []cloud.Model{
		{ModelID: "fake-image", Type: "image", Name: "假图像模型", PriceNote: "10 积分/张",
			UISchema: json.RawMessage(`{"ratio":{"label":"比例","options":[{"value":"1:1","label":"1:1"}],"default":"1:1"}}`)},
		{ModelID: "fake-chat", Type: "text", Name: "假对话模型"},
	}}
	return c
}

// upAccount 造一个账号服务：接上 stub 云端，signedIn 为 true 时已登录。
func upAccount(t *testing.T, conn *sql.DB, c *upCloud, signedIn bool) *account.Service {
	t.Helper()
	svc := account.New(account.NewSQLStore(conn), 5123, nil)
	svc.SetCloud(c)
	svc.SetOrigin(upOrigin)
	if signedIn {
		ls, err := svc.StartLogin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(ls.URL)
		if err := svc.CompleteLogin(context.Background(), "code-1", u.Query().Get("state")); err != nil {
			t.Fatal(err)
		}
	}
	return svc
}

type upApp struct {
	srv  *httptest.Server
	conn *sql.DB
	acct *account.Service
	cl   *upCloud
	app  *app
}

func newUpApp(t *testing.T, signedIn bool, prep func(conn *sql.DB)) *upApp {
	t.Helper()
	conn := dbtest.Open(t)
	if err := builtin.Apply(conn); err != nil { // 和 main 一样先导入内置数据（设置接口要读 base_domain）
		t.Fatal(err)
	}
	if prep != nil {
		prep(conn)
	}
	cl := newUpCloud()
	acct := upAccount(t, conn, cl, signedIn)
	dataDir := t.TempDir()
	storage, err := assets.NewLocalStorage(assets.LocalConfig{Root: filepath.Join(dataDir, "media"), BaseURL: "http://127.0.0.1:1", Token: e2eMediaToken})
	if err != nil {
		t.Fatal(err)
	}
	a, err := wire(conn, storage, localauth.Config{Token: upWebToken, CLIToken: upCLIToken, MediaToken: e2eMediaToken}, dataDir, "test", upstreamEnv{acct: acct})
	if err != nil {
		t.Fatal(err)
	}
	// 账号和脚本节点在 main 里单独装配，这里照做，提交闸的入口表才能覆盖到它们。
	a.deps.Account = apphttp.NewAccountHandler(acct, a.deps.Auth.AllowedHosts)
	ctx, cancel := context.WithCancel(context.Background())
	script, workers, err := wireCanvasScript(ctx, conn, dataDir, "", upstreamEnv{acct: acct})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	a.deps.CanvasScript = script
	t.Cleanup(func() {
		cancel()
		for _, w := range workers {
			<-w
		}
	})
	apphttp.MustWire(a.deps)
	apphttp.MustWireCLI(a.deps)
	srv := httptest.NewServer(apphttp.NewRouter(a.deps))
	t.Cleanup(srv.Close)
	return &upApp{srv: srv, conn: conn, acct: acct, cl: cl, app: a}
}

func (u *upApp) do(t *testing.T, method, path, token, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, u.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

func modelIDs(t *testing.T, body string) []string {
	t.Helper()
	var out struct {
		Data []struct {
			ModelID string `json:"modelId"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	ids := []string{}
	for _, m := range out.Data {
		ids = append(ids, m.ModelID)
	}
	return ids
}

// isLocalList：列表里有本地模型（内置的加上测试塞的 local-img），没有任何云端模型。
func isLocalList(ids []string) bool {
	has := map[string]bool{}
	for _, id := range ids {
		has[id] = true
	}
	return has["local-img"] && !has["fake-image"] && !has["fake-chat"]
}

func seedLocalModel(conn *sql.DB) {
	repo := models.NewSQLiteRepository(conn)
	_, _ = repo.Create(models.ModelConfig{Type: "image", Name: "本地图像", ModelID: "local-img", BasePath: "/v1/x", Enabled: true, RequestTemplate: json.RawMessage(`{}`)})
}

// 全新数据目录 + 配了云端：默认 cloud。网页的 /models 和 miaoju 用的 /cli/models 给出同一份云端列表，估价来自云端。
func TestFreshCloudConfiguredServesCloudModelsToWebAndCLI(t *testing.T) {
	u := newUpApp(t, true, seedLocalModel)
	code, body := u.do(t, "GET", "/api/v1/models", upWebToken, "")
	if code != 200 || strings.Join(modelIDs(t, body), ",") != "fake-image,fake-chat" {
		t.Fatalf("网页: %d %s", code, body)
	}
	code, body = u.do(t, "GET", "/api/v1/cli/models", upCLIToken, "")
	if code != 200 || strings.Join(modelIDs(t, body), ",") != "fake-image,fake-chat" {
		t.Fatalf("CLI: %d %s", code, body)
	}
	if code, body = u.do(t, "POST", "/api/v1/models/estimate", upWebToken, `{"modelId":"fake-image","inputs":{"ratio":"1:1"}}`); code != 200 || !strings.Contains(body, `"credits":10`) {
		t.Fatalf("估价: %d %s", code, body)
	}
	if n := u.cl.modelCalls.Load(); n != 1 {
		t.Fatalf("网页和 CLI 共用一份 5 分钟缓存，云端应只被问 1 次，got %d", n)
	}
	// 令牌不进任何响应。
	if strings.Contains(body, "SECRET") {
		t.Fatalf("响应含令牌: %s", body)
	}
}

// 切到自填：模型列表变回本地模型；切回云端：又是云端的。
func TestSwitchingModeSwitchesModelListsAndKeepsCloudSession(t *testing.T) {
	u := newUpApp(t, true, seedLocalModel)
	if code, body := u.do(t, "PUT", "/api/v1/settings/upstream-mode", upWebToken, `{"mode":"custom"}`); code != 200 || !strings.Contains(body, `"upstreamMode":"custom"`) {
		t.Fatalf("%d %s", code, body)
	}
	if _, body := u.do(t, "GET", "/api/v1/models", upWebToken, ""); !isLocalList(modelIDs(t, body)) {
		t.Fatalf("自填模式应是本地模型: %s", body)
	}
	if _, body := u.do(t, "GET", "/api/v1/cli/models", upCLIToken, ""); !isLocalList(modelIDs(t, body)) {
		t.Fatalf("CLI 自填模式应是本地模型: %s", body)
	}
	if code, _ := u.do(t, "PUT", "/api/v1/settings/upstream-mode", upWebToken, `{"mode":"cloud"}`); code != 200 {
		t.Fatalf("切回云端: %d", code)
	}
	if _, body := u.do(t, "GET", "/api/v1/models", upWebToken, ""); strings.Join(modelIDs(t, body), ",") != "fake-image,fake-chat" {
		t.Fatalf("切回后应是云端模型: %s", body)
	}
}

// 升级用户：库里已有 API Key，即使配了云端也保持自填，模型列表和以前一样，云端一次都不被问。
func TestUpgradedUserWithKeyStaysCustomAndNeverAsksCloud(t *testing.T) {
	u := newUpApp(t, true, func(conn *sql.DB) {
		seedLocalModel(conn)
		_ = settings.NewSQLiteRepository(conn).Set("upstream_api_key", "sk-fake-upgrade-key")
	})
	if _, body := u.do(t, "GET", "/api/v1/models", upWebToken, ""); !isLocalList(modelIDs(t, body)) {
		t.Fatalf("升级用户应看到本地模型: %s", body)
	}
	if _, body := u.do(t, "GET", "/api/v1/settings/general", upWebToken, ""); !strings.Contains(body, `"upstreamMode":"custom"`) || !strings.Contains(body, `"upstreamModeExplicit":true`) {
		t.Fatalf("%s", body)
	}
	if u.cl.modelCalls.Load() != 0 {
		t.Fatal("自填模式不该问云端")
	}
}

// 云端模式未登录：空列表加原因，不拿本地模型冒充，也不问云端。
func TestCloudModeSignedOutIsEmptyWithNotice(t *testing.T) {
	u := newUpApp(t, false, seedLocalModel)
	code, body := u.do(t, "GET", "/api/v1/models", upWebToken, "")
	if code != 200 || len(modelIDs(t, body)) != 0 || !strings.Contains(body, `"signedIn":false`) || !strings.Contains(body, "登录") {
		t.Fatalf("%d %s", code, body)
	}
	if u.cl.modelCalls.Load() != 0 {
		t.Fatal("未登录不该问云端")
	}
}

// 云端报 TOKEN_ 错误：账号回到未登录（只在被拒的令牌仍是当前令牌时），响应里不含令牌，也不再给出旧列表。
func TestTokenErrorFromCloudSignsAccountOut(t *testing.T) {
	for _, code := range []string{cloud.CodeTokenInvalid, cloud.CodeTokenExpired, cloud.CodeTokenRevoked} {
		u := newUpApp(t, true, nil)
		u.cl.modelsErr.Store(&cloud.APIError{Status: 401, Code: code, Message: "desk_SECRET_TOKEN 过期了"})
		status, body := u.do(t, "GET", "/api/v1/models", upWebToken, "")
		if status != 200 || len(modelIDs(t, body)) != 0 || !strings.Contains(body, `"signedIn":false`) {
			t.Fatalf("%s: %d %s", code, status, body)
		}
		if strings.Contains(body, "SECRET") {
			t.Fatalf("%s: 响应泄露了令牌: %s", code, body)
		}
		if _, _, ok := u.acct.Identity(); ok {
			t.Fatalf("%s: 账号应回到未登录", code)
		}
		if _, err := u.acct.Token(context.Background()); err == nil {
			t.Fatalf("%s: 退出后不该再交出令牌", code)
		}
	}
}

// 非 TOKEN_ 的错误（云端暂时不可用）不会让账号退出。
func TestNonAuthCloudErrorKeepsAccountSignedIn(t *testing.T) {
	u := newUpApp(t, true, nil)
	u.cl.modelsErr.Store(&cloud.APIError{Status: 503, Code: cloud.CodeUpstreamUnavailable})
	_, body := u.do(t, "GET", "/api/v1/models", upWebToken, "")
	if len(modelIDs(t, body)) != 0 || !strings.Contains(body, `"signedIn":true`) {
		t.Fatalf("%s", body)
	}
	if _, _, ok := u.acct.Identity(); !ok {
		t.Fatal("503 不该让账号退出")
	}
}

// 估价收到 TOKEN_ 错误同样让账号退出。
func TestEstimateTokenErrorSignsAccountOut(t *testing.T) {
	u := newUpApp(t, true, nil)
	g := cloudGateway{acct: u.acct, api: &estimateFailsCloud{upCloud: u.cl}}
	if _, err := g.Estimate(context.Background(), cloud.EstimateRequest{ModelID: "fake-image"}); !cloud.IsAuthError(err) {
		t.Fatalf("应原样返回错误: %v", err)
	}
	if _, _, ok := u.acct.Identity(); ok {
		t.Fatal("估价被拒后账号应回到未登录")
	}
}

type estimateFailsCloud struct{ *upCloud }

func (estimateFailsCloud) Estimate(context.Context, cloud.EstimateRequest) (*cloud.Estimate, error) {
	return nil, &cloud.APIError{Status: 401, Code: cloud.CodeTokenRevoked}
}

// 一个迟到的旧令牌被拒，不会踢掉刚重新登录的会话。
func TestLateRejectionOfOldTokenKeepsNewSession(t *testing.T) {
	u := newUpApp(t, true, nil)
	gate := make(chan struct{})
	slow := &slowRejectCloud{upCloud: u.cl, gate: gate}
	g := cloudGateway{acct: u.acct, api: slow}
	done := make(chan error, 1)
	go func() { _, err := g.Models(context.Background()); done <- err }()
	slow.waitStarted()
	// 请求在途时用户退出、又登录（拿到新会话；stub 签发的令牌值相同，所以换一个不同的令牌）。
	if err := u.acct.Logout(); err != nil {
		t.Fatal(err)
	}
	u.cl.setToken("desk_NEW_TOKEN")
	ls, err := u.acct.StartLogin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	q, _ := url.Parse(ls.URL)
	if err := u.acct.CompleteLogin(context.Background(), "code-2", q.Query().Get("state")); err != nil {
		t.Fatal(err)
	}
	close(gate)
	if err := <-done; !cloud.IsAuthError(err) {
		t.Fatalf("应收到 TOKEN_ 错误: %v", err)
	}
	if _, _, ok := u.acct.Identity(); !ok {
		t.Fatal("旧令牌迟到的拒绝把新会话踢掉了")
	}
}

type slowRejectCloud struct {
	*upCloud
	gate    chan struct{}
	started atomic.Bool
}

func (s *slowRejectCloud) Models(context.Context) ([]cloud.Model, error) {
	s.started.Store(true)
	<-s.gate
	return nil, &cloud.APIError{Status: 401, Code: cloud.CodeTokenExpired}
}

func (s *slowRejectCloud) waitStarted() {
	for !s.started.Load() {
		time.Sleep(time.Millisecond)
	}
}

// ResolveUpstream 经装配出来的设置：升级用户是 custom 目标，全新且配了云端是 cloud 目标。
func TestWiredSettingsResolveUpstreamByMode(t *testing.T) {
	conn := dbtest.Open(t)
	_ = settings.NewSQLiteRepository(conn).Set("base_domain", "http://gw.example")
	_ = settings.NewSQLiteRepository(conn).Set("upstream_api_key", "sk-fake-golden-0001")
	env := upstreamEnv{acct: upAccount(t, conn, newUpCloud(), true)}
	tgt, err := models.ResolveUpstream(nil, env.settings(conn))
	if err != nil || tgt != (models.CustomUpstream{BaseURL: "http://gw.example", APIKey: "sk-fake-golden-0001"}) {
		t.Fatalf("升级用户: %#v %v", tgt, err)
	}
	if got := tgt.Fingerprint(upOrigin); got != "http://gw.example#b3eee62bc64537f1" {
		t.Fatalf("custom 指纹变了: %s", got)
	}

	conn2 := dbtest.Open(t)
	env2 := upstreamEnv{acct: upAccount(t, conn2, newUpCloud(), true)}
	tgt, err = models.ResolveUpstream(nil, env2.settings(conn2))
	if err != nil || tgt != (models.CloudUpstream{UserID: "1001"}) {
		t.Fatalf("全新+云端: %#v %v", tgt, err)
	}
	// 没接账号（零值 env）：永远是 custom。
	tgt, err = models.ResolveUpstream(nil, upstreamEnv{}.settings(conn2))
	if _, ok := tgt.(models.CustomUpstream); !ok || err != nil {
		t.Fatalf("零值 env: %#v %v", tgt, err)
	}
}
