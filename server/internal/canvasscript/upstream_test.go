package canvasscript

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/models"
)

func runOneTask(t *testing.T, svc *Service, sk *fakeSkills) {
	t.Helper()
	submitOne(t, svc)
	task, ok := svc.claimOne(context.Background())
	if !ok {
		t.Fatal("应抢到任务")
	}
	svc.execute(context.Background(), task, testConfig())
	if len(sk.runs) != 1 {
		t.Fatalf("应调一次上游, got %d", len(sk.runs))
	}
}

// 剧本生成分镜：canvas_script_config 选中的模型配了独立上游，就用模型自己的地址和 Key。
func TestExecuteUsesModelOwnUpstream(t *testing.T) {
	sk := &fakeSkills{content: validCandidate}
	svc, _ := newTestService(t, testConfig(), sk, fakeModels{upstream: map[string][2]string{testModel: {"https://own.example", "sk-own"}}})
	runOneTask(t, svc, sk)
	if m := sk.runs[0].Model; m.BaseURL != "https://own.example" || m.APIKey != "sk-own" {
		t.Fatalf("应走模型独立上游: %#v", m)
	}
}

func TestExecuteFallsBackToGlobalUpstream(t *testing.T) {
	sk := &fakeSkills{content: validCandidate}
	svc, _ := newTestService(t, testConfig(), sk, fakeModels{})
	runOneTask(t, svc, sk)
	if m := sk.runs[0].Model; m.BaseURL != "https://up.example" || m.APIKey != "sk-test" {
		t.Fatalf("应走全局上游: %#v", m)
	}
}

// 全局地址没配，但模型配了独立上游：不应以“未配置上游地址”失败。
func TestExecuteModelOwnUpstreamWithoutGlobal(t *testing.T) {
	sk := &fakeSkills{content: validCandidate}
	svc, conn := newTestService(t, testConfig(), sk, fakeModels{upstream: map[string][2]string{testModel: {"https://own.example", "sk-own"}}})
	_ = svc.settings.Set("base_domain", "")
	id := submitOne(t, svc)
	task, _ := svc.claimOne(context.Background())
	svc.execute(context.Background(), task, testConfig())
	if st, msg, _ := taskRow(t, conn, id); st != StatusSucceeded {
		t.Fatalf("status=%s err=%s", st, msg)
	}
}

// 独立上游地址存成了 .../v1（旧值），交给 skillruntime 的是根地址，由它补一层 /v1。
func TestExecuteOwnUpstreamWithTrailingV1(t *testing.T) {
	sk := &fakeSkills{content: validCandidate}
	svc, _ := newTestService(t, testConfig(), sk, fakeModels{upstream: map[string][2]string{testModel: {"https://own.example/v1", "sk-own"}}})
	runOneTask(t, svc, sk)
	if m := sk.runs[0].Model; m.BaseURL != "https://own.example" {
		t.Fatalf("应交出规范化后的根地址: %#v", m)
	}
}

type cloudModeStore struct{ settingsStore }

func (cloudModeStore) UpstreamMode() (models.ModeState, error) {
	return models.ModeState{ModeDecision: models.ModeDecision{Mode: models.ModeCloud}, CloudConfigured: true, CloudSignedIn: true, CloudUserID: "u-1"}, nil
}

// 一个任务按提交那一刻的模式执行：云端模式在本版本里不接受剧本任务，提交时就拒绝，不落任务行。
func TestSubmitCloudModeRejectsBeforeInsert(t *testing.T) {
	sk := &fakeSkills{content: validCandidate}
	svc, conn := newTestService(t, testConfig(), sk, fakeModels{})
	svc.settings = cloudModeStore{svc.settings}
	_, err := svc.Submit(context.Background(), 1, 7, "node-1", testStyle, "第一场：安岁推门。", 10, testModel, nil)
	if !errors.Is(err, models.ErrCloudModeUnsupported) {
		t.Fatalf("应返回统一的云端模式哨兵错误（HTTP 层映射成 409）, got %v", err)
	}
	var n int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM canvas_script_tasks`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("不该落任务行: n=%d err=%v", n, err)
	}
}

type unknownModeStore struct{ settingsStore }

func (unknownModeStore) UpstreamMode() (models.ModeState, error) {
	return models.ModeState{}, errors.New("injected: 读上游模式失败")
}

// 模式无法确定：提交拒绝（不落行），worker 不领取、领取后发现也不计尝试不判失败。
func TestScriptWhenModeUnknown(t *testing.T) {
	sk := &fakeSkills{content: validCandidate}
	svc, conn := newTestService(t, testConfig(), sk, fakeModels{upstream: map[string][2]string{testModel: {"https://own.example", "sk-own"}}})
	id := submitOne(t, svc)
	custom := svc.settings
	svc.settings = unknownModeStore{custom}

	_, err := svc.Submit(context.Background(), 1, 7, "node-2", testStyle, "第一场：安岁推门。", 10, testModel, nil)
	if err == nil || !strings.Contains(err.Error(), "暂时无法确认上游模式") {
		t.Fatalf("提交应因无法确认模式而拒绝, got %v", err)
	}
	var n int
	if err := conn.QueryRow(`SELECT COUNT(*) FROM canvas_script_tasks`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("不该多出任务行: n=%d err=%v", n, err)
	}

	svc.claimAndRun(context.Background())
	svc.running.Wait()
	if st, _, attempts := taskRow(t, conn, id); st != StatusPending || attempts != 0 {
		t.Fatalf("模式无法确定时不该领取: status=%s attempts=%d", st, attempts)
	}

	task, ok := func() (*Task, bool) { svc.settings = custom; return svc.claimOne(context.Background()) }()
	if !ok {
		t.Fatal("应领到任务")
	}
	svc.settings = unknownModeStore{custom}
	svc.execute(context.Background(), task, testConfig())
	if len(sk.runs) != 0 {
		t.Fatalf("不该运行 skill: %d", len(sk.runs))
	}
	if st, msg, attempts := taskRow(t, conn, id); st != StatusPending || attempts != 0 || msg != "" {
		t.Fatalf("领取后才发现无法确认：应回到 pending 且不计尝试: status=%s attempts=%d err=%q", st, attempts, msg)
	}
}

// 按自填提交、还在排队的剧本任务：执行时模式已是云端 → 不调 skill 运行时、不计一次尝试、不判失败，回到 pending 等切回自填。
func TestExecuteCloudModeKeepsTaskPendingWithoutRunning(t *testing.T) {
	sk := &fakeSkills{content: validCandidate}
	svc, conn := newTestService(t, testConfig(), sk, fakeModels{upstream: map[string][2]string{testModel: {"https://own.example", "sk-own"}}})
	id := submitOne(t, svc)
	custom := svc.settings
	svc.settings = cloudModeStore{custom}
	task, _ := svc.claimOne(context.Background())
	svc.execute(context.Background(), task, testConfig())
	if len(sk.runs) != 0 {
		t.Fatalf("云端模式下不应运行 skill: %d", len(sk.runs))
	}
	if st, msg, attempts := taskRow(t, conn, id); st != StatusPending || attempts != 0 || msg != "" {
		t.Fatalf("应保持 pending 且不计尝试: status=%s attempts=%d err=%q", st, attempts, msg)
	}

	svc.settings = custom
	task, ok := svc.claimOne(context.Background())
	if !ok {
		t.Fatal("切回自填后应能再领取")
	}
	svc.execute(context.Background(), task, testConfig())
	if st, _, _ := taskRow(t, conn, id); st != StatusSucceeded || len(sk.runs) != 1 {
		t.Fatalf("切回自填后应成功: status=%s runs=%d", st, len(sk.runs))
	}
}

// 云端模式下 worker 根本不领取剧本任务。
func TestClaimAndRunDoesNotClaimInCloudMode(t *testing.T) {
	sk := &fakeSkills{content: validCandidate}
	svc, conn := newTestService(t, testConfig(), sk, fakeModels{})
	id := submitOne(t, svc)
	svc.settings = cloudModeStore{svc.settings}
	svc.claimAndRun(context.Background())
	svc.running.Wait()
	if st, _, attempts := taskRow(t, conn, id); st != StatusPending || attempts != 0 {
		t.Fatalf("云端模式下不该领取: status=%s attempts=%d", st, attempts)
	}
}

// 查模型行遇到 ErrNotFound 以外的错误（数据库忙等）时不能静默回落全局——那可能是另一个
// 计费账号，剧本内容也会发过去。应失败（按既有逻辑重试），不调上游。
func TestExecuteModelLookupErrorDoesNotFallBackToGlobal(t *testing.T) {
	sk := &fakeSkills{content: validCandidate}
	svc, conn := newTestService(t, testConfig(), sk, fakeModels{})
	id := submitOne(t, svc)
	svc.models = fakeModels{err: errors.New("database is locked")}
	task, _ := svc.claimOne(context.Background())
	svc.execute(context.Background(), task, testConfig())
	if len(sk.runs) != 0 {
		t.Fatalf("不应调上游: %d", len(sk.runs))
	}
	if st, _, _ := taskRow(t, conn, id); st == StatusSucceeded {
		t.Fatalf("status=%s", st)
	}
}
