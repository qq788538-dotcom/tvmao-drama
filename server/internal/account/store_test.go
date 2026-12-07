package account

import (
	"strings"
	"testing"
	"time"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/db/dbtest"
)

func TestEncodeDecodeRoundTrip(t *testing.T) {
	for _, st := range []State{
		pend("S", time.Minute),
		signedIn("T", time.Hour),
	} {
		raw, err := encode(st)
		if err != nil {
			t.Fatal(err)
		}
		got, err := decode(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got.Kind() != st.Kind() {
			t.Fatalf("kind = %s, want %s", got.Kind(), st.Kind())
		}
		switch w := st.(type) {
		case Pending:
			g := got.(Pending)
			if g.State != w.State || g.CodeVerifier != w.CodeVerifier || !g.CreatedAt.Equal(w.CreatedAt) {
				t.Fatalf("pending = %v", g)
			}
		case SignedIn:
			g := got.(SignedIn)
			if g.AccessToken != w.AccessToken || !g.ExpiresAt.Equal(w.ExpiresAt) || g.UserID != w.UserID || g.Email != w.Email {
				t.Fatalf("signedIn = %v", g)
			}
		}
	}
	if raw, _ := encode(SignedOut{}); raw != "" {
		t.Fatalf("signedOut 不该存，得到 %q", raw)
	}
	if st, err := decode(""); err != nil || st.Kind() != KindSignedOut {
		t.Fatalf("空串应是未登录：%v %v", st, err)
	}
}

func TestDecodeRejectsBadRecords(t *testing.T) {
	for _, raw := range []string{
		"not json",
		`{"kind":"mystery"}`,
		`{"kind":"signedIn","accessToken":"tok"}`,
		`{"kind":"signedIn","accessToken":"tok","expiresAt":"2026-12-07T08:00:00Z"}`,
		`{"kind":"pending","state":"s"}`,
	} {
		_, err := decode(raw)
		if err == nil {
			t.Errorf("%q 应该解析失败", raw)
		} else if strings.Contains(err.Error(), "tok") {
			t.Errorf("错误文本不得回显记录内容：%v", err)
		}
	}
}

// 真实的加密库：重启（重新构造 Service）后仍是已登录；退出后键被删除。
func TestSQLStoreSurvivesRestart(t *testing.T) {
	conn := dbtest.Open(t)
	store := NewSQLStore(conn)
	now := func() time.Time { return t0 }

	svc := New(store, 5000, now)
	if _, err := svc.apply(LoginStarted{"S", "V"}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.apply(CallbackSucceeded{"S", signedIn("TOK", time.Hour)}); err != nil {
		t.Fatal(err)
	}

	again := New(NewSQLStore(conn), 5000, now)
	si, ok := again.current().(SignedIn)
	if !ok || si.AccessToken != "TOK" || si.Email != "user@example.test" {
		t.Fatalf("重启后应仍是已登录，得到 %v", again.current())
	}

	if err := again.Logout(); err != nil {
		t.Fatal(err)
	}
	if v, _ := store.Get(SessionKey); v != "" {
		t.Fatalf("退出后会话应被删除，还剩 %d 字节", len(v))
	}
	if New(NewSQLStore(conn), 5000, now).current().Kind() != KindSignedOut {
		t.Fatal("退出后重启应是未登录")
	}
}

func TestCorruptSessionStartsSignedOut(t *testing.T) {
	conn := dbtest.Open(t)
	store := NewSQLStore(conn)
	if err := store.Set(SessionKey, `{"kind":"signedIn","accessToken":"leaky-token"`); err != nil {
		t.Fatal(err)
	}
	svc := New(store, 5000, func() time.Time { return t0 })
	if svc.current().Kind() != KindSignedOut {
		t.Fatal("损坏的记录应按未登录处理")
	}
}
