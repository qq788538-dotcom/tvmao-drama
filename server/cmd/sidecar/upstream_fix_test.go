package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/models"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/settings"
)

func storedMode(t *testing.T, conn *sql.DB) string {
	t.Helper()
	v, err := settings.NewSQLiteRepository(conn).Get(models.SettingUpstreamMode)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func generalMode(t *testing.T, u *upApp) string {
	t.Helper()
	code, body := u.do(t, "GET", "/api/v1/settings/general", upWebToken, "")
	var v struct {
		UpstreamMode string `json:"upstreamMode"`
	}
	if code != 200 || json.Unmarshal([]byte(body), &v) != nil {
		t.Fatalf("%d %s", code, body)
	}
	return v.UpstreamMode
}

// 没存过模式、全局 Key 为空、只有一个模型配了独立上游：在模型编辑器把它改回「使用全局」，
// 用户的模式必须仍是 custom，不能被悄悄推断成 cloud。
func TestClearingLastModelUpstreamNeverFlipsToCloud(t *testing.T) {
	var modelID int64
	u := newUpApp(t, true, func(conn *sql.DB) {
		repo := models.NewSQLiteRepository(conn)
		created, err := repo.Create(models.ModelConfig{Type: "image", Name: "独立上游模型", ModelID: "own-img", BasePath: "/v1/x", Enabled: true, RequestTemplate: json.RawMessage(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		modelID = created.ID
		if err := repo.SetUpstream(created.ID, "http://gw.example", "sk-fake-own-0001"); err != nil {
			t.Fatal(err)
		}
	})
	if got := generalMode(t, u); got != "custom" {
		t.Fatalf("升级用户起点应是 custom, got %s", got)
	}
	if code, body := u.do(t, "PATCH", fmt.Sprintf("/api/v1/settings/models/%d", modelID), upWebToken, `{"upstream":null}`); code != 200 {
		t.Fatalf("PATCH: %d %s", code, body)
	}
	if got := generalMode(t, u); got != "custom" {
		t.Fatalf("清掉最后一个独立上游后模式变成了 %s", got)
	}
	if _, body := u.do(t, "GET", "/api/v1/models", upWebToken, ""); !strings.Contains(body, `"mode":"custom"`) {
		t.Fatalf("模型列表也该是 custom: %s", body)
	}
}

// 清全局 Key 同样不会改变模式（不再依赖 handler 里的专门钉法）。
func TestClearingGlobalKeyNeverFlipsToCloud(t *testing.T) {
	u := newUpApp(t, true, func(conn *sql.DB) {
		_ = settings.NewSQLiteRepository(conn).Set(models.SettingUpstreamAPIKey, "sk-fake-upgrade-key")
	})
	if code, body := u.do(t, "PUT", "/api/v1/settings/upstream", upWebToken, `{"clearApiKey":true}`); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if got := generalMode(t, u); got != "custom" {
		t.Fatalf("清 Key 后模式变成了 %s", got)
	}
}

// 启动时就把推断结果落成显式值：升级用户是 custom，全新且配了云端是 cloud。此后只有 PUT /settings/upstream-mode 能改。
func TestWireInitializesModeToExplicitValue(t *testing.T) {
	u := newUpApp(t, true, func(conn *sql.DB) {
		_ = settings.NewSQLiteRepository(conn).Set(models.SettingUpstreamAPIKey, "sk-fake-upgrade-key")
	})
	if got := storedMode(t, u.conn); got != "custom" {
		t.Fatalf("升级用户应落成 custom, got %q", got)
	}
	f := newUpApp(t, true, nil)
	if got := storedMode(t, f.conn); got != "cloud" {
		t.Fatalf("全新+云端应落成 cloud, got %q", got)
	}
	if code, _ := f.do(t, "PUT", "/api/v1/settings/upstream-mode", upWebToken, `{"mode":"custom"}`); code != 200 || storedMode(t, f.conn) != "custom" {
		t.Fatal("显式切换应能改")
	}
}

// cloudGateway 把「取身份、取令牌、发请求」绑成对同一个身份快照的操作：
// 身份快照是 A，但发请求时账号已经是 B：不发请求，返回 ErrCloudIdentityChanged。
func TestCloudGatewayRefusesWhenIdentityChangedBeforeRequest(t *testing.T) {
	u := newUpApp(t, true, nil)
	var calls atomic.Int32
	g := cloudGateway{acct: u.acct, api: &countingModels{upCloud: u.cl, n: &calls}}
	uid, origin, epoch, _ := u.acct.IdentityEpoch()

	ctx := models.WithCloudIdentity(context.Background(), models.CloudIdentity{UserID: uid, Origin: origin, Epoch: epoch})
	if _, err := g.Models(ctx); err != nil || calls.Load() != 1 {
		t.Fatalf("身份一致应放行: %v calls=%d", err, calls.Load())
	}
	stale := models.WithCloudIdentity(context.Background(), models.CloudIdentity{UserID: "someone-else", Origin: origin, Epoch: epoch})
	if _, err := g.Models(stale); err == nil || !isIdentityChanged(err) {
		t.Fatalf("身份不一致应拒绝: %v", err)
	}
	if _, err := g.Estimate(stale, cloud.EstimateRequest{ModelID: "fake-image"}); err == nil || !isIdentityChanged(err) {
		t.Fatalf("估价同理: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("身份不一致时不该发出请求, calls=%d", calls.Load())
	}
}

func isIdentityChanged(err error) bool {
	return err != nil && strings.Contains(err.Error(), models.ErrCloudIdentityChanged.Error())
}

type countingModels struct {
	*upCloud
	n *atomic.Int32
}

func (c *countingModels) Models(ctx context.Context) ([]cloud.Model, error) {
	c.n.Add(1)
	return c.upCloud.Models(ctx)
}

// 同一账号重新登录：估价被拒（TOKEN_）之后，目录不再给出撤销之前缓存的列表。
func TestReloginAfterEstimateRejectionRefetchesCatalog(t *testing.T) {
	u := newUpApp(t, true, nil)
	if _, body := u.do(t, "GET", "/api/v1/models", upWebToken, ""); len(modelIDs(t, body)) != 2 {
		t.Fatalf("%s", body)
	}
	u.cl.setEstimateErr(&cloud.APIError{Status: 401, Code: cloud.CodeTokenRevoked})
	if code, _ := u.do(t, "POST", "/api/v1/models/estimate", upWebToken, `{"modelId":"fake-image","inputs":{}}`); code != 401 {
		t.Fatalf("估价被拒应 401, got %d", code)
	}
	if _, _, ok := u.acct.Identity(); ok {
		t.Fatal("账号应回到未登录")
	}
	u.cl.setEstimateErr(nil)
	ls, err := u.acct.StartLogin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	q, _ := url.Parse(ls.URL)
	if err := u.acct.CompleteLogin(context.Background(), "code-2", q.Query().Get("state")); err != nil {
		t.Fatal(err)
	}
	before := u.cl.modelCalls.Load()
	if _, body := u.do(t, "GET", "/api/v1/models", upWebToken, ""); len(modelIDs(t, body)) != 2 {
		t.Fatalf("%s", body)
	}
	if u.cl.modelCalls.Load() != before+1 {
		t.Fatalf("重新登录后应重新取目录，调用 %d→%d", before, u.cl.modelCalls.Load())
	}
}
