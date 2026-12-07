package main

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/qq788538-dotcom/tvmao-drama/server/internal/agent"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/aicharacters"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/assets"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/builtin"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/canvasowner"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/cliapi"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/directorlibrary"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/directormodels"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/events"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/generation"
	apphttp "github.com/qq788538-dotcom/tvmao-drama/server/internal/http"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/library"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/localauth"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/models"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/objectstore"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/projects"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/reveal"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/seedance"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/settings"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/users"
	"github.com/qq788538-dotcom/tvmao-drama/server/internal/workflows"
)

// app 是装配好的 sidecar：HTTP 依赖 + 需要在启动后运行的后台任务。
type app struct {
	deps    apphttp.Deps
	cleaner *apphttp.ProjectCleaner
	sweeper *library.OrphanSweeper
	gen     *genWiring
	// assets 交给 main 里的 wireAgent（附件查找）。
	assets *assets.SQLiteRepository
	// seedance 是 Seedance 合规校验服务（同步调用内置模型 seedance-asset，无后台 worker）。
	seedance *library.SeedanceService
	// publisher 是对象存储发布器（用户自配 TOS/OSS），main 把它交给 wireAgent 的媒体解析。
	publisher *objectstore.Publisher
	// events 是项目变更事件中心：CLI 写画布后发布，网页经 SSE 订阅；退出时由 main 关闭。
	events *events.Hub
}

// wire 是唯一的装配点。
// 生成任务清理（taskProjectCleanup）接 generation 仓库：删项目时清掉该项目的终态任务历史。
// 画布变更广播（canvas_changed）依赖 Agent Hub，Hub 在 run() 里 wireAgent 之后才存在：
// 这里构造的 handler 与生成回写都先不带 Notifier，由 run() 用 SetChangeNotifier 补注入。
// 生成后台循环不在这里启动，由 run() 在 HTTP 就绪前用可取消的 ctx 调 a.gen.Gen.StartBackground。
//
// env 是上游模式需要的云端账号，不传等于没接云端（所有上游都是自填）。
func wire(conn *sql.DB, storage *assets.LocalStorage, auth localauth.Config, dataDir, version string, envs ...upstreamEnv) (*app, error) {
	env := firstEnv(envs)
	// 上游模式在这里一次性初始化成显式值：此后任何写入口（清 Key、清模型独立上游…）都不会再把模式推断成 cloud。
	env.initMode(conn)
	catalog := env.catalog(conn)
	signer := apphttp.NewMediaSigner(storage)
	// 对象存储（用户自配 TOS/OSS）：本机视频/音频经它交给上游。
	publisher := objectstore.NewPublisher(settings.NewSQLiteRepository(conn), storage, nil)
	projectsRepo := projects.NewSQLiteRepository(conn)
	assetsRepo := assets.NewSQLiteRepository(conn)
	usersRepo := users.NewSQLiteRepository(conn)
	orphans := library.NewSQLiteOrphansRepository(conn)
	folders := library.NewSQLiteFoldersRepository(conn)
	items := library.NewSQLiteItemsRepository(conn)
	duplicator := workflows.NewAssetDuplicator(storage, assetsRepo, usersRepo, workflows.NewDeleteNowQueue(storage))
	sweeper := library.NewOrphanSweeper(orphans, storage, conn)
	genTasks := generation.NewSQLiteRepository(conn)

	genW, err := wireGeneration(conn, dataDir, genExternal{
		Storage:   storage,
		Assets:    assetsRepo,
		Reclaimer: libraryReclaimer{orphans: orphans},
		Signer:    signer,
		Env:       env,
		Catalog:   catalog,
	})
	if err != nil {
		return nil, fmt.Errorf("装配生成链路: %w", err)
	}

	// 网页上传与 CLI 上传共用同一个 AssetHandler（CLIAssetHandler 复用它的落盘与登记）。
	assetHandler := apphttp.NewAssetHandler(storage, assetsRepo, usersRepo, signer)

	deps := apphttp.Deps{
		Auth:              auth,
		DataDir:           dataDir,
		Version:           version,
		MediaSigner:       signer,
		Media:             apphttp.NewMediaHandler(storage, signer, apphttp.NewSQLMediaMimeStore(conn), reveal.InFileManager),
		Me:                apphttp.NewMeHandler(usersRepo),
		Asset:             assetHandler,
		Project:           apphttp.NewProjectHandler(projectsRepo, signer, storage, assetsRepo, usersRepo, genTasks, orphans, conn, duplicator),
		CanvasMutation:    apphttp.NewCanvasMutationHandler(projectsRepo, canvasowner.NewLocal(), signer),
		CanvasAssetImport: apphttp.NewCanvasAssetImportHandler(apphttp.NewSQLCanvasAssetRefStore(conn), assetsRepo),
		LibraryFolder:     apphttp.NewLibraryFolderHandler(folders, items, orphans, usersRepo, conn),
		LibraryItem:       apphttp.NewLibraryItemHandler(items, folders, orphans, storage, usersRepo, signer, conn),
		LibraryBridge:     apphttp.NewLibraryBridgeHandler(items, folders, assetsRepo, signer, conn),
		AdminGC:           apphttp.NewAdminGCHandler(sweeper),

		Generation:          genW.Routes,
		GenerationRepersist: genW.Repersist,
	}

	genW.Gen.SetMediaPublisher(publisher)

	// ── 用户端接口 ──
	settingsRepo := env.settings(conn)
	modelsRepo := models.NewSQLiteRepository(conn)
	aiCharactersRepo := aicharacters.NewSQLiteRepository(conn)
	charImages := aicharacters.NewImageCache(aiCharactersRepo, aicharacters.EmbeddedImages(), charImageStore{storage})

	// Seedance 合规走隐藏内置模型 seedance-asset：同步注册，拿到 asset_id 即通过。
	librarySeedanceSvc := library.NewSeedanceService(
		library.NewSQLiteSeedanceAssetsRepository(conn),
		seedance.NewRegistrar(modelsRepo, settingsRepo, nil),
		signer)
	// AI 角色图是平台预置、已过校验的公共资产：状态角标兜底。
	librarySeedanceSvc.SetPublicAssets(aiCharactersRepo)
	librarySeedanceSvc.SetMediaPublisher(publisher)
	// 生成时真人素材自动以 asset://<id> 提交。
	genW.Gen.WithRealPersonResolver(librarySeedanceSvc)

	// 自由画布 CLI 契约：service 层及以下与网页共用。
	// CLI 写画布成功后经事件中心通知网页（SSE），网页空闲时整拉快照。
	hub := events.NewHub()
	deps.Events = hub
	cliStore := cliapi.WithChangeNotifier(projectsRepo, hub)
	deps.CLI = apphttp.NewCLIHandler(
		cliapi.NewService(cliStore, signer.Sign).
			// 模型查找走目录：云端模式下云端独有的模型 ID 也查得到，提交时由生成入口给出「云端模式暂不支持」，而不是「模型不存在」。
			WithGeneration(genW.CanvasGen, catalog).
			// 合规校验复用网页那一个 library.SeedanceService：状态挂在 object_key 上，两条路共用一份。
			WithSeedance(librarySeedanceSvc, storage),
		cliapi.NewSQLiteIdempotency(conn),
	)
	// miaoju 列模型走同一个目录，看到的和网页一致：自填是本地模型，云端是云端的列表。
	deps.CLIModel = apphttp.NewCLIModelHandler(catalog)
	deps.CLIAsset = apphttp.NewCLIAssetHandler(assetHandler, assetsRepo, signer)

	// 后处理（去字幕/转高清/转白模）直接入生成管线。
	deps.CanvasPostprocess = apphttp.NewCanvasPostprocessHandler(settingsRepo, genW.CanvasGen, projectsRepo, assetsRepo, genW.Gen, modelsRepo, signer).
		WithObjectStore(storage)
	deps.GenImagePreset = apphttp.NewGenImagePresetHandler(settingsRepo)
	deps.MultiAngle = apphttp.NewMultiAngleHandler(settingsRepo)
	deps.LightControl = apphttp.NewLightControlHandler(settingsRepo)
	deps.AICharacter = apphttp.NewAICharacterHandler(aiCharactersRepo, signer)
	deps.AICharacterImages = charImages
	deps.Seedance = apphttp.NewSeedanceHandler(librarySeedanceSvc, storage, conn)
	deps.DirectorModel = apphttp.NewDirectorModelHandler(
		&directormodels.Service{Repo: directormodels.NewSQLiteRepository(conn)},
		storage, orphans, usersRepo, signer, conn)
	deps.DirectorLibrary = apphttp.NewDirectorLibraryHandler(directorlibrary.NewSQLiteRepository(conn), signer)

	// ── 设置页 ── 内置模型的修改只经 builtin.Service（白名单 + 改动记录）。
	// 五项画布配置与 Agent 模型写死为内置值，设置页不再提供修改接口。/admin/canvas/* 的整份覆盖写接口不注册（见 router.go）。
	policy, err := builtin.NewService(conn)
	if err != nil {
		return nil, fmt.Errorf("初始化内置数据编辑服务: %w", err)
	}
	deps.SettingsCenter = apphttp.SettingsCenterDeps{
		Settings: settingsRepo,
		Models:   modelsRepo,
		// 对象存储连接测试。
		ObjectStore: publisher,
		// 每模型独立上游：本机字段，直接写 model_configs，不经内置编辑策略。
		ModelUpstream: modelsRepo,
		ModelEdit:     apphttp.NewPolicyModelEdit(policy, modelsRepo),
		SettingEdit:   apphttp.NewPolicySettingEdit(policy, settingsRepo),
		// Agent 模型只读（写死为内置值），仅供模型中心标注引用。
		Agent: apphttp.NewBackboneAgentModels(agent.NewBackboneRepo(conn)),
	}

	cleaner := apphttp.NewProjectCleaner(projectsRepo, assetsRepo, usersRepo, genTasks, orphans, conn)
	return &app{deps: deps, cleaner: cleaner, sweeper: sweeper, gen: genW, assets: assetsRepo, seedance: librarySeedanceSvc, publisher: publisher, events: hub}, nil
}

// charImageStore 把 assets.Storage 适配成 aicharacters.ObjectStore（角色形象图缓存用）。
type charImageStore struct{ s assets.Storage }

func (c charImageStore) Exists(ctx context.Context, key string) bool {
	rc, err := c.s.GetObject(ctx, key)
	if err != nil {
		return false
	}
	rc.Close()
	return true
}

func (c charImageStore) Put(ctx context.Context, key, contentType string, body []byte) error {
	_, err := c.s.PutObject(ctx, assets.PutObjectInput{Key: key, ContentType: contentType, Body: body})
	return err
}
