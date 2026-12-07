package account

import (
	"context"
	"testing"
	"time"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
)

func tokenErr(code string) error {
	return &cloud.APIError{Status: 401, Code: code}
}

// Identity 只给出用户 ID、云端地址和是否已登录，不含令牌，也不访问云端。
func TestIdentity(t *testing.T) {
	f := newFixture(t)
	if _, _, ok := f.svc.Identity(); ok {
		t.Fatal("未登录不应有身份")
	}
	f.login(t)
	f.cloud.me = func() (*cloud.User, error) { t.Fatal("Identity 不该访问云端"); return nil, nil }
	uid, origin, ok := f.svc.Identity()
	if !ok || uid != "1001" || origin != testOrigin {
		t.Fatalf("got %q %q %v", uid, origin, ok)
	}
	// 令牌过期后和未登录一样。
	*f.now = f.now.Add(2 * time.Hour)
	if _, _, ok := f.svc.Identity(); ok {
		t.Fatal("令牌过期后不应再有身份")
	}
}

// 云端地址换了之后，旧会话不再给出身份。
func TestIdentityForeignOriginIsSignedOut(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	f.svc.SetOrigin("http://other.test")
	if _, _, ok := f.svc.Identity(); ok {
		t.Fatal("别的云端签发的会话不应给出身份")
	}
}

func TestRejectTokenSignsOutOnlyWhenStillCurrent(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	tok, err := f.svc.Token(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	// 迟到的旧令牌不能踢掉当前会话。
	f.svc.RejectToken("desk_OLD_TOKEN")
	if _, _, ok := f.svc.Identity(); !ok {
		t.Fatal("别的令牌被拒不应让当前会话退出")
	}
	f.svc.RejectToken(tok)
	if _, _, ok := f.svc.Identity(); ok {
		t.Fatal("当前令牌被拒后应回到未登录")
	}
	v := f.svc.View(context.Background())
	if v.Status != KindSignedOut || v.Notice == "" {
		t.Fatalf("应显示未登录和原因: %+v", v)
	}
	if _, err := f.svc.Token(context.Background()); err == nil {
		t.Fatal("退出后不应再交出令牌")
	}
}

func TestRejectOnAuthErrorOnlyForTokenCodes(t *testing.T) {
	for code, wantOut := range map[string]bool{
		cloud.CodeTokenInvalid:        true,
		cloud.CodeTokenExpired:        true,
		cloud.CodeTokenRevoked:        true,
		cloud.CodeUpstreamUnavailable: false,
		cloud.CodeRateLimited:         false,
		cloud.CodeModelNotFound:       false,
	} {
		f := newFixture(t)
		f.login(t)
		tok, _ := f.svc.Token(context.Background())
		got := f.svc.RejectOnAuthError(tok, tokenErr(code))
		if got != wantOut {
			t.Errorf("%s: RejectOnAuthError=%v want %v", code, got, wantOut)
		}
		_, _, signedIn := f.svc.Identity()
		if signedIn == wantOut {
			t.Errorf("%s: signedIn=%v 与预期相反", code, signedIn)
		}
	}
	f := newFixture(t)
	f.login(t)
	tok, _ := f.svc.Token(context.Background())
	if f.svc.RejectOnAuthError(tok, nil) {
		t.Fatal("nil 错误不应退出")
	}
}
