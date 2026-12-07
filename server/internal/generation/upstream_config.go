package generation

import (
	"errors"
	"fmt"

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

// cloudModeActive 报告当前是不是云端模式。设置没带模式来源（单测、没接云端的装配）一律是自填。
// 读模式出错时按「不是云端」处理：自填路径随后自己的读配置会报同一个错，不会因此多放行或多拦截什么。
func (s *Service) cloudModeActive() bool {
	src, ok := s.settings.(models.ModeSource)
	if !ok {
		return false
	}
	st, err := src.UpstreamMode()
	return err == nil && st.Mode == models.ModeCloud
}

// rejectInCloudMode 是所有会建任务的入口的第一道检查：一个任务按提交那一刻的模式执行，
// 云端模式在本版本里不接受任何生成任务，所以在入队、冻结、查模型之前就拒绝，不写任何库。
func (s *Service) rejectInCloudMode() error {
	if s.cloudModeActive() {
		return models.ErrCloudModeUnsupported
	}
	return nil
}
