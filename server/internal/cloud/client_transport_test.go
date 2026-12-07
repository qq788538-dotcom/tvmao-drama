package cloud

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
)

type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// 任何 3xx 都稳定返回 ErrUnexpectedRedirect：响应体读不出来、Location 格式错误、没有 Location 都一样，错误文本不含 Location。
func TestRedirectAlwaysUnexpected(t *testing.T) {
	cases := []struct {
		name   string
		status int
		loc    string
		body   io.Reader
	}{
		{"响应体读取失败", 302, "https://other.test/SECRET-LOC", iotest.ErrReader(io.ErrUnexpectedEOF)},
		{"Location 格式错误", 302, "/bad%SECRET-LOC", strings.NewReader("")},
		{"Location 不是合法 URL", 308, "http://[::1SECRET-LOC", strings.NewReader("x")},
		{"没有 Location", 300, "", strings.NewReader("")},
		{"没有 Location 且体读取失败", 301, "", iotest.ErrReader(io.ErrUnexpectedEOF)},
	}
	for _, tc := range cases {
		hc := &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
			h := http.Header{}
			if tc.loc != "" {
				h.Set("Location", tc.loc)
			}
			return &http.Response{StatusCode: tc.status, Header: h, Body: io.NopCloser(tc.body), Request: r}, nil
		})}
		_, err := newTestClient(t, "http://cloud.test", func(o *Options) { o.HTTPClient = hc }).Me(context.Background())
		if !errors.Is(err, ErrUnexpectedRedirect) {
			t.Errorf("%s：err = %v，期望 ErrUnexpectedRedirect", tc.name, err)
			continue
		}
		if strings.Contains(err.Error(), "SECRET-LOC") || strings.Contains(err.Error(), "bad%") {
			t.Errorf("%s：错误文本不应含 Location：%v", tc.name, err)
		}
	}
}

// error.code 要符合形状（大写字母、数字、下划线，最多 64 个字符），否则归为 UNKNOWN_ERROR，不进入 Error()。
func TestErrorCodeShapeWhitelist(t *testing.T) {
	good := []string{"TOKEN_INVALID", "BRAND_NEW_CODE_2", "A", strings.Repeat("A", 64)}
	bad := []string{testToken, "token_invalid", "TOKEN INVALID", "TOKEN-INVALID", "令牌无效", strings.Repeat("A", 65), "A\nB", "A\"B"}
	run := func(code string) *APIError {
		b, _ := json.Marshal(map[string]any{"error": map[string]any{"code": code, "message": "m", "retryable": true}})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 418, string(b)) }))
		defer srv.Close()
		_, err := newTestClient(t, srv.URL).Me(context.Background())
		var ae *APIError
		if !errors.As(err, &ae) {
			t.Fatalf("code %q：err = %v", code, err)
		}
		return ae
	}
	for _, code := range good {
		if ae := run(code); ae.Code != code {
			t.Errorf("合法形状的码 %q 被改成了 %q", code, ae.Code)
		}
	}
	for _, code := range bad {
		ae := run(code)
		if ae.Code != CodeUnknownError || ae.Status != 418 || !ae.Retryable || ae.Message != "m" {
			t.Errorf("码 %q：%+v，期望 UNKNOWN_ERROR 且保留状态、retryable、message", code, ae)
		}
		if strings.Contains(ae.Error(), code) {
			t.Errorf("码 %q 不应进入 Error()：%s", code, ae.Error())
		}
	}
}

// 错误体是合法 JSON 且带 error 对象时，code 为空、缺失或类型不符一律归 UNKNOWN_ERROR，保留状态码和 retryable；
// 只有响应体不是契约错误体（非 JSON、没有 error 对象）时才按状态码推断。
func TestErrorBodyWithoutUsableCode(t *testing.T) {
	cases := []struct {
		name, body string
		status     int
		wantCode   string
		wantRetry  bool
	}{
		{"显式空 code", `{"error":{"code":"","message":"m","retryable":true}}`, 401, CodeUnknownError, true},
		{"缺 code", `{"error":{"message":"m","retryable":true}}`, 401, CodeUnknownError, true},
		{"code 是 null", `{"error":{"code":null,"message":"m","retryable":true}}`, 401, CodeUnknownError, true},
		{"空的 error 对象", `{"error":{}}`, 401, CodeUnknownError, false},
		{"code 不是字符串", `{"error":{"code":42,"message":"m","retryable":true}}`, 401, CodeUnknownError, true},
		{"非 JSON", `<html>bad gateway</html>`, 401, CodeTokenInvalid, false},
		{"非 JSON 的 503", `<html>down</html>`, 503, CodeUpstreamUnavailable, true},
		{"没有 error 对象", `{"message":"x"}`, 401, CodeTokenInvalid, false},
		{"error 是字符串", `{"error":"boom"}`, 429, CodeRateLimited, true},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, tc.status, tc.body) }))
		_, err := newTestClient(t, srv.URL).Me(context.Background())
		srv.Close()
		var ae *APIError
		if !errors.As(err, &ae) {
			t.Errorf("%s：err = %v", tc.name, err)
			continue
		}
		if ae.Code != tc.wantCode || ae.Status != tc.status || ae.Retryable != tc.wantRetry {
			t.Errorf("%s：%+v，期望 code=%s status=%d retryable=%v", tc.name, ae, tc.wantCode, tc.status, tc.wantRetry)
		}
	}
}

// 在复用连接上发出请求、对端读完后不回响应直接断开。记录对端各收到几次请求。
// 用 net.Pipe 做内存连接，不监听端口。
func countResends(t *testing.T, call func(c *Client) error) (reqs int, err error) {
	t.Helper()
	var mu sync.Mutex
	var dials int
	serve := func(c net.Conn, idx int) {
		defer c.Close()
		br := bufio.NewReader(c)
		for {
			req, rerr := http.ReadRequest(br)
			if rerr != nil {
				return
			}
			b, _ := io.ReadAll(req.Body)
			_ = b
			if req.URL.Path == "/api/v1/desktop/models" {
				body := `{"models":[]}`
				fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
				continue
			}
			mu.Lock()
			reqs++
			mu.Unlock()
			if idx == 1 {
				return // 读完整个请求，响应头发出前断开
			}
			body := `{"id":"1001","email":"a@b.test","balanceCredits":990,"modelId":"m1","credits":10}`
			fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
		}
	}
	tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		cc, sc := net.Pipe()
		mu.Lock()
		dials++
		idx := dials
		mu.Unlock()
		go serve(sc, idx)
		return cc, nil
	}}
	defer tr.CloseIdleConnections()
	c := newTestClient(t, "http://cloud.test", func(o *Options) { o.HTTPClient = &http.Client{Transport: tr} })
	if _, merr := c.Models(context.Background()); merr != nil { // 先建立一条可复用的连接
		t.Fatal(merr)
	}
	err = call(c)
	mu.Lock()
	defer mu.Unlock()
	return reqs, err
}

// 刻画 net/http 的实际行为：复用连接被对端关闭时，GET 会被连接层重发，不带幂等键的 POST 不会。
func TestConnectionLevelResendByMethod(t *testing.T) {
	reqs, err := countResends(t, func(c *Client) error { _, err := c.Me(context.Background()); return err })
	if err != nil || reqs != 2 {
		t.Errorf("无键 GET：对端收到 %d 个请求，err = %v，期望 2 个且成功", reqs, err)
	}
	reqs, err = countResends(t, func(c *Client) error {
		_, err := c.Estimate(context.Background(), EstimateRequest{ModelID: "m1", Inputs: map[string]any{"prompt": "cat"}})
		return err
	})
	if err == nil || reqs != 1 {
		t.Errorf("无键 POST：对端收到 %d 个请求，err = %v，期望 1 个且返回网络错误", reqs, err)
	}
}

type postRecord struct {
	idemHeader, body string
}

// net/http 在复用的空闲连接被对端关闭时，会把带 Idempotency-Key 的 POST 在连接层重发一次。
// 应用层没有重试，但云端会收到两次请求：两次的幂等键和请求体必须相同，云端靠键去重。
// 这里用 net.Pipe 做内存连接，不监听端口。
func TestSubmitConnectionLevelResendKeepsKeyAndBody(t *testing.T) {
	var mu sync.Mutex
	var posts []postRecord
	var dials int
	reply := func(c net.Conn, body string) {
		fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", len(body), body)
	}
	serve := func(c net.Conn, idx int) {
		defer c.Close()
		br := bufio.NewReader(c)
		for {
			req, err := http.ReadRequest(br)
			if err != nil {
				return
			}
			b, _ := io.ReadAll(req.Body)
			if req.Method != http.MethodPost {
				reply(c, `{"id":"1001","email":"a@b.test","balanceCredits":990}`)
				continue
			}
			mu.Lock()
			posts = append(posts, postRecord{req.Header.Get("Idempotency-Key"), string(b)})
			mu.Unlock()
			if idx == 1 {
				return // 第一条连接：读完整个 POST，响应头发出前断开
			}
			reply(c, genJSON("processing"))
		}
	}
	tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		cc, sc := net.Pipe()
		mu.Lock()
		dials++
		idx := dials
		mu.Unlock()
		go serve(sc, idx)
		return cc, nil
	}}
	defer tr.CloseIdleConnections()
	c := newTestClient(t, "http://cloud.test", func(o *Options) { o.HTTPClient = &http.Client{Transport: tr} })
	if _, err := c.Me(context.Background()); err != nil { // 先建立一条可复用的连接
		t.Fatal(err)
	}
	g, err := c.SubmitGeneration(context.Background(), SubmitRequest{ModelID: "m1", Inputs: map[string]any{"prompt": "cat"}, IdempotencyKey: "resend-1"})
	if err != nil || g.ID != "5001" {
		t.Fatalf("SubmitGeneration = %+v, %v", g, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(posts) != 2 {
		t.Fatalf("连接层应重发一次，云端收到 %d 个 POST", len(posts))
	}
	if posts[0].idemHeader != "resend-1" || posts[0] != posts[1] || !strings.Contains(posts[0].body, `"prompt":"cat"`) {
		t.Errorf("两次请求的幂等键和请求体必须相同：%+v", posts)
	}
}

// 契约错误码表里的码与客户端常量一一对应（UNKNOWN_ERROR 是客户端自己的码，不在表里）。
func TestContractErrorTableMatchesConstants(t *testing.T) {
	doc, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "cloud-contract.md"))
	if err != nil {
		t.Fatal(err)
	}
	var inDoc []string
	for _, m := range regexp.MustCompile("(?m)^\\| `([A-Z_]+)` \\| \\d{3} \\| (?:true|false) \\|").FindAllStringSubmatch(string(doc), -1) {
		inDoc = append(inDoc, m[1])
	}
	want := []string{
		CodeTokenInvalid, CodeTokenExpired, CodeTokenRevoked, CodeAudienceDenied, CodeInsufficientBalance, CodeModelNotFound,
		CodeGenerationNotFound, CodeNotFound, CodeInvalidRequest, CodeCodeInvalid, CodeFileTooLarge, CodeIdempotencyKeyReused,
		CodeIdempotencyInProgress, CodeRateLimited, CodeUpstreamFailed, CodeUpstreamUnavailable,
	}
	sort.Strings(inDoc)
	sort.Strings(want)
	if !slices.Equal(inDoc, want) {
		t.Errorf("契约错误码表与客户端常量不一致：\n契约 %v\n常量 %v", inDoc, want)
	}
}
