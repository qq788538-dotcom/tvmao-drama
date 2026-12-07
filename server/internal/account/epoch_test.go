package account

import (
	"context"
	"testing"
	"time"
)

func epochOf(t *testing.T, s *Service) uint64 {
	t.Helper()
	_, _, e, _ := s.IdentityEpoch()
	return e
}

// 登录身份发生任何变化（登录成功、退出、令牌被拒、过期、云端地址变化）世代号都加一；没变化不加。
func TestIdentityEpochBumpsOnEveryIdentityChange(t *testing.T) {
	f := newFixture(t)
	e0 := epochOf(t, f.svc)
	if epochOf(t, f.svc) != e0 {
		t.Fatal("没有变化不该加")
	}

	f.login(t)
	e1 := epochOf(t, f.svc)
	if e1 <= e0 {
		t.Fatalf("登录成功应加: %d→%d", e0, e1)
	}
	if uid, _, e, ok := f.svc.IdentityEpoch(); !ok || uid != "1001" || e != e1 {
		t.Fatalf("已登录应给出身份和同一个世代: %q %d %v", uid, e, ok)
	}
	if epochOf(t, f.svc) != e1 {
		t.Fatal("读取不该加")
	}

	if err := f.svc.Logout(); err != nil {
		t.Fatal(err)
	}
	e2 := epochOf(t, f.svc)
	if e2 <= e1 {
		t.Fatalf("退出应加: %d→%d", e1, e2)
	}
	if _, _, _, ok := f.svc.IdentityEpoch(); ok {
		t.Fatal("退出后不该有身份")
	}

	f.login(t)
	e3 := epochOf(t, f.svc)
	tok, _ := f.svc.Token(context.Background())
	f.svc.RejectToken("desk_OLD_TOKEN")
	if epochOf(t, f.svc) != e3 {
		t.Fatal("别的令牌被拒不改变身份，不该加")
	}
	f.svc.RejectToken(tok)
	e4 := epochOf(t, f.svc)
	if e4 <= e3 {
		t.Fatalf("令牌被拒应加: %d→%d", e3, e4)
	}

	f.login(t)
	e5 := epochOf(t, f.svc)
	f.svc.SetOrigin("http://other.test")
	e6 := epochOf(t, f.svc)
	if e6 <= e5 {
		t.Fatalf("云端地址变化应加: %d→%d", e5, e6)
	}
	f.svc.SetOrigin(testOrigin)

	f.login(t)
	e7 := epochOf(t, f.svc)
	*f.now = f.now.Add(2 * time.Hour)
	e8 := epochOf(t, f.svc)
	if e8 <= e7 {
		t.Fatalf("过期应加: %d→%d", e7, e8)
	}
}
