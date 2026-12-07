package generation

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/models"
)

// 排队超时的「最近一次切回自填」读不出或读到的值解析不了时，这一轮巡检什么都不做：
// 不能当成「没有这条记录」按任务创建时间判超时退款（读取恢复后任务就回不来了）。

// sinceFlaky 让对 upstream_custom_since 的读取失败或返回垃圾，其余照常。
type sinceFlaky struct {
	*switchSettings
	fail atomic.Bool
	junk atomic.Value // string
}

func (f *sinceFlaky) Get(k string) (string, error) {
	if k == models.SettingUpstreamCustomSince {
		if f.fail.Load() {
			return "", errors.New("injected: 读 upstream_custom_since 失败")
		}
		if v, _ := f.junk.Load().(string); v != "" {
			return v, nil
		}
	}
	return f.switchSettings.Get(k)
}

func sevenHourQueued(t *testing.T) (*sql.DB, *Service, *sinceFlaky, int64) {
	t.Helper()
	m := &models.ModelConfig{ModelID: "m", Enabled: true}
	conn, svc, st := cloudTaskHarness(t, m, "https://api.example.com")
	f := &sinceFlaky{switchSettings: st}
	svc.settings = f
	id := insertQueued(t, conn, "m")
	if _, err := conn.Exec(`UPDATE generation_tasks SET created_at = datetime('now','-7 hours') WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	st.planSettings[models.SettingUpstreamCustomSince] = time.Now().UTC().Format(time.RFC3339)
	return conn, svc, f, id
}

func TestSweepStuckQueuedSkipsRoundWhenCustomSinceUnreadable(t *testing.T) {
	conn, svc, f, id := sevenHourQueued(t)

	f.fail.Store(true)
	svc.SweepStuckQueued()
	if status, _ := taskState(t, conn, id); status != "queued" {
		t.Fatalf("读不出切回时刻的这一轮不该判超时, got %s", status)
	}
	assertOps(t, svc)

	f.fail.Store(false)
	svc.SweepStuckQueued()
	if status, _ := taskState(t, conn, id); status != "queued" {
		t.Fatalf("读取恢复后仍在切回后的一个超时时长之内，应保持排队, got %s", status)
	}
	assertOps(t, svc)
}

func TestSweepStuckQueuedSkipsRoundWhenCustomSinceUnparseableAndLogs(t *testing.T) {
	conn, svc, f, id := sevenHourQueued(t)
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

	f.junk.Store("not-a-time")
	svc.SweepStuckQueued()
	if status, _ := taskState(t, conn, id); status != "queued" {
		t.Fatalf("解析不了的切回时刻不该当成没有记录, got %s", status)
	}
	assertOps(t, svc)
	if !strings.Contains(buf.String(), "upstream_custom_since") {
		t.Fatalf("应记一条日志, got %q", buf.String())
	}
}

// 没有这条记录（从未进入过云端模式）仍按创建时间判超时：这是原有行为，不能被这次修改带坏。
func TestSweepStuckQueuedStillTimesOutWithoutCustomSince(t *testing.T) {
	conn, svc, f, id := sevenHourQueued(t)
	delete(f.switchSettings.planSettings, models.SettingUpstreamCustomSince)
	svc.SweepStuckQueued()
	if status, _ := taskState(t, conn, id); status != "failed" {
		t.Fatalf("没有记录时应按创建时间判超时, got %s", status)
	}
}

// 素材检查遇到「模式无法确定」：原样往上传，不能换成「素材上游不一致」。
func TestApplyRealPersonRefsPassesThroughModeUnknown(t *testing.T) {
	gen := seedanceModel("https://u1.example", "sk-u1")
	s := seedanceSvc(gen, assetModel("https://u1.example", "sk-u1"))
	st := &switchSettings{planSettings: okSettings()}
	st.broken.Store(true)
	s.settings = st
	_, err := s.applyRealPersonRefs(1, gen, map[string]any{"images": []any{"asset://A1"}})
	if !errors.Is(err, models.ErrUpstreamModeUnknown) {
		t.Fatalf("want ErrUpstreamModeUnknown, got %v", err)
	}
	if errors.Is(err, ErrVerifiedAssetUpstreamMismatch) {
		t.Fatal("不该报上游不一致")
	}
}

// 已领取的任务在素材检查处遇到「模式无法确定」：放回队列，不计尝试、不退款，恢复后照常执行。
func TestRunQueuedTaskRequeuesWhenModeUnknownAtAssetCheck(t *testing.T) {
	srv, hits := countingUpstream(t)
	gen := seedanceModel(srv.URL, "sk-own")
	gen.BasePath = "/v1/x"
	asset := assetModel(srv.URL, "sk-own")
	conn, svc, st := cloudTaskHarness(t, gen, srv.URL)
	svc.models = mapModels{gen.ModelID: gen, asset.ModelID: asset}
	svc.storage = fakeKeyStorage{}
	svc.realPerson = fakeRPResolver{resolve: func(int64, string) (string, error) { return "", nil }}

	snapshot, _ := json.Marshal(map[string]any{"modelId": gen.ModelID, "inputs": map[string]any{"images": []any{"asset://A1"}}})
	res, err := conn.Exec(`INSERT INTO generation_tasks (user_id, model_id, status, input, frozen_cents, sink, lease_version)
		VALUES (1, ?, 'queued', ?, 40, '{"kind":"canvas_node","projectId":1,"nodeId":"n"}', 0)`, gen.ModelID, string(snapshot))
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	lease, won, err := svc.repo.ClaimQueued(id, "me")
	if err != nil || !won {
		t.Fatalf("claim: %v %v", won, err)
	}
	task, err := svc.repo.Get(1, id)
	if err != nil {
		t.Fatal(err)
	}
	var attemptsBefore int
	_ = conn.QueryRow(`SELECT COALESCE(attempt,0) FROM generation_tasks WHERE id=?`, id).Scan(&attemptsBefore)
	st.broken.Store(true)

	svc.runQueuedTask(*task, lease)

	if status, _ := taskState(t, conn, id); status != "queued" {
		t.Fatalf("应放回队列, got %s", status)
	}
	assertOps(t, svc) // 没有退款
	if hits.Load() != 0 {
		t.Fatalf("收到 %d 个请求", hits.Load())
	}
	var attemptsAfter int
	_ = conn.QueryRow(`SELECT COALESCE(attempt,0) FROM generation_tasks WHERE id=?`, id).Scan(&attemptsAfter)
	if attemptsAfter != attemptsBefore {
		t.Fatalf("不该计入尝试, %d -> %d", attemptsBefore, attemptsAfter)
	}
}
