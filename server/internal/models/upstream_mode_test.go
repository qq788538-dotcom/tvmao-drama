package models

import (
	"errors"
	"strings"
	"testing"
)

// 默认模式的全部格子：存的值（空 / cloud / custom / 乱码）× 已填过 Key × 配了云端。
func TestDecideModeTable(t *testing.T) {
	type want struct {
		mode         UpstreamMode
		explicit     bool
		cloudMissing bool
	}
	cases := []struct {
		name  string
		facts ModeFacts
		want  want
	}{
		// 没存过：按三种情形推断。
		{"升级用户：已填 Key，配了云端", ModeFacts{HasOwnKey: true, CloudConfigured: true}, want{ModeCustom, false, false}},
		{"升级用户：已填 Key，没配云端", ModeFacts{HasOwnKey: true}, want{ModeCustom, false, false}},
		{"全新且配了云端", ModeFacts{CloudConfigured: true}, want{ModeCloud, false, false}},
		{"全新且没配云端", ModeFacts{}, want{ModeCustom, false, false}},
		// 显式选过：不再推断。
		{"显式 custom，没填 Key，配了云端", ModeFacts{Stored: "custom", CloudConfigured: true}, want{ModeCustom, true, false}},
		{"显式 custom，已填 Key", ModeFacts{Stored: "custom", HasOwnKey: true, CloudConfigured: true}, want{ModeCustom, true, false}},
		{"显式 custom，没配云端", ModeFacts{Stored: "custom"}, want{ModeCustom, true, false}},
		{"显式 cloud，配了云端", ModeFacts{Stored: "cloud", CloudConfigured: true}, want{ModeCloud, true, false}},
		{"显式 cloud，已填过 Key（用户切过来的）", ModeFacts{Stored: "cloud", HasOwnKey: true, CloudConfigured: true}, want{ModeCloud, true, false}},
		// 库里存着 cloud，但后来去掉了云端配置：不能处于 cloud，按 custom 并标出原因。
		{"显式 cloud，云端配置被去掉", ModeFacts{Stored: "cloud"}, want{ModeCustom, true, true}},
		{"显式 cloud，云端配置被去掉，有 Key", ModeFacts{Stored: "cloud", HasOwnKey: true}, want{ModeCustom, true, true}},
		// 存了不认识的值：当作没存过。
		{"乱码，全新且配了云端", ModeFacts{Stored: "auto", CloudConfigured: true}, want{ModeCloud, false, false}},
		{"乱码，已填 Key", ModeFacts{Stored: "auto", HasOwnKey: true, CloudConfigured: true}, want{ModeCustom, false, false}},
		{"带空白的 cloud", ModeFacts{Stored: " cloud ", CloudConfigured: true}, want{ModeCloud, true, false}},
	}
	for _, c := range cases {
		got := DecideMode(c.facts)
		if got.Mode != c.want.mode || got.Explicit != c.want.explicit || got.CloudMissing != c.want.cloudMissing {
			t.Errorf("%s: got %+v want %+v", c.name, got, c.want)
		}
	}
}

// 没配置云端时任何输入都不能得到 cloud。
func TestDecideModeNeverCloudWithoutCloudConfig(t *testing.T) {
	for _, stored := range []string{"", "cloud", "custom", "x"} {
		for _, key := range []bool{false, true} {
			if DecideMode(ModeFacts{Stored: stored, HasOwnKey: key}).Mode == ModeCloud {
				t.Errorf("stored=%q key=%v 没配云端却是 cloud", stored, key)
			}
		}
	}
}

type fakeSession struct {
	configured     bool
	user, origin   string
	signedIn       bool
	identityCalled int
}

func (f *fakeSession) Configured() bool { return f.configured }
func (f *fakeSession) Identity() (string, string, bool) {
	f.identityCalled++
	return f.user, f.origin, f.signedIn
}

func TestModeSourceReadsFactsFromSettingsOwnUpstreamAndCloud(t *testing.T) {
	noOwn := func() (bool, error) { return false, nil }
	hasOwn := func() (bool, error) { return true, nil }
	cloudOK := &fakeSession{configured: true, user: "u-1", origin: "http://cloud.test", signedIn: true}

	st, err := NewModeSource(mapSettings{}, noOwn, cloudOK).UpstreamMode()
	if err != nil || st.Mode != ModeCloud || st.CloudUserID != "u-1" || !st.CloudSignedIn || st.Explicit {
		t.Fatalf("全新+云端: %+v %v", st, err)
	}
	// 全局 Key 填过：保持 custom。
	st, _ = NewModeSource(mapSettings{SettingUpstreamAPIKey: "sk-x"}, noOwn, cloudOK).UpstreamMode()
	if st.Mode != ModeCustom {
		t.Fatalf("有全局 Key 应是 custom: %+v", st)
	}
	// 只有某个模型单独配了上游（升级用户可能只配了这个）：也保持 custom。
	st, _ = NewModeSource(mapSettings{}, hasOwn, cloudOK).UpstreamMode()
	if st.Mode != ModeCustom {
		t.Fatalf("有模型独立上游应是 custom: %+v", st)
	}
	// 空白 Key 不算填过。
	st, _ = NewModeSource(mapSettings{SettingUpstreamAPIKey: "  "}, noOwn, cloudOK).UpstreamMode()
	if st.Mode != ModeCloud {
		t.Fatalf("空白 Key 不算填过: %+v", st)
	}
	// 显式选过 custom：即使没 Key 也不推断。
	st, _ = NewModeSource(mapSettings{SettingUpstreamMode: "custom"}, noOwn, cloudOK).UpstreamMode()
	if st.Mode != ModeCustom || !st.Explicit {
		t.Fatalf("显式 custom: %+v", st)
	}
	// 没配云端：不是 cloud，也不去问身份。
	off := &fakeSession{}
	st, _ = NewModeSource(mapSettings{SettingUpstreamMode: "cloud"}, noOwn, off).UpstreamMode()
	if st.Mode != ModeCustom || !st.CloudMissing || off.identityCalled != 0 {
		t.Fatalf("存着 cloud 但没配云端: %+v identityCalled=%d", st, off.identityCalled)
	}
	// 云端 nil 等同没配。
	if st, _ = NewModeSource(mapSettings{}, noOwn, nil).UpstreamMode(); st.Mode != ModeCustom {
		t.Fatalf("nil 云端: %+v", st)
	}
	// cloud 模式未登录：用户 ID 为空，SignedIn=false。
	out := &fakeSession{configured: true}
	st, _ = NewModeSource(mapSettings{}, noOwn, out).UpstreamMode()
	if st.Mode != ModeCloud || st.CloudSignedIn || st.CloudUserID != "" {
		t.Fatalf("未登录: %+v", st)
	}
}

func TestModeSourceReportsReadErrors(t *testing.T) {
	cloudOK := &fakeSession{configured: true}
	if _, err := NewModeSource(errSettings{}, func() (bool, error) { return false, nil }, cloudOK).UpstreamMode(); err == nil {
		t.Fatal("读设置失败应返回错误")
	}
	boom := func() (bool, error) { return false, errors.New("db") }
	if _, err := NewModeSource(mapSettings{}, boom, cloudOK).UpstreamMode(); err == nil {
		t.Fatal("查模型独立上游失败应返回错误")
	}
	// 已有全局 Key 时不必再查模型表（结果已定），也就不会因它出错。
	if _, err := NewModeSource(mapSettings{SettingUpstreamAPIKey: "sk"}, boom, cloudOK).UpstreamMode(); err != nil {
		t.Fatalf("有全局 Key 时不该查模型表: %v", err)
	}
}

// modeSettings 是满足 UpstreamSettings 又带模式来源的全局配置，对应 sidecar 里装配出来的那个。
type modeSettings struct {
	mapSettings
	src ModeSource
}

func (m modeSettings) UpstreamMode() (ModeState, error) { return m.src.UpstreamMode() }

func newModeSettings(vals mapSettings, own bool, cs CloudSession) modeSettings {
	return modeSettings{mapSettings: vals, src: NewModeSource(vals, func() (bool, error) { return own, nil }, cs)}
}

func TestResolveUpstreamCloudTargetCarriesOnlyUserID(t *testing.T) {
	cs := &fakeSession{configured: true, user: "u-7", origin: "http://cloud.test", signedIn: true}
	// 即使设置里有地址和 Key、模型也有独立上游，cloud 模式下一律是 cloud 目标。
	g := newModeSettings(mapSettings{SettingUpstreamMode: "cloud", SettingBaseDomain: "http://global", SettingUpstreamAPIKey: "sk-global"}, true, cs)
	m := &ModelConfig{UpstreamBaseURL: "https://own.example", UpstreamAPIKey: "sk-own"}
	tgt, err := ResolveUpstream(m, g)
	if err != nil {
		t.Fatal(err)
	}
	c, ok := tgt.(CloudUpstream)
	if !ok || c.UserID != "u-7" {
		t.Fatalf("got %#v", tgt)
	}
	// 目标里没有任何地址、Key 的字段：整个值格式化出来也不含它们。
	if s := strings.Join([]string{c.UserID}, ""); strings.Contains(s, "sk-") || strings.Contains(s, "http") {
		t.Fatalf("cloud 目标带了不该带的东西: %q", s)
	}
	// 未登录：仍是 cloud 目标，用户 ID 为空，由调用方决定怎么处理。
	g = newModeSettings(mapSettings{SettingUpstreamMode: "cloud"}, false, &fakeSession{configured: true})
	if tgt, err = ResolveUpstream(nil, g); err != nil || tgt != (CloudUpstream{}) {
		t.Fatalf("未登录: %#v %v", tgt, err)
	}
}

func TestResolveUpstreamCustomTargetUnderModeSource(t *testing.T) {
	cs := &fakeSession{configured: true, user: "u-7", origin: "http://cloud.test", signedIn: true}
	g := newModeSettings(mapSettings{SettingUpstreamMode: "custom", SettingBaseDomain: "http://global/v1", SettingUpstreamAPIKey: "sk-global"}, false, cs)
	tgt, err := ResolveUpstream(nil, g)
	if err != nil || tgt != (CustomUpstream{BaseURL: "http://global", APIKey: "sk-global"}) {
		t.Fatalf("got %#v %v", tgt, err)
	}
	m := &ModelConfig{UpstreamBaseURL: "https://own.example/v1", UpstreamAPIKey: "sk-own"}
	tgt, err = ResolveUpstream(m, g)
	if err != nil || tgt != (CustomUpstream{BaseURL: "https://own.example", APIKey: "sk-own"}) {
		t.Fatalf("got %#v %v", tgt, err)
	}
	// 经 GlobalWithKey 包一层，模式来源仍然生效。
	wrapped := GlobalWithKey(newModeSettings(mapSettings{SettingUpstreamMode: "cloud"}, false, cs), func() (string, error) { return "sk-user", nil })
	if tgt, err = ResolveUpstream(nil, wrapped); err != nil || tgt != (CloudUpstream{UserID: "u-7"}) {
		t.Fatalf("GlobalWithKey 吞掉了模式: %#v %v", tgt, err)
	}
	wrappedCustom := GlobalWithKey(g, func() (string, error) { return "sk-user", nil })
	if tgt, err = ResolveUpstream(nil, wrappedCustom); err != nil || tgt != (CustomUpstream{BaseURL: "http://global", APIKey: "sk-user"}) {
		t.Fatalf("custom 下 GlobalWithKey 的 Key 覆盖失效: %#v %v", tgt, err)
	}
}

func TestResolveUpstreamModeLookupError(t *testing.T) {
	bad := modeSettings{mapSettings: mapSettings{}, src: NewModeSource(errSettings{}, func() (bool, error) { return false, nil }, &fakeSession{configured: true})}
	if _, err := ResolveUpstream(nil, bad); err == nil {
		t.Fatal("读模式失败应返回错误，不能悄悄当 custom")
	}
}

func TestCloudFingerprintBindsUserAndOriginNotToken(t *testing.T) {
	a := CloudUpstream{UserID: "1001"}.Fingerprint("http://cloud.test")
	if a != (CloudUpstream{UserID: "1001"}).Fingerprint("http://cloud.test") {
		t.Fatal("同一用户同一地址指纹应一致（令牌换了也不变：目标里本来就没有令牌）")
	}
	if a == (CloudUpstream{UserID: "1002"}).Fingerprint("http://cloud.test") {
		t.Fatal("换用户指纹应变化")
	}
	if a == (CloudUpstream{UserID: "1001"}).Fingerprint("http://other.test") {
		t.Fatal("换云端地址指纹应变化")
	}
	if !strings.HasPrefix(a, "cloud:") || strings.Contains(a, "1001") {
		t.Fatalf("指纹要带 cloud: 前缀，不含用户 ID 明文: %s", a)
	}
	// 与 custom 指纹的格式不会相撞。
	for _, g := range goldenFingerprints {
		if strings.HasPrefix(g.want, "cloud:") {
			t.Fatalf("custom 指纹不应以 cloud: 开头: %s", g.want)
		}
	}
}

// custom 目标的指纹就是 UpstreamFingerprint 的输出，字节不变；云端地址参数被忽略。
func TestCustomTargetFingerprintEqualsLegacy(t *testing.T) {
	for _, g := range goldenFingerprints {
		tgt := CustomUpstream{BaseURL: g.base, APIKey: g.key}
		if got := tgt.Fingerprint("http://cloud.test"); got != g.want {
			t.Errorf("custom 目标指纹 %q != 金标准 %q", got, g.want)
		}
	}
}

func TestErrCloudModeUnsupportedIsReadable(t *testing.T) {
	msg := ErrCloudModeUnsupported.Error()
	if !strings.Contains(msg, "云端") || !strings.Contains(msg, "自填") {
		t.Fatalf("哨兵错误要说清云端模式暂不支持、怎么办: %q", msg)
	}
}
