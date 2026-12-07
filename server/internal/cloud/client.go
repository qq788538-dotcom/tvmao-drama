// Package cloud 是 sidecar 访问云端（huabu_studio）的唯一出口，接口约定见 docs/cloud-contract.md。
//
// 云端只负责用户登录和模型接口，桌面端数据全部留在本机。Client 不落盘、不打日志，
// 令牌只在发请求的一刻由调用方的回调取出，不保存在 Client 里，也不会出现在错误文本里。
package cloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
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
	CodeTokenInvalid        = "TOKEN_INVALID"
	CodeTokenExpired        = "TOKEN_EXPIRED"
	CodeInsufficientCredits = "INSUFFICIENT_CREDITS"
	CodeModelNotFound       = "MODEL_NOT_FOUND"
	CodeGenerationNotFound  = "GENERATION_NOT_FOUND"
	CodeUpstreamFailed      = "UPSTREAM_FAILED"
	CodeFileTooLarge        = "FILE_TOO_LARGE"
	CodeInvalidRequest      = "INVALID_REQUEST"
	CodeCodeInvalid         = "CODE_INVALID"
	CodeIdempotencyConflict = "IDEMPOTENCY_CONFLICT"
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

// APIError 是云端返回的统一错误体。
type APIError struct {
	Status    int // HTTP 状态码
	Code      string
	Message   string
	Retryable bool
}

func (e *APIError) Error() string {
	return fmt.Sprintf("云端错误 %s（HTTP %d）：%s", e.Code, e.Status, e.Message)
}

// IsCode 判断 err 链里是否有指定错误码的 APIError。
func IsCode(err error, code string) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Code == code
}

// IsAuthError 表示令牌无效或过期，需要重新登录。
func IsAuthError(err error) bool {
	return IsCode(err, CodeTokenInvalid) || IsCode(err, CodeTokenExpired)
}

// TokenFunc 每次请求前现取令牌。返回空串或错误时请求不会发出。
type TokenFunc func(ctx context.Context) (string, error)

// Options 构造 Client 的参数。
type Options struct {
	// Origin 云端地址，形如 https://host，不带路径。空表示未配置，所有方法返回 ErrNotConfigured。
	Origin string
	// Token 现取令牌的回调。
	Token TokenFunc
	// HTTPClient 默认 &http.Client{}。超时由 Timeout 用 context 控制，不要在这里设 Timeout。
	HTTPClient *http.Client
	// Timeout 是除上传外每个调用的总时限，默认 30 秒。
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
	origin := strings.TrimRight(strings.TrimSpace(opts.Origin), "/")
	if origin != "" {
		u, err := url.Parse(origin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
			return nil, fmt.Errorf("云端地址 %s 不合法：需要形如 https://host 的地址", OriginEnv)
		}
	}
	c := &Client{
		origin:        origin,
		token:         opts.Token,
		http:          opts.HTTPClient,
		timeout:       opts.Timeout,
		uploadTimeout: opts.UploadTimeout,
	}
	if c.http == nil {
		c.http = &http.Client{}
	}
	if c.timeout <= 0 {
		c.timeout = defaultTimeout
	}
	if c.uploadTimeout <= 0 {
		c.uploadTimeout = defaultUploadTimeout
	}
	return c, nil
}

// Configured 表示是否配置了云端地址。
func (c *Client) Configured() bool { return c.origin != "" }

// ---- 数据类型，字段名与契约一致 ----

// User 是 GET /me 的响应。
type User struct {
	ID      string `json:"id"`
	Email   string `json:"email"`
	Credits int64  `json:"credits"`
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

// EstimateRequest 是估价入参。
type EstimateRequest struct {
	ModelID string         `json:"modelId"`
	Params  map[string]any `json:"params,omitempty"`
}

// Estimate 是估价结果，只估算不扣费。
type Estimate struct {
	ModelID string `json:"modelId"`
	Credits int64  `json:"credits"`
}

// SubmitRequest 是提交生成的入参。IdempotencyKey 必填：同一个键重复提交返回同一个任务，不重复扣费，
// 所以网络超时后用同一个键重试是安全的。
type SubmitRequest struct {
	ModelID        string         `json:"modelId"`
	Params         map[string]any `json:"params,omitempty"`
	IdempotencyKey string         `json:"idempotencyKey"`
}

// Output 是一个产物，URL 与 DataBase64 二选一。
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

// Generation 是任务对象。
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

// Upload 是临时上传的结果，URL 可公网读取，ExpiresAt 之后失效（24 小时）。
type Upload struct {
	URL         string    `json:"url"`
	ExpiresAt   time.Time `json:"expiresAt"`
	Size        int64     `json:"size"`
	ContentType string    `json:"contentType"`
}

// ---- 接口方法 ----

// Me 返回当前用户和积分余额。
func (c *Client) Me(ctx context.Context) (*User, error) {
	var out User
	if err := c.doJSON(ctx, http.MethodGet, "/me", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Models 返回对桌面端开放的模型列表。
func (c *Client) Models(ctx context.Context) ([]Model, error) {
	var out struct {
		Data []Model `json:"data"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/models", nil, &out); err != nil {
		return nil, err
	}
	return out.Data, nil
}

// Estimate 估算一次生成要扣多少积分。
func (c *Client) Estimate(ctx context.Context, req EstimateRequest) (*Estimate, error) {
	var out Estimate
	if err := c.doJSON(ctx, http.MethodPost, "/models/estimate", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SubmitGeneration 提交一次生成。IdempotencyKey 为空时不发请求直接报错，免得误扣费后无法安全重试。
func (c *Client) SubmitGeneration(ctx context.Context, req SubmitRequest) (*Generation, error) {
	if req.IdempotencyKey == "" {
		return nil, errors.New("提交生成需要幂等键")
	}
	var out Generation
	if err := c.doJSON(ctx, http.MethodPost, "/generations", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetGeneration 查询任务，重复调用安全。
func (c *Client) GetGeneration(ctx context.Context, id string) (*Generation, error) {
	if id == "" {
		return nil, errors.New("任务 ID 不能为空")
	}
	var out Generation
	if err := c.doJSON(ctx, http.MethodGet, "/generations/"+url.PathEscape(id), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UploadTemp 把一个文件临时放到云端，换一个 24 小时内可公网读取的地址。
// contentType 为空时按 application/octet-stream 上传。r 被流式读取，不会整个读进内存。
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
	var out Upload
	err := c.do(ctx, c.uploadTimeout, http.MethodPost, "/uploads", pr, mw.FormDataContentType(), &out)
	pr.Close()
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// ChatBaseURL 给 OpenAI 兼容客户端用：返回 base URL（已含 /api/v1/desktop/v1）和当前令牌，
// 令牌当作 API key，对话请求由 OpenAI 兼容客户端自己发。这里不发请求，所以没有 401 和超时。
func (c *Client) ChatBaseURL(ctx context.Context) (baseURL, token string, err error) {
	if c.origin == "" {
		return "", "", ErrNotConfigured
	}
	token, err = c.currentToken(ctx)
	if err != nil {
		return "", "", err
	}
	return c.origin + apiPrefix + "/v1", token, nil
}

// ---- 内部实现 ----

func (c *Client) currentToken(ctx context.Context) (string, error) {
	if c.token == nil {
		return "", ErrNoToken
	}
	tok, err := c.token(ctx)
	if err != nil {
		return "", err
	}
	if tok == "" {
		return "", ErrNoToken
	}
	return tok, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	ctype := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("编码请求失败：%w", err)
		}
		body = bytes.NewReader(b)
		ctype = "application/json"
	}
	return c.do(ctx, c.timeout, method, path, body, ctype, out)
}

func (c *Client) do(ctx context.Context, timeout time.Duration, method, path string, body io.Reader, ctype string, out any) error {
	if c.origin == "" {
		return ErrNotConfigured
	}
	token, err := c.currentToken(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, method, c.origin+apiPrefix+path, body)
	if err != nil {
		return fmt.Errorf("构造请求失败：%w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return wrapTransportError(err)
	}
	defer resp.Body.Close()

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
	var body struct {
		Error struct {
			Code      string `json:"code"`
			Message   string `json:"message"`
			Retryable bool   `json:"retryable"`
		} `json:"error"`
	}
	ae := &APIError{Status: status}
	if json.Unmarshal(data, &body) == nil && body.Error.Code != "" {
		ae.Code = body.Error.Code
		ae.Message = body.Error.Message
		ae.Retryable = body.Error.Retryable
		return ae
	}
	// 不是统一错误体（网关错误页等）：按状态码归类，不回显响应内容
	ae.Message = http.StatusText(status)
	switch {
	case status == http.StatusUnauthorized:
		ae.Code = CodeTokenInvalid
	case status >= 500:
		ae.Code = CodeUpstreamFailed
		ae.Retryable = true
	default:
		ae.Code = CodeInvalidRequest
	}
	return ae
}

var quoteEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\r", "", "\n", "")

func escapeQuotes(s string) string { return quoteEscaper.Replace(s) }
