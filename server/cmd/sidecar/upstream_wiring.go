package main

import (
	"context"
	"database/sql"
	"errors"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/account"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cloud"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/models"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/settings"
)

// 上游模式的装配。云端账号在 main 里端口确定后创建，再经 upstreamEnv 交给各处装配：
// 所有读全局上游配置的服务都拿到同一种带模式来源的设置，models.ResolveUpstream 才能按模式分派。

// upstreamEnv 是装配上游模式需要的云端账号。零值（acct 为 nil）等于没接云端：所有设置都是 custom，行为与没有上游模式时一致。
type upstreamEnv struct {
	acct *account.Service
}

// modeSettings 是设置仓库加上游模式来源：读写照旧，另外让 models.ResolveUpstream 看得到模式。
type modeSettings struct {
	*settings.SQLiteRepository
	models.ModeSource
}

// settings 造一份带模式来源的设置仓库。
func (e upstreamEnv) settings(conn *sql.DB) *modeSettings {
	repo := settings.NewSQLiteRepository(conn)
	return &modeSettings{SQLiteRepository: repo, ModeSource: e.modeSource(repo, models.NewSQLiteRepository(conn))}
}

func (e upstreamEnv) modeSource(repo *settings.SQLiteRepository, modelsRepo *models.SQLiteRepository) models.ModeSource {
	var session models.CloudSession
	if e.acct != nil {
		session = e.acct
	}
	return models.NewModeSource(repo, modelsRepo.AnyOwnUpstream, session)
}

// catalog 造按模式给出模型列表的目录：网页的 /models 和 miaoju 的 /cli/models 共用它，所以两边一致。
func (e upstreamEnv) catalog(conn *sql.DB) *models.ModelCatalog {
	modelsRepo := models.NewSQLiteRepository(conn)
	var api models.CloudAPI
	if e.acct != nil {
		api = cloudGateway{acct: e.acct}
	}
	return models.NewModelCatalog(modelsRepo, e.modeSource(settings.NewSQLiteRepository(conn), modelsRepo), api)
}

func firstEnv(env []upstreamEnv) upstreamEnv {
	if len(env) > 0 {
		return env[0]
	}
	return upstreamEnv{}
}

// cloudModelsAPI 是云端客户端里模型目录要用的两个方法（*cloud.Client 满足）。account.Service.Cloud() 返回的接口里没有它们。
type cloudModelsAPI interface {
	Models(ctx context.Context) ([]cloud.Model, error)
	Estimate(ctx context.Context, req cloud.EstimateRequest) (*cloud.Estimate, error)
}

// cloudGateway 经账号服务访问云端的模型接口，并在云端报 TOKEN_ 类错误时让账号回到未登录。
// 令牌在发起请求之前取：被拒的是这一个令牌，之后用户重新登录换了新令牌，迟到的拒绝不会踢掉新会话（account.RejectToken 只认当前令牌）。
type cloudGateway struct {
	acct *account.Service
	api  cloudModelsAPI // 测试用，nil 时取账号服务的云端客户端
}

func (g cloudGateway) client() (cloudModelsAPI, error) {
	if g.api != nil {
		return g.api, nil
	}
	if c, ok := g.acct.Cloud().(cloudModelsAPI); ok {
		return c, nil
	}
	return nil, errors.New("云端接口不可用")
}

func (g cloudGateway) Models(ctx context.Context) ([]cloud.Model, error) {
	api, err := g.client()
	if err != nil {
		return nil, err
	}
	tok, _ := g.acct.Token(ctx)
	out, err := api.Models(ctx)
	g.acct.RejectOnAuthError(tok, err)
	return out, err
}

func (g cloudGateway) Estimate(ctx context.Context, req cloud.EstimateRequest) (*cloud.Estimate, error) {
	api, err := g.client()
	if err != nil {
		return nil, err
	}
	tok, _ := g.acct.Token(ctx)
	out, err := api.Estimate(ctx, req)
	g.acct.RejectOnAuthError(tok, err)
	return out, err
}
