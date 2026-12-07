package http

import (
	nethttp "net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/datadir"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/models"
)

const (
	settingBaseDomain     = "base_domain"
	settingUpstreamAPIKey = "upstream_api_key"
)

func init() {
	settingsRouteRegistrars = append(settingsRouteRegistrars, registerGeneralSettings, registerDataDirCheck)
}

func registerGeneralSettings(r chi.Router, d SettingsCenterDeps) {
	if d.Settings == nil || d.SettingEdit == nil {
		return
	}
	h := &generalSettingsHandler{d: d}
	r.Get("/general", h.get)
	r.Put("/upstream", h.putUpstream)
	r.Put("/upstream-mode", h.putUpstreamMode)
	r.Post("/upstream/base-domain/restore-default", h.restoreBaseDomain)
}

func registerDataDirCheck(r chi.Router, d SettingsCenterDeps) {
	if d.DataDir == "" {
		return
	}
	r.Post("/data-dir/check", func(w nethttp.ResponseWriter, req *nethttp.Request) {
		var body struct {
			Path string `json:"path"`
		}
		if err := scDecodeStrict(w, req, &body); err != nil {
			scWriteError(w, err)
			return
		}
		// state：empty → 迁移过去；existing → 已有喵剧数据，前端提供“直接使用该目录（不迁移）”。非空且无关 → 400。
		t, err := datadir.InspectChosenFolder(d.DataDir, body.Path)
		if err != nil {
			scWriteError(w, scValidation("path", err.Error()))
			return
		}
		writeJSON(w, nethttp.StatusOK, map[string]any{"path": t.Path, "state": t.State})
	})
}

type generalSettingsHandler struct{ d SettingsCenterDeps }

type generalSettingsView struct {
	Version            string `json:"version"`
	DataDir            string `json:"dataDir"`
	BaseDomain         string `json:"baseDomain"`
	BaseDomainModified bool   `json:"baseDomainModified"`
	APIKeySet          bool   `json:"apiKeySet"`
	APIKeyMasked       string `json:"apiKeyMasked"`
	// SignupURL 是设置页"还没有账号"引导链接；前端不写死公网地址（noPublicHost 守护）。
	SignupURL string `json:"signupUrl"`
	// UpstreamMode 是当前生效的上游模式（cloud / custom）；UpstreamModeExplicit 表示它来自用户的显式选择而不是推断。
	UpstreamMode         string `json:"upstreamMode"`
	UpstreamModeExplicit bool   `json:"upstreamModeExplicit"`
	// CloudConfigured：sidecar 配置了云端地址，只有这时才能切到 cloud。
	CloudConfigured bool `json:"cloudConfigured"`
	// CloudMissing：库里存着 cloud，但现在没有配置云端，已按 custom 处理。
	CloudMissing bool `json:"cloudMissing"`
}

// modeState 读当前上游模式。设置仓库没带模式来源（单测、没接云端的装配）时一律是 custom、没配云端。
func (h *generalSettingsHandler) modeState() (models.ModeState, error) {
	if src, ok := h.d.Settings.(models.ModeSource); ok {
		return src.UpstreamMode()
	}
	return models.ModeState{ModeDecision: models.ModeDecision{Mode: models.ModeCustom}}, nil
}

// upstreamSignupURL：全局上游默认留空，引导用户去 qqdao 申请账号。
const upstreamSignupURL = "https://www.qqdao.com"

func (h *generalSettingsHandler) view(r *nethttp.Request) (generalSettingsView, error) {
	bd, err := h.d.Settings.Get(settingBaseDomain)
	if err != nil {
		return generalSettingsView{}, err
	}
	key, err := h.d.Settings.Get(settingUpstreamAPIKey)
	if err != nil {
		return generalSettingsView{}, err
	}
	mods, err := h.d.SettingEdit.ModifiedSettings(r.Context())
	if err != nil {
		return generalSettingsView{}, err
	}
	ms, err := h.modeState()
	if err != nil {
		return generalSettingsView{}, err
	}
	modified := false
	for _, k := range mods {
		if k == settingBaseDomain {
			modified = true
		}
	}
	return generalSettingsView{
		Version: h.d.Version, DataDir: h.d.DataDir,
		BaseDomain: bd, BaseDomainModified: modified,
		APIKeySet: key != "", APIKeyMasked: maskAPIKey(key),
		SignupURL:    upstreamSignupURL,
		UpstreamMode: string(ms.Mode), UpstreamModeExplicit: ms.Explicit,
		CloudConfigured: ms.CloudConfigured, CloudMissing: ms.CloudMissing,
	}, nil
}

func (h *generalSettingsHandler) writeView(w nethttp.ResponseWriter, r *nethttp.Request) {
	v, err := h.view(r)
	if err != nil {
		scWriteError(w, err)
		return
	}
	writeJSON(w, nethttp.StatusOK, v)
}

func (h *generalSettingsHandler) get(w nethttp.ResponseWriter, r *nethttp.Request) { h.writeView(w, r) }

func (h *generalSettingsHandler) putUpstream(w nethttp.ResponseWriter, r *nethttp.Request) {
	var body struct {
		BaseDomain  *string `json:"baseDomain"`
		APIKey      *string `json:"apiKey"`
		ClearAPIKey bool    `json:"clearApiKey"`
	}
	if err := scDecodeStrict(w, r, &body); err != nil {
		scWriteError(w, err)
		return
	}
	if body.BaseDomain == nil && body.APIKey == nil && !body.ClearAPIKey {
		scWriteError(w, scValidation("", "没有要修改的字段"))
		return
	}
	if body.APIKey != nil && body.ClearAPIKey {
		scWriteError(w, scValidation("apiKey", "不能同时设置和清除 API Key"))
		return
	}
	// 清掉 Key 会减少「已填上游」：模式无法确定时拒绝（503），否则初始化还没成功的升级用户清 Key 之后会被推断成云端。
	if body.ClearAPIKey && rejectIfModeUnknown(w, h.d.Settings) {
		return
	}
	// 先全部校验，再写入：避免地址写进去了、Key 却因格式错误被拒的半成功。
	var newBase, newKey string
	var err error
	if body.BaseDomain != nil {
		if newBase, err = normalizeBaseDomain(*body.BaseDomain); err != nil {
			scWriteError(w, err)
			return
		}
	}
	if body.APIKey != nil {
		if newKey, err = normalizeAPIKey(*body.APIKey); err != nil {
			scWriteError(w, err)
			return
		}
	}
	if body.BaseDomain != nil {
		cur, err := h.d.Settings.Get(settingBaseDomain)
		if err != nil {
			scWriteError(w, err)
			return
		}
		if strings.TrimRight(cur, "/") != newBase {
			if err := h.d.SettingEdit.UpdateSetting(r.Context(), settingBaseDomain, newBase); err != nil {
				scWriteError(w, err)
				return
			}
		}
	}
	// API Key 没有内置默认值、不参与内置默认值合并，直接写 settings。
	if body.APIKey != nil || body.ClearAPIKey {
		if err := h.d.Settings.Set(settingUpstreamAPIKey, newKey); err != nil {
			scWriteError(w, err)
			return
		}
	}
	h.writeView(w, r)
}

// putUpstreamMode PUT /upstream-mode {mode} 显式选择上游模式并存下来，之后不再推断。
// 只切模式，不动已填的地址和 API Key。没有配置云端时不能切到 cloud。
func (h *generalSettingsHandler) putUpstreamMode(w nethttp.ResponseWriter, r *nethttp.Request) {
	var body struct {
		Mode string `json:"mode"`
	}
	if err := scDecodeStrict(w, r, &body); err != nil {
		scWriteError(w, err)
		return
	}
	mode, ok := models.ParseUpstreamMode(body.Mode)
	if !ok {
		scWriteError(w, scValidation("mode", "上游模式只能是 cloud 或 custom"))
		return
	}
	ms, merr := h.modeState()
	if mode == models.ModeCloud {
		if merr != nil {
			writeSubmitGate(w, models.ErrUpstreamModeUnknown)
			return
		}
		if !ms.CloudConfigured {
			scWriteError(w, scValidation("mode", "没有配置云端，不能切换到云端模式"))
			return
		}
	}
	// 由云端（或读不出来）切到自填时记下这个时刻：自填任务在云端模式下排队是暂停，排队超时从这里算起。
	// 本来就是自填再点一次不改它，免得反复点把超时一直往后推。先写它再写模式：写失败时什么都没变。
	if mode == models.ModeCustom && (merr != nil || ms.Mode != models.ModeCustom) {
		if err := h.d.Settings.Set(models.SettingUpstreamCustomSince, time.Now().UTC().Format(time.RFC3339)); err != nil {
			scWriteError(w, err)
			return
		}
	}
	if err := h.d.Settings.Set(models.SettingUpstreamMode, string(mode)); err != nil {
		scWriteError(w, err)
		return
	}
	h.writeView(w, r)
}

func (h *generalSettingsHandler) restoreBaseDomain(w nethttp.ResponseWriter, r *nethttp.Request) {
	if err := h.d.SettingEdit.RestoreSettingDefault(r.Context(), settingBaseDomain); err != nil {
		scWriteError(w, err)
		return
	}
	h.writeView(w, r)
}

// maskAPIKey 返回固定格式的掩码：最多露后 4 位，不露前几位；不足 12 位全部遮住。
// 以 "sk-" 开头的 Key 保留这个通用前缀（格式 sk-••••••••末4位）。Key 明文永不出 sidecar。
func maskAPIKey(k string) string {
	if k == "" {
		return ""
	}
	const dots = "••••••••"
	r := []rune(k)
	if len(r) < 12 {
		return dots
	}
	prefix := ""
	if strings.HasPrefix(k, "sk-") {
		prefix = "sk-"
	}
	return prefix + dots + string(r[len(r)-4:])
}

// normalizeBaseDomain 只接受 http/https 绝对地址，去掉末尾 "/" 和 "/v1"（各调用路径
// 自己会补 /v1，保存带 /v1 的地址会拼出 /v1/v1）；允许路径前缀（反向代理场景）。
func normalizeBaseDomain(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", scValidation("baseDomain", "请填写上游地址")
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", scValidation("baseDomain", "上游地址必须是 http:// 或 https:// 开头的完整地址")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", scValidation("baseDomain", "上游地址不能包含账号、查询参数或 #")
	}
	return models.NormalizeUpstreamBaseURL(u.Scheme + "://" + u.Host + u.Path), nil
}

// normalizeAPIKey 去首尾空白；只允许可见 ASCII，最长 512。
func normalizeAPIKey(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", scValidation("apiKey", "API Key 不能为空；要删除请点「清除」")
	}
	if len(s) > 512 {
		return "", scValidation("apiKey", "API Key 过长")
	}
	for _, c := range s {
		if c <= 0x20 || c >= 0x7f {
			return "", scValidation("apiKey", "API Key 只能包含可见的英文字符，不能有空格")
		}
	}
	return s, nil
}
