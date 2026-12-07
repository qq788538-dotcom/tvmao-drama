package account

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
)

// gatedStore 的 Delete 先通知「已进入」，再等放行，用来把 DELETE 停在处理中。
type gatedStore struct {
	*memStore
	entered chan struct{}
	release chan struct{}
}

func (g *gatedStore) Delete(k string) error {
	g.entered <- struct{}{}
	<-g.release
	return g.memStore.Delete(k)
}

// DELETE 处理期间到达的 GET，在 DELETE 完成后返回时不得带旧身份，也不得去问云端要旧令牌的余额。
func TestViewArrivingDuringLogoutDoesNotReturnOldIdentity(t *testing.T) {
	f := newFixture(t)
	f.login(t)
	g := &gatedStore{memStore: f.store, entered: make(chan struct{}, 1), release: make(chan struct{})}
	f.svc.store = g

	var meCalls int
	var mu sync.Mutex
	f.cloud.me = func() (*cloud.User, error) {
		mu.Lock()
		meCalls++
		mu.Unlock()
		return &cloud.User{ID: "1001", Email: "user@example.test", BalanceCredits: 1000}, nil
	}

	logoutDone := make(chan error, 1)
	go func() { logoutDone <- f.svc.Logout() }()
	<-g.entered

	viewDone := make(chan View, 1)
	go func() { viewDone <- f.svc.View(context.Background()) }()
	select {
	case v := <-viewDone:
		t.Fatalf("DELETE 还在处理时 GET 不应先返回旧身份：%+v", v)
	case <-time.After(100 * time.Millisecond):
	}
	close(g.release)
	if err := <-logoutDone; err != nil {
		t.Fatal(err)
	}
	v := <-viewDone
	if v.Status != KindSignedOut || v.Email != "" || v.UserID != "" || v.BalanceAvailable {
		t.Fatalf("DELETE 完成后 GET 应是未登录：%+v", v)
	}
	mu.Lock()
	defer mu.Unlock()
	if meCalls != 0 {
		t.Fatalf("退出后不得再用旧令牌问云端：%d 次", meCalls)
	}
}
