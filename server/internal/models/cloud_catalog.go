package models

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"sync"
	"time"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
)

const (
	// CatalogTTL 是云端模型列表的缓存时长。
	CatalogTTL = 5 * time.Minute
	// catalogRetryAfter：云端取失败后，这段时间内直接给上次的列表，不再重复请求。
	catalogRetryAfter = 15 * time.Second
	// catalogFetchTimeout：一次取云端模型列表的时限。
	catalogFetchTimeout = 8 * time.Second
	// estimateTimeout：一次估价的时限。
	estimateTimeout = 8 * time.Second
	// maxCloudModels 是接受云端模型条数的上限；maxCloudUISchemaBytes 是单个模型 uiSchema 的字节上限，超了丢弃该模型的 uiSchema。
	maxCloudModels        = 500
	maxCloudUISchemaBytes = 64 << 10
)

// 给用户看的原因。不含云端错误原文，也不含令牌。
const (
	noticeSignIn      = "请先登录云端账号，登录后可使用云端模型"
	noticeTokenGone   = "云端登录已失效，请重新登录"
	noticeStale       = "云端暂时连不上，显示的是上次获取的模型列表，可能已过期"
	noticeUnavailable = "暂时连不上云端，没有可用的模型列表"
)

// ErrCloudNotSignedIn：云端模式下还没登录。
var ErrCloudNotSignedIn = errors.New("请先登录云端账号")

var (
	// ErrEstimateModelRequired：云端估价没有指定模型。
	ErrEstimateModelRequired = errors.New("估价需要指定模型")
	// ErrEstimateBatchTooLarge：一次批量估价的条数超过上限。
	ErrEstimateBatchTooLarge = errors.New("批量估价一次最多 50 项")
)

const maxEstimateBatch = 50

// EstimateItem 是批量估价的一项。
type EstimateItem struct {
	ModelID string
	Inputs  map[string]any
}

// LocalModels 是模型目录对本地模型表的最小依赖，*SQLiteRepository 满足它。
type LocalModels interface {
	List(onlyVisible bool) ([]ModelConfig, error)
	GetByModelID(modelID string) (*ModelConfig, error)
}

// CloudAPI 是模型目录对云端的最小依赖。调用方负责在云端报 TOKEN_ 错误时让账号回到未登录
// （sidecar 里由账号服务的适配器做），目录自己只负责不再给出那个账号的缓存。
type CloudAPI interface {
	Models(ctx context.Context) ([]cloud.Model, error)
	Estimate(ctx context.Context, req cloud.EstimateRequest) (*cloud.Estimate, error)
}

// CatalogSnapshot 是模型目录此刻的内容，连同前端要展示的状态。
type CatalogSnapshot struct {
	Mode   UpstreamMode
	Models []ModelConfig
	// SignedIn 只在 cloud 模式下有意义：是否已登录云端。
	SignedIn bool
	// Stale 为 true 表示云端暂时取不到，Models 是上次取到的列表，可能已过期。
	Stale bool
	// Notice 是给用户看的原因：列表为空或已过期时说明为什么。没有则为空。
	Notice string
	// CloudMissing 表示库里存着 cloud 但没有配置云端，已按 custom 处理。
	CloudMissing bool
}

// ModelCatalog 按当前上游模式给出模型列表：custom 是本地模型表，cloud 是云端的模型列表（缓存 5 分钟）。
// 它也满足各处对"模型列表"的窄接口（List、GetByModelID），所以网页的 /models 和 miaoju 的 /cli/models 自然一致。
//
// 云端请求都绑定发起时的身份快照（CloudIdentity，随 ctx 交给 CloudAPI）：缓存按它的键存取，
// TOKEN_ 错误只清这个身份的缓存，迟到的旧身份结果和错误碰不到新身份的缓存。
type ModelCatalog struct {
	local LocalModels
	mode  ModeSource
	cloud CloudAPI
	now   func() time.Time
	ttl   time.Duration

	mu      sync.Mutex
	entry   *catalogEntry // 只留一份：换账号、换云端、退出登录都会丢掉旧的
	epoch   uint64        // 每次丢弃缓存加一：发请求之前的 epoch 变了，说明结果可能已作废，不写缓存
	flights map[string]*catalogFlight
}

type catalogEntry struct {
	key       string
	models    []ModelConfig
	hasList   bool      // 成功取到过列表；false 表示只有一次失败记录（用于退避）
	fetchedAt time.Time // 最近一次成功的时间
	failedAt  time.Time // 最近一次取失败的时间；零值表示最近一次成功
}

// catalogFlight 合并同一个身份的并发取目录：只有一个请求真的打云端，其余等它的结果。
type catalogFlight struct {
	done chan struct{}
	snap CatalogSnapshot
}

// NewModelCatalog 造一个模型目录。cloud 可以为 nil（没接云端时 cloud 模式不会出现）。
func NewModelCatalog(local LocalModels, mode ModeSource, cloud CloudAPI) *ModelCatalog {
	return &ModelCatalog{local: local, mode: mode, cloud: cloud, now: time.Now, ttl: CatalogTTL, flights: map[string]*catalogFlight{}}
}

// Snapshot 返回当前模式下的模型列表和状态。err 只表示读模式或本地模型表失败；云端取不到不是错误，体现在 Stale 和 Notice 里。
func (c *ModelCatalog) Snapshot(ctx context.Context) (CatalogSnapshot, error) {
	st, err := c.mode.UpstreamMode()
	if err != nil {
		return CatalogSnapshot{}, err
	}
	return c.snapshotFor(ctx, st)
}

func (c *ModelCatalog) snapshotFor(ctx context.Context, st ModeState) (CatalogSnapshot, error) {
	if st.Mode != ModeCloud {
		list, err := c.local.List(true)
		if err != nil {
			return CatalogSnapshot{}, err
		}
		return CatalogSnapshot{Mode: ModeCustom, Models: list, CloudMissing: st.CloudMissing}, nil
	}
	base := CatalogSnapshot{Mode: ModeCloud, SignedIn: st.CloudSignedIn}
	if !st.CloudSignedIn || c.cloud == nil {
		c.mu.Lock()
		c.dropLocked("")
		c.mu.Unlock()
		base.SignedIn = false
		base.Notice = noticeSignIn
		return base, nil
	}
	id := CloudIdentity{UserID: st.CloudUserID, Origin: st.CloudOrigin, Epoch: st.CloudEpoch}
	key := id.key()

	c.mu.Lock()
	if c.entry != nil && c.entry.key != key {
		c.dropLocked("")
	}
	if snap, ok := c.cachedLocked(base); ok {
		c.mu.Unlock()
		return snap, nil
	}
	if f := c.flights[key]; f != nil {
		c.mu.Unlock()
		select {
		case <-f.done:
			return cloneSnapshot(f.snap), nil
		case <-ctx.Done():
			return CatalogSnapshot{}, ctx.Err()
		}
	}
	f := &catalogFlight{done: make(chan struct{})}
	c.flights[key] = f
	epoch := c.epoch
	c.mu.Unlock()

	// 取云端目录的请求不跟着某一个调用方的取消走：它的结果要给所有在等的调用方。
	fctx, cancel := context.WithTimeout(WithCloudIdentity(context.WithoutCancel(ctx), id), catalogFetchTimeout)
	list, ferr := c.cloud.Models(fctx)
	cancel()

	c.mu.Lock()
	snap := c.finishFetchLocked(base, key, epoch, list, ferr)
	f.snap = snap
	delete(c.flights, key)
	c.mu.Unlock()
	close(f.done)
	return cloneSnapshot(snap), nil
}

// cachedLocked：缓存能直接回答时给出快照。新鲜的列表直接给；刚失败过（退避期内）的给上次的列表带过期标记，
// 从没取到过列表的给「暂时连不上」，都不再打云端。
func (c *ModelCatalog) cachedLocked(base CatalogSnapshot) (CatalogSnapshot, bool) {
	e := c.entry
	if e == nil {
		return base, false
	}
	now := c.now()
	switch {
	case e.failedAt.IsZero() && e.hasList && now.Sub(e.fetchedAt) < c.ttl:
		base.Models = cloneModels(e.models)
		return base, true
	case !e.failedAt.IsZero() && now.Sub(e.failedAt) < catalogRetryAfter:
		if e.hasList {
			base.Models, base.Stale, base.Notice = cloneModels(e.models), true, noticeStale
		} else {
			base.Notice = noticeUnavailable
		}
		return base, true
	}
	return base, false
}

// finishFetchLocked 把一次云端取目录的结果记进缓存并给出快照。epoch 是发请求之前读的：
// 期间缓存被丢过（退出、换号、TOKEN_ 错误），这次的成功或失败就不写缓存了。
func (c *ModelCatalog) finishFetchLocked(base CatalogSnapshot, key string, epoch uint64, list []cloud.Model, ferr error) CatalogSnapshot {
	now := c.now()
	fresh := c.epoch == epoch
	switch {
	case ferr == nil:
		models := cloudModelsToConfigs(list)
		if fresh {
			c.entry = &catalogEntry{key: key, models: models, hasList: true, fetchedAt: now}
		}
		base.Models = cloneModels(models)
	case cloud.IsAuthError(ferr):
		// 只清发请求时那个身份的缓存：账号 A 迟到的鉴权错误不能清掉刚缓存的账号 B 的目录。
		c.dropLocked(key)
		base.SignedIn = false
		base.Notice = noticeTokenGone
	case errors.Is(ferr, ErrCloudIdentityChanged):
		// 请求没发出去（账号换了）：不缓存、不退避，下一次按新身份再取。
		base.Notice = noticeUnavailable
	default:
		if fresh {
			if c.entry == nil || c.entry.key != key {
				c.entry = &catalogEntry{key: key}
			}
			c.entry.failedAt = now
		}
		if e := c.entry; e != nil && e.key == key && e.hasList {
			base.Models, base.Stale, base.Notice = cloneModels(e.models), true, noticeStale
		} else {
			base.Notice = noticeUnavailable
		}
	}
	return base
}

// dropLocked 丢掉缓存并让在途请求的结果作废。key 非空时只丢这个身份的（别的身份的缓存不动）。
func (c *ModelCatalog) dropLocked(key string) {
	if c.entry == nil {
		return
	}
	if key != "" && c.entry.key != key {
		return
	}
	c.entry = nil
	c.epoch++
}

func cloneSnapshot(s CatalogSnapshot) CatalogSnapshot {
	s.Models = cloneModels(s.Models)
	return s
}

// SubmitGate 是目录这一侧的提交闸（CheckSubmitGate 的转发），让只拿到模型目录的入口（CLI 运行）也能在查模型之前先过闸。
func (c *ModelCatalog) SubmitGate() error { return CheckSubmitGate(c.mode) }

// List 满足 runtimeModelLister 和 CLI 的模型接口：当前模式下的模型列表。云端模式下的状态说明看 Snapshot。
func (c *ModelCatalog) List(onlyVisible bool) ([]ModelConfig, error) {
	snap, err := c.Snapshot(context.Background())
	if err != nil {
		return nil, err
	}
	return snap.Models, nil
}

// GetByModelID 在当前模式的列表里按 model_id 找；找不到返回 ErrNotFound。
// 自填模式只读本地那一行，不为了知道模式去列出整张表。
func (c *ModelCatalog) GetByModelID(modelID string) (*ModelConfig, error) {
	st, err := c.mode.UpstreamMode()
	if err != nil {
		return nil, err
	}
	if st.Mode != ModeCloud {
		return c.local.GetByModelID(modelID)
	}
	snap, err := c.snapshotFor(context.Background(), st)
	if err != nil {
		return nil, err
	}
	for i := range snap.Models {
		if snap.Models[i].ModelID == modelID {
			return &snap.Models[i], nil
		}
	}
	return nil, ErrNotFound
}

// Estimate 估算一次生成要冻结的积分。custom 模式恒为 0（自填网关不经云端计费，不发请求）；
// cloud 模式转给云端，返回云端给的积分数。云端的错误原样返回，由调用方分类；TOKEN_ 错误同时丢掉该身份的目录缓存。
func (c *ModelCatalog) Estimate(ctx context.Context, modelID string, inputs map[string]any) (int64, error) {
	st, err := c.mode.UpstreamMode()
	if err != nil {
		return 0, err
	}
	if st.Mode != ModeCloud {
		return 0, nil
	}
	if !st.CloudSignedIn || c.cloud == nil {
		return 0, ErrCloudNotSignedIn
	}
	if modelID == "" {
		return 0, ErrEstimateModelRequired
	}
	id := CloudIdentity{UserID: st.CloudUserID, Origin: st.CloudOrigin, Epoch: st.CloudEpoch}
	ectx, cancel := context.WithTimeout(WithCloudIdentity(ctx, id), estimateTimeout)
	defer cancel()
	est, err := c.cloud.Estimate(ectx, cloud.EstimateRequest{ModelID: modelID, Inputs: inputs})
	if err != nil {
		if cloud.IsAuthError(err) {
			c.mu.Lock()
			c.dropLocked(id.key())
			c.mu.Unlock()
		}
		return 0, err
	}
	return est.Credits, nil
}

// EstimateBatch 逐项估价，返回与 items 同序的积分数。custom 模式恒为 0 且不限条数；cloud 模式一次最多 50 项，逐项转给云端，
// 任何一项失败整批失败。
func (c *ModelCatalog) EstimateBatch(ctx context.Context, items []EstimateItem) ([]int64, error) {
	out := make([]int64, len(items))
	st, err := c.mode.UpstreamMode()
	if err != nil {
		return nil, err
	}
	if st.Mode != ModeCloud {
		return out, nil
	}
	if len(items) > maxEstimateBatch {
		return nil, ErrEstimateBatchTooLarge
	}
	for i, it := range items {
		if out[i], err = c.Estimate(ctx, it.ModelID, it.Inputs); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func cloneModels(in []ModelConfig) []ModelConfig {
	return append([]ModelConfig{}, in...)
}

// ---- 云端模型 → 前端现有的模型形状 ----
//
// 云端只给 modelId / type / name / priceNote / uiSchema / inputLimits。前端的模型下拉和参数表单读本地 ModelConfig 的形状：
//
//	modelId、type、name      原样（name 为空用 modelId）
//	priceNote                原样（前端不显示，保留给模型中心的只读列表）
//	uiSchema                 逐字段整理后放进 uiSchema：字段顺序不变，形状不对的字段丢掉
//	inputLimits              整理后放进 genControl.inputLimits（只认 image / video / audio）
//	id                       modelId 的哈希，稳定、为正、本次列表内不重复
//	enabled=true hidden=false sortOrder=云端给的顺序
//	basePath=""  requestTemplate={}  imageInputFormat=url  imageRequestMode=json  billingConfig={}
//
// 上游路径、请求模板、地址、密钥一个都不编造：云端模型根本没有这些。
func cloudModelsToConfigs(in []cloud.Model) []ModelConfig {
	out := make([]ModelConfig, 0, len(in))
	seenModel := map[string]bool{}
	seenID := map[int64]bool{}
	for _, cm := range in {
		if len(out) >= maxCloudModels {
			break
		}
		if cm.ModelID == "" || seenModel[cm.ModelID] || !validCloudModelType(cm.Type) {
			continue
		}
		seenModel[cm.ModelID] = true
		id := stableModelID(cm.ModelID)
		for seenID[id] {
			id++
		}
		seenID[id] = true
		name := cm.Name
		if name == "" {
			name = cm.ModelID
		}
		m := ModelConfig{
			ID: id, Type: cm.Type, Name: name, ModelID: cm.ModelID, PriceNote: cm.PriceNote,
			Enabled: true, SortOrder: len(out),
			RequestTemplate:  json.RawMessage(`{}`),
			BillingConfigRaw: json.RawMessage(`{}`),
		}
		if len(cm.UISchema) <= maxCloudUISchemaBytes {
			m.UISchema = sanitizeUISchema(cm.UISchema)
		}
		if limits := sanitizeInputLimits(cm.InputLimits); limits != nil {
			m.GenControlRaw = limits
		}
		normalizeImageProtocolDefaults(&m)
		out = append(out, m)
	}
	return out
}

func validCloudModelType(t string) bool {
	switch t {
	case "text", "image", "video", "audio":
		return true
	}
	return false
}

func stableModelID(modelID string) int64 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(modelID))
	id := int64(h.Sum32() & 0x7fffffff)
	if id == 0 {
		id = 1
	}
	return id
}

type uiOption struct {
	Value any    `json:"value"`
	Label string `json:"label"`
}

type uiField struct {
	Label   string     `json:"label"`
	Options []uiOption `json:"options"`
	Default any        `json:"default,omitempty"`
}

// sanitizeUISchema 把云端的 uiSchema 整理成前端读得动的形状：每个字段是 {label, options[{value,label}], default}，
// value 和 default 只能是字符串或数字。字段顺序按云端给的顺序。整体不是对象或没有一个合法字段时返回 nil。
func sanitizeUISchema(raw json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	var out bytes.Buffer
	out.WriteByte('{')
	n := 0
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil
		}
		key, _ := kt.(string)
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil
		}
		f, ok := parseUIField(key, val)
		if !ok {
			continue
		}
		kb, _ := json.Marshal(key)
		fb, _ := json.Marshal(f)
		if n > 0 {
			out.WriteByte(',')
		}
		out.Write(kb)
		out.WriteByte(':')
		out.Write(fb)
		n++
	}
	if n == 0 {
		return nil
	}
	out.WriteByte('}')
	return out.Bytes()
}

func parseUIField(key string, raw json.RawMessage) (uiField, bool) {
	var in struct {
		Label   *string `json:"label"`
		Options []struct {
			Value any     `json:"value"`
			Label *string `json:"label"`
		} `json:"options"`
		Default any `json:"default"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&in); err != nil || len(in.Options) == 0 {
		return uiField{}, false
	}
	f := uiField{Label: key}
	if in.Label != nil && *in.Label != "" {
		f.Label = *in.Label
	}
	for _, o := range in.Options {
		if !scalarOption(o.Value) {
			return uiField{}, false
		}
		label := fmt.Sprint(o.Value)
		if o.Label != nil && *o.Label != "" {
			label = *o.Label
		}
		f.Options = append(f.Options, uiOption{Value: o.Value, Label: label})
	}
	if scalarOption(in.Default) {
		f.Default = in.Default
	}
	return f, true
}

func scalarOption(v any) bool {
	switch v.(type) {
	case string, json.Number:
		return true
	}
	return false
}

type limitOut struct {
	Min *int `json:"min,omitempty"`
	Max *int `json:"max,omitempty"`
}

// sanitizeInputLimits 把云端的 inputLimits 整理成 genControl 的形状 {"inputLimits":{image|video|audio:{min,max}}}。
// min、max 缺失即不限，max 为 0 即禁止连接。没有一个合法条目时返回 nil。
func sanitizeInputLimits(raw json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var in map[string]json.RawMessage
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil
	}
	limits := map[string]limitOut{}
	for _, kind := range []string{"image", "video", "audio"} {
		v, ok := in[kind]
		if !ok {
			continue
		}
		var l limitOut
		if err := json.Unmarshal(v, &l); err != nil || (l.Min != nil && *l.Min < 0) || (l.Max != nil && *l.Max < 0) {
			continue
		}
		limits[kind] = l
	}
	if len(limits) == 0 {
		return nil
	}
	b, err := json.Marshal(map[string]any{"inputLimits": limits})
	if err != nil {
		return nil
	}
	return b
}
