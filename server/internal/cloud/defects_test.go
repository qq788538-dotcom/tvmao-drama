package cloud

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// 验证者给出的缺陷复现，先失败后修。

type zeroReader struct{ n int64 }

func (z *zeroReader) Read(p []byte) (int, error) {
	if z.n <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > z.n {
		p = p[:z.n]
	}
	clear(p)
	z.n -= int64(len(p))
	return len(p), nil
}

func TestDefectUploadEarly413NoBrokenPipe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = http.ReadRequest(bufio.NewReader(c))
				body := `{"error":{"code":"FILE_TOO_LARGE","message":"x","retryable":false}}`
				_, _ = io.WriteString(c, "HTTP/1.1 413 Payload Too Large\r\nContent-Type: application/json\r\nContent-Length: 67\r\nConnection: close\r\n\r\n"+body)
				c.Close()
			}()
		}
	}()
	for i := 0; i < 20; i++ {
		_, err := newTestClient(t, "http://"+ln.Addr().String()).UploadTemp(context.Background(), "big", "", &zeroReader{60 << 20})
		if !IsCode(err, CodeFileTooLarge) {
			t.Fatalf("第 %d 次：err = %v，期望 FILE_TOO_LARGE", i, err)
		}
	}
}

func TestDefectBadOrigins(t *testing.T) {
	for _, bad := range []string{"https://host#frag", "https://host#", "https://host?", "https://user:pw@host", "https://user@host/"} {
		if _, err := NewClient(Options{Origin: bad}); err == nil {
			t.Errorf("%q 应被拒绝", bad)
		}
	}
}

func TestDefectOriginTrailingSlashRequestPath(t *testing.T) {
	var gotURI string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURI = r.RequestURI
		writeJSON(w, 200, `{"id":"u","email":"e","credits":1}`)
	}))
	defer srv.Close()
	if _, err := newTestClient(t, srv.URL+"/").Me(context.Background()); err != nil {
		t.Fatal(err)
	}
	if gotURI != "/api/v1/desktop/me" {
		t.Errorf("请求 URI = %q", gotURI)
	}
}

func TestDefectNoRedirectFollow(t *testing.T) {
	var otherAuth atomic.Value
	var otherHit atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		otherHit.Store(true)
		otherAuth.Store(r.Header.Get("Authorization"))
		writeJSON(w, 200, `{"id":"u","email":"e","credits":1}`)
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusFound)
	}))
	defer srv.Close()
	_, err := newTestClient(t, srv.URL).Me(context.Background())
	if err == nil {
		t.Fatal("3xx 应当作错误返回")
	}
	if otherHit.Load() {
		t.Errorf("不应跟随重定向，另一个端口收到了 Authorization=%v", otherAuth.Load())
	}
}

func TestDefectTokenCallbackBoundByTimeout(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		writeJSON(w, 200, `{"id":"u","email":"e","credits":1}`)
	}))
	defer srv.Close()
	c := newTestClient(t, srv.URL, func(o *Options) {
		o.Timeout = 20 * time.Millisecond
		o.Token = func(ctx context.Context) (string, error) {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(2 * time.Second):
				return testToken, nil
			}
		}
	})
	start := time.Now()
	_, err := c.Me(context.Background())
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("取令牌应受总时限约束：err=%v 耗时=%v", err, time.Since(start))
	}
	if hits.Load() != 0 {
		t.Errorf("超时后不应发请求")
	}
}

func TestDefectErrorTextOmitsCloudMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 401, `{"error":{"code":"TOKEN_INVALID","message":"bad token `+testToken+`","retryable":false}}`)
	}))
	defer srv.Close()
	_, err := newTestClient(t, srv.URL).Me(context.Background())
	if err == nil || strings.Contains(err.Error(), testToken) {
		t.Fatalf("Error() 不应带出云端 message：%v", err)
	}
	var ae *APIError
	if !errors.As(err, &ae) || !strings.Contains(ae.Message, testToken) || ae.Code != "TOKEN_INVALID" || ae.Status != 401 {
		t.Errorf("Message 字段仍应保留给调用方：%+v", ae)
	}
}

func TestDefectNonJSONStatusMapping(t *testing.T) {
	cases := []struct {
		status int
		code   string
		retry  bool
	}{
		{429, "RATE_LIMITED", true},
		{503, "UPSTREAM_UNAVAILABLE", true},
		{402, "UNKNOWN_ERROR", false},
	}
	for _, tc := range cases {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, tc.status, "oops") }))
		_, err := newTestClient(t, srv.URL).Me(context.Background())
		srv.Close()
		var ae *APIError
		if !errors.As(err, &ae) || ae.Code != tc.code || ae.Retryable != tc.retry {
			t.Errorf("status %d：err=%v，期望 %s retryable=%v", tc.status, err, tc.code, tc.retry)
		}
	}
}
