package models

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// 提交闸：「现在能不能按自填网关提交」的唯一判定。
//
// 所有会建任务、或在云端模式下会连上游的入口（生成的 Submit 和 SubmitTx、画布提交、去字幕、转高清、转白模、后处理预估、
// CLI 运行节点和合规提交、Agent 工具、剧本提交、Seedance 合规提交……）只调 CheckSubmitGate 或 GateOf，不各写各的判断。
// 读模式出错、模式初始化还没成功，一律是 GateUnknown：拒绝，绝不当成自填放行。
// cmd/sidecar 的 TestSubmitGate* 用一张入口表对三种状态逐个断言；TestTaskCreationSitesAreCovered 盯着新增的建任务点。

// SubmitGate 是提交闸的三态结果。
type SubmitGate int

const (
	// GateCustom：模式确定是自填，可以按自填提交。
	GateCustom SubmitGate = iota
	// GateCloud：模式确定是云端，本版本不接受任何生成任务（HTTP 409，说明让用户切回自填）。
	GateCloud
	// GateUnknown：模式读不出来（读库失败、初始化还没成功）或值不认识，什么都不做（HTTP 503，可重试）。
	GateUnknown
)

// GateOf 是唯一的判定函数：输入是读取当前模式的结果。err 非空、或模式不是两个合法值之一，都是 GateUnknown。
func GateOf(st ModeState, err error) SubmitGate {
	if err != nil {
		return GateUnknown
	}
	switch st.Mode {
	case ModeCustom:
		return GateCustom
	case ModeCloud:
		return GateCloud
	}
	return GateUnknown
}

// ErrUpstreamModeUnknown 是 GateUnknown 对应的错误：和 ErrCloudModeUnsupported 不同，它不是「这个操作不支持」，
// 是「现在说不准，稍后再试」。HTTP 503，CLI 是可重试的 UPSTREAM_UNAVAILABLE。
var ErrUpstreamModeUnknown = errors.New("暂时无法确认上游模式，请稍后再试")

// Err 把三态变成入口返回的错误：自填 nil，云端 ErrCloudModeUnsupported，无法确定 ErrUpstreamModeUnknown。
func (g SubmitGate) Err() error {
	switch g {
	case GateCustom:
		return nil
	case GateCloud:
		return ErrCloudModeUnsupported
	}
	return ErrUpstreamModeUnknown
}

// ReadGate 现读一次模式并判定。settings 没带模式来源（单测里的假设置、没接云端的装配）一律是自填，行为与加上游模式之前一致。
func ReadGate(settings any) SubmitGate {
	src, ok := settings.(ModeSource)
	if !ok {
		return GateCustom
	}
	return GateOf(src.UpstreamMode())
}

// CheckSubmitGate 是各入口的第一行：ReadGate(settings).Err()。
func CheckSubmitGate(settings any) error { return ReadGate(settings).Err() }

// SettingUpstreamCustomSince 记录模式最近一次由云端变回自填的时刻（RFC 3339，UTC）。
// 自填任务在云端模式下排队是暂停，不是滞留：排队超时从这个时刻起算（见 generation.SweepStuckQueued）。
const SettingUpstreamCustomSince = "upstream_custom_since"

// CustomSince 读 SettingUpstreamCustomSince。没有这条记录（空值，从未进入过云端模式）返回 ok=false、err=nil；
// 读取出错或值解析不了返回 err：调用方不能把它当成「没有记录」，否则会按任务创建时间提前判超时。
func CustomSince(settings UpstreamSettings) (t time.Time, ok bool, err error) {
	if settings == nil {
		return time.Time{}, false, nil
	}
	raw, err := settings.Get(SettingUpstreamCustomSince)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("读 %s: %w", SettingUpstreamCustomSince, err)
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false, nil
	}
	t, err = time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("解析 %s=%q: %w", SettingUpstreamCustomSince, raw, err)
	}
	return t, true, nil
}
