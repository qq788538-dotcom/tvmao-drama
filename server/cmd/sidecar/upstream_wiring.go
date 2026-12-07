package main

import (
	"context"
	"database/sql"
	"errors"
	"log"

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

// pinSettings 是设置仓库加「模式没有合法值才写」的原子写入，供 models.NewModeSource 把推断结果一次性落成显式值。
type pinSettings struct {
	*settings.SQLiteRepository
	db *sql.DB
}

// PinUpstreamModeIfUnset 满足 models.ModePinner：upstream_mode 没有合法值（没有这一行、空串或不认识的值）才写入 mode；
// 已有合法值（包括用户刚好在这一刻显式选的）原样不动。一条语句，没有「先读后写」的竞态。
func (p pinSettings) PinUpstreamModeIfUnset(mode models.UpstreamMode) error {
	_, err := p.db.Exec(`INSERT INTO settings ("key", value) VALUES (?, ?)
		ON CONFLICT ("key") DO UPDATE SET value = excluded.value
		WHERE trim(settings.value) NOT IN (?, ?)`,
		models.SettingUpstreamMode, string(mode), string(models.ModeCloud), string(models.ModeCustom))
	return err
}

// settings 造一份带模式来源的设置仓库。
func (e upstreamEnv) settings(conn *sql.DB) *modeSettings {
	repo := settings.NewSQLiteRepository(conn)
	return &modeSettings{SQLiteRepository: repo, ModeSource: e.modeSource(conn, models.NewSQLiteRepository(conn))}
}

func (e upstreamEnv) modeSource(conn *sql.DB, modelsRepo *models.SQLiteRepository) models.ModeSource {
	var session models.CloudSession
	if e.acct != nil {
		session = e.acct
	}
	return models.NewModeSource(pinSettings{SQLiteRepository: settings.NewSQLiteRepository(conn), db: conn}, modelsRepo.AnyOwnUpstream, session)
}

// initMode 在启动时把上游模式初始化成显式值（推断一次、立即落库）。此后清 Key、清模型独立上游等任何写入口都不会再触发推断；
// 只有 PUT /settings/upstream-mode 能改。失败只记日志：之后每次读取模式都会再试，试不成功读取就报错，不会落到 cloud。
func (e upstreamEnv) initMode(conn *sql.DB) {
	if _, err := e.modeSource(conn, models.NewSQLiteRepository(conn)).UpstreamMode(); err != nil {
		log.Printf("初始化上游模式失败（之后读取时会重试，失败时不会按云端处理）: %v", err)
	}
}

// catalog 造按模式给出模型列表的目录：网页的 /models 和 miaoju 的 /cli/models 共用它，所以两边一致。
func (e upstreamEnv) catalog(conn *sql.DB) *models.ModelCatalog {
	modelsRepo := models.NewSQLiteRepository(conn)
	var api models.CloudAPI
	if e.acct != nil {
		api = cloudGateway{acct: e.acct}
	}
	return models.NewModelCatalog(modelsRepo, e.modeSource(conn, modelsRepo), api)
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

// bind 取令牌，并核对账号还是 ctx 里那个身份快照（取令牌前后各核对一次）：
// 目录按身份 A 的键缓存，请求却用了刚登录的 B 的令牌，B 的列表就会被缓存到 A 的键下。核对不过返回 ErrCloudIdentityChanged，不发请求。
// 云端客户端自己在发请求时再取一次令牌，所以返回的 same 要在请求返回后再核对一次：这期间账号变过，这份结果就作废。
// ctx 里没有身份快照（直接调用）时不核对。
func (g cloudGateway) bind(ctx context.Context) (tok string, same func() bool, err error) {
	want, bound := models.CloudIdentityFrom(ctx)
	same = func() bool {
		if !bound {
			return true
		}
		uid, origin, epoch, ok := g.acct.IdentityEpoch()
		return ok && uid == want.UserID && origin == want.Origin && epoch == want.Epoch
	}
	if !same() {
		return "", same, models.ErrCloudIdentityChanged
	}
	tok, _ = g.acct.Token(ctx)
	if !same() {
		return "", same, models.ErrCloudIdentityChanged
	}
	return tok, same, nil
}

func (g cloudGateway) Models(ctx context.Context) ([]cloud.Model, error) {
	api, err := g.client()
	if err != nil {
		return nil, err
	}
	tok, same, err := g.bind(ctx)
	if err != nil {
		return nil, err
	}
	out, err := api.Models(ctx)
	if g.acct.RejectOnAuthError(tok, err) {
		return nil, err // TOKEN_ 错误原样交给目录：它只清发请求时那个身份的缓存
	}
	if !same() {
		return nil, models.ErrCloudIdentityChanged
	}
	return out, err
}

func (g cloudGateway) Estimate(ctx context.Context, req cloud.EstimateRequest) (*cloud.Estimate, error) {
	api, err := g.client()
	if err != nil {
		return nil, err
	}
	tok, same, err := g.bind(ctx)
	if err != nil {
		return nil, err
	}
	out, err := api.Estimate(ctx, req)
	if g.acct.RejectOnAuthError(tok, err) {
		return nil, err // TOKEN_ 错误原样交给目录：它只清发请求时那个身份的缓存
	}
	if !same() {
		return nil, models.ErrCloudIdentityChanged
	}
	return out, err
}
