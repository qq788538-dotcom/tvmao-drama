package cloud

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// startFakeCloud 起 scripts/ratchet/fake-cloud.mjs，让 Client 和假云端互相对一遍契约。没有 node 时跳过。
func startFakeCloud(t *testing.T, args ...string) string {
	t.Helper()
	if testing.Short() {
		t.Skip("-short 不起假云端")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("没有 node，跳过假云端对照")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "..", "scripts", "ratchet", "fake-cloud.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(t.TempDir(), "requests.log")
	cmd := exec.Command(node, append([]string{script, "--log", logPath}, args...)...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	sc := bufio.NewScanner(out)
	if !sc.Scan() {
		t.Fatal("假云端没有输出监听地址")
	}
	const prefix = "fake cloud listening on "
	line := sc.Text()
	if !strings.HasPrefix(line, prefix) {
		t.Fatalf("意外的输出：%q", line)
	}
	return strings.TrimPrefix(line, prefix)
}

// fakeLogin 走一遍真实的登录流程：登录页 302 回授权码，再用 Client.Exchange 换令牌。
func fakeLogin(t *testing.T, c *Client) *Session {
	t.Helper()
	const redirect = "http://127.0.0.1:53124/callback"
	verifier := strings.Repeat("v", 48)
	loginURL, err := c.LoginURL(redirect, "st_fake_1", CodeChallenge(verifier))
	if err != nil {
		t.Fatal(err)
	}
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noFollow.Get(loginURL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("登录页状态 %d", resp.StatusCode)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if loc.Query().Get("state") != "st_fake_1" {
		t.Fatalf("回跳 state = %q", loc.Query().Get("state"))
	}
	s, err := c.Exchange(context.Background(), ExchangeRequest{
		Code: loc.Query().Get("code"), State: "st_fake_1", RedirectURI: redirect, CodeVerifier: verifier,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAgainstFakeCloud(t *testing.T) {
	origin := startFakeCloud(t, "--polls", "1")
	var token string
	c := newTestClient(t, origin, func(o *Options) { o.Token = func(context.Context) (string, error) { return token, nil } })

	// 授权码一次有效：同一个码第二次换要得到 CODE_INVALID
	sess := fakeLogin(t, c)
	token = sess.AccessToken
	if sess.User.BalanceCredits != 1000 || sess.ExpiresAt.Before(time.Now()) {
		t.Fatalf("session = %v", sess)
	}
	if _, err := c.Exchange(context.Background(), ExchangeRequest{Code: "never-issued", State: "s", RedirectURI: "http://127.0.0.1:1/cb", CodeVerifier: "v"}); !IsCode(err, CodeCodeInvalid) {
		t.Errorf("未签发的码：err = %v", err)
	}

	ctx := context.Background()
	me, err := c.Me(ctx)
	if err != nil || me.ID != sess.User.ID || me.BalanceCredits != 1000 {
		t.Fatalf("me = %+v err=%v", me, err)
	}
	models, err := c.Models(ctx)
	if err != nil || len(models) != 4 {
		t.Fatalf("models = %+v err=%v", models, err)
	}
	est, err := c.Estimate(ctx, EstimateRequest{ModelID: "fake-image", Inputs: map[string]any{"ratio": "1:1"}})
	if err != nil || est.Credits != 10 {
		t.Fatalf("estimate = %+v err=%v", est, err)
	}
	if _, err := c.Estimate(ctx, EstimateRequest{ModelID: "nope"}); !IsCode(err, CodeModelNotFound) {
		t.Errorf("未知模型：err = %v", err)
	}

	req := SubmitRequest{ModelID: "fake-image", Inputs: map[string]any{"prompt": "猫", "ratio": "1:1"}, IdempotencyKey: "go-idem-1"}
	g, err := c.SubmitGeneration(ctx, req)
	if err != nil || g.Status != StatusProcessing || g.CreditsCharged != 10 {
		t.Fatalf("submit = %+v err=%v", g, err)
	}
	replay, err := c.SubmitGeneration(ctx, req)
	if err != nil || replay.ID != g.ID {
		t.Fatalf("同键重放应返回同一任务：%+v err=%v", replay, err)
	}
	other := req
	other.ModelID = "fake-video"
	if _, err := c.SubmitGeneration(ctx, other); !IsCode(err, CodeIdempotencyKeyReused) {
		t.Errorf("同键换模型：err = %v", err)
	}
	if me, _ := c.Me(ctx); me == nil || me.BalanceCredits != 990 {
		t.Errorf("只应冻结一次：%+v", me)
	}
	first, err := c.GetGeneration(ctx, g.ID)
	if err != nil || first.Terminal() {
		t.Fatalf("第一次轮询 = %+v err=%v", first, err)
	}
	done, err := c.GetGeneration(ctx, g.ID)
	if err != nil || done.Status != StatusSucceeded || len(done.Outputs) != 1 || !strings.HasPrefix(done.Outputs[0].URL, origin) {
		t.Fatalf("终态 = %+v err=%v", done, err)
	}
	if _, err := c.GetGeneration(ctx, "no-such-task"); !IsCode(err, CodeGenerationNotFound) {
		t.Errorf("未知任务：err = %v", err)
	}

	up, err := c.UploadTemp(ctx, "a.png", "image/png", strings.NewReader("hello"))
	if err != nil || up.Size != 5 || !strings.HasPrefix(up.URL, origin+"/tmp/up_") {
		t.Fatalf("upload = %+v err=%v", up, err)
	}
	// 远超上限：假云端要把请求体读完再回 413，客户端拿到 FILE_TOO_LARGE 而不是 broken pipe
	for i := 0; i < 3; i++ {
		_, err = c.UploadTemp(ctx, "huge.bin", "", &zeroReader{60 << 20})
		if !IsCode(err, CodeFileTooLarge) {
			t.Fatalf("第 %d 次 60 MiB 上传：err = %v", i, err)
		}
	}

	base, tok, err := c.ChatBaseURL(ctx)
	if err != nil || base != origin+"/api/v1/desktop/v1" || tok != token {
		t.Errorf("ChatBaseURL = %q %q err=%v", base, tok, err)
	}

	token = "desk_forged"
	if _, err := c.Me(ctx); !IsAuthError(err) || !IsCode(err, CodeTokenInvalid) {
		t.Errorf("伪造令牌：err = %v", err)
	}
}

func TestAgainstFakeCloudTokenExpiry(t *testing.T) {
	origin := startFakeCloud(t, "--token-ttl-ms", "0")
	var token string
	c := newTestClient(t, origin, func(o *Options) { o.Token = func(context.Context) (string, error) { return token, nil } })
	sess := fakeLogin(t, c)
	token = sess.AccessToken
	_, err := c.Me(context.Background())
	if !IsCode(err, CodeTokenExpired) || !IsAuthError(err) {
		t.Fatalf("err = %v", err)
	}
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 401 {
		t.Errorf("ae = %+v", ae)
	}
}

func TestAgainstFakeCloudFaultFlag(t *testing.T) {
	origin := startFakeCloud(t, "--fault", "insufficient_balance")
	var token string
	c := newTestClient(t, origin, func(o *Options) { o.Token = func(context.Context) (string, error) { return token, nil } })
	token = fakeLogin(t, c).AccessToken
	_, err := c.SubmitGeneration(context.Background(), SubmitRequest{ModelID: "fake-image", IdempotencyKey: "k"})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != CodeInsufficientBalance || ae.Status != 400 || ae.Retryable {
		t.Fatalf("err = %v", err)
	}
}
