package library

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/models"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/seedance"
)

type cloudAssetModels struct{ m *models.ModelConfig }

func (c cloudAssetModels) GetByModelID(string) (*models.ModelConfig, error) { return c.m, nil }

type cloudModeSettings map[string]string

func (c cloudModeSettings) Get(k string) (string, error) { return c[k], nil }
func (cloudModeSettings) UpstreamMode() (models.ModeState, error) {
	return models.ModeState{ModeDecision: models.ModeDecision{Mode: models.ModeCloud, Explicit: true}, CloudConfigured: true, CloudSignedIn: true, CloudUserID: "u-1"}, nil
}

// 云端模式下合规校验：返回云端模式的说明，而不是误导用户去「配置」上游（Configured 把云端哨兵折成了 false）。
func TestSubmitCloudModeReturnsModeMessageNotDisabled(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()
	m := &models.ModelConfig{ModelID: seedance.ModelID, Enabled: true, BasePath: "/v1/x"}
	reg := seedance.NewRegistrar(cloudAssetModels{m}, cloudModeSettings{models.SettingBaseDomain: srv.URL, models.SettingUpstreamAPIKey: "sk-k"}, nil)
	svc := NewSeedanceService(newFakeAssets(), reg, fakeLibrarySigner{})

	_, err := svc.Submit(context.Background(), 1, "u1/a.png", seedance.AssetTypeImage)
	if !errors.Is(err, models.ErrCloudModeUnsupported) {
		t.Fatalf("应返回云端模式说明, got %v", err)
	}
	if errors.Is(err, ErrSeedanceDisabled) {
		t.Fatal("不该说「未配置」")
	}
	if hits.Load() != 0 {
		t.Fatalf("不该发请求: %d", hits.Load())
	}
}
