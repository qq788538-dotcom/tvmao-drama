package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/agent"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/generation"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/models"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/settings"
)

// 提交闸：所有会建任务的入口在三种模式状态下的行为，由一张入口表驱动。
//
//	custom   按自填提交，入口不被闸拦（后面各自的校验另说）
//	cloud    409 加云端模式说明（CLI 是不可重试的 INVALID_ARGUMENT），没有任务行、没有网络请求
//	unknown  读模式失败或初始化还没成功：503 加「暂时无法确认上游模式」（CLI 是可重试的 UPSTREAM_UNAVAILABLE），同样什么都不建
//
// 以后新增会建任务的入口，漏接这道闸，这张表里没有它，TestTaskCreationSitesAreCovered 会提醒。

const (
	cloudModeWords   = "云端模式"
	modeUnknownWords = "暂时无法确认上游模式"
	failModeTrigger  = `CREATE TRIGGER inject_mode_fail BEFORE INSERT ON settings WHEN NEW."key" = 'upstream_mode'
		BEGIN SELECT RAISE(ABORT, 'injected: 写上游模式失败'); END`
)

type gateState string

const (
	stateCustom  gateState = "custom"
	stateCloud   gateState = "cloud"
	stateUnknown gateState = "unknown"
)

// newGateApp 起一个处于指定模式状态的完整装配。gatewayHits 数自填网关收到的请求。
func newGateApp(t *testing.T, state gateState) (*upApp, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.Error(w, "boom", http.StatusBadRequest)
	}))
	t.Cleanup(gw.Close)
	u := newUpApp(t, true, func(conn *sql.DB) {
		repo := settings.NewSQLiteRepository(conn)
		_ = repo.Set(models.SettingBaseDomain, gw.URL)
		if state == stateCustom {
			_ = repo.Set(models.SettingUpstreamAPIKey, "sk-fake-gate-0001")
		}
		if state == stateUnknown {
			if _, err := conn.Exec(failModeTrigger); err != nil {
				t.Fatal(err)
			}
		}
		// 停用 seedance-asset：云端模式下也要给模式说明，不能是「未启用」。
		_, _ = conn.Exec(`UPDATE model_configs SET enabled = 0 WHERE model_id = 'seedance-asset'`)
	})
	return u, &hits
}

type gateEntry struct {
	name, path, body string
	cli              bool
}

// 任何会建任务（或在云端模式下会连上游）的 HTTP 入口。bodies 故意不合法：闸要在校验、查模型之前判。
var gateHTTPEntries = []gateEntry{
	{name: "画布提交", path: "/api/v1/canvas-tasks", body: `{"projectId":1,"nodeId":"n1","modelId":"fake-image","inputs":{}}`},
	{name: "去字幕", path: "/api/v1/canvas-tasks/desub", body: `{}`},
	{name: "转高清", path: "/api/v1/canvas-tasks/upscale", body: `{}`},
	{name: "转白模", path: "/api/v1/canvas-tasks/whitemodel", body: `{}`},
	{name: "后处理预估", path: "/api/v1/canvas-tasks/postprocess-estimate", body: `{}`},
	{name: "剧本提交", path: "/api/v1/canvas-script-tasks", body: `{}`},
	{name: "Seedance 合规提交", path: "/api/v1/seedance/verify", body: `{}`},
	{name: "CLI 运行节点", path: "/api/v1/cli/projects/1/nodes/n1/runs", body: `{}`, cli: true},
	{name: "CLI 合规提交", path: "/api/v1/cli/projects/1/nodes/n1/compliance", body: `{}`, cli: true},
}

func (u *upApp) doEntry(t *testing.T, e gateEntry) (int, string) {
	t.Helper()
	tok := upWebToken
	if e.cli {
		tok = upCLIToken
	}
	return u.do(t, "POST", e.path, tok, e.body)
}

func cliErrorCode(t *testing.T, body string) string {
	t.Helper()
	var v struct {
		Error struct {
			Code      string `json:"code"`
			Retryable bool   `json:"retryable"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("CLI 错误不是 JSON: %s", body)
	}
	return v.Error.Code
}

func countRows(t *testing.T, conn *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSubmitGateHTTPEntries(t *testing.T) {
	for _, state := range []gateState{stateCustom, stateCloud, stateUnknown} {
		t.Run(string(state), func(t *testing.T) {
			u, hits := newGateApp(t, state)
			for _, e := range gateHTTPEntries {
				code, body := u.doEntry(t, e)
				switch state {
				case stateCustom:
					if strings.Contains(body, cloudModeWords) || strings.Contains(body, modeUnknownWords) {
						t.Errorf("%s: 自填模式不该被闸拦: %d %s", e.name, code, body)
					}
				case stateCloud:
					if e.cli {
						if c := cliErrorCode(t, body); c != "INVALID_ARGUMENT" || !strings.Contains(body, cloudModeWords) {
							t.Errorf("%s: 云端模式应是不可重试的 INVALID_ARGUMENT 加说明: %d %s", e.name, code, body)
						}
					} else if code != http.StatusConflict || !strings.Contains(body, cloudModeWords) {
						t.Errorf("%s: 云端模式应 409 加说明: %d %s", e.name, code, body)
					}
				case stateUnknown:
					if e.cli {
						if c := cliErrorCode(t, body); c != "UPSTREAM_UNAVAILABLE" || !strings.Contains(body, modeUnknownWords) {
							t.Errorf("%s: 无法确定应是可重试的 UPSTREAM_UNAVAILABLE 加说明: %d %s", e.name, code, body)
						}
					} else if code != http.StatusServiceUnavailable || !strings.Contains(body, modeUnknownWords) {
						t.Errorf("%s: 无法确定应 503 加说明: %d %s", e.name, code, body)
					}
					if strings.Contains(body, cloudModeWords) {
						t.Errorf("%s: 无法确定不能说成云端模式: %s", e.name, body)
					}
				}
			}
			if state == stateCustom {
				return
			}
			for _, table := range []string{"generation_tasks", "canvas_script_tasks"} {
				if n := countRows(t, u.conn, table); n != 0 {
					t.Errorf("%s 不该有新行，实际 %d", table, n)
				}
			}
			if n := hits.Load(); n != 0 {
				t.Errorf("自填网关不该收到请求，收到 %d 个", n)
			}
			if n := u.cl.modelCalls.Load(); n != 0 {
				t.Errorf("云端目录不该被请求，收到 %d 个", n)
			}
		})
	}
}

// 不经 HTTP 的入口：生成服务的 Submit、SubmitTx，和 Agent 工具。
func TestSubmitGateServiceEntries(t *testing.T) {
	sink := json.RawMessage(`{"kind":"canvas_node","projectId":1,"nodeId":"n"}`)
	entries := map[string]func(u *upApp) error{
		"Submit 带 sink": func(u *upApp) error {
			_, err := u.app.gen.Gen.Submit(context.Background(), generation.SubmitInput{UserID: 1, ModelID: "fake-image", Inputs: map[string]any{"prompt": "p"}, Sink: sink})
			return err
		},
		"Submit sinkless": func(u *upApp) error {
			_, err := u.app.gen.Gen.Submit(context.Background(), generation.SubmitInput{UserID: 1, ModelID: "fake-image", Inputs: map[string]any{"prompt": "p"}})
			return err
		},
		"SubmitTx": func(u *upApp) error {
			tx, err := u.conn.Begin()
			if err != nil {
				return err
			}
			defer tx.Rollback()
			_, err = u.app.gen.Gen.SubmitTx(context.Background(), tx, generation.SubmitInput{UserID: 1, ModelID: "fake-image", Inputs: map[string]any{"prompt": "p"}, Sink: sink})
			return err
		},
		"Agent 工具": func(u *upApp) error {
			tool := &agent.DynamicTool{ToolName: "t", ModelID: "fake-image", GenService: u.app.gen.Gen}
			_, err := tool.InvokableRun(agent.WithUserID(context.Background(), 1), `{"prompt":"p"}`)
			return err
		},
	}
	for name, call := range entries {
		for _, state := range []gateState{stateCustom, stateCloud, stateUnknown} {
			t.Run(name+"/"+string(state), func(t *testing.T) {
				if name == "SubmitTx" && state == stateUnknown {
					// 开着写事务再去重试模式初始化会等满 10 秒的库忙超时；SubmitTx 唯一的生产调用方 Submit 在开事务之前已过闸，
					// 这一格由 generation 包的 TestSubmitWhenModeUnknownRejectsBeforeAnyWrite 覆盖。
					t.Skip("见注释")
				}
				u, hits := newGateApp(t, state)
				err := call(u)
				switch state {
				case stateCustom:
					if err != nil && (strings.Contains(err.Error(), cloudModeWords) || strings.Contains(err.Error(), modeUnknownWords)) {
						t.Fatalf("自填模式不该被闸拦: %v", err)
					}
					return
				case stateCloud:
					if err == nil || !strings.Contains(err.Error(), cloudModeWords) {
						t.Fatalf("云端模式应拒绝并说明: %v", err)
					}
				case stateUnknown:
					if err == nil || !strings.Contains(err.Error(), modeUnknownWords) {
						t.Fatalf("无法确定应拒绝并说明: %v", err)
					}
				}
				if n := countRows(t, u.conn, "generation_tasks"); n != 0 {
					t.Errorf("不该有任务行，实际 %d", n)
				}
				if hits.Load() != 0 || u.cl.modelCalls.Load() != 0 {
					t.Errorf("不该有网络请求: 网关 %d 云端 %d", hits.Load(), u.cl.modelCalls.Load())
				}
			})
		}
	}
}

// 会减少「已填上游」的设置写入口，在模式无法确定时拒绝写入（503），不是 200。
func TestUpstreamReducingWritesRefusedWhenModeUnknown(t *testing.T) {
	var modelID int64
	u := newUpApp(t, true, func(conn *sql.DB) {
		_ = settings.NewSQLiteRepository(conn).Set(models.SettingUpstreamAPIKey, "sk-fake-upgrade-key")
		repo := models.NewSQLiteRepository(conn)
		created, err := repo.Create(models.ModelConfig{Type: "image", Name: "独立上游模型", ModelID: "own-img", BasePath: "/v1/x", Enabled: true, RequestTemplate: json.RawMessage(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		modelID = created.ID
		if err := repo.SetUpstream(created.ID, "http://gw.example", "sk-fake-own-0001"); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(failModeTrigger); err != nil {
			t.Fatal(err)
		}
	})
	storedKey := func() string {
		v, _ := settings.NewSQLiteRepository(u.conn).Get(models.SettingUpstreamAPIKey)
		return v
	}

	code, body := u.do(t, "PUT", "/api/v1/settings/upstream", upWebToken, `{"clearApiKey":true}`)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, modeUnknownWords) {
		t.Fatalf("清 Key 应 503 加说明: %d %s", code, body)
	}
	if storedKey() == "" {
		t.Fatal("拒绝时不能清掉 Key")
	}
	code, body = u.do(t, "PATCH", fmt.Sprintf("/api/v1/settings/models/%d", modelID), upWebToken, `{"upstream":null}`)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, modeUnknownWords) {
		t.Fatalf("改回使用全局应 503 加说明: %d %s", code, body)
	}
	if own, _ := models.NewSQLiteRepository(u.conn).AnyOwnUpstream(); !own {
		t.Fatal("拒绝时不能清掉模型的独立上游")
	}

	// 故障解除后、下一次成功读取之前来的清 Key：先重试初始化，模式落成 custom（有 Key 的升级用户），再清。
	if _, err := u.conn.Exec(`DROP TRIGGER inject_mode_fail`); err != nil {
		t.Fatal(err)
	}
	if code, body = u.do(t, "PUT", "/api/v1/settings/upstream", upWebToken, `{"clearApiKey":true}`); code != 200 {
		t.Fatalf("故障解除后清 Key 应成功: %d %s", code, body)
	}
	if got := storedMode(t, u.conn); got != "custom" {
		t.Fatalf("清 Key 后库里的模式变成了 %q，应是 custom", got)
	}
}

// 查余额（/me）遇到 TOKEN_ 错误回到未登录，同账号重新登录后，模型目录必须重新向云端取。
func TestReloginAfterBalanceRejectionRefetchesCatalog(t *testing.T) {
	u := newUpApp(t, true, nil)
	if _, body := u.do(t, "GET", "/api/v1/models", upWebToken, ""); len(modelIDs(t, body)) != 2 {
		t.Fatalf("%s", body)
	}
	u.cl.meErr.Store(errBox{&cloud.APIError{Status: 401, Code: cloud.CodeTokenRevoked}})
	u.do(t, "GET", "/api/v1/account", upWebToken, "")
	if _, _, ok := u.acct.Identity(); ok {
		t.Fatal("查余额被拒后账号应回到未登录")
	}
	u.cl.meErr.Store(errBox{})
	u.cl.models = append(u.cl.models, cloud.Model{ModelID: "fake-video", Type: "video", Name: "假视频模型"})
	ls, err := u.acct.StartLogin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	q, _ := url.Parse(ls.URL)
	if err := u.acct.CompleteLogin(context.Background(), "code-2", q.Query().Get("state")); err != nil {
		t.Fatal(err)
	}
	before := u.cl.modelCalls.Load()
	if _, body := u.do(t, "GET", "/api/v1/models", upWebToken, ""); len(modelIDs(t, body)) != 3 {
		t.Fatalf("重新登录后应给出云端新目录: %s", body)
	}
	if u.cl.modelCalls.Load() != before+1 {
		t.Fatalf("重新登录后应重新取目录，调用 %d→%d", before, u.cl.modelCalls.Load())
	}
}

// Seedance 在 custom 设置页停用 seedance-asset 之后切到云端：给统一的 409 加说明，不是 503「未配置」。
func TestSeedanceDisabledModelStillGetsCloudModeConflict(t *testing.T) {
	u, _ := newGateApp(t, stateCloud)
	code, body := u.do(t, "POST", "/api/v1/seedance/verify", upWebToken, `{"url":"http://x/y.png","kind":"image"}`)
	if code != http.StatusConflict || !strings.Contains(body, cloudModeWords) {
		t.Fatalf("%d %s", code, body)
	}
}

// 由云端切到自填时记下这个时刻（排队超时从这里算起）；已经是自填时再点一次不改它。
func TestSwitchingToCustomRecordsSince(t *testing.T) {
	u := newUpApp(t, true, nil)
	repo := settings.NewSQLiteRepository(u.conn)
	since := func() string { v, _ := repo.Get("upstream_custom_since"); return v }
	if since() != "" {
		t.Fatalf("起点不该有: %q", since())
	}
	if code, body := u.do(t, "PUT", "/api/v1/settings/upstream-mode", upWebToken, `{"mode":"custom"}`); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	first := since()
	at, err := time.Parse(time.RFC3339, first)
	if err != nil || time.Since(at) > time.Minute || time.Since(at) < -time.Minute {
		t.Fatalf("应记下 RFC3339 的当前时刻: %q %v", first, err)
	}
	const old = "2020-01-02T03:04:05Z"
	if err := repo.Set("upstream_custom_since", old); err != nil {
		t.Fatal(err)
	}
	u.do(t, "PUT", "/api/v1/settings/upstream-mode", upWebToken, `{"mode":"custom"}`)
	if since() != old {
		t.Fatalf("本来就是自填，再点一次不该改它: %q", since())
	}
	u.do(t, "PUT", "/api/v1/settings/upstream-mode", upWebToken, `{"mode":"cloud"}`)
	u.do(t, "PUT", "/api/v1/settings/upstream-mode", upWebToken, `{"mode":"custom"}`)
	if since() == old || since() == "" {
		t.Fatalf("云端切回自填应更新: %q", since())
	}
}
