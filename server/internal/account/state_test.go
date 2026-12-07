package account

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)

const testOrigin = "http://cloud.test"

func pend(state string, age time.Duration) Pending {
	return Pending{State: state, CodeVerifier: "verifier-" + state, CreatedAt: t0.Add(-age)}
}

func signedIn(token string, ttl time.Duration) SignedIn {
	return SignedIn{AccessToken: token, ExpiresAt: t0.Add(ttl), UserID: "1001", Email: "user@example.test", Origin: testOrigin}
}

// TestTransitionTable 把 Transition 文档里的转移表逐格测一遍：当前状态 × 事件，结果状态与拒绝原因都对。
func TestTransitionTable(t *testing.T) {
	live := pend("S", time.Minute) // 未过期
	stale := pend("S", PendingTTL) // 刚好到期，按过期算
	in := signedIn("T", time.Hour) // 未过期
	inExpired := signedIn("T", -time.Second)
	newSession := signedIn("NEW", time.Hour)

	cases := []struct {
		name    string
		cur     State
		ev      Event
		want    State // 比较类型和字段；LoginStarted 产生的 Pending 比较 State/Verifier/CreatedAt
		wantErr error
	}{
		// SignedOut
		{"未登录+发起登录", SignedOut{}, LoginStarted{"N", "V"}, Pending{State: "N", CodeVerifier: "V", CreatedAt: t0}, nil},
		{"未登录+回调到达", SignedOut{}, CallbackArrived{"S"}, SignedOut{}, ErrNoPending},
		{"未登录+换令牌成功", SignedOut{}, CallbackSucceeded{"S", newSession}, SignedOut{}, ErrNoPending},
		{"未登录+换令牌失败", SignedOut{}, CallbackFailed{"S"}, SignedOut{}, ErrNoPending},
		{"未登录+令牌被拒", SignedOut{}, TokenRejected{"T"}, SignedOut{}, nil},
		{"未登录+退出", SignedOut{}, LoggedOut{}, SignedOut{}, nil},
		{"未登录+过期", SignedOut{}, Expire{}, SignedOut{}, nil},

		// Pending，state 相符且未过期
		{"登录中+发起登录（换新 state）", live, LoginStarted{"N", "V"}, Pending{State: "N", CodeVerifier: "V", CreatedAt: t0}, nil},
		{"登录中+回调到达（放行）", live, CallbackArrived{"S"}, live, nil},
		{"登录中+换令牌成功", live, CallbackSucceeded{"S", newSession}, newSession, nil},
		{"登录中+换令牌失败（state 作废）", live, CallbackFailed{"S"}, SignedOut{}, nil},
		{"登录中+令牌被拒", live, TokenRejected{"T"}, live, nil},
		{"登录中+退出", live, LoggedOut{}, SignedOut{}, nil},
		{"登录中+过期（未到期，不变）", live, Expire{}, live, nil},

		// Pending，state 相符但已过期
		{"过期的登录中+发起登录", stale, LoginStarted{"N", "V"}, Pending{State: "N", CodeVerifier: "V", CreatedAt: t0}, nil},
		{"过期的登录中+回调到达", stale, CallbackArrived{"S"}, SignedOut{}, ErrPendingExpired},
		{"过期的登录中+换令牌成功", stale, CallbackSucceeded{"S", newSession}, SignedOut{}, ErrPendingExpired},
		{"过期的登录中+换令牌失败", stale, CallbackFailed{"S"}, SignedOut{}, ErrPendingExpired},
		{"过期的登录中+过期", stale, Expire{}, SignedOut{}, nil},

		// Pending，state 不符：进行中的登录原样保留
		{"登录中+错 state 到达", live, CallbackArrived{"X"}, live, ErrStateMismatch},
		{"登录中+错 state 成功", live, CallbackSucceeded{"X", newSession}, live, ErrStateMismatch},
		{"登录中+错 state 失败", live, CallbackFailed{"X"}, live, ErrStateMismatch},
		{"登录中+空 state 到达", live, CallbackArrived{""}, live, ErrStateMismatch},
		{"过期的登录中+错 state 到达（不动）", stale, CallbackArrived{"X"}, stale, ErrStateMismatch},

		// SignedIn：回调永远动不了它
		{"已登录+发起登录（拒绝）", in, LoginStarted{"N", "V"}, in, ErrAlreadySignedIn},
		{"已登录+陌生回调到达", in, CallbackArrived{"S"}, in, ErrNoPending},
		{"已登录+陌生换令牌成功", in, CallbackSucceeded{"S", newSession}, in, ErrNoPending},
		{"已登录+陌生换令牌失败", in, CallbackFailed{"S"}, in, ErrNoPending},
		{"已登录+同令牌被拒", in, TokenRejected{"T"}, SignedOut{}, nil},
		{"已登录+别的令牌被拒（迟到的旧请求）", in, TokenRejected{"OLD"}, in, nil},
		{"已登录+退出", in, LoggedOut{}, SignedOut{}, nil},
		{"已登录+过期（未到期，不变）", in, Expire{}, in, nil},

		// SignedIn 已过期
		{"已过期的登录+发起登录", inExpired, LoginStarted{"N", "V"}, Pending{State: "N", CodeVerifier: "V", CreatedAt: t0}, nil},
		{"已过期的登录+回调到达", inExpired, CallbackArrived{"S"}, inExpired, ErrNoPending},
		{"已过期的登录+同令牌被拒", inExpired, TokenRejected{"T"}, SignedOut{}, nil},
		{"已过期的登录+退出", inExpired, LoggedOut{}, SignedOut{}, nil},
		{"已过期的登录+过期", inExpired, Expire{}, SignedOut{}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Transition(c.cur, c.ev, t0)
			if !errors.Is(err, c.wantErr) || (c.wantErr == nil && err != nil) {
				t.Fatalf("err = %v, want %v", err, c.wantErr)
			}
			if fmt.Sprintf("%#v|%T", got, got) != fmt.Sprintf("%#v|%T", c.want, c.want) {
				t.Fatalf("next = %#v, want %#v", got, c.want)
			}
			// 字段也要对（GoString 会隐去令牌，所以单独比）
			if gp, ok := got.(Pending); ok {
				if wp := c.want.(Pending); gp != wp {
					t.Fatalf("pending 字段不符：%v vs %v", gp, wp)
				}
			}
			if gs, ok := got.(SignedIn); ok {
				if ws := c.want.(SignedIn); gs != ws {
					t.Fatalf("signedIn 字段不符：%v vs %v", gs, ws)
				}
			}
		})
	}
}

func TestStateReplayIsRejectedAfterUse(t *testing.T) {
	cur, err := Transition(SignedOut{}, LoginStarted{"S", "V"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	cur, err = Transition(cur, CallbackSucceeded{"S", signedIn("T", time.Hour)}, t0)
	if err != nil {
		t.Fatal(err)
	}
	// 同一个 state 再来一次：已登录，被拒，登录不变
	again, err := Transition(cur, CallbackArrived{"S"}, t0)
	if !errors.Is(err, ErrNoPending) || again.Kind() != KindSignedIn {
		t.Fatalf("重放：next=%v err=%v", again, err)
	}
}

func TestNilStateIsSignedOut(t *testing.T) {
	got, err := Transition(nil, LoginStarted{"N", "V"}, t0)
	if err != nil || got.Kind() != KindPending {
		t.Fatalf("got=%v err=%v", got, err)
	}
}

func TestEmptyStateNeverMatches(t *testing.T) {
	// 空 state 不能与一个空 state 的 Pending 相符（Pending 本身不该有空 state，但比较函数要稳）
	if stateEqual("", "") {
		t.Fatal("空串不应相等")
	}
}

func TestSecretsAreRedactedInFormatting(t *testing.T) {
	si := signedIn("super-secret-token", time.Hour)
	p := Pending{State: "secret-state", CodeVerifier: "secret-verifier", CreatedAt: t0}
	for _, s := range []string{
		fmt.Sprint(si), fmt.Sprintf("%v", si), fmt.Sprintf("%+v", si), fmt.Sprintf("%#v", si), fmt.Sprintf("%v", &si),
		fmt.Sprint(p), fmt.Sprintf("%+v", p), fmt.Sprintf("%#v", p),
	} {
		for _, secret := range []string{"super-secret-token", "secret-state", "secret-verifier"} {
			if strings.Contains(s, secret) {
				t.Fatalf("格式化输出泄露了 %q：%s", secret, s)
			}
		}
	}
}
