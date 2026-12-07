package http

import (
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/models"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/settings"
)

// modeRepo 是装配后的设置仓库：读写照旧，另外带上游模式来源。
type modeRepo struct {
	*settings.SQLiteRepository
	models.ModeSource
}

type stubCloudSession struct{ configured, signedIn bool }

func (s stubCloudSession) Configured() bool { return s.configured }
func (s stubCloudSession) Identity() (string, string, bool) {
	return "1001", "http://cloud.test", s.signedIn
}

// pinRepo 让模式来源能把推断结果落成显式值（装配里由 sidecar 的 pinSettings 做原子写入，这里用读后写足够）。
type pinRepo struct{ *settings.SQLiteRepository }

func (p pinRepo) PinUpstreamModeIfUnset(mode models.UpstreamMode) error {
	if v, err := p.Get(models.SettingUpstreamMode); err != nil {
		return err
	} else if _, ok := models.ParseUpstreamMode(v); ok {
		return nil
	}
	return p.Set(models.SettingUpstreamMode, string(mode))
}

// withCloud 让环境带上模式来源；cloudConfigured 对应是否配置了云端。推断结果不落库（模式来源没有落库能力）。
func (e *scEnv) withCloud(cloudConfigured bool) { e.withCloudSource(cloudConfigured, false) }

// withCloudSource 同 withCloud；pin 为 true 时推断结果当场落成显式值，和装配里一致。
func (e *scEnv) withCloudSource(cloudConfigured, pin bool) {
	e.t.Helper()
	repo := e.settings
	var store models.UpstreamSettings = repo
	if pin {
		store = pinRepo{repo}
	}
	src := models.NewModeSource(store, e.models.AnyOwnUpstream, stubCloudSession{configured: cloudConfigured, signedIn: true})
	_ = repo.Set("base_domain", "") // 全新数据目录没有地址和 Key
	d := e.deps()
	d.Settings = modeRepo{repo, src}
	r := chi.NewRouter()
	mountSettingsCenter(r, d)
	e.handler = r
}

type modeResp struct {
	UpstreamMode         string `json:"upstreamMode"`
	UpstreamModeExplicit bool   `json:"upstreamModeExplicit"`
	CloudConfigured      bool   `json:"cloudConfigured"`
	CloudMissing         bool   `json:"cloudMissing"`
	APIKeySet            bool   `json:"apiKeySet"`
	APIKeyMasked         string `json:"apiKeyMasked"`
}

func getMode(t *testing.T, e *scEnv) modeResp {
	t.Helper()
	code, body := e.do("GET", "/general", nil)
	if code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	return decodeTo[modeResp](t, body)
}

// 三种默认情形：已填过 Key（升级用户）、全新且配了云端、全新且没配云端。
func TestGeneralViewDefaultModeThreeCases(t *testing.T) {
	// 升级用户：填过 Key，配了云端也保持 custom，没有显式选择。
	e := newSCEnv(t)
	e.withCloud(true)
	if err := e.settings.Set("upstream_api_key", "sk-old-user-key"); err != nil {
		t.Fatal(err)
	}
	if m := getMode(t, e); m.UpstreamMode != "custom" || m.UpstreamModeExplicit || !m.CloudConfigured {
		t.Fatalf("已填 Key: %+v", m)
	}
	// 全新且配了云端：cloud。
	e = newSCEnv(t)
	e.withCloud(true)
	if m := getMode(t, e); m.UpstreamMode != "cloud" || m.UpstreamModeExplicit || !m.CloudConfigured {
		t.Fatalf("全新+云端: %+v", m)
	}
	// 全新且没配云端：custom。
	e = newSCEnv(t)
	e.withCloud(false)
	if m := getMode(t, e); m.UpstreamMode != "custom" || m.UpstreamModeExplicit || m.CloudConfigured {
		t.Fatalf("全新+没云端: %+v", m)
	}
	// 没接模式来源的装配（等同没配云端）。
	e = newSCEnv(t)
	if m := getMode(t, e); m.UpstreamMode != "custom" || m.CloudConfigured {
		t.Fatalf("无模式来源: %+v", m)
	}
}

func TestPutUpstreamModeCloudNeedsCloudConfig(t *testing.T) {
	e := newSCEnv(t)
	e.withCloud(false)
	code, body := e.do("PUT", "/upstream-mode", map[string]any{"mode": "cloud"})
	if code != 400 || !strings.Contains(body, "云端") {
		t.Fatalf("没配云端不能切到 cloud: %d %s", code, body)
	}
	if v, _ := e.settings.Get("upstream_mode"); v != "" {
		t.Fatalf("被拒绝的请求不能写库: %q", v)
	}
	for _, bad := range []any{map[string]any{"mode": "auto"}, map[string]any{}, map[string]any{"mode": "cloud", "x": 1}, "not json"} {
		if code, _ := e.do("PUT", "/upstream-mode", bad); code != 400 {
			t.Fatalf("%v 应 400，got %d", bad, code)
		}
	}
	// 没配云端时切 custom 没问题，且记为显式选择。
	code, body = e.do("PUT", "/upstream-mode", map[string]any{"mode": "custom"})
	if m := decodeTo[modeResp](t, body); code != 200 || m.UpstreamMode != "custom" || !m.UpstreamModeExplicit {
		t.Fatalf("%d %s", code, body)
	}
}

// 来回切换不丢已填的 API Key；显式选择之后不再推断。
func TestSwitchModeKeepsAPIKeyAndExplicitChoiceSticks(t *testing.T) {
	e := newSCEnv(t)
	e.withCloud(true)
	const key = "sk-abcdef1234567890WXYZ"
	if code, body := e.do("PUT", "/upstream", map[string]any{"apiKey": key}); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	code, body := e.do("PUT", "/upstream-mode", map[string]any{"mode": "cloud"})
	if m := decodeTo[modeResp](t, body); code != 200 || m.UpstreamMode != "cloud" || !m.UpstreamModeExplicit || !m.APIKeySet {
		t.Fatalf("切到云端: %d %s", code, body)
	}
	code, body = e.do("PUT", "/upstream-mode", map[string]any{"mode": "custom"})
	m := decodeTo[modeResp](t, body)
	if code != 200 || m.UpstreamMode != "custom" || !m.APIKeySet || m.APIKeyMasked != "sk-••••••••WXYZ" {
		t.Fatalf("切回自填: %d %s", code, body)
	}
	if stored, _ := e.settings.Get("upstream_api_key"); stored != key {
		t.Fatalf("API Key 丢了: %q", stored)
	}
	if strings.Contains(body, "abcdef1234567890") {
		t.Fatalf("响应泄露明文: %s", body)
	}
	// 清掉 Key 之后仍是 custom：显式选过就不再按「没有 Key 且配了云端」推断成 cloud。
	e.do("PUT", "/upstream", map[string]any{"clearApiKey": true})
	if m := getMode(t, e); m.UpstreamMode != "custom" || !m.UpstreamModeExplicit {
		t.Fatalf("显式 custom 之后清 Key: %+v", m)
	}
}

// 升级用户清掉 Key：模式已在首次读取时落成显式 custom，清 Key 这个写入口什么都不用做，模式也不会被改成 cloud。
func TestClearingKeyNeverFlipsUpgradeUserToCloud(t *testing.T) {
	e := newSCEnv(t)
	e.withCloudSource(true, true)
	_ = e.settings.Set("upstream_api_key", "sk-old-user-key")
	if m := getMode(t, e); m.UpstreamMode != "custom" || !m.UpstreamModeExplicit {
		t.Fatalf("前置：首次读取应把推断结果落成显式 custom: %+v", m)
	}
	if code, body := e.do("PUT", "/upstream", map[string]any{"clearApiKey": true}); code != 200 {
		t.Fatalf("%d %s", code, body)
	}
	if m := getMode(t, e); m.UpstreamMode != "custom" || !m.UpstreamModeExplicit || m.APIKeySet {
		t.Fatalf("清 Key 后模式不该变: %+v", m)
	}
}

// 库里存着 cloud，但后来去掉了云端配置：按 custom 处理，并标出原因，界面据此说明。
func TestStoredCloudWithoutCloudConfigFallsBackToCustomWithNotice(t *testing.T) {
	e := newSCEnv(t)
	e.withCloud(false)
	_ = e.settings.Set("upstream_mode", "cloud")
	m := getMode(t, e)
	if m.UpstreamMode != "custom" || !m.CloudMissing || !m.UpstreamModeExplicit {
		t.Fatalf("%+v", m)
	}
}
