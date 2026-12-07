package http

import (
	"context"
	"errors"
	nethttp "net/http"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/models"
)

type runtimeModelLister interface {
	List(onlyVisible bool) ([]models.ModelConfig, error)
}

// runtimeCatalog 是按上游模式给出模型列表和估价的目录（*models.ModelCatalog 满足它）。
// repo 只实现了 runtimeModelLister 时（单测、没接云端的装配）等同 custom 模式：列表来自本地模型表，估价恒为 0。
type runtimeCatalog interface {
	Snapshot(ctx context.Context) (models.CatalogSnapshot, error)
	Estimate(ctx context.Context, modelID string, inputs map[string]any) (int64, error)
	EstimateBatch(ctx context.Context, items []models.EstimateItem) ([]int64, error)
}

// RuntimeModelHandler：画布取可用模型列表和估价。
//
// custom 模式：列表是本地启用且未隐藏的模型，估价恒返回 0（自填网关没有积分与估价；前端仍有调用方，返回 0 比 404 平滑）。
// cloud 模式：列表和估价来自云端（经 models.ModelCatalog，列表缓存 5 分钟）。
// 单独成文件，与设置页的模型中心 handler 分开。
type RuntimeModelHandler struct {
	repo runtimeModelLister
}

func NewRuntimeModelHandler(repo runtimeModelLister) *RuntimeModelHandler {
	return &RuntimeModelHandler{repo: repo}
}

// upstreamStatus 是 /models 响应里的 upstream：前端据此显示模式、「登录后使用」和「可能已过期」。
type upstreamStatus struct {
	Mode         string `json:"mode"`
	SignedIn     bool   `json:"signedIn"`
	Stale        bool   `json:"stale"`
	Notice       string `json:"notice"`
	CloudMissing bool   `json:"cloudMissing"`
}

// List GET /api/v1/models → {data:[ModelConfig], upstream:{mode,signedIn,stale,notice,cloudMissing}}
// custom 模式只含启用且未隐藏的本地模型；cloud 模式是云端的列表（未登录或取不到时为空，原因在 upstream.notice）。
func (h *RuntimeModelHandler) List(w nethttp.ResponseWriter, r *nethttp.Request) {
	var snap models.CatalogSnapshot
	var err error
	if c, ok := h.repo.(runtimeCatalog); ok {
		snap, err = c.Snapshot(r.Context())
	} else {
		snap.Mode = models.ModeCustom
		snap.Models, err = h.repo.List(true)
	}
	if err != nil {
		writeError(w, nethttp.StatusInternalServerError, err.Error())
		return
	}
	list := snap.Models
	if list == nil {
		list = []models.ModelConfig{}
	}
	for i := range list {
		list[i].AdminNote = ""
		if snap.Mode != models.ModeCloud {
			list[i].PriceNote = "" // 自填网关不下发价格说明；云端的价格说明保留，模型中心的列表要显示
		}
	}
	writeJSON(w, nethttp.StatusOK, map[string]any{"data": list, "upstream": upstreamStatus{
		Mode: string(snap.Mode), SignedIn: snap.SignedIn, Stale: snap.Stale, Notice: snap.Notice, CloudMissing: snap.CloudMissing,
	}})
}

// Estimate POST /api/v1/models/estimate {modelId, inputs} → {credits}
// custom 模式恒为 0（不读请求体）；cloud 模式返回云端给的冻结额度。
func (h *RuntimeModelHandler) Estimate(w nethttp.ResponseWriter, r *nethttp.Request) {
	c, ok := h.repo.(runtimeCatalog)
	if !ok {
		writeJSON(w, nethttp.StatusOK, map[string]any{"credits": 0})
		return
	}
	var body struct {
		ModelID string         `json:"modelId"`
		Inputs  map[string]any `json:"inputs"`
	}
	// 读不出来（含 inputs 类型不对）一律按缺模型处理：custom 不看请求体，cloud 返回 400，
	// 不能保留解出一半的 modelId、拿缺省入参去报另一个价。
	if err := decodeJSON(r, &body); err != nil {
		body.ModelID, body.Inputs = "", nil
	}
	credits, err := c.Estimate(r.Context(), body.ModelID, body.Inputs)
	if err != nil {
		writeCloudError(w, err)
		return
	}
	writeJSON(w, nethttp.StatusOK, map[string]any{"credits": credits})
}

// EstimateBatch POST /api/v1/models/estimate-batch → {total, items:[…]}（条数与请求一致）
//
// 自填模式与加上游模式之前逐字节一致：items 的每一项按任意对象读，不看字段类型，恒为 0。
// 云端模式才逐项检查 modelId 是字符串、inputs 是对象，不合格的项按缺模型处理（400）。
func (h *RuntimeModelHandler) EstimateBatch(w nethttp.ResponseWriter, r *nethttp.Request) {
	var body struct {
		Items []map[string]any `json:"items"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, nethttp.StatusBadRequest, "invalid body")
		return
	}
	items := make([]int64, len(body.Items))
	if c, ok := h.repo.(runtimeCatalog); ok {
		req := make([]models.EstimateItem, len(body.Items))
		for i, it := range body.Items {
			req[i] = estimateItemOf(it)
		}
		var err error
		if items, err = c.EstimateBatch(r.Context(), req); err != nil {
			writeCloudError(w, err)
			return
		}
	}
	var total int64
	for _, v := range items {
		total += v
	}
	writeJSON(w, nethttp.StatusOK, map[string]any{"total": total, "items": items})
}

// estimateItemOf 把一项请求读成 EstimateItem；类型不对的项变成缺模型的项（云端模式下被拒，自填模式不看）。
func estimateItemOf(it map[string]any) models.EstimateItem {
	id, ok := it["modelId"].(string)
	if !ok {
		return models.EstimateItem{}
	}
	var inputs map[string]any
	if raw, present := it["inputs"]; present && raw != nil {
		if inputs, ok = raw.(map[string]any); !ok {
			return models.EstimateItem{}
		}
	}
	return models.EstimateItem{ModelID: id, Inputs: inputs}
}

// writeCloudModeUnsupported 是云端模式下所有会建任务的入口的统一拒绝：409（当前模式与这个操作冲突，用户切回自填即可），
// 响应里带那句能照着做的中文说明，前端和 CLI 直接显示。不是 5xx：不是服务故障。
func writeCloudModeUnsupported(w nethttp.ResponseWriter) {
	writeError(w, nethttp.StatusConflict, models.ErrCloudModeUnsupported.Error())
}

// cloudModeActive 报告设置仓库当前是不是云端模式。没带模式来源（单测、没接云端的装配）一律是自填；读模式出错按自填处理，
// 之后各入口自己读配置时会报同一个错。
func cloudModeActive(settings any) bool {
	src, ok := settings.(models.ModeSource)
	if !ok {
		return false
	}
	st, err := src.UpstreamMode()
	return err == nil && st.Mode == models.ModeCloud
}

// writeCloudError 把云端模式下估价的失败翻成给用户看的中文和状态码。
// 文案全部是固定的：不带云端的 message、令牌或底层网络错误，它们可能含请求内容。
func writeCloudError(w nethttp.ResponseWriter, err error) {
	switch {
	case errors.Is(err, models.ErrCloudNotSignedIn), errors.Is(err, cloud.ErrNoToken):
		writeError(w, nethttp.StatusUnauthorized, "请先登录云端账号")
	case cloud.IsAuthError(err):
		writeError(w, nethttp.StatusUnauthorized, "云端登录已失效，请重新登录")
	case cloud.IsCode(err, cloud.CodeModelNotFound):
		writeError(w, nethttp.StatusNotFound, "云端没有这个模型")
	case cloud.IsCode(err, cloud.CodeInvalidRequest), errors.Is(err, models.ErrEstimateModelRequired):
		writeError(w, nethttp.StatusBadRequest, "估价参数不合法")
	case errors.Is(err, models.ErrEstimateBatchTooLarge):
		writeError(w, nethttp.StatusBadRequest, models.ErrEstimateBatchTooLarge.Error())
	default:
		writeError(w, nethttp.StatusBadGateway, "云端暂时不可用，请稍后重试")
	}
}
