package generation

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/models"
)

const modeUnknownWords = "暂时无法确认上游模式"

// 模式读取失败（或初始化还没成功）时不能当成自填放行：提交一律拒绝，建行、冻结、网络请求都没有。
func TestSubmitWhenModeUnknownRejectsBeforeAnyWrite(t *testing.T) {
	srv, hits := countingUpstream(t)
	m := &models.ModelConfig{ModelID: "m", Enabled: true, BasePath: "/v1/x", RequestTemplate: json.RawMessage(`{"prompt":"{{prompt}}"}`)}
	conn, svc, st := cloudTaskHarness(t, m, srv.URL)
	st.broken.Store(true)

	for name, in := range map[string]SubmitInput{
		"带 sink":   queuedInput(),
		"sinkless": {UserID: 1, ModelID: "m", Inputs: map[string]any{"prompt": "p"}},
	} {
		_, err := svc.Submit(context.Background(), in)
		if err == nil || !strings.Contains(err.Error(), modeUnknownWords) {
			t.Fatalf("%s Submit: want 无法确认上游模式, got %v", name, err)
		}
	}
	tx, err := conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := svc.SubmitTx(context.Background(), tx, queuedInput()); err == nil || !strings.Contains(err.Error(), modeUnknownWords) {
		t.Fatalf("SubmitTx: want 无法确认上游模式, got %v", err)
	}
	_ = tx.Rollback()
	if n := countTasks(t, conn); n != 0 {
		t.Fatalf("不该建任务行，实际 %d 行", n)
	}
	assertOps(t, svc)
	if hits.Load() != 0 {
		t.Fatalf("不该发请求，收到 %d 个", hits.Load())
	}
}

// 模式无法确定时后台路径什么都不做：不领取、不判超时、不退款。
func TestBackgroundDoesNothingWhenModeUnknown(t *testing.T) {
	srv, hits := countingUpstream(t)
	m := &models.ModelConfig{ModelID: "m", Enabled: true, BasePath: "/v1/x", RequestTemplate: json.RawMessage(`{"prompt":"{{prompt}}"}`)}
	conn, svc, st := cloudTaskHarness(t, m, srv.URL)
	id := insertQueued(t, conn, "m")
	if _, err := conn.Exec(`UPDATE generation_tasks SET created_at = datetime('now','-30 hours') WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	st.broken.Store(true)

	svc.pumpQueueOnce()
	svc.tracker().Wait(2 * time.Second)
	svc.SweepStuckQueued()
	svc.RecoverStaleQueueTasks()
	svc.ResumeOrphanedTasks()

	if status, lease := taskState(t, conn, id); status != "queued" || lease != 0 {
		t.Fatalf("模式无法确定时任务应原样不动, got %s lease=%d", status, lease)
	}
	assertOps(t, svc)
	if hits.Load() != 0 {
		t.Fatalf("不该发请求，收到 %d 个", hits.Load())
	}
}

// 排队暂停的时间不计入超时：任务在云端模式下排了 7 小时，切回自填后不能被判超时；
// 切回之后再过一个超时时长才判。
func TestQueueTimeoutIgnoresCloudPause(t *testing.T) {
	m := &models.ModelConfig{ModelID: "m", Enabled: true}
	conn, svc, st := cloudTaskHarness(t, m, "https://api.example.com")
	id := insertQueued(t, conn, "m")
	if _, err := conn.Exec(`UPDATE generation_tasks SET created_at = datetime('now','-7 hours') WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}

	st.cloud.Store(true)
	svc.SweepStuckQueued()
	st.cloud.Store(false)
	// 与 PUT /settings/upstream-mode 切到 custom 时写入的键一致。
	st.planSettings["upstream_custom_since"] = time.Now().UTC().Format(time.RFC3339)

	svc.SweepStuckQueued()
	if status, _ := taskState(t, conn, id); status != "queued" {
		t.Fatalf("切回自填后不该立刻按创建时间判超时, got %s", status)
	}
	assertOps(t, svc)

	st.planSettings["upstream_custom_since"] = time.Now().Add(-7 * time.Hour).UTC().Format(time.RFC3339)
	svc.SweepStuckQueued()
	if status, _ := taskState(t, conn, id); status != "failed" {
		t.Fatalf("切回自填后再过超时时长应判超时, got %s", status)
	}
}
