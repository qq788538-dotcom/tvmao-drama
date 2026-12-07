package http

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/account"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
)

// AccountHandler 是云端账号的 HTTP 入口。令牌只在 account.Service 里，这里的响应从不含令牌、
// 授权码、state 和 verifier。
type AccountHandler struct {
	svc          *account.Service
	allowedHosts map[string]bool
}

// NewAccountHandler 构造账号 handler。allowedHosts 是回调路由接受的 Host（localauth 的 AllowedHosts），
// 回调路由不走 localauth，所以在这里自己挡 DNS 重绑定；为空时不检查（单测）。
func NewAccountHandler(svc *account.Service, allowedHosts []string) *AccountHandler {
	hosts := make(map[string]bool, len(allowedHosts))
	for _, h := range allowedHosts {
		hosts[strings.ToLower(h)] = true
	}
	return &AccountHandler{svc: svc, allowedHosts: hosts}
}

// accountResponse 是 GET /api/v1/account 和 DELETE /api/v1/account 的响应。
//
//	configured       是否配置了云端地址（没配时其余字段都是未登录的样子）
//	status           signedOut | pending | signedIn
//	email、userId    已登录时的云端账号
//	expiresAt        已登录：令牌过期时间；登录中：这次登录请求的截止时间（RFC 3339）
//	balanceCredits   已登录且 balanceAvailable 为 true 时的可用余额，每次现取自云端
//	balanceAvailable 云端不可达等原因取不到余额时为 false，此时仍是已登录
//	notice           最近一次回到未登录的原因（登录失败、超时、令牌失效），可能为空
type accountResponse struct {
	Configured       bool       `json:"configured"`
	Status           string     `json:"status"`
	Email            string     `json:"email,omitempty"`
	UserID           string     `json:"userId,omitempty"`
	ExpiresAt        *time.Time `json:"expiresAt,omitempty"`
	BalanceCredits   *int64     `json:"balanceCredits,omitempty"`
	BalanceAvailable bool       `json:"balanceAvailable"`
	Notice           string     `json:"notice,omitempty"`
}

func toAccountResponse(v account.View) accountResponse {
	out := accountResponse{
		Configured: v.Configured, Status: string(v.Status), Email: v.Email, UserID: v.UserID,
		BalanceAvailable: v.BalanceAvailable, Notice: v.Notice,
	}
	if !v.ExpiresAt.IsZero() {
		t := v.ExpiresAt.UTC()
		out.ExpiresAt = &t
	}
	if v.BalanceAvailable {
		b := v.BalanceCredits
		out.BalanceCredits = &b
	}
	return out
}

func writeAccountError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": message, "code": code})
}

// Get 返回账号状态。已登录时现取余额；云端不可达时仍返回已登录的邮箱，余额标记为暂不可用。
func (h *AccountHandler) Get(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, toAccountResponse(h.svc.View(r.Context())))
}

// Logout 退出并删除会话，返回退出后的账号状态。
func (h *AccountHandler) Logout(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.Logout(); err != nil {
		writeAccountError(w, http.StatusInternalServerError, "LOGOUT_FAILED", "退出失败，请重试")
		return
	}
	writeJSON(w, http.StatusOK, toAccountResponse(h.svc.View(r.Context())))
}

// LoginStart 生成登录请求，返回让前端在系统浏览器里打开的云端登录地址。
//
//	响应 {"loginUrl": "...", "expiresAt": "RFC 3339"}
func (h *AccountHandler) LoginStart(w http.ResponseWriter, r *http.Request) {
	ls, err := h.svc.StartLogin(r.Context())
	switch {
	case errors.Is(err, cloud.ErrNotConfigured):
		writeAccountError(w, http.StatusConflict, "CLOUD_NOT_CONFIGURED", "未配置云端")
	case errors.Is(err, account.ErrAlreadySignedIn):
		writeAccountError(w, http.StatusConflict, "ALREADY_SIGNED_IN", "已经登录，请先退出再登录")
	case errors.Is(err, account.ErrCloudDown):
		writeAccountError(w, http.StatusServiceUnavailable, "CLOUD_UNREACHABLE", account.ErrCloudDown.Error())
	case err != nil:
		writeAccountError(w, http.StatusInternalServerError, "LOGIN_START_FAILED", "无法发起登录，请重试")
	default:
		writeJSON(w, http.StatusOK, map[string]any{"loginUrl": ls.URL, "expiresAt": ls.ExpiresAt.UTC()})
	}
}

// Callback 是云端登录完成后系统浏览器跳回的地址，由路由层直接挂在 localauth 之外：
// 浏览器的导航请求带不了本地令牌，这是 sidecar 上唯一不带鉴权的写入口。它只做一件事：
// 拿未用过、未过期的 state 找到进行中的登录，用其中的 verifier 换令牌（见 account.Service.CompleteLogin）。
// 响应是静态页面，文案按失败类别从固定表里选，从不回显请求里的任何内容，也不含令牌。
func (h *AccountHandler) Callback(w http.ResponseWriter, r *http.Request) {
	hdr := w.Header()
	hdr.Set("Content-Type", "text/html; charset=utf-8")
	hdr.Set("Cache-Control", "no-store")
	hdr.Set("Referrer-Policy", "no-referrer")
	hdr.Set("X-Content-Type-Options", "nosniff")
	hdr.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")

	if len(h.allowedHosts) > 0 && !h.allowedHosts[strings.ToLower(r.Host)] {
		http.Error(w, "host not allowed", http.StatusForbidden)
		return
	}
	q := r.URL.Query()
	// 授权码一次有效，换令牌不能因为浏览器关掉页面（请求 ctx 取消）而半途中止
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 45*time.Second)
	defer cancel()
	if err := h.svc.CompleteLogin(ctx, q.Get("code"), q.Get("state")); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(callbackPage("登录没有完成", account.Describe(err))))
		return
	}
	_, _ = w.Write([]byte(callbackPage("登录成功", "可以回到喵剧了。这个页面可以关闭。")))
}

// callbackPage 拼静态页面：title 和 body 都只来自代码里的固定文案，不含任何请求内容，所以不需要转义。
func callbackPage(title, body string) string {
	return `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><title>喵剧</title>` +
		`<meta name="viewport" content="width=device-width,initial-scale=1">` +
		`<style>body{font:16px/1.6 -apple-system,"PingFang SC",sans-serif;display:flex;min-height:100vh;align-items:center;justify-content:center;margin:0;background:#f5f5f5;color:#222}` +
		`main{background:#fff;padding:32px 40px;border-radius:12px;box-shadow:0 2px 12px rgba(0,0,0,.08);max-width:420px}h1{font-size:20px;margin:0 0 8px}p{margin:0;color:#555}</style></head>` +
		`<body><main><h1>` + title + `</h1><p>` + body + `</p></main></body></html>`
}

// withAccountCallback 在 localauth 之外接住回调路由（只接 GET 这一条路径），其余请求原样交给 next。
// 不放宽别的路由：其他方法、其他路径仍然先过 localauth 的令牌、Host 和 Origin 校验。
func withAccountCallback(next http.Handler, h *AccountHandler) http.Handler {
	if h == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == account.CallbackPath {
			h.Callback(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}
