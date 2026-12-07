package generation

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/models"
)

// cloudSettings 是云端模式下的全局配置：地址和 Key 都有值，但模式是 cloud，不许用它们。
type cloudSettings struct{ base string }

func (c cloudSettings) Get(k string) (string, error) {
	switch k {
	case models.SettingBaseDomain:
		return c.base, nil
	case models.SettingUpstreamAPIKey:
		return "sk-global", nil
	}
	return "", nil
}

func (cloudSettings) UpstreamMode() (models.ModeState, error) {
	return models.ModeState{ModeDecision: models.ModeDecision{Mode: models.ModeCloud}, CloudConfigured: true, CloudSignedIn: true, CloudUserID: "u-1"}, nil
}

// hitCounter 起一个会数请求的假上游，云端模式下它必须一个请求都收不到。
func hitCounter(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func TestUpstreamCredentialsCloudModeReturnsSentinel(t *testing.T) {
	srv, hits := hitCounter(t)
	for name, m := range map[string]*models.ModelConfig{
		"走全局":    {ModelID: "m"},
		"模型独立上游": {ModelID: "m", UpstreamBaseURL: srv.URL, UpstreamAPIKey: "sk-own"},
		"模型 nil": nil,
	} {
		s := planService(m, okSettings(), "sk-global")
		s.settings = cloudSettings{base: srv.URL}
		key, base, err := s.upstreamCredentials(1, m)
		if !errors.Is(err, models.ErrCloudModeUnsupported) || key != "" || base != "" {
			t.Errorf("%s: got %q %q %v", name, key, base, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("云端模式下不该有任何网络请求，收到 %d 个", hits.Load())
	}
}

func TestPrepareExecutionCloudModeReturnsSentinelWithoutRequests(t *testing.T) {
	srv, hits := hitCounter(t)
	m := &models.ModelConfig{ModelID: "m", Enabled: true, RequestTemplate: json.RawMessage(`{"prompt":"{{prompt}}"}`), UpstreamBaseURL: srv.URL, UpstreamAPIKey: "sk-own"}
	s := planService(m, okSettings(), "sk-global")
	s.settings = cloudSettings{base: srv.URL}
	if _, err := s.prepareExecution(context.Background(), 1, "m", map[string]any{"prompt": "p"}, "", "", nil); !errors.Is(err, models.ErrCloudModeUnsupported) {
		t.Fatalf("got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("收到 %d 个请求", hits.Load())
	}
}

// 真人素材的上游一致性检查在云端模式下不能把「云端暂不支持」说成「上游不一致」。
func TestApplyRealPersonRefsCloudModeReturnsSentinel(t *testing.T) {
	srv, hits := hitCounter(t)
	gen := seedanceModel(srv.URL, "sk-own")
	s := seedanceSvc(gen, assetModel("", ""))
	s.settings = cloudSettings{base: srv.URL}
	_, err := s.prepareExecution(context.Background(), 1, gen.ModelID, map[string]any{"images": []any{"asset://A1"}}, "", "", nil)
	if !errors.Is(err, models.ErrCloudModeUnsupported) {
		t.Fatalf("got %v", err)
	}
	if errors.Is(err, ErrVerifiedAssetUpstreamMismatch) {
		t.Fatal("不该报上游不一致")
	}
	if hits.Load() != 0 {
		t.Fatalf("收到 %d 个请求", hits.Load())
	}
}
