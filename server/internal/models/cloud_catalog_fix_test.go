package models

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
)

var errRevoked = &cloud.APIError{Status: 401, Code: cloud.CodeTokenRevoked}

// gateAPI 在 fakeCloudAPI 之上让指定的第 n 次调用停在门口，并记录每次调用带的身份快照。
type gateAPI struct {
	*fakeCloudAPI
	mu       sync.Mutex
	gateCall int           // 第几次 Models 调用停住（1 起，0 不停）
	gate     chan struct{} // 关闭后放行
	gateErr  error         // 放行后这次调用返回的错误
	started  chan struct{}
	n        atomic.Int32
	estGate  chan struct{}
	estErr   error
	estStart chan struct{}
	seen     []CloudIdentity
	seenOK   []bool
	forceErr func(call int) error
}

func newGateAPI(f *fakeCloudAPI) *gateAPI {
	return &gateAPI{fakeCloudAPI: f, started: make(chan struct{}, 16), estStart: make(chan struct{}, 16)}
}

func (g *gateAPI) Models(ctx context.Context) ([]cloud.Model, error) {
	call := int(g.n.Add(1))
	id, ok := CloudIdentityFrom(ctx)
	g.mu.Lock()
	g.seen, g.seenOK = append(g.seen, id), append(g.seenOK, ok)
	gateCall, gate, gerr, force := g.gateCall, g.gate, g.gateErr, g.forceErr
	g.mu.Unlock()
	g.started <- struct{}{}
	if force != nil {
		if err := force(call); err != nil {
			return nil, err
		}
	}
	if gateCall == call && gate != nil {
		<-gate
		if gerr != nil {
			return nil, gerr
		}
	}
	return g.fakeCloudAPI.Models(ctx)
}

func (g *gateAPI) Estimate(ctx context.Context, req cloud.EstimateRequest) (*cloud.Estimate, error) {
	g.estStart <- struct{}{}
	if g.estGate != nil {
		<-g.estGate
	}
	if g.estErr != nil {
		return nil, g.estErr
	}
	return g.fakeCloudAPI.Estimate(ctx, req)
}

func envWith(api *gateAPI) *catalogEnv {
	e := newCatalogEnv(ModeCloud)
	api.fakeCloudAPI = e.api
	e.cat = NewModelCatalog(e.local, liveMode{mode: ModeCloud, api: e.api}, api)
	e.cat.now = func() time.Time { return e.now }
	return e
}

func switchTo(e *catalogEnv, user string) {
	e.api.set(func(f *fakeCloudAPI) { f.user, f.signedIn = user, true })
}

// 一、预估返回 TOKEN_ 错误：同一账号重新登录后不能再拿到撤销前缓存的目录。
func TestCatalogEstimateAuthErrorDropsCachedCatalogForThatIdentity(t *testing.T) {
	e := newCatalogEnv(ModeCloud)
	if _, err := e.cat.Snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.api.set(func(f *fakeCloudAPI) { f.estErr = errRevoked })
	if _, err := e.cat.Estimate(context.Background(), "fake-image", nil); !cloud.IsAuthError(err) {
		t.Fatalf("应原样返回 TOKEN_ 错误: %v", err)
	}
	// 同一账号重新登录：身份没变，缓存键也没变。
	e.api.set(func(f *fakeCloudAPI) { f.estErr = nil })
	if _, err := e.cat.Snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := e.api.calls(); n != 2 {
		t.Fatalf("TOKEN_ 错误之后必须重新取目录，云端目录调用 %d 次（想要 2）", n)
	}
}

// 二、账号 A 迟到的鉴权错误不能清掉刚缓存的账号 B 的目录。
func TestCatalogLateAuthErrorOfOldIdentityKeepsNewIdentitysCache(t *testing.T) {
	api := newGateAPI(nil)
	api.gateCall, api.gate, api.gateErr = 1, make(chan struct{}), errRevoked
	e := envWith(api)
	e.api.set(func(f *fakeCloudAPI) { f.user = "A" })

	done := make(chan error, 1)
	go func() { _, err := e.cat.Snapshot(context.Background()); done <- err }()
	<-api.started

	switchTo(e, "B")
	snap, err := e.cat.Snapshot(context.Background())
	if err != nil || ids(snap.Models) != "fake-image,fake-chat" {
		t.Fatalf("B 的目录应取到: %+v %v", snap, err)
	}
	close(api.gate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// B 断网：只有缓存还在，才会给出上次的列表。
	e.api.set(func(f *fakeCloudAPI) { f.err = errors.New("offline") })
	e.now = e.now.Add(CatalogTTL + time.Minute)
	snap, _ = e.cat.Snapshot(context.Background())
	if ids(snap.Models) != "fake-image,fake-chat" || !snap.Stale {
		t.Fatalf("A 迟到的鉴权错误把 B 的目录清掉了: %+v", snap)
	}
}

// 预估那一路同理：A 的预估迟到地被拒，不清 B 的目录。
func TestCatalogLateEstimateAuthErrorOfOldIdentityKeepsNewIdentitysCache(t *testing.T) {
	api := newGateAPI(nil)
	api.estGate, api.estErr = make(chan struct{}), errRevoked
	e := envWith(api)
	e.api.set(func(f *fakeCloudAPI) { f.user = "A" })

	done := make(chan error, 1)
	go func() { _, err := e.cat.Estimate(context.Background(), "fake-image", nil); done <- err }()
	<-api.estStart

	switchTo(e, "B")
	if _, err := e.cat.Snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	close(api.estGate)
	if err := <-done; !cloud.IsAuthError(err) {
		t.Fatalf("%v", err)
	}
	before := e.api.calls()
	if _, err := e.cat.Snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if e.api.calls() != before {
		t.Fatalf("B 的缓存应还在，不该重新取目录")
	}
}

// 三、请求带着发出时的身份快照；云端侧发现账号已换（ErrCloudIdentityChanged）时这次结果不缓存，也不清别人的缓存。
func TestCatalogRequestCarriesIdentitySnapshotAndIdentityChangeIsNotCached(t *testing.T) {
	api := newGateAPI(nil)
	e := envWith(api)
	api.forceErr = func(call int) error {
		if call == 1 {
			return ErrCloudIdentityChanged
		}
		return nil
	}
	snap, _ := e.cat.Snapshot(context.Background())
	if len(snap.Models) != 0 || snap.Notice == "" {
		t.Fatalf("账号变了这次不该有列表: %+v", snap)
	}
	snap, _ = e.cat.Snapshot(context.Background())
	if ids(snap.Models) != "fake-image,fake-chat" {
		t.Fatalf("账号变化不该进入退避，下一次应直接重取: %+v", snap)
	}
	if len(api.seen) != 2 || !api.seenOK[0] || api.seen[0] != (CloudIdentity{UserID: "1001", Origin: "http://cloud.test"}) {
		t.Fatalf("请求没带身份快照: %+v %v", api.seen, api.seenOK)
	}
}

// 四、云端挂了且还没有缓存：失败进入退避，退避期内不再打云端；过了再试。
func TestCatalogFirstFetchFailureBacksOff(t *testing.T) {
	e := newCatalogEnv(ModeCloud)
	e.api.set(func(f *fakeCloudAPI) { f.err = errors.New("down") })
	for i := 0; i < 3; i++ {
		snap, err := e.cat.Snapshot(context.Background())
		if err != nil || len(snap.Models) != 0 || snap.Notice == "" || snap.Stale {
			t.Fatalf("%+v %v", snap, err)
		}
	}
	if n := e.api.calls(); n != 1 {
		t.Fatalf("退避期内不该每次都打云端，调用 %d 次", n)
	}
	e.now = e.now.Add(catalogRetryAfter + time.Second)
	e.api.set(func(f *fakeCloudAPI) { f.err = nil })
	snap, _ := e.cat.Snapshot(context.Background())
	if ids(snap.Models) != "fake-image,fake-chat" || e.api.calls() != 2 {
		t.Fatalf("退避过后应重试: %+v calls=%d", snap, e.api.calls())
	}
}

// 五、并发的首次请求合并成一次云端调用。
func TestCatalogConcurrentFirstFetchIsCoalesced(t *testing.T) {
	api := newGateAPI(nil)
	api.gateCall, api.gate = 1, make(chan struct{})
	e := envWith(api)
	var wg sync.WaitGroup
	results := make([]CatalogSnapshot, 6)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], _ = e.cat.Snapshot(context.Background())
		}(i)
	}
	<-api.started
	time.Sleep(50 * time.Millisecond) // 让其余请求都走到等待点
	close(api.gate)
	wg.Wait()
	if n := e.api.calls(); n != 1 {
		t.Fatalf("并发首取应合并成一次，云端被调用 %d 次", n)
	}
	for i, r := range results {
		if ids(r.Models) != "fake-image,fake-chat" {
			t.Fatalf("第 %d 个调用方没拿到列表: %+v", i, r)
		}
	}
}

// 六、云端返回的条数和 uiSchema 大小有上限。
func TestCloudModelsConversionHasSizeCaps(t *testing.T) {
	in := make([]cloud.Model, 0, 700)
	for i := 0; i < 700; i++ {
		in = append(in, cloud.Model{ModelID: fmt.Sprintf("m-%d", i), Type: "image"})
	}
	if got := len(cloudModelsToConfigs(in)); got != maxCloudModels {
		t.Fatalf("条数应被限到 %d, got %d", maxCloudModels, got)
	}

	var b strings.Builder
	b.WriteString(`{"ratio":{"label":"比例","options":[`)
	for i := 0; i < 20000; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"value":"v%d","label":"选项%d"}`, i, i)
	}
	b.WriteString(`]}}`)
	huge := cloud.Model{ModelID: "huge", Type: "image", UISchema: json.RawMessage(b.String())}
	small := cloud.Model{ModelID: "small", Type: "image", UISchema: json.RawMessage(fakeImageUISchema)}
	out := cloudModelsToConfigs([]cloud.Model{huge, small})
	if len(out) != 2 || len(out[0].UISchema) != 0 || len(out[1].UISchema) == 0 {
		t.Fatalf("过大的 uiSchema 应丢弃，正常的保留: %d %d", len(out[0].UISchema), len(out[1].UISchema))
	}
}

// 七、自填模式按 model_id 取模型只读本地一行，不为了拿模式去列出整张表。
func TestCatalogGetByModelIDInCustomModeDoesNotListAllModels(t *testing.T) {
	e := newCatalogEnv(ModeCustom)
	if m, err := e.cat.GetByModelID("local-img"); err != nil || m.ModelID != "local-img" {
		t.Fatalf("%v %v", m, err)
	}
	if e.local.calls != 0 {
		t.Fatalf("不该调用 List，调用了 %d 次", e.local.calls)
	}
}

// ---- 模式只推断一次并落成显式值 ----

type pinSettings struct {
	mu     sync.Mutex
	m      map[string]string
	gets   int
	pinErr error
	onPin  func() // 落库之前插入一次并发写入
}

func (p *pinSettings) Get(k string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gets++
	return p.m[k], nil
}
func (p *pinSettings) set(k, v string) { p.mu.Lock(); p.m[k] = v; p.mu.Unlock() }
func (p *pinSettings) PinUpstreamModeIfUnset(mode UpstreamMode) error {
	if p.onPin != nil {
		p.onPin()
	}
	if p.pinErr != nil {
		return p.pinErr
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := ParseUpstreamMode(p.m[SettingUpstreamMode]); !ok {
		p.m[SettingUpstreamMode] = string(mode)
	}
	return nil
}

type pinSession struct {
	configured bool
	user       string
}

func (f pinSession) Configured() bool { return f.configured }
func (f pinSession) Identity() (string, string, bool) {
	return f.user, "http://cloud.test", f.user != ""
}

func TestModeSourcePinsInferredModeSoLaterWritesCannotFlipIt(t *testing.T) {
	// 升级用户：只有某个模型配了独立上游，全局 Key 为空。
	own := true
	ps := &pinSettings{m: map[string]string{}}
	src := NewModeSource(ps, func() (bool, error) { return own, nil }, pinSession{configured: true, user: "1001"})
	st, err := src.UpstreamMode()
	if err != nil || st.Mode != ModeCustom {
		t.Fatalf("%+v %v", st, err)
	}
	if ps.m[SettingUpstreamMode] != "custom" {
		t.Fatalf("推断结果应立即落成显式值, settings=%v", ps.m)
	}
	// 用户把最后一个独立上游清了：不能再被推断成 cloud。
	own = false
	st, err = src.UpstreamMode()
	if err != nil || st.Mode != ModeCustom || !st.Explicit {
		t.Fatalf("清掉独立上游后模式被改了: %+v %v", st, err)
	}
}

func TestModeSourcePinsCloudForFreshDataDir(t *testing.T) {
	ps := &pinSettings{m: map[string]string{}}
	src := NewModeSource(ps, func() (bool, error) { return false, nil }, pinSession{configured: true, user: "1001"})
	st, err := src.UpstreamMode()
	if err != nil || st.Mode != ModeCloud || ps.m[SettingUpstreamMode] != "cloud" {
		t.Fatalf("%+v %v %v", st, err, ps.m)
	}
	// 之后用户填了 Key 又清掉：仍然是 cloud（显式的），不会因为别的写入改变。
	ps.set(SettingUpstreamAPIKey, "sk-x")
	ps.set(SettingUpstreamAPIKey, "")
	if st, _ = src.UpstreamMode(); st.Mode != ModeCloud {
		t.Fatalf("%+v", st)
	}
}

// 没配云端：模式只可能是 custom，不推断、不落库、不探测 Key 和独立上游（不为每次解析多一个 COUNT 查询）。
func TestModeSourceWithoutCloudDoesNoProbing(t *testing.T) {
	ps := &pinSettings{m: map[string]string{}}
	probes := 0
	src := NewModeSource(ps, func() (bool, error) { probes++; return false, nil }, pinSession{configured: false})
	for i := 0; i < 3; i++ {
		st, err := src.UpstreamMode()
		if err != nil || st.Mode != ModeCustom {
			t.Fatalf("%+v %v", st, err)
		}
	}
	if probes != 0 || ps.m[SettingUpstreamMode] != "" {
		t.Fatalf("probes=%d settings=%v", probes, ps.m)
	}
	if ps.gets > 3 {
		t.Fatalf("每次只该读一个键, gets=%d", ps.gets)
	}
}

// 显式值落库后每次读取只是一次键读取，不再探测 Key 和独立上游。
func TestModeSourceExplicitModeIsASingleKeyRead(t *testing.T) {
	ps := &pinSettings{m: map[string]string{SettingUpstreamMode: "custom"}}
	probes := 0
	src := NewModeSource(ps, func() (bool, error) { probes++; return true, nil }, pinSession{configured: true, user: "1"})
	for i := 0; i < 5; i++ {
		if _, err := src.UpstreamMode(); err != nil {
			t.Fatal(err)
		}
	}
	if probes != 0 || ps.gets != 5 {
		t.Fatalf("probes=%d gets=%d", probes, ps.gets)
	}
}

// 落库失败：不能落到 cloud，也不能悄悄放行，返回错误。
func TestModeSourcePinFailureIsAnErrorNeverCloud(t *testing.T) {
	ps := &pinSettings{m: map[string]string{}, pinErr: errors.New("disk full")}
	src := NewModeSource(ps, func() (bool, error) { return false, nil }, pinSession{configured: true, user: "1001"})
	st, err := src.UpstreamMode()
	if err == nil || st.Mode == ModeCloud {
		t.Fatalf("落库失败应返回错误且不是 cloud: %+v %v", st, err)
	}
}

// 推断到落库之间用户刚好显式选了模式：以用户的为准。
func TestModeSourceUserChoiceWinsOverConcurrentPin(t *testing.T) {
	ps := &pinSettings{m: map[string]string{}}
	ps.onPin = func() { ps.set(SettingUpstreamMode, "custom") }
	src := NewModeSource(ps, func() (bool, error) { return false, nil }, pinSession{configured: true, user: "1001"})
	st, err := src.UpstreamMode()
	if err != nil || st.Mode != ModeCustom || !st.Explicit {
		t.Fatalf("%+v %v", st, err)
	}
}

// ---- 14：CustomUpstream 的 API Key 不能被格式化出来 ----

func TestCustomUpstreamNeverPrintsAPIKey(t *testing.T) {
	const key = "sk-live-VERY-SECRET-1234567890"
	tgt := CustomUpstream{BaseURL: "https://gw.example", APIKey: key}
	var asTarget UpstreamTarget = tgt
	wrapper := struct {
		T UpstreamTarget
		P *CustomUpstream
	}{tgt, &tgt}
	for name, s := range map[string]string{
		"%v": fmt.Sprintf("%v", tgt), "%+v": fmt.Sprintf("%+v", tgt), "%#v": fmt.Sprintf("%#v", tgt), "%s": fmt.Sprintf("%s", tgt),
		"指针 %+v": fmt.Sprintf("%+v", &tgt), "接口 %v": fmt.Sprintf("%v", asTarget), "嵌套 %+v": fmt.Sprintf("%+v", wrapper),
		"嵌套 %#v": fmt.Sprintf("%#v", wrapper), "Sprint": fmt.Sprint(tgt),
	} {
		if strings.Contains(s, key) || strings.Contains(s, "SECRET") {
			t.Errorf("%s 打印出了 API Key: %s", name, s)
		}
	}
	if !strings.Contains(fmt.Sprintf("%+v", tgt), "https://gw.example") {
		t.Errorf("地址应保留以便排错: %+v", tgt)
	}
}
