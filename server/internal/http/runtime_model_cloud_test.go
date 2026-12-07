package http

import (
	"context"
	"encoding/json"
	"errors"
	nethttp "net/http"
	"strings"
	"testing"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/models"
)

type fakeRuntimeCatalog struct {
	snap      models.CatalogSnapshot
	snapErr   error
	estimate  int64
	estErr    error
	estCalls  []string
	estInputs []map[string]any
}

func (f *fakeRuntimeCatalog) List(bool) ([]models.ModelConfig, error) {
	return f.snap.Models, f.snapErr
}
func (f *fakeRuntimeCatalog) Snapshot(context.Context) (models.CatalogSnapshot, error) {
	return f.snap, f.snapErr
}
func (f *fakeRuntimeCatalog) Estimate(_ context.Context, modelID string, inputs map[string]any) (int64, error) {
	f.estCalls = append(f.estCalls, modelID)
	f.estInputs = append(f.estInputs, inputs)
	return f.estimate, f.estErr
}

func (f *fakeRuntimeCatalog) EstimateBatch(ctx context.Context, items []models.EstimateItem) ([]int64, error) {
	out := make([]int64, len(items))
	for i, it := range items {
		c, err := f.Estimate(ctx, it.ModelID, it.Inputs)
		if err != nil {
			return nil, err
		}
		out[i] = c
	}
	return out, nil
}

func cloudSnap() models.CatalogSnapshot {
	return models.CatalogSnapshot{
		Mode: models.ModeCloud, SignedIn: true,
		Models: []models.ModelConfig{{ID: 7, Type: "image", Name: "假图像模型", ModelID: "fake-image", PriceNote: "10 积分/张", Enabled: true,
			AdminNote: "不该出现", RequestTemplate: json.RawMessage(`{}`)}},
	}
}

func decodeModelsBody(t *testing.T, body string) (data []map[string]any, up map[string]any) {
	t.Helper()
	var out struct {
		Data     []map[string]any `json:"data"`
		Upstream map[string]any   `json:"upstream"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return out.Data, out.Upstream
}

func TestRuntimeModelsCloudModeListsCloudModelsWithUpstreamStatus(t *testing.T) {
	cat := &fakeRuntimeCatalog{snap: cloudSnap()}
	cat.snap.Stale, cat.snap.Notice = true, "云端暂时连不上，显示的是上次获取的模型列表，可能已过期"
	routes := GenerationRoutes{Models: NewRuntimeModelHandler(cat)}
	rec := serve(t, routes, nethttp.MethodGet, "/api/v1/models", "")
	if rec.Code != 200 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	data, up := decodeModelsBody(t, rec.Body.String())
	if len(data) != 1 || data[0]["modelId"] != "fake-image" || data[0]["priceNote"] != "10 积分/张" {
		t.Fatalf("data: %v", data)
	}
	if strings.Contains(rec.Body.String(), "不该出现") {
		t.Fatalf("不得返回管理备注: %s", rec.Body.String())
	}
	if up["mode"] != "cloud" || up["signedIn"] != true || up["stale"] != true || !strings.Contains(up["notice"].(string), "过期") {
		t.Fatalf("upstream: %v", up)
	}
}

func TestRuntimeModelsCloudSignedOutHasEmptyDataAndNotice(t *testing.T) {
	cat := &fakeRuntimeCatalog{snap: models.CatalogSnapshot{Mode: models.ModeCloud, Notice: "请先登录云端账号，登录后可使用云端模型"}}
	rec := serve(t, GenerationRoutes{Models: NewRuntimeModelHandler(cat)}, nethttp.MethodGet, "/api/v1/models", "")
	if !strings.Contains(rec.Body.String(), `"data":[]`) {
		t.Fatalf("data 应是空数组而不是 null: %s", rec.Body.String())
	}
	_, up := decodeModelsBody(t, rec.Body.String())
	if up["mode"] != "cloud" || up["signedIn"] != false || up["notice"] == "" {
		t.Fatalf("upstream: %v", up)
	}
}

// custom 模式经目录取列表：和以前一样隐藏备注与价格说明。
func TestRuntimeModelsCustomModeKeepsLegacyShape(t *testing.T) {
	cat := &fakeRuntimeCatalog{snap: models.CatalogSnapshot{Mode: models.ModeCustom, Models: []models.ModelConfig{
		{ID: 1, Type: "image", Name: "n", ModelID: "m1", AdminNote: "内部备注", PriceNote: "100积分/张", RequestTemplate: json.RawMessage(`{}`)}}}}
	rec := serve(t, GenerationRoutes{Models: NewRuntimeModelHandler(cat)}, nethttp.MethodGet, "/api/v1/models", "")
	if strings.Contains(rec.Body.String(), "内部备注") || strings.Contains(rec.Body.String(), "100积分") {
		t.Fatalf("custom 下不得返回备注与价格说明: %s", rec.Body.String())
	}
	data, up := decodeModelsBody(t, rec.Body.String())
	if len(data) != 1 || up["mode"] != "custom" {
		t.Fatalf("%v %v", data, up)
	}
}

func TestRuntimeEstimateCloudModeForwardsAndReturnsCloudCredits(t *testing.T) {
	cat := &fakeRuntimeCatalog{snap: cloudSnap(), estimate: 10}
	routes := GenerationRoutes{Models: NewRuntimeModelHandler(cat)}
	rec := serve(t, routes, nethttp.MethodPost, "/api/v1/models/estimate", `{"modelId":"fake-image","inputs":{"prompt":"猫","ratio":"1:1"}}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"credits":10`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if len(cat.estCalls) != 1 || cat.estCalls[0] != "fake-image" || cat.estInputs[0]["ratio"] != "1:1" {
		t.Fatalf("没把模型和入参转给云端: %v %v", cat.estCalls, cat.estInputs)
	}
	rec = serve(t, routes, nethttp.MethodPost, "/api/v1/models/estimate-batch", `{"items":[{"modelId":"fake-image","inputs":{}},{"modelId":"fake-image"}]}`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"total":20`) || !strings.Contains(rec.Body.String(), `"items":[10,10]`) {
		t.Fatalf("批量估价: %d %s", rec.Code, rec.Body.String())
	}
}

func TestRuntimeEstimateErrorsAreReadableAndLeakNothing(t *testing.T) {
	const leak = "token desk_SECRET_TOKEN sk-leak"
	cases := []struct {
		name   string
		err    error
		status int
		want   string
	}{
		{"未登录", models.ErrCloudNotSignedIn, 401, "请先登录"},
		{"令牌被拒", &cloud.APIError{Status: 401, Code: cloud.CodeTokenExpired, Message: leak}, 401, "重新登录"},
		{"没有令牌", cloud.ErrNoToken, 401, "请先登录"},
		{"模型不存在", &cloud.APIError{Status: 404, Code: cloud.CodeModelNotFound, Message: leak}, 404, "没有这个模型"},
		{"参数不对", &cloud.APIError{Status: 400, Code: cloud.CodeInvalidRequest, Message: leak}, 400, "估价"},
		{"缺模型", models.ErrEstimateModelRequired, 400, "估价"},
		{"批量太多", models.ErrEstimateBatchTooLarge, 400, "批量"},
		{"云端挂了", &cloud.APIError{Status: 503, Code: cloud.CodeUpstreamUnavailable, Message: leak}, 502, "云端暂时不可用"},
		{"网络错误", errors.New("dial tcp: " + leak), 502, "云端暂时不可用"},
	}
	for _, c := range cases {
		cat := &fakeRuntimeCatalog{snap: cloudSnap(), estErr: c.err}
		rec := serve(t, GenerationRoutes{Models: NewRuntimeModelHandler(cat)}, nethttp.MethodPost, "/api/v1/models/estimate", `{"modelId":"fake-image"}`)
		if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("%s: %d %s", c.name, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "SECRET") || strings.Contains(rec.Body.String(), "sk-leak") {
			t.Errorf("%s: 响应泄露了云端回显: %s", c.name, rec.Body.String())
		}
	}
}

// custom 模式：估价恒为 0，不解析请求体，不访问云端。
func TestRuntimeEstimateCustomModeIsZero(t *testing.T) {
	cat := &fakeRuntimeCatalog{snap: models.CatalogSnapshot{Mode: models.ModeCustom}}
	routes := GenerationRoutes{Models: NewRuntimeModelHandler(cat)}
	rec := serve(t, routes, nethttp.MethodPost, "/api/v1/models/estimate", `not json`)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"credits":0`) {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	rec = serve(t, routes, nethttp.MethodPost, "/api/v1/models/estimate-batch", `{"items":[{"modelId":"a"},{"modelId":"b"}]}`)
	if !strings.Contains(rec.Body.String(), `"total":0`) || !strings.Contains(rec.Body.String(), `"items":[0,0]`) {
		t.Fatalf("%s", rec.Body.String())
	}
}
