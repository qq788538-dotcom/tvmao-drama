package models

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
)

// SettingUpstreamMode 是上游模式所在的 settings key。没有值时按 DecideMode 推断一次并立即落库成显式值（见 modeSource.initialize），此后只有用户显式切换才会改它。
const SettingUpstreamMode = "upstream_mode"

// UpstreamMode 是上游模式：生成、对话等调用走云端，还是走用户自填的网关。
type UpstreamMode string

const (
	ModeCloud  UpstreamMode = "cloud"
	ModeCustom UpstreamMode = "custom"
)

// ParseUpstreamMode 解析存下来的模式值（容忍首尾空白）。不是两个合法值之一返回 ok=false。
func ParseUpstreamMode(s string) (UpstreamMode, bool) {
	switch m := UpstreamMode(strings.TrimSpace(s)); m {
	case ModeCloud, ModeCustom:
		return m, true
	}
	return "", false
}

// ModeFacts 是决定上游模式需要的全部事实。
type ModeFacts struct {
	// Stored 是 settings.upstream_mode 的原值；空串表示用户没选过。
	Stored string
	// HasOwnKey：已经填过 API Key（全局的，或任一模型单独配置的上游）。
	HasOwnKey bool
	// CloudConfigured：sidecar 配置了云端地址。
	CloudConfigured bool
}

// ModeDecision 是 DecideMode 的结果。
type ModeDecision struct {
	Mode UpstreamMode
	// Explicit 表示模式来自用户的显式选择（已存下），而不是推断。
	Explicit bool
	// CloudMissing 表示库里存着 cloud，但现在没有配置云端，已按 custom 处理。界面要说明这件事。
	CloudMissing bool
}

// DecideMode 是上游模式的唯一决策点，纯函数。
//
//	存的值        已填 Key   配了云端   模式      说明
//	cloud         任意       是         cloud     显式
//	cloud         任意       否         custom    显式，CloudMissing：云端配置后来被去掉了，不能处于 cloud
//	custom        任意       任意       custom    显式
//	空 / 不认识   是         任意       custom    升级用户保持原样
//	空 / 不认识   否         是         cloud     全新数据目录，配了云端
//	空 / 不认识   否         否         custom    全新数据目录，没配云端
//
// 显式选过就不再推断：用户选了 custom 之后清掉 Key 也不会被改成 cloud。
func DecideMode(f ModeFacts) ModeDecision {
	if m, ok := ParseUpstreamMode(f.Stored); ok {
		if m == ModeCloud && !f.CloudConfigured {
			return ModeDecision{Mode: ModeCustom, Explicit: true, CloudMissing: true}
		}
		return ModeDecision{Mode: m, Explicit: true}
	}
	if !f.HasOwnKey && f.CloudConfigured {
		return ModeDecision{Mode: ModeCloud}
	}
	return ModeDecision{Mode: ModeCustom}
}

// ModeState 是 ModeSource 给出的当前模式和云端会话的事实。
type ModeState struct {
	ModeDecision
	CloudConfigured bool
	// CloudSignedIn 为 true 时 CloudUserID 和 CloudOrigin 才有值。只在 cloud 模式下查。
	CloudSignedIn bool
	CloudUserID   string
	// CloudOrigin 是签发这个会话的云端地址（规范化后），模型目录和指纹按它分键。
	CloudOrigin string
	// CloudEpoch 是登录身份的世代号：登录成功、退出、令牌被拒、过期、云端地址变化都会让它加一。
	// 模型目录的缓存键包含它，世代一变旧缓存自然失效，不靠各条路径各自记得清缓存。会话不提供世代号时恒为 0。
	CloudEpoch uint64
}

// ModeSource 报告当前上游模式。传给 ResolveUpstream 的全局配置如果同时实现了它，ResolveUpstream 就按模式分派；
// 没实现（测试里的假设置、没接入云端的装配）一律是 custom，行为与加上游模式之前完全一致。
type ModeSource interface {
	UpstreamMode() (ModeState, error)
}

// CloudSession 是 ModeSource 对云端账号的最小依赖，account.Service 满足它。
type CloudSession interface {
	Configured() bool
	// Identity 返回已登录会话的云端用户 ID 和云端地址；未登录时 ok 为 false。不含令牌。
	Identity() (userID, origin string, ok bool)
}

// EpochSession 是 CloudSession 的可选能力（account.Service 满足）：同一次加锁里给出身份和身份世代号，
// 二者是一致的快照。会话没有它时世代号恒为 0。
type EpochSession interface {
	IdentityEpoch() (userID, origin string, epoch uint64, ok bool)
}

// NewModeSource 用 settings（读 upstream_mode 和 upstream_api_key）、模型独立上游探测（own，可为 nil）
// 和云端会话（可为 nil，等同没配云端）造一个 ModeSource。每次调用都现读，不缓存。
func NewModeSource(settings UpstreamSettings, own func() (bool, error), cloud CloudSession) ModeSource {
	return modeSource{settings: settings, own: own, cloud: cloud}
}

type modeSource struct {
	settings UpstreamSettings
	own      func() (bool, error)
	cloud    CloudSession
}

func (s modeSource) UpstreamMode() (ModeState, error) {
	stored, err := s.settings.Get(SettingUpstreamMode)
	if err != nil {
		return ModeState{}, err
	}
	facts := ModeFacts{Stored: stored, CloudConfigured: s.cloud != nil && s.cloud.Configured()}
	// 没配云端时模式只可能是 custom：不推断、不落库、不探测 Key（解析上游的热路径上不多一个查询）。
	// 显式选过也不读 Key。只有「没选过且配了云端」才需要推断，推断结果当场落成显式值。
	if _, explicit := ParseUpstreamMode(stored); !explicit && facts.CloudConfigured {
		if facts, err = s.initialize(facts); err != nil {
			return ModeState{}, err
		}
	}
	st := ModeState{ModeDecision: DecideMode(facts), CloudConfigured: facts.CloudConfigured}
	if st.Mode == ModeCloud {
		var uid, origin string
		var epoch uint64
		var ok bool
		if es, has := s.cloud.(EpochSession); has {
			uid, origin, epoch, ok = es.IdentityEpoch()
		} else {
			uid, origin, ok = s.cloud.Identity()
		}
		if ok {
			st.CloudSignedIn, st.CloudUserID, st.CloudOrigin, st.CloudEpoch = true, uid, origin, epoch
		}
	}
	return st, nil
}

// initialize 是模式的一次性初始化：按已填 Key 的事实推断一次，立即写成显式值。此后只有用户显式切换才能改它，
// 清 Key、清模型独立上游、以后新增的任何写入口都不会再把模式推断成 cloud。
// 落库是原子的「没有才写」，以落库后读到的值为准（推断到落库之间用户刚好选了，以用户的为准）。
// 落库失败返回错误，不会落到 cloud。设置仓库不支持落库（测试里的假设置）时只推断、不落库。
func (s modeSource) initialize(facts ModeFacts) (ModeFacts, error) {
	key, err := s.settings.Get(SettingUpstreamAPIKey)
	if err != nil {
		return facts, err
	}
	facts.HasOwnKey = strings.TrimSpace(key) != ""
	if !facts.HasOwnKey && s.own != nil {
		if facts.HasOwnKey, err = s.own(); err != nil {
			return facts, err
		}
	}
	pinner, ok := s.settings.(ModePinner)
	if !ok {
		return facts, nil
	}
	if err := pinner.PinUpstreamModeIfUnset(DecideMode(facts).Mode); err != nil {
		return facts, err
	}
	if facts.Stored, err = s.settings.Get(SettingUpstreamMode); err != nil {
		return facts, err
	}
	return facts, nil
}

// ErrCloudModeUnsupported 是云端模式下尚未接入云端的调用点返回的错误：不发任何网络请求。
// 文案会写进任务的 error 列、显示在画布节点上，必须是用户能照着做的中文。
var ErrCloudModeUnsupported = errors.New("当前是云端模式，这项功能暂不支持云端，云端生成即将上线。要现在使用，请在「设置 → 模型中心 → 高级」里切换为自填网关")

// UpstreamTarget 是 ResolveUpstream 的结果，带标签，只有 CustomUpstream 和 CloudUpstream 两种。
// 每个调用点都要用 type switch 显式处理两种情况。
type UpstreamTarget interface {
	// Fingerprint 标识"哪个上游账号"，落库的任务据此判断重启后上游有没有变。
	// cloudOrigin 是当前云端地址（规范化后），custom 目标忽略它。
	Fingerprint(cloudOrigin string) string
	upstreamTarget()
}

// CustomUpstream 是用户自填的网关：和加上游模式之前 ResolveUpstream 返回的两个字符串一样。
type CustomUpstream struct {
	BaseURL string
	APIKey  string
}

// CloudUpstream 表示走云端。没有地址、密钥、模板：这些永远在云端那一侧。
// UserID 是云端用户 ID（不透明字符串），未登录时为空。
type CloudUpstream struct {
	UserID string
}

// String 和 GoString 把 API Key 遮住：%v、%+v、%#v 打印（日志、错误、测试失败信息）都不会带出明文。
func (t CustomUpstream) String() string {
	return "CustomUpstream{BaseURL:" + t.BaseURL + " APIKey:" + redactedKey(t.APIKey) + "}"
}

func (t CustomUpstream) GoString() string {
	return "models.CustomUpstream{BaseURL:" + strconv.Quote(t.BaseURL) + ", APIKey:" + strconv.Quote(redactedKey(t.APIKey)) + "}"
}

func redactedKey(k string) string {
	if k == "" {
		return "<empty>"
	}
	return "<redacted>"
}

func (CustomUpstream) upstreamTarget() {}
func (CloudUpstream) upstreamTarget()  {}

// Fingerprint 就是 UpstreamFingerprint(BaseURL, APIKey)，算法和输出与加上游模式之前逐字节相同。
func (t CustomUpstream) Fingerprint(string) string { return UpstreamFingerprint(t.BaseURL, t.APIKey) }

// Fingerprint 按云端地址和云端用户 ID 算，不含令牌：令牌续期、重新登录后指纹不变，换账号或换云端才变。
// 用户 ID 只以哈希形式出现。前缀 "cloud:" 与 custom 指纹（以地址开头）不会相撞。
func (t CloudUpstream) Fingerprint(cloudOrigin string) string {
	sum := sha256.Sum256([]byte(t.UserID))
	return "cloud:" + strings.TrimRight(strings.TrimSpace(cloudOrigin), "/") + "#" + hex.EncodeToString(sum[:])[:16]
}
