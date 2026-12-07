package account

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/db/dbtest"
)

// 规范化只有一个出口：scheme、host 小写，去掉与 scheme 对应的默认端口，去尾斜杠；
// 主机名只接受 ASCII，不合法的返回空串。
func TestNormalizeOrigin(t *testing.T) {
	cases := []struct{ in, want string }{
		{"http://cloud.test", "http://cloud.test"},
		{"HTTP://Cloud.Test/", "http://cloud.test"},
		{"  https://cloud.test  ", "https://cloud.test"},
		{"http://cloud.test:80", "http://cloud.test"},
		{"http://cloud.test:80/", "http://cloud.test"},
		{"https://cloud.test:443", "https://cloud.test"},
		{"https://cloud.test:443/", "https://cloud.test"},
		{"http://cloud.test:443", "http://cloud.test:443"},
		{"https://cloud.test:80", "https://cloud.test:80"},
		{"http://cloud.test:8080", "http://cloud.test:8080"},
		{"http://cloud.test:08080", "http://cloud.test:8080"},
		{"http://127.0.0.1:80", "http://127.0.0.1"},
		{"http://127.0.0.1:5000", "http://127.0.0.1:5000"},
		{"http://[::1]", "http://[::1]"},
		{"http://[::1]:80", "http://[::1]"},
		{"http://[::1]:8080", "http://[::1]:8080"},
		{"https://[2001:DB8::1]:443/", "https://[2001:db8::1]"},
		{"https://[2001:DB8::1]:8443", "https://[2001:db8::1]:8443"},
		{"https://xn--i-9bb.example.test", "https://xn--i-9bb.example.test"},
		{"https://i.example.test", "https://i.example.test"},

		{"", ""},
		{"cloud.test", ""},
		{"ftp://cloud.test", ""},
		{"https://İ.example.test", ""},
		{"https://i̇.example.test", ""},
		{"https://例え.test", ""},
		{"https://i%C4%B1.example.test", ""},
		{"https://cloud.test/api", ""},
		{"https://cloud.test?x=1", ""},
		{"https://cloud.test#x", ""},
		{"https://user:pw@cloud.test", ""},
		{"https://cloud.test:0", ""},
		{"https://cloud.test:99999", ""},
		{"https://cloud.test:abc", ""},
		{"https://[fe80::1%25eth0]", ""},
	}
	for _, c := range cases {
		if got := NormalizeOrigin(c.in); got != c.want {
			t.Errorf("NormalizeOrigin(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// 补写或省略默认端口、大小写、尾斜杠都是同一个云端：重启后保持登录。
func TestSameCloudWrittenDifferentlyStaysSignedIn(t *testing.T) {
	pairs := []struct{ signed, restart string }{
		{"http://cloud.test", "http://cloud.test:80"},
		{"http://cloud.test:80", "http://cloud.test"},
		{"https://cloud.test", "https://cloud.test:443"},
		{"https://cloud.test:443/", "https://cloud.test"},
		{"https://cloud.test", "HTTPS://Cloud.Test/"},
		{"http://[::1]:8080", "http://[::1]:8080/"},
		{"http://[::1]", "http://[::1]:80"},
		{"https://[2001:db8::1]", "https://[2001:DB8::1]:443/"},
	}
	for _, p := range pairs {
		f := newFixture(t)
		f.svc.SetOrigin(p.signed)
		f.login(t)
		svc, _ := f.restart(p.restart)
		if _, err := svc.Token(context.Background()); err != nil {
			t.Errorf("%s 登录后改成 %s，应保持已登录：%v", p.signed, p.restart, err)
		}
		if st := svc.View(context.Background()).Status; st != KindSignedIn {
			t.Errorf("%s -> %s：状态 = %s，应是 signedIn", p.signed, p.restart, st)
		}
	}
}

// 实际连到不同主机（或不同端口）的地址，不能共用会话。
func TestDifferentCloudsDoNotShareSession(t *testing.T) {
	pairs := []struct{ signed, restart string }{
		{"https://i.example.test", "https://İ.example.test"},
		{"https://İ.example.test", "https://i.example.test"},
		{"https://i.example.test", "https://xn--i-9bb.example.test"},
		{"http://cloud.test", "http://cloud.test:8080"},
		{"http://cloud.test", "https://cloud.test"},
		{"https://cloud.test", "https://cloud.test:80"},
		{"http://[::1]:8080", "http://[::1]:8081"},
	}
	for _, p := range pairs {
		f := newFixture(t)
		f.svc.SetOrigin(p.signed)
		f.login(t)
		svc, _ := f.restart(p.restart)
		if tok, err := svc.Token(context.Background()); err == nil || tok != "" {
			t.Errorf("%s 登录后改成 %s，不得交出令牌：%q %v", p.signed, p.restart, tok, err)
		}
		if st := svc.View(context.Background()).Status; st != KindSignedOut {
			t.Errorf("%s -> %s：状态 = %s，应是 signedOut", p.signed, p.restart, st)
		}
	}
}

// 含非 ASCII 主机名的配置当作未配置：不连、不探测、不签发。
func TestWireTreatsNonASCIIHostAsUnconfigured(t *testing.T) {
	for _, origin := range []string{"https://İ.example.test", "https://i.example.test:443/İ", "https://例え.test"} {
		t.Setenv(cloud.OriginEnv, origin)
		s := Wire(dbtest.Open(t), 5000)
		if s.Configured() {
			t.Errorf("%q 应按未配置处理", origin)
		}
		if s.probe != nil {
			t.Errorf("%q 未配置时不应有探测", origin)
		}
		if v := s.View(context.Background()); v.Configured {
			t.Errorf("%q：视图应是未配置", origin)
		}
	}
}

// 比较用的、探测用的、cloud.Client 实际用的是同一个规范化结果。
func TestWireUsesOneNormalizedOriginEverywhere(t *testing.T) {
	var probed atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probed.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)

	raw := "HTTP://" + strings.ToUpper(u.Host) + "/"
	t.Setenv(cloud.OriginEnv, raw)
	s := Wire(dbtest.Open(t), 5000)
	want := "http://" + u.Host
	if s.origin != want {
		t.Fatalf("会话比较用的地址 = %q, want %q", s.origin, want)
	}
	loginURL, err := s.Cloud().(*cloud.Client).LoginURL(s.RedirectURI(), "st", "ch")
	if err != nil || !strings.HasPrefix(loginURL, want+"/") {
		t.Fatalf("cloud.Client 用的地址与会话比较不一致：%q %v", loginURL, err)
	}
	if s.probe == nil {
		t.Fatal("已配置应有探测")
	}
	if err := s.probe(context.Background()); err != nil || probed.Load() != 1 {
		t.Fatalf("探测应连到同一个地址：%v，请求 %d 次", err, probed.Load())
	}

	t.Setenv(cloud.OriginEnv, "http://Cloud.Test:80/")
	s = Wire(dbtest.Open(t), 5000)
	loginURL, _ = s.Cloud().(*cloud.Client).LoginURL(s.RedirectURI(), "st", "ch")
	if s.origin != "http://cloud.test" || !strings.HasPrefix(loginURL, "http://cloud.test/") {
		t.Fatalf("默认端口应被去掉：会话 %q，登录地址 %q", s.origin, loginURL)
	}
}
