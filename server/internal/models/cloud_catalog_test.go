package models

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
)

type fakeCloudAPI struct {
	mu       sync.Mutex
	user     string
	origin   string
	signedIn bool
	list     []cloud.Model
	err      error
	est      int64
	estErr   error

	modelCalls int
	estCalls   []cloud.EstimateRequest
}

func (f *fakeCloudAPI) Configured() bool { return true }
func (f *fakeCloudAPI) Identity() (string, string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.user, f.origin, f.signedIn
}
func (f *fakeCloudAPI) Models(context.Context) ([]cloud.Model, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.modelCalls++
	if f.err != nil {
		return nil, f.err
	}
	return append([]cloud.Model(nil), f.list...), nil
}
func (f *fakeCloudAPI) Estimate(_ context.Context, req cloud.EstimateRequest) (*cloud.Estimate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.estCalls = append(f.estCalls, req)
	if f.estErr != nil {
		return nil, f.estErr
	}
	return &cloud.Estimate{ModelID: req.ModelID, Credits: f.est}, nil
}
func (f *fakeCloudAPI) set(fn func(*fakeCloudAPI)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}
func (f *fakeCloudAPI) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.modelCalls
}

type fakeLocal struct {
	list  []ModelConfig
	calls int
}

func (f *fakeLocal) List(bool) ([]ModelConfig, error) { f.calls++; return f.list, nil }
func (f *fakeLocal) GetByModelID(id string) (*ModelConfig, error) {
	for i := range f.list {
		if f.list[i].ModelID == id {
			return &f.list[i], nil
		}
	}
	return nil, ErrNotFound
}

type fixedMode struct{ st ModeState }

func (f *fixedMode) UpstreamMode() (ModeState, error) { return f.st, nil }

// liveMode 的云端部分跟着 fakeCloudAPI 走，像真实装配里跟着账号走一样。
type liveMode struct {
	mode UpstreamMode
	api  *fakeCloudAPI
}

func (l liveMode) UpstreamMode() (ModeState, error) {
	uid, origin, ok := l.api.Identity()
	st := ModeState{ModeDecision: ModeDecision{Mode: l.mode, Explicit: true}, CloudConfigured: true}
	if l.mode == ModeCloud && ok {
		st.CloudSignedIn, st.CloudUserID, st.CloudOrigin = true, uid, origin
	}
	return st, nil
}

const fakeImageUISchema = `{"ratio":{"label":"比例","options":[{"value":"1:1","label":"1:1"},{"value":"16:9","label":"16:9"}],"default":"1:1"},"n":{"label":"张数","options":[{"value":1,"label":"1"},{"value":2,"label":"2"}],"default":1}}`

func fakeModels() []cloud.Model {
	return []cloud.Model{
		{ModelID: "fake-image", Type: "image", Name: "假图像模型", PriceNote: "10 积分/张", UISchema: json.RawMessage(fakeImageUISchema), InputLimits: json.RawMessage(`{"image":{"min":0,"max":4}}`)},
		{ModelID: "fake-chat", Type: "text", Name: "假对话模型", PriceNote: "1 积分/次"},
	}
}

type catalogEnv struct {
	api   *fakeCloudAPI
	local *fakeLocal
	cat   *ModelCatalog
	now   time.Time
}

func newCatalogEnv(mode UpstreamMode) *catalogEnv {
	e := &catalogEnv{
		api:   &fakeCloudAPI{user: "1001", origin: "http://cloud.test", signedIn: true, list: fakeModels(), est: 10},
		local: &fakeLocal{list: []ModelConfig{{ID: 1, ModelID: "local-img", Type: "image", Name: "本地图像", Enabled: true}}},
		now:   time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC),
	}
	e.cat = NewModelCatalog(e.local, liveMode{mode: mode, api: e.api}, e.api)
	e.cat.now = func() time.Time { return e.now }
	return e
}

func ids(ms []ModelConfig) string {
	var out []string
	for _, m := range ms {
		out = append(out, m.ModelID)
	}
	return strings.Join(out, ",")
}

func TestCatalogCustomModeServesLocalModelsAndNeverCallsCloud(t *testing.T) {
	e := newCatalogEnv(ModeCustom)
	snap, err := e.cat.Snapshot(context.Background())
	if err != nil || snap.Mode != ModeCustom || ids(snap.Models) != "local-img" || snap.Stale || snap.Notice != "" {
		t.Fatalf("%+v %v", snap, err)
	}
	if e.api.calls() != 0 {
		t.Fatal("custom 模式不该访问云端")
	}
	if est, err := e.cat.Estimate(context.Background(), "local-img", nil); err != nil || est != 0 {
		t.Fatalf("custom 估价应恒为 0: %d %v", est, err)
	}
	if len(e.api.estCalls) != 0 {
		t.Fatal("custom 估价不该访问云端")
	}
}

func TestCatalogCloudModeMapsCloudModelsToFrontendShape(t *testing.T) {
	e := newCatalogEnv(ModeCloud)
	snap, err := e.cat.Snapshot(context.Background())
	if err != nil || snap.Mode != ModeCloud || !snap.SignedIn || snap.Stale || snap.Notice != "" {
		t.Fatalf("%+v %v", snap, err)
	}
	if ids(snap.Models) != "fake-image,fake-chat" {
		t.Fatalf("不能混入本地模型: %s", ids(snap.Models))
	}
	m := snap.Models[0]
	if m.Type != "image" || m.Name != "假图像模型" || m.PriceNote != "10 积分/张" || !m.Enabled || m.Hidden || m.ID <= 0 {
		t.Fatalf("%+v", m)
	}
	// 缺的字段给安全缺省，不编造上游路径或请求模板。
	if m.BasePath != "" || string(m.RequestTemplate) != "{}" || m.ImageInputFormat != ImageInputFormatURL || m.ImageRequestMode != ImageRequestModeJSON {
		t.Fatalf("缺省值不对: %+v", m)
	}
	if m.UpstreamBaseURL != "" || m.UpstreamAPIKey != "" || len(m.PollingTemplate) != 0 {
		t.Fatalf("不该有上游信息: %+v", m)
	}
	// uiSchema 原样（保持字段顺序：ratio 在 n 前面）。
	if string(m.UISchema) != fakeImageUISchema {
		t.Fatalf("uiSchema 变了或顺序乱了: %s", m.UISchema)
	}
	// inputLimits 放进 genControl.inputLimits，与本地模型同一形状。
	if limits := m.InputLimits(); limits["image"].Max == nil || *limits["image"].Max != 4 || *limits["image"].Min != 0 {
		t.Fatalf("inputLimits: %v", limits)
	}
	// 没有 uiSchema / inputLimits 的模型：字段为空，不是 "null"。
	if c := snap.Models[1]; len(c.UISchema) != 0 || len(c.GenControlRaw) != 0 {
		t.Fatalf("缺失字段应为空: %s %s", c.UISchema, c.GenControlRaw)
	}
	// 序列化给前端的 JSON 里没有任何地址或 Key 字段的值。
	b, _ := json.Marshal(snap.Models)
	for _, bad := range []string{"upstream", "sk-", "http"} {
		if strings.Contains(strings.ToLower(string(b)), bad) {
			t.Fatalf("响应里不该出现 %q: %s", bad, b)
		}
	}
}

// 云端给的 uiSchema / inputLimits 形状不对时，整理成前端读得动的样子，而不是原样透传。
func TestCatalogSanitizesMalformedCloudFields(t *testing.T) {
	e := newCatalogEnv(ModeCloud)
	e.api.set(func(f *fakeCloudAPI) {
		f.list = []cloud.Model{
			{ModelID: "m1", Type: "video", Name: "", UISchema: json.RawMessage(`{"ok":{"label":"好","options":[{"value":"a","label":"A"},{"value":2}],"default":"a"},"noOptions":{"label":"x"},"badValue":{"label":"y","options":[{"value":true,"label":"T"}]},"notObject":3}`),
				InputLimits: json.RawMessage(`{"image":{"min":1,"max":2},"video":"x","other":{"max":1},"audio":{"max":0}}`)},
			{ModelID: "m2", Type: "video", Name: "垃圾", UISchema: json.RawMessage(`[1,2]`), InputLimits: json.RawMessage(`"x"`)},
			{ModelID: "", Type: "image", Name: "无 ID"},
			{ModelID: "m3", Type: "weird", Name: "未知类型"},
			{ModelID: "m1", Type: "video", Name: "重复"},
		}
	})
	snap, _ := e.cat.Snapshot(context.Background())
	if ids(snap.Models) != "m1,m2" {
		t.Fatalf("应丢弃没有 ID、未知类型、重复的模型: %s", ids(snap.Models))
	}
	m1, m2 := snap.Models[0], snap.Models[1]
	if m1.Name != "m1" {
		t.Fatalf("名称为空时用 modelId: %q", m1.Name)
	}
	var schema map[string]struct {
		Label   string `json:"label"`
		Options []struct {
			Value any    `json:"value"`
			Label string `json:"label"`
		} `json:"options"`
		Default any `json:"default"`
	}
	if err := json.Unmarshal(m1.UISchema, &schema); err != nil || len(schema) != 1 {
		t.Fatalf("只应留下合法字段: %s %v", m1.UISchema, err)
	}
	ok := schema["ok"]
	if ok.Label != "好" || len(ok.Options) != 2 || ok.Options[1].Label != "2" || ok.Default != "a" {
		t.Fatalf("ok 字段: %+v", ok)
	}
	limits := m1.InputLimits()
	if len(limits) != 2 || *limits["image"].Max != 2 || *limits["audio"].Max != 0 {
		t.Fatalf("inputLimits: %v", limits)
	}
	if len(m2.UISchema) != 0 || len(m2.GenControlRaw) != 0 {
		t.Fatalf("整体不合法应为空: %s %s", m2.UISchema, m2.GenControlRaw)
	}
}

func TestCatalogSignedOutCloudModeIsEmptyWithReasonAndNoLocalModels(t *testing.T) {
	e := newCatalogEnv(ModeCloud)
	e.api.set(func(f *fakeCloudAPI) { f.signedIn = false })
	snap, err := e.cat.Snapshot(context.Background())
	if err != nil || snap.Mode != ModeCloud || snap.SignedIn || len(snap.Models) != 0 || snap.Notice == "" {
		t.Fatalf("%+v %v", snap, err)
	}
	if e.api.calls() != 0 || e.local.calls != 0 {
		t.Fatalf("未登录不该访问云端或本地: cloud=%d local=%d", e.api.calls(), e.local.calls)
	}
	if _, err := e.cat.Estimate(context.Background(), "fake-image", nil); !errors.Is(err, ErrCloudNotSignedIn) {
		t.Fatalf("未登录估价应返回 ErrCloudNotSignedIn: %v", err)
	}
}

func TestCatalogCachesForFiveMinutes(t *testing.T) {
	e := newCatalogEnv(ModeCloud)
	ctx := context.Background()
	if _, err := e.cat.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(4*time.Minute + 59*time.Second)
	snap, _ := e.cat.Snapshot(ctx)
	if e.api.calls() != 1 || ids(snap.Models) != "fake-image,fake-chat" || snap.Stale {
		t.Fatalf("5 分钟内应命中缓存: calls=%d %+v", e.api.calls(), snap)
	}
	// 命中缓存时拿到的是副本：调用方改它不会污染缓存。
	snap.Models[0].Name = "被改了"
	again, _ := e.cat.Snapshot(ctx)
	if again.Models[0].Name != "假图像模型" {
		t.Fatal("缓存被调用方改动污染")
	}
	e.now = e.now.Add(2 * time.Second)
	e.api.set(func(f *fakeCloudAPI) { f.list = f.list[:1] })
	snap, _ = e.cat.Snapshot(ctx)
	if e.api.calls() != 2 || ids(snap.Models) != "fake-image" {
		t.Fatalf("过 5 分钟应重新取: calls=%d %s", e.api.calls(), ids(snap.Models))
	}
}

func TestCatalogCloudFailureReturnsLastListMarkedStale(t *testing.T) {
	e := newCatalogEnv(ModeCloud)
	ctx := context.Background()
	if _, err := e.cat.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(6 * time.Minute)
	e.api.set(func(f *fakeCloudAPI) { f.err = errors.New("boom-secret-detail") })
	snap, err := e.cat.Snapshot(ctx)
	if err != nil || !snap.Stale || ids(snap.Models) != "fake-image,fake-chat" || !strings.Contains(snap.Notice, "过期") || !snap.SignedIn {
		t.Fatalf("%+v %v", snap, err)
	}
	if strings.Contains(snap.Notice, "boom-secret-detail") {
		t.Fatalf("提示里不要带底层错误原文: %q", snap.Notice)
	}
	// 失败后短时间内不再重复打云端。
	callsAfterFail := e.api.calls()
	e.now = e.now.Add(5 * time.Second)
	if snap, _ = e.cat.Snapshot(ctx); !snap.Stale || e.api.calls() != callsAfterFail {
		t.Fatalf("失败后短时间内不应重试: calls=%d", e.api.calls())
	}
	// 过了重试间隔，云端恢复就换回新列表，标记消失。
	e.now = e.now.Add(time.Minute)
	e.api.set(func(f *fakeCloudAPI) { f.err = nil; f.list = f.list[:1] })
	snap, _ = e.cat.Snapshot(ctx)
	if snap.Stale || ids(snap.Models) != "fake-image" || snap.Notice != "" {
		t.Fatalf("恢复后应是新列表: %+v", snap)
	}
}

// 从没取到过时：空列表加可读原因，绝不拿本地内置模型冒充。
func TestCatalogCloudFailureWithoutPriorListIsEmptyNotLocal(t *testing.T) {
	e := newCatalogEnv(ModeCloud)
	e.api.set(func(f *fakeCloudAPI) { f.err = errors.New("boom-secret-detail") })
	snap, err := e.cat.Snapshot(context.Background())
	if err != nil || len(snap.Models) != 0 || snap.Notice == "" || snap.Stale {
		t.Fatalf("%+v %v", snap, err)
	}
	if e.local.calls != 0 {
		t.Fatal("不该读本地模型")
	}
}

func TestCatalogAuthErrorClearsCacheAndNeverServesStale(t *testing.T) {
	for _, code := range []string{cloud.CodeTokenInvalid, cloud.CodeTokenExpired, cloud.CodeTokenRevoked} {
		e := newCatalogEnv(ModeCloud)
		ctx := context.Background()
		if _, err := e.cat.Snapshot(ctx); err != nil {
			t.Fatal(err)
		}
		e.now = e.now.Add(6 * time.Minute)
		e.api.set(func(f *fakeCloudAPI) { f.err = &cloud.APIError{Status: 401, Code: code} })
		snap, _ := e.cat.Snapshot(ctx)
		if snap.Stale || len(snap.Models) != 0 || snap.SignedIn || !strings.Contains(snap.Notice, "登录") {
			t.Fatalf("%s: %+v", code, snap)
		}
		// 之后云端好了、同一账号重新登录：也是重新取，不是旧缓存。
		e.api.set(func(f *fakeCloudAPI) { f.err = &cloud.APIError{Status: 503, Code: cloud.CodeUpstreamUnavailable} })
		snap, _ = e.cat.Snapshot(ctx)
		if len(snap.Models) != 0 {
			t.Fatalf("%s: 令牌被拒后不能再给出旧列表: %+v", code, snap)
		}
	}
}

// 退出登录、换账号、换云端之后，看不到上一个账号的缓存。
func TestCatalogCacheIsKeyedByUserAndOrigin(t *testing.T) {
	e := newCatalogEnv(ModeCloud)
	ctx := context.Background()
	if _, err := e.cat.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	// 退出登录。
	e.api.set(func(f *fakeCloudAPI) { f.signedIn = false })
	if snap, _ := e.cat.Snapshot(ctx); len(snap.Models) != 0 {
		t.Fatalf("退出后不该有列表: %+v", snap)
	}
	// 换成另一个账号登录，云端又恰好连不上：不能看到账号 1001 的列表。
	e.api.set(func(f *fakeCloudAPI) { f.signedIn, f.user, f.err = true, "2002", errors.New("boom-secret-detail") })
	if snap, _ := e.cat.Snapshot(ctx); len(snap.Models) != 0 || snap.Stale {
		t.Fatalf("换账号后看到了上一个账号的缓存: %+v", snap)
	}
	// 不经过退出，直接换账号。
	e = newCatalogEnv(ModeCloud)
	_, _ = e.cat.Snapshot(ctx)
	e.api.set(func(f *fakeCloudAPI) { f.user, f.err = "2002", errors.New("boom-secret-detail") })
	if snap, _ := e.cat.Snapshot(ctx); len(snap.Models) != 0 {
		t.Fatalf("直接换账号看到了旧缓存: %+v", snap)
	}
	// 同一账号换云端地址。
	e = newCatalogEnv(ModeCloud)
	_, _ = e.cat.Snapshot(ctx)
	e.api.set(func(f *fakeCloudAPI) { f.origin, f.err = "http://other.test", errors.New("boom-secret-detail") })
	if snap, _ := e.cat.Snapshot(ctx); len(snap.Models) != 0 {
		t.Fatalf("换云端地址看到了旧缓存: %+v", snap)
	}
	// 同一账号回来：命中自己的缓存（没过期时不再请求云端）。
	e = newCatalogEnv(ModeCloud)
	_, _ = e.cat.Snapshot(ctx)
	e.api.set(func(f *fakeCloudAPI) { f.signedIn = false })
	_, _ = e.cat.Snapshot(ctx)
	e.api.set(func(f *fakeCloudAPI) { f.signedIn = true; f.err = errors.New("boom-secret-detail") })
	if snap, _ := e.cat.Snapshot(ctx); len(snap.Models) != 0 {
		t.Fatalf("退出会清缓存，再登录应重新取: %+v", snap)
	}
}

func TestCatalogEstimateForwardsToCloud(t *testing.T) {
	e := newCatalogEnv(ModeCloud)
	est, err := e.cat.Estimate(context.Background(), "fake-image", map[string]any{"prompt": "一只猫", "ratio": "1:1"})
	if err != nil || est != 10 {
		t.Fatalf("%d %v", est, err)
	}
	if len(e.api.estCalls) != 1 || e.api.estCalls[0].ModelID != "fake-image" || e.api.estCalls[0].Inputs["ratio"] != "1:1" {
		t.Fatalf("%+v", e.api.estCalls)
	}
	boom := &cloud.APIError{Status: 404, Code: cloud.CodeModelNotFound}
	e.api.set(func(f *fakeCloudAPI) { f.estErr = boom })
	if _, err := e.cat.Estimate(context.Background(), "nope", nil); !errors.Is(err, boom) {
		t.Fatalf("云端错误应原样返回给调用方分类: %v", err)
	}
}

func TestCatalogListAndGetByModelIDFollowMode(t *testing.T) {
	e := newCatalogEnv(ModeCloud)
	list, err := e.cat.List(true)
	if err != nil || ids(list) != "fake-image,fake-chat" {
		t.Fatalf("%s %v", ids(list), err)
	}
	m, err := e.cat.GetByModelID("fake-chat")
	if err != nil || m.Name != "假对话模型" {
		t.Fatalf("%+v %v", m, err)
	}
	if _, err := e.cat.GetByModelID("local-img"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("云端模式下查不到本地模型: %v", err)
	}
	c := newCatalogEnv(ModeCustom)
	if list, _ = c.cat.List(true); ids(list) != "local-img" {
		t.Fatalf("custom: %s", ids(list))
	}
	if m, err = c.cat.GetByModelID("local-img"); err != nil || m.ModelID != "local-img" {
		t.Fatalf("custom: %+v %v", m, err)
	}
}

func TestCatalogCloudModelIDsAreStableAndUnique(t *testing.T) {
	e := newCatalogEnv(ModeCloud)
	a, _ := e.cat.Snapshot(context.Background())
	e2 := newCatalogEnv(ModeCloud)
	b, _ := e2.cat.Snapshot(context.Background())
	seen := map[int64]bool{}
	for i := range a.Models {
		if a.Models[i].ID != b.Models[i].ID {
			t.Fatal("同一个模型在两次装配里 ID 应一致")
		}
		if seen[a.Models[i].ID] {
			t.Fatal("ID 重复")
		}
		seen[a.Models[i].ID] = true
	}
}

func TestCatalogEstimateBatch(t *testing.T) {
	e := newCatalogEnv(ModeCloud)
	got, err := e.cat.EstimateBatch(context.Background(), []EstimateItem{{ModelID: "fake-image"}, {ModelID: "fake-image", Inputs: map[string]any{"ratio": "1:1"}}})
	if err != nil || len(got) != 2 || got[0] != 10 || got[1] != 10 || len(e.api.estCalls) != 2 {
		t.Fatalf("%v %v calls=%d", got, err, len(e.api.estCalls))
	}
	var many []EstimateItem
	for i := 0; i < 51; i++ {
		many = append(many, EstimateItem{ModelID: "fake-image"})
	}
	before := len(e.api.estCalls)
	if _, err := e.cat.EstimateBatch(context.Background(), many); !errors.Is(err, ErrEstimateBatchTooLarge) || len(e.api.estCalls) != before {
		t.Fatalf("超过上限应拒绝且不访问云端: %v", err)
	}
	if _, err := e.cat.Estimate(context.Background(), "", nil); !errors.Is(err, ErrEstimateModelRequired) {
		t.Fatalf("缺模型: %v", err)
	}
	// custom：恒为 0，不限条数，不访问云端。
	c := newCatalogEnv(ModeCustom)
	got, err = c.cat.EstimateBatch(context.Background(), many)
	if err != nil || len(got) != 51 || got[0] != 0 || len(c.api.estCalls) != 0 {
		t.Fatalf("custom: %v %v", err, len(got))
	}
}
