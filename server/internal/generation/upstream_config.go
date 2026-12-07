package generation

import (
	"errors"
	"fmt"
	"time"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/models"
)

// 首次启动 settings 里还没有 base_domain / upstream_api_key（种子数据不含 Key）。
// 错误文案直接写进任务 error 列、显示在画布节点上，必须是用户能照着做的中文。
var (
	ErrUpstreamKeyNotConfigured = errors.New("未配置上游 API Key，请在设置中填写后重试")
	ErrBaseDomainNotConfigured  = errors.New("未配置上游地址（base_domain），请在设置中填写后重试")
)

// upstreamCredentials 现读本次调用要用的 Key 与上游地址（每次请求现读 settings）。
// 经 models.ResolveUpstream 解析：模型单独配了上游就用模型的，否则回落全局（Key 走 upstreamKey）。
func (s *Service) upstreamCredentials(userID int64, model *models.ModelConfig) (apiKey, baseDomain string, err error) {
	global := models.GlobalWithKey(s.settings, func() (string, error) {
		if s.upstreamKey == nil {
			return "", nil
		}
		return s.upstreamKey.Resolve(userID)
	})
	target, err := models.ResolveUpstream(model, global)
	if err != nil {
		return "", "", fmt.Errorf("load upstream config: %w", err)
	}
	switch t := target.(type) {
	case models.CustomUpstream:
		baseDomain, apiKey = t.BaseURL, t.APIKey
	case models.CloudUpstream:
		return "", "", models.ErrCloudModeUnsupported
	default:
		return "", "", fmt.Errorf("load upstream config: 未知的上游目标 %T", target)
	}
	if apiKey == "" {
		return "", "", ErrUpstreamKeyNotConfigured
	}
	if baseDomain == "" {
		return "", "", ErrBaseDomainNotConfigured
	}
	return apiKey, baseDomain, nil
}

// SubmitGate 是所有会建任务的入口的第一道检查（Submit、SubmitTx，以及经它们的画布提交、CLI 运行、Agent 工具）：
// 一个任务按提交那一刻的模式执行，云端模式在本版本里不接受任何生成任务，模式无法确定时也不接受，
// 所以在入队、冻结、查模型之前就拒绝，不写任何库、不发请求。判定本身只在 models.CheckSubmitGate。
func (s *Service) SubmitGate() error { return models.CheckSubmitGate(s.settings) }

// modeGate 给后台路径用：只有 GateCustom 才该动手。
func (s *Service) modeGate() models.SubmitGate { return models.ReadGate(s.settings) }

// queuePausedSinceCustom 报告排队时钟是否还在「切回自填之后的一个超时时长」之内。
// 自填任务在云端模式下排队是暂停，不是滞留：判滞留的起点是任务创建时间与「模式最近一次变为自填」中较晚的一个。
// 切回之后不满一个超时时长，没有任何任务能满足「起点早于现在减超时时长」，整轮扫描直接跳过。
// 读不出或解析不了切回时刻时返回错误，由调用方放弃这一轮：不能当成没有暂停去判超时退款。
func (s *Service) queuePausedSinceCustom() (bool, error) {
	since, ok, err := models.CustomSince(s.settings)
	if err != nil {
		return false, err
	}
	return ok && time.Since(since) < time.Duration(s.queueStuckSec())*time.Second, nil
}
