package models

import (
	"errors"
	"testing"
	"time"
)

type gateSource struct {
	st  ModeState
	err error
}

func (g gateSource) UpstreamMode() (ModeState, error) { return g.st, g.err }
func (gateSource) Get(string) (string, error)         { return "", nil }

func modeSt(m UpstreamMode) ModeState { return ModeState{ModeDecision: ModeDecision{Mode: m}} }

// 三态：确定自填、确定云端、其余一律无法确定（读失败、模式值不认识）。
func TestGateOfThreeStates(t *testing.T) {
	for name, tc := range map[string]struct {
		st   ModeState
		err  error
		want SubmitGate
	}{
		"自填":          {modeSt(ModeCustom), nil, GateCustom},
		"云端":          {modeSt(ModeCloud), nil, GateCloud},
		"读失败":         {ModeState{}, errors.New("db"), GateUnknown},
		"读失败但带着自填的值":  {modeSt(ModeCustom), errors.New("db"), GateUnknown},
		"读失败但带着云端的值":  {modeSt(ModeCloud), errors.New("db"), GateUnknown},
		"没有值（来源出了问题）": {ModeState{}, nil, GateUnknown},
		"不认识的值":       {modeSt("weird"), nil, GateUnknown},
	} {
		if got := GateOf(tc.st, tc.err); got != tc.want {
			t.Errorf("%s: got %v want %v", name, got, tc.want)
		}
	}
}

func TestGateErrors(t *testing.T) {
	if GateCustom.Err() != nil {
		t.Fatal("自填放行")
	}
	if !errors.Is(GateCloud.Err(), ErrCloudModeUnsupported) {
		t.Fatal("云端应是云端模式错误")
	}
	if !errors.Is(GateUnknown.Err(), ErrUpstreamModeUnknown) || errors.Is(GateUnknown.Err(), ErrCloudModeUnsupported) {
		t.Fatal("无法确定应是自己的错误，不能说成云端模式")
	}
}

func TestReadGate(t *testing.T) {
	if ReadGate(nil) != GateCustom || ReadGate(struct{}{}) != GateCustom {
		t.Fatal("没带模式来源的设置一律是自填（与加上游模式之前一致）")
	}
	if ReadGate(gateSource{st: modeSt(ModeCloud)}) != GateCloud {
		t.Fatal("云端")
	}
	if CheckSubmitGate(gateSource{err: errors.New("db")}) == nil {
		t.Fatal("读失败不能放行")
	}
	// 套了 GlobalWithKey 之后闸仍然看得到底层的模式来源。
	if ReadGate(GlobalWithKey(gateSource{st: modeSt(ModeCloud)}, nil)) != GateCloud {
		t.Fatal("包一层之后应仍是云端")
	}
}

// ResolveUpstream 在模式读不出来时不退回自填：返回可识别的 ErrUpstreamModeUnknown。
func TestResolveUpstreamModeUnknownIsNotCustom(t *testing.T) {
	_, err := ResolveUpstream(nil, gateSource{err: errors.New("db")})
	if !errors.Is(err, ErrUpstreamModeUnknown) {
		t.Fatalf("got %v", err)
	}
}

func TestCustomSince(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	if got, ok, err := CustomSince(mapSettings{SettingUpstreamCustomSince: now.Format(time.RFC3339)}); err != nil || !ok || !got.Equal(now) {
		t.Fatalf("%v %v %v", got, ok, err)
	}
	// 没有这条记录：不是错误，也没有暂停。
	for _, none := range []mapSettings{{}, {SettingUpstreamCustomSince: ""}, {SettingUpstreamCustomSince: "  "}} {
		if _, ok, err := CustomSince(none); ok || err != nil {
			t.Errorf("%v 应是没有记录, ok=%v err=%v", none, ok, err)
		}
	}
	// 值解析不了：是错误，不能当成没有记录。
	for _, bad := range []string{"yesterday", "2020-01-02 03:04:05"} {
		if _, ok, err := CustomSince(mapSettings{SettingUpstreamCustomSince: bad}); ok || err == nil {
			t.Errorf("%q 应报错, ok=%v err=%v", bad, ok, err)
		}
	}
	if _, ok, err := CustomSince(nil); ok || err != nil {
		t.Fatal("nil")
	}
}
