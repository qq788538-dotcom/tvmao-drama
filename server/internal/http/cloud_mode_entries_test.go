package http

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/canvasgen"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/models"
)

// 云端模式在本版本里不接受任何会建任务的入口：状态码是 4xx，响应里带那句能照着做的中文说明。

const cloudUnsupportedWords = "云端模式"

func TestCanvasGenSubmitCloudModeUnsupported409(t *testing.T) {
	for name, err := range map[string]error{
		"直接":   models.ErrCloudModeUnsupported,
		"被包装过": fmt.Errorf("submit: %w", models.ErrCloudModeUnsupported),
	} {
		h := NewCanvasGenHandler(canvasgen.NewService(fakeGenClient{err: err}, nil), nil)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/canvas-tasks",
			strings.NewReader(`{"projectId":1,"nodeId":"n1","modelId":"fake-image","inputs":{}}`))
		rec := httptest.NewRecorder()
		h.Submit(rec, req)
		if rec.Code != http.StatusConflict {
			t.Fatalf("%s: 应 409（不是 5xx）, got %d: %s", name, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), cloudUnsupportedWords) {
			t.Fatalf("%s: 响应应带云端模式说明: %s", name, rec.Body.String())
		}
	}
}

// cloudModeSettings 是带模式来源的后处理设置。
type cloudModeSettings struct {
	*desubFakeSettings
	cloud bool
}

func (c cloudModeSettings) UpstreamMode() (models.ModeState, error) {
	m := models.ModeCustom
	if c.cloud {
		m = models.ModeCloud
	}
	return models.ModeState{ModeDecision: models.ModeDecision{Mode: m, Explicit: true}, CloudConfigured: true, CloudSignedIn: c.cloud, CloudUserID: "u"}, nil
}

func TestPostprocessEntriesInCloudModeReturnModeMessageWithoutWork(t *testing.T) {
	h, enq := newDesubTestHandler(
		[]canvasgen.CanvasDesubBinding{{ModelID: "desub-std"}},
		desubSnapshot(t, "node-src", "media://video1.mp4", nil),
		&desubFakeAssets{found: map[string]int64{"video1.mp4": 8000}}, nil,
	)
	h.settings = cloudModeSettings{desubFakeSettings: h.settings.(*desubFakeSettings), cloud: true}
	body := map[string]any{"projectId": 2, "nodeId": "n", "sourceNodeId": "node-src", "modelId": "desub-std"}

	for name, call := range map[string]func(*httptest.ResponseRecorder){
		"desub":      func(rec *httptest.ResponseRecorder) { h.Desub(rec, desubReq(body)) },
		"upscale":    func(rec *httptest.ResponseRecorder) { h.Upscale(rec, desubReq(body)) },
		"whitemodel": func(rec *httptest.ResponseRecorder) { h.WhiteModel(rec, desubReq(body)) },
		"estimate":   func(rec *httptest.ResponseRecorder) { h.Estimate(rec, estimateReq(body)) },
	} {
		rec := httptest.NewRecorder()
		call(rec)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), cloudUnsupportedWords) {
			t.Errorf("%s: want 409 + 云端模式说明, got %d %s", name, rec.Code, rec.Body.String())
		}
	}
	if enq.captured != nil {
		t.Error("云端模式下不该入队")
	}
}

// 自填模式的后处理预估照旧返回本地计费配置的数字。
func TestPostprocessEstimateCustomModeUnchanged(t *testing.T) {
	h, _ := newEstimateTestHandler(
		desubSnapshot(t, "node-src", "media://video1.mp4", nil),
		&desubFakeAssets{found: map[string]int64{"video1.mp4": 8000}},
	)
	h.settings = cloudModeSettings{desubFakeSettings: h.settings.(*desubFakeSettings)}
	rec := httptest.NewRecorder()
	h.Estimate(rec, estimateReq(map[string]any{"projectId": 2, "sourceNodeId": "node-src", "modelId": "desub-std"}))
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if credits, _ := decodeEstimate(t, rec); credits != 8 {
		t.Fatalf("credits=%d", credits)
	}
}

// ---- 预估的三处差异 ----

// CLI 提交入口：云端模式拒绝归 INVALID_ARGUMENT（不可重试、4xx），不是会被 CLI 自动重试的 UPSTREAM_UNAVAILABLE。
func TestCLIRunCloudModeUnsupportedIsNotRetryable(t *testing.T) {
	env := newCLIRunEnv(t)
	env.gen.err = fmt.Errorf("submit: %w", models.ErrCloudModeUnsupported)
	rec := env.run(t, "gen", "", nil)
	if rec.Code < 400 || rec.Code >= 500 {
		t.Fatalf("应是 4xx, got %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), cloudUnsupportedWords) || !strings.Contains(rec.Body.String(), "INVALID_ARGUMENT") {
		t.Fatalf("应带云端模式说明和 INVALID_ARGUMENT: %s", rec.Body.String())
	}
}

// 自填模式批量预估：base 对 {"items":[{"modelId":1}]} 返回 200 {"items":[0],"total":0}，逐字节一致。
func TestEstimateBatchCustomModeAcceptsWhatBaseAccepted(t *testing.T) {
	cat := &fakeRuntimeCatalog{snap: models.CatalogSnapshot{Mode: models.ModeCustom}}
	routes := GenerationRoutes{Models: NewRuntimeModelHandler(cat)}
	for _, body := range []string{
		`{"items":[{"modelId":1}]}`,
		`{"items":[{"modelId":"a","inputs":[]},{"modelId":null},{}]}`,
	} {
		rec := serve(t, routes, http.MethodPost, "/api/v1/models/estimate-batch", body)
		n := strings.Count(body, "},{") + 1
		if body == `{"items":[{"modelId":"a","inputs":[]},{"modelId":null},{}]}` {
			n = 3
		}
		want := `{"items":[` + strings.TrimSuffix(strings.Repeat("0,", n), ",") + `],"total":0}`
		if rec.Code != 200 || strings.TrimSpace(rec.Body.String()) != want {
			t.Fatalf("%s: got %d %q want %q", body, rec.Code, rec.Body.String(), want)
		}
	}
	rec := serve(t, routes, http.MethodPost, "/api/v1/models/estimate-batch", `{"items":"x"}`)
	if rec.Code != 400 {
		t.Fatalf("整体形状不对仍应 400, got %d", rec.Code)
	}
}

// 云端模式：入参类型不对返回 400，不能悄悄换成另一组入参去报价。
func TestEstimateCloudModeRejectsMalformedInputsWith400(t *testing.T) {
	cat := &realishCatalog{fakeRuntimeCatalog: &fakeRuntimeCatalog{snap: cloudSnap(), estimate: 10}}
	routes := GenerationRoutes{Models: NewRuntimeModelHandler(cat)}
	for _, tc := range []struct{ path, body string }{
		{"/api/v1/models/estimate", `{"modelId":"fake-image","inputs":[]}`},
		{"/api/v1/models/estimate", `{"modelId":5}`},
		{"/api/v1/models/estimate", `not json`},
		{"/api/v1/models/estimate-batch", `{"items":[{"modelId":"fake-image","inputs":[]}]}`},
		{"/api/v1/models/estimate-batch", `{"items":[{"modelId":1}]}`},
	} {
		rec := serve(t, routes, http.MethodPost, tc.path, tc.body)
		if rec.Code != 400 {
			t.Errorf("%s %s: want 400, got %d %s", tc.path, tc.body, rec.Code, rec.Body.String())
		}
		if len(cat.estCalls) != 0 {
			t.Fatalf("%s: 不该把任何报价请求转给云端: %v", tc.body, cat.estCalls)
		}
	}
	rec := serve(t, routes, http.MethodPost, "/api/v1/models/estimate", `{"modelId":"fake-image","inputs":{"ratio":"1:1"}}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"credits":10`) {
		t.Fatalf("合法请求仍应 200: %d %s", rec.Code, rec.Body.String())
	}
}

// realishCatalog 在 fake 之上带上真实目录的语义：云端模式下没有模型 ID 就拒绝，自填模式恒为 0。
type realishCatalog struct{ *fakeRuntimeCatalog }

func (r *realishCatalog) Estimate(ctx context.Context, modelID string, inputs map[string]any) (int64, error) {
	if r.snap.Mode == models.ModeCloud && modelID == "" {
		return 0, models.ErrEstimateModelRequired
	}
	return r.fakeRuntimeCatalog.Estimate(ctx, modelID, inputs)
}

func (r *realishCatalog) EstimateBatch(ctx context.Context, items []models.EstimateItem) ([]int64, error) {
	out := make([]int64, len(items))
	for i, it := range items {
		c, err := r.Estimate(ctx, it.ModelID, it.Inputs)
		if err != nil {
			return nil, err
		}
		out[i] = c
	}
	return out, nil
}
