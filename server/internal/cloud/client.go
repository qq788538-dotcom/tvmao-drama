// Package cloud 是 sidecar 访问云端（huabu_studio）的唯一出口，接口约定见 docs/cloud-contract.md。
//
// 云端只负责用户登录和模型接口，桌面端数据全部留在本机。Client 不落盘、不打日志，
// 令牌只在发请求的一刻由调用方的回调取出，不保存在 Client 里，也不会出现在错误文本里。
// 云端返回的 message 同样不进错误文本（云端可能回显请求内容），要看时读 APIError.Message。
package cloud

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// OriginEnv 是云端地址的环境变量名。仓库里不写死任何云端地址。
const OriginEnv = "MIAOJU_CLOUD_ORIGIN"

const (
	apiPrefix            = "/api/v1/desktop"
	defaultTimeout       = 30 * time.Second
	defaultUploadTimeout = 5 * time.Minute
	maxResponseBytes     = 32 << 20 // 内联产物是 Base64，给足余量
)

// 错误码，与契约文档的错误表一一对应。
const (
	CodeTokenInvalid          = "TOKEN_INVALID"
	CodeTokenExpired          = "TOKEN_EXPIRED"
	CodeTokenRevoked          = "TOKEN_REVOKED"
	CodeAudienceDenied        = "AUDIENCE_DENIED"
	CodeInsufficientBalance   = "INSUFFICIENT_BALANCE"
	CodeModelNotFound         = "MODEL_NOT_FOUND"
	CodeGenerationNotFound    = "GENERATION_NOT_FOUND"
	CodeNotFound              = "NOT_FOUND"
	CodeInvalidRequest        = "INVALID_REQUEST"
	CodeCodeInvalid           = "CODE_INVALID"
	CodeFileTooLarge          = "FILE_TOO_LARGE"
	CodeIdempotencyKeyReused  = "IDEMPOTENCY_KEY_REUSED"
	CodeIdempotencyInProgress = "IDEMPOTENCY_IN_PROGRESS"
	CodeRateLimited           = "RATE_LIMITED"
	CodeUpstreamFailed        = "UPSTREAM_FAILED"
	CodeUpstreamUnavailable   = "UPSTREAM_UNAVAILABLE"

	// CodeUnknownError 不在契约里：响应不是统一错误体，又没有一个能归类的状态码时，客户端自己给的码。
	CodeUnknownError = "UNKNOWN_ERROR"
)

// 任务状态，只有 succeeded 和 failed 是终态。
const (
	StatusProcessing = "processing"
	StatusSucceeded  = "succeeded"
	StatusFailed     = "failed"
)

// ErrNotConfigured 在 MIAOJU_CLOUD_ORIGIN 没设置（或为空）时返回，此时不发任何请求。
var ErrNotConfigured = errors.New("未配置云端：请设置环境变量 " + OriginEnv)

// ErrNoToken 表示没有可用的令牌，调用方需要先登录。
var ErrNoToken = errors.New("没有云端令牌，请先登录")

// ErrUnexpectedRedirect 表示云端回了 3xx。契约里没有重定向，客户端不跟随（跟随会把 Authorization 带到别处）。
var ErrUnexpectedRedirect = errors.New("云端返回了重定向，契约里没有重定向")

// ErrStateMismatch 表示 exchange 响应里的 state 与请求的不一致，令牌不应被采用。
var ErrStateMismatch = errors.New("云端返回的 state 与请求的不一致")

// APIError 是云端返回的统一错误体。Error() 只含错误码和 HTTP 状态，不含 Message。
type APIError struct {
	Status    int // HTTP 状态码
	Code      string
	Message   string // 云端给人看的说明，可能回显请求内容，调用方要用时显式读取，不要写日志
	Retryable bool
	RequestID string // 云端附带的排障 ID，可能为空
}

func (e *APIError) Error() string {
	return fmt.Sprintf("云端错误 %s（HTTP %d）", e.Code, e.Status)
}

// IsCode 判断 err 链里是否有指定错误码的 APIError。
func IsCode(err error, code string) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Code == code
}

// IsAuthError 表示令牌无效、过期或被撤销，调用方应转为未登录并要求重新登录。
func IsAuthError(err error) bool {
	return IsCode(err, CodeTokenInvalid) || IsCode(err, CodeTokenExpired) || IsCode(err, CodeTokenRevoked)
}

// IsRetryable 表示云端说原样重试可能成功。网络错误不在此列：调用方自己判断。
func IsRetryable(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Retryable
}

// TokenFunc 每次请求前现取令牌，受这次调用的总时限约束（ctx 带截止时间）。返回空串或错误时请求不会发出。
type TokenFunc func(ctx context.Context) (string, error)

// Options 构造 Client 的参数。
type Options struct {
	// Origin 云端地址，形如 https://host[:port]，不带路径、查询串、片段、用户名密码。空表示未配置，所有方法返回 ErrNotConfigured。
	Origin string
	// Token 现取令牌的回调。Exchange 和 LoginURL 不需要它。
	Token TokenFunc
	// HTTPClient 默认 &http.Client{}。超时由 Timeout 用 context 控制，不要在这里设 Timeout。
	// NewClient 会复制它并关掉重定向跟随。
	HTTPClient *http.Client
	// Timeout 是除上传外每个调用的总时限（含取令牌），默认 30 秒。
	Timeout time.Duration
	// UploadTimeout 是上传的总时限，默认 5 分钟。
	UploadTimeout time.Duration
}

// Client 访问云端。零个字段保存令牌，可并发使用。
type Client struct {
	origin        string
	token         TokenFunc
	http          *http.Client
	timeout       time.Duration
	uploadTimeout time.Duration
}

// OriginFromEnv 读 MIAOJU_CLOUD_ORIGIN，未设置时返回空串。
func OriginFromEnv() string { return strings.TrimSpace(os.Getenv(OriginEnv)) }

// NewClient 构造 Client。Origin 不是合法的 http(s) 地址时返回错误；Origin 为空不算错，
// 方法调用时才返回 ErrNotConfigured，这样没配云端的桌面端照常启动。
func NewClient(opts Options) (*Client, error) {
	origin, err := normalizeOrigin(opts.Origin)
	if err != nil {
		return nil, err
	}
	hc := &http.Client{}
	if opts.HTTPClient != nil {
		cp := *opts.HTTPClient
		hc = &cp
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	// http.Client 在 CheckRedirect 之前就会解析 Location，格式错误时返回带原始 Location 的错误。
	// 在 Transport 外面去掉 3xx 的 Location，让任何 3xx 都原样回到 do()，由它统一返回 ErrUnexpectedRedirect。
	next := hc.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	hc.Transport = noLocationTransport{next}
	c := &Client{
		origin:        origin,
		token:         opts.Token,
		http:          hc,
		timeout:       opts.Timeout,
		uploadTimeout: opts.UploadTimeout,
	}
	if c.timeout <= 0 {
		c.timeout = defaultTimeout
	}
	if c.uploadTimeout <= 0 {
		c.uploadTimeout = defaultUploadTimeout
	}
	return c, nil
}

// noLocationTransport 只改响应头，不碰连接、不改重试行为。
type noLocationTransport struct{ next http.RoundTripper }

func (t noLocationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if err == nil && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		resp.Header = resp.Header.Clone()
		resp.Header.Del("Location")
	}
	return resp, err
}

func normalizeOrigin(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	bad := fmt.Errorf("云端地址 %s 不合法：需要形如 https://host[:port] 的地址，不能带路径、查询串、片段或用户名密码", OriginEnv)
	// 空查询串（https://host?）和空片段（https://host#）解析后看不出来，直接按字符拒绝
	if strings.ContainsAny(raw, "?#") {
		return "", bad
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Opaque != "" || u.User != nil || u.Hostname() == "" {
		return "", bad
	}
	if p := strings.Trim(u.Path, "/"); p != "" {
		return "", bad
	}
	return u.Scheme + "://" + u.Host, nil
}

// Configured 表示是否配置了云端地址。
func (c *Client) Configured() bool { return c.origin != "" }

// ---- 数据类型，字段名与契约一致 ----

// User 是 GET /me 的响应，也是 exchange 响应里的 user。ID 是不透明字符串，不要解析。
// BalanceCredits 是可用余额，已扣除在途任务的冻结。
type User struct {
	ID             string `json:"id"`
	Email          string `json:"email"`
	BalanceCredits int64  `json:"balanceCredits"`
}

// Model 是裁剪后的模型。UISchema 和 InputLimits 保持原始 JSON，由调用方按需解析。
type Model struct {
	ModelID     string          `json:"modelId"`
	Type        string          `json:"type"` // text / image / video / audio
	Name        string          `json:"name"`
	PriceNote   string          `json:"priceNote,omitempty"`
	UISchema    json.RawMessage `json:"uiSchema,omitempty"`
	InputLimits json.RawMessage `json:"inputLimits,omitempty"`
}

// EstimateRequest 是估价入参。Inputs 缺省等价于 {}。
type EstimateRequest struct {
	ModelID string         `json:"modelId"`
	Inputs  map[string]any `json:"inputs,omitempty"`
}

// Estimate 是估价结果：提交时会冻结的额度，对按量计费的模型是上限不是实价。只估算，不冻结。
type Estimate struct {
	ModelID string `json:"modelId"`
	Credits int64  `json:"credits"`
}

// SubmitRequest 是提交生成的入参。IdempotencyKey 必填，作为请求头 Idempotency-Key 发出（不进请求体）：
// 同一个键、同样内容重复提交返回同一个任务，不重复冻结，所以网络超时后用同一个键重试是安全的。
// failed 是终态，重做要换新键。
type SubmitRequest struct {
	ModelID        string         `json:"modelId"`
	Inputs         map[string]any `json:"inputs,omitempty"`
	IdempotencyKey string         `json:"-"`
}

// Output 是一个产物，URL 与 DataBase64 二选一。URL 自返回起至少 1 小时有效，应立即下载到本机。
type Output struct {
	Kind        string `json:"kind"` // image / video / audio
	ContentType string `json:"contentType"`
	URL         string `json:"url,omitempty"`
	DataBase64  string `json:"dataBase64,omitempty"`
}

// GenerationError 是任务失败时的错误对象。
type GenerationError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable"`
}

// Generation 是任务对象。ID 是不透明字符串。CreditsCharged 在 processing 期是冻结额，终态是结算额。
type Generation struct {
	ID             string           `json:"id"`
	ModelID        string           `json:"modelId"`
	Status         string           `json:"status"`
	Outputs        []Output         `json:"outputs"`
	CreditsCharged int64            `json:"creditsCharged"`
	Error          *GenerationError `json:"error"`
	PollAfterMs    int64            `json:"pollAfterMs"`
	CreatedAt      time.Time        `json:"createdAt"`
	UpdatedAt      time.Time        `json:"updatedAt"`
}

// Terminal 表示任务已到终态，不会再变。
func (g *Generation) Terminal() bool {
	return g.Status == StatusSucceeded || g.Status == StatusFailed
}

// PollAfter 是建议的下次轮询等待时间，云端没给时用 fallback。
func (g *Generation) PollAfter(fallback time.Duration) time.Duration {
	if g.PollAfterMs > 0 {
		return time.Duration(g.PollAfterMs) * time.Millisecond
	}
	return fallback
}

// Upload 是临时上传的结果，URL 可公网读取、本身就是凭据（别写日志），ExpiresAt 之后失效（24 小时）。
type Upload struct {
	URL         string    `json:"url"`
	ExpiresAt   time.Time `json:"expiresAt"`
	Size        int64     `json:"size"`
	ContentType string    `json:"contentType"`
}

// ExchangeRequest 是用授权码换令牌的入参，字段含义见契约第 1 节。
type ExchangeRequest struct {
	Code         string `json:"code"`
	State        string `json:"state"`
	RedirectURI  string `json:"redirectUri"`
	CodeVerifier string `json:"codeVerifier"`
}

// Session 是 exchange 的结果。AccessToken 是凭据，String 会把它隐去，别自己拼进日志。
type Session struct {
	AccessToken string    `json:"accessToken"`
	TokenType   string    `json:"tokenType"`
	ExpiresAt   time.Time `json:"expiresAt"`
	State       string    `json:"state"`
	User        User      `json:"user"`
}

func (s Session) String() string {
	return fmt.Sprintf("Session{user=%s expiresAt=%s token=<redacted>}", s.User.ID, s.ExpiresAt.Format(time.RFC3339))
}

// CodeChallenge 算 PKCE 的 code_challenge：base64url(sha256(verifier))，不带填充。
func CodeChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// ---- 接口方法 ----

// LoginURL 拼出让用户在系统浏览器里打开的登录地址（契约第 1 节第 2 步）。纯函数，不发请求，不需要令牌。
// redirectURI 必须是本机回环回调，是否合法由云端校验。
func (c *Client) LoginURL(redirectURI, state, codeChallenge string) (string, error) {
	if c.origin == "" {
		return "", ErrNotConfigured
	}
	if redirectURI == "" || state == "" || codeChallenge == "" {
		return "", errors.New("登录地址需要 redirectURI、state 和 codeChallenge")
	}
	q := url.Values{}
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	q.Set("code_challenge", codeChallenge)
	q.Set("code_challenge_method", "S256")
	return c.origin + apiPrefix + "/auth/login?" + q.Encode(), nil
}

// Exchange 用登录回跳里的授权码换令牌。不需要令牌（不调 Token 回调）。
// 授权码一次有效，失败后要重新走登录。返回的 state 与请求不一致时返回 ErrStateMismatch。
func (c *Client) Exchange(ctx context.Context, req ExchangeRequest) (*Session, error) {
	if req.Code == "" || req.State == "" || req.RedirectURI == "" || req.CodeVerifier == "" {
		return nil, errors.New("换令牌需要 code、state、redirectUri 和 codeVerifier")
	}
	var out Session
	if err := c.doJSON(ctx, request{method: http.MethodPost, path: "/auth/exchange", noAuth: true}, req, &out); err != nil {
		return nil, err
	}
	if out.AccessToken == "" {
		return nil, errors.New("云端响应缺少 accessToken")
	}
	if out.State != req.State {
		return nil, ErrStateMismatch
	}
	return &out, nil
}

// Me 返回当前用户和可用余额。
func (c *Client) Me(ctx context.Context) (*User, error) {
	var out User
	if err := c.doJSON(ctx, request{method: http.MethodGet, path: "/me"}, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Models 返回对桌面端开放的模型列表。
func (c *Client) Models(ctx context.Context) ([]Model, error) {
	var out struct {
		Data []Model `json:"data"`
	}
	if err := c.doJSON(ctx, request{method: http.MethodGet, path: "/models"}, nil, &out); err != nil {
		return nil, err
	}
	return out.Data, nil
}

// Estimate 估算一次生成要冻结多少积分。
func (c *Client) Estimate(ctx context.Context, req EstimateRequest) (*Estimate, error) {
	var out Estimate
	if err := c.doJSON(ctx, request{method: http.MethodPost, path: "/models/estimate"}, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SubmitGeneration 提交一次生成。IdempotencyKey 为空时不发请求直接报错，免得误冻结后无法安全重试。
func (c *Client) SubmitGeneration(ctx context.Context, req SubmitRequest) (*Generation, error) {
	if req.IdempotencyKey == "" {
		return nil, errors.New("提交生成需要幂等键")
	}
	spec := request{method: http.MethodPost, path: "/generations", header: http.Header{"Idempotency-Key": {req.IdempotencyKey}}}
	var out Generation
	if err := c.doJSON(ctx, spec, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetGeneration 查询任务，重复调用安全。令牌过期后重新登录，仍可用任务 ID 继续轮询。
func (c *Client) GetGeneration(ctx context.Context, id string) (*Generation, error) {
	if id == "" {
		return nil, errors.New("任务 ID 不能为空")
	}
	var out Generation
	if err := c.doJSON(ctx, request{method: http.MethodGet, path: "/generations/" + url.PathEscape(id)}, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UploadTemp 把一个文件临时放到云端，换一个 24 小时内可公网读取的地址。
// contentType 为空时按 application/octet-stream 上传。r 被流式读取，不会整个读进内存。
//
// 请求带 Expect: 100-continue，让云端有机会在收请求体之前就拒绝（例如 413），这时客户端不发请求体，
// 调用方拿到 FILE_TOO_LARGE 而不是写到一半的 broken pipe。但这只是机会，不是保证：对持久连接，
// 或自定义 Transport 没设 ExpectContinueTimeout（不等 100 就直接发）时，请求体仍可能被发出一部分或全部。
// 调用方不能依赖它省流量。
func (c *Client) UploadTemp(ctx context.Context, filename, contentType string, r io.Reader) (*Upload, error) {
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, escapeQuotes(filename)))
		h.Set("Content-Type", contentType)
		part, err := mw.CreatePart(h)
		if err == nil {
			_, err = io.Copy(part, r)
		}
		if err == nil {
			err = mw.Close()
		}
		pw.CloseWithError(err)
	}()
	spec := request{
		method:      http.MethodPost,
		path:        "/uploads",
		body:        pr,
		contentType: mw.FormDataContentType(),
		header:      http.Header{"Expect": {"100-continue"}},
		timeout:     c.uploadTimeout,
	}
	var out Upload
	err := c.do(ctx, spec, &out)
	pr.Close()
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ChatBaseURL 给 OpenAI 兼容客户端用：返回 base URL（已含 /api/v1/desktop/v1）和当前令牌，
// 令牌当作 API key，对话请求由 OpenAI 兼容客户端自己发。这里不发请求，所以没有 401。
// 对话没有幂等键，流中途断开按网络错误处理，不要自动重试。请求由调用方的 OpenAI 兼容客户端发出，
// 连接层怎么重发取决于它用的 Transport；Go 的 net/http 不会重发云端已收到的无键 POST。
func (c *Client) ChatBaseURL(ctx context.Context) (baseURL, token string, err error) {
	if c.origin == "" {
		return "", "", ErrNotConfigured
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	token, err = c.currentToken(ctx)
	if err != nil {
		return "", "", err
	}
	return c.origin + apiPrefix + "/v1", token, nil
}

// ---- 内部实现 ----

type request struct {
	method      string
	path        string
	body        io.Reader
	contentType string
	header      http.Header
	noAuth      bool          // 登录相关接口不需要令牌
	timeout     time.Duration // 0 表示用 Client 的默认总时限
}

func (c *Client) currentToken(ctx context.Context) (string, error) {
	if c.token == nil {
		return "", ErrNoToken
	}
	tok, err := c.token(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return "", wrapTransportError(ctx.Err())
		}
		return "", fmt.Errorf("取云端令牌失败：%w", err)
	}
	if err := ctx.Err(); err != nil {
		return "", wrapTransportError(err)
	}
	if tok == "" {
		return "", ErrNoToken
	}
	return tok, nil
}

func (c *Client) doJSON(ctx context.Context, spec request, in, out any) error {
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("编码请求失败：%w", err)
		}
		spec.body = bytes.NewReader(b)
		spec.contentType = "application/json"
	}
	return c.do(ctx, spec, out)
}

func (c *Client) do(ctx context.Context, spec request, out any) error {
	if c.origin == "" {
		return ErrNotConfigured
	}
	timeout := spec.timeout
	if timeout <= 0 {
		timeout = c.timeout
	}
	// 总时限从这里开始算，取令牌也在里面
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var token string
	if !spec.noAuth {
		var err error
		if token, err = c.currentToken(ctx); err != nil {
			return err
		}
	}

	req, err := http.NewRequestWithContext(ctx, spec.method, c.origin+apiPrefix+spec.path, spec.body)
	if err != nil {
		return fmt.Errorf("构造请求失败：%w", err)
	}
	for k, vs := range spec.header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/json")
	if spec.contentType != "" {
		req.Header.Set("Content-Type", spec.contentType)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return wrapTransportError(err)
	}
	defer resp.Body.Close()

	// 3xx 先于读响应体判断：体读不出来也不影响归类，错误文本不含 Location
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return fmt.Errorf("%w（HTTP %d）", ErrUnexpectedRedirect, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return wrapTransportError(err)
	}
	if len(data) > maxResponseBytes {
		return errors.New("云端响应过大")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return parseAPIError(resp.StatusCode, data)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("云端响应不是预期的 JSON：%w", err)
	}
	return nil
}

// wrapTransportError 去掉 *url.Error 里带的完整 URL（里面可能有 query），只留原因。
func wrapTransportError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("请求云端超时：%w", err)
	}
	return fmt.Errorf("请求云端失败：%w", err)
}

func parseAPIError(status int, data []byte) error {
	ae := &APIError{Status: status}
	// 合法 JSON 且带 error 对象就是契约错误体：code 缺失、为空或形状不符一律 UNKNOWN_ERROR，状态码和 retryable 照云端给的
	var body struct {
		Error map[string]json.RawMessage `json:"error"`
	}
	if json.Unmarshal(data, &body) == nil && body.Error != nil {
		ae.Code = CodeUnknownError
		var code string
		if json.Unmarshal(body.Error["code"], &code) == nil && codeShape.MatchString(code) {
			// 云端给的码会进入 Error() 和日志，形状不对的不原样放行
			ae.Code = code
		}
		_ = json.Unmarshal(body.Error["message"], &ae.Message)
		_ = json.Unmarshal(body.Error["retryable"], &ae.Retryable)
		_ = json.Unmarshal(body.Error["requestId"], &ae.RequestID)
		return ae
	}
	// 不是统一错误体（网关错误页、云端现有接口的字符串 error 等）：按状态码归类，不回显响应内容
	ae.Message = http.StatusText(status)
	switch {
	case status == http.StatusUnauthorized:
		ae.Code = CodeTokenInvalid
	case status == http.StatusTooManyRequests:
		ae.Code, ae.Retryable = CodeRateLimited, true
	case status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout:
		ae.Code, ae.Retryable = CodeUpstreamUnavailable, true
	case status >= 500:
		ae.Code, ae.Retryable = CodeUpstreamFailed, true
	case status == http.StatusRequestEntityTooLarge:
		ae.Code = CodeFileTooLarge
	case status == http.StatusBadRequest:
		ae.Code = CodeInvalidRequest
	default:
		ae.Code = CodeUnknownError
	}
	return ae
}

// codeShape 是 error.code 允许的形状：大写字母、数字、下划线，最多 64 个字符。
var codeShape = regexp.MustCompile(`^[A-Z0-9_]{1,64}$`)

var quoteEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\r", "", "\n", "")

func escapeQuotes(s string) string { return quoteEscaper.Replace(s) }
