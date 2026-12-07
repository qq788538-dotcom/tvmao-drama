package generation

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/db/dbtest"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/lifecycle"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/models"
)

// 一个任务在提交那一刻按什么模式提交，就只能按那个模式执行；云端模式在本版本里不接受任何生成任务。

// switchSettings 是能在测试中途切换模式的全局配置。
type switchSettings struct {
	planSettings
	cloud  atomic.Bool
	broken atomic.Bool // 读模式失败：模式「无法确定」
}

func (s *switchSettings) UpstreamMode() (models.ModeState, error) {
	if s.broken.Load() {
		return models.ModeState{}, errors.New("injected: 读上游模式失败")
	}
	if s.cloud.Load() {
		return models.ModeState{ModeDecision: models.ModeDecision{Mode: models.ModeCloud, Explicit: true}, CloudConfigured: true, CloudSignedIn: true, CloudUserID: "u-1"}, nil
	}
	return models.ModeState{ModeDecision: models.ModeDecision{Mode: models.ModeCustom, Explicit: true}, CloudConfigured: true}, nil
}

type notFoundModels struct{}

func (notFoundModels) GetByModelID(string) (*models.ModelConfig, error) {
	return nil, models.ErrNotFound
}

func cloudTaskHarness(t *testing.T, m *models.ModelConfig, upstreamURL string) (*sql.DB, *Service, *switchSettings) {
	t.Helper()
	conn := dbtest.Open(t)
	st := &switchSettings{planSettings: planSettings{"base_domain": upstreamURL}}
	var lookup ModelLookup = planModels{m: m}
	if m == nil {
		lookup = notFoundModels{}
	}
	svc := &Service{
		repo:          NewSQLiteRepository(conn),
		billing:       &billingSpy{},
		db:            conn,
		leaseStaleSec: 60,
		models:        lookup,
		settings:      st,
		upstreamKey:   planKeys{key: "sk-global"},
		concurrency:   NewConcurrencyRegistry(),
		taskTracker:   &lifecycle.Tracker{},
	}
	return conn, svc, st
}

func countTasks(t *testing.T, conn *sql.DB) int {
	t.Helper()
	var n int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM generation_tasks`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func insertQueued(t *testing.T, conn *sql.DB, modelID string) int64 {
	t.Helper()
	res, err := conn.Exec(`INSERT INTO generation_tasks (user_id, model_id, status, input, frozen_cents, sink, lease_version)
		VALUES (1, ?, 'queued', ?, 40, '{"kind":"canvas_node","projectId":1,"nodeId":"n"}', 0)`,
		modelID, `{"modelId":"`+modelID+`","inputs":{"prompt":"p"}}`)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}

func countingUpstream(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		http.Error(w, "boom", http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func queuedInput() SubmitInput {
	return SubmitInput{UserID: 1, ModelID: "m", Inputs: map[string]any{"prompt": "p"}, Sink: json.RawMessage(`{"kind":"canvas_node"}`)}
}

// 云端模式下提交：入队之前就拒绝，不建任务行、不冻结。
func TestSubmitInCloudModeRejectsBeforeAnyWrite(t *testing.T) {
	m := &models.ModelConfig{ModelID: "m", Enabled: true, RequestTemplate: json.RawMessage(`{"prompt":"{{prompt}}"}`)}
	conn, svc, st := cloudTaskHarness(t, m, "https://api.example.com")
	st.cloud.Store(true)

	if _, err := svc.Submit(context.Background(), queuedInput()); !errors.Is(err, models.ErrCloudModeUnsupported) {
		t.Fatalf("Submit: got %v", err)
	}
	tx, err := conn.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := svc.SubmitTx(context.Background(), tx, queuedInput()); !errors.Is(err, models.ErrCloudModeUnsupported) {
		t.Fatalf("SubmitTx: got %v", err)
	}
	_ = tx.Rollback()
	if n := countTasks(t, conn); n != 0 {
		t.Fatalf("不该建任务行，实际 %d 行", n)
	}
	assertOps(t, svc)
}

// 云端独有的模型 ID 本地库里查不到：返回的必须是云端模式说明，而不是 502 "load model: model not found"。
func TestSubmitCloudOnlyModelInCloudModeReturnsModeMessage(t *testing.T) {
	conn, svc, st := cloudTaskHarness(t, nil, "https://api.example.com")
	st.cloud.Store(true)
	in := queuedInput()
	in.ModelID = "fake-image"
	_, err := svc.Submit(context.Background(), in)
	if !errors.Is(err, models.ErrCloudModeUnsupported) {
		t.Fatalf("got %v", err)
	}
	if countTasks(t, conn) != 0 {
		t.Fatal("不该建任务行")
	}
}

// 自填模式照旧入队。
func TestSubmitInCustomModeStillQueues(t *testing.T) {
	m := &models.ModelConfig{ModelID: "m", Enabled: true, RequestTemplate: json.RawMessage(`{"prompt":"{{prompt}}"}`)}
	conn, svc, _ := cloudTaskHarness(t, m, "https://api.example.com")
	res, err := svc.Submit(context.Background(), queuedInput())
	if err != nil || res.Status != statusQueued {
		t.Fatalf("%v %+v", err, res)
	}
	if countTasks(t, conn) != 1 {
		t.Fatal("应建一行")
	}
}

// 按自填提交、还在排队的任务：执行时模式已是云端 → 不判失败退款、不发请求，保持排队；切回自填后照常领取执行。
func TestQueuedTaskStaysQueuedWhileCloudAndRunsAfterSwitchBack(t *testing.T) {
	srv, hits := countingUpstream(t)
	m := &models.ModelConfig{ModelID: "m", Enabled: true, BasePath: "/v1/x", RequestTemplate: json.RawMessage(`{"prompt":"{{prompt}}"}`)}
	conn, svc, st := cloudTaskHarness(t, m, srv.URL)
	id := insertQueued(t, conn, "m")

	st.cloud.Store(true)
	for i := 0; i < 3; i++ {
		svc.pumpQueueOnce()
		svc.tracker().Wait(2 * time.Second)
	}
	if status, _ := taskState(t, conn, id); status != "queued" {
		t.Fatalf("云端模式下应保持排队, got %s", status)
	}
	assertOps(t, svc) // 没有退款
	if hits.Load() != 0 {
		t.Fatalf("云端模式下不该发请求，收到 %d 个", hits.Load())
	}

	st.cloud.Store(false)
	svc.pumpQueueOnce()
	svc.tracker().Wait(5 * time.Second)
	if hits.Load() == 0 {
		t.Fatal("切回自填后应领取并发出请求")
	}
}

// 领取之后（竞态）才发现模式已变成云端：放回队列，不退款、不发请求。
func TestRunQueuedTaskRequeuesWhenModeBecomesCloud(t *testing.T) {
	srv, hits := countingUpstream(t)
	m := &models.ModelConfig{ModelID: "m", Enabled: true, BasePath: "/v1/x", RequestTemplate: json.RawMessage(`{"prompt":"{{prompt}}"}`)}
	conn, svc, st := cloudTaskHarness(t, m, srv.URL)
	id := insertQueued(t, conn, "m")
	lease, won, err := svc.repo.ClaimQueued(id, "me")
	if err != nil || !won {
		t.Fatalf("claim: %v %v", won, err)
	}
	task, err := svc.repo.Get(1, id)
	if err != nil {
		t.Fatal(err)
	}
	st.cloud.Store(true)

	svc.runQueuedTask(*task, lease)

	if status, _ := taskState(t, conn, id); status != "queued" {
		t.Fatalf("应放回队列, got %s", status)
	}
	assertOps(t, svc)
	if hits.Load() != 0 {
		t.Fatalf("收到 %d 个请求", hits.Load())
	}
}

// 排队滞留兜底在云端模式下不退款：任务是按自填提交的，等切回去。
func TestSweepStuckQueuedHoldsInCloudMode(t *testing.T) {
	m := &models.ModelConfig{ModelID: "m", Enabled: true}
	conn, svc, st := cloudTaskHarness(t, m, "https://api.example.com")
	id := insertQueued(t, conn, "m")
	if _, err := conn.Exec(`UPDATE generation_tasks SET created_at = datetime('now','-30 hours') WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	st.cloud.Store(true)
	svc.SweepStuckQueued()
	if status, _ := taskState(t, conn, id); status != "queued" {
		t.Fatalf("云端模式下不该把排队任务判失败退款, got %s", status)
	}
	assertOps(t, svc)
}

// 已有上游任务 ID 的在途任务：云端模式下保持 processing、不退款；切回自填后续轮询。
func TestInFlightTaskWithUpstreamIDStaysWhileCloudAndResumesAfter(t *testing.T) {
	srv, hits := countingUpstream(t)
	m := &models.ModelConfig{ModelID: "m", Enabled: true, PollingTemplate: json.RawMessage(`{"url":"/x/{{taskId}}"}`)}
	conn, svc, st := cloudTaskHarness(t, m, srv.URL)
	id := insertOrphan(t, conn, models.UpstreamFingerprint(srv.URL, "sk-global"))

	st.cloud.Store(true)
	svc.ResumeOrphanedTasks()
	if status, lease := taskState(t, conn, id); status != "processing" || lease != 3 {
		t.Fatalf("云端模式下应保持原样, got %s lease=%d", status, lease)
	}
	assertOps(t, svc)
	if hits.Load() != 0 {
		t.Fatalf("云端模式下不该发请求，收到 %d 个", hits.Load())
	}

	st.cloud.Store(false)
	svc.ResumeOrphanedTasks()
	svc.tracker().Wait(2 * time.Second)
	if _, lease := taskState(t, conn, id); lease <= 3 {
		t.Fatalf("切回自填后应接管续轮询, lease=%d", lease)
	}
}
