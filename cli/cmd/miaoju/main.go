// Command miaoju 是喵剧桌面端的画布命令行。
//
// 这是**唯一**调用 os.Exit 的地方：子命令一律返回 typed error，
// 由 app.Execute 统一映射退出码（见 internal/exitcode）。
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"

	"github.com/qq788538-dotcom/tvmao-drama/cli/internal/app"
)

// version 由构建时 ldflags 注入：
//
//	go build -ldflags "-X main.version=1.2.0"
var version = "dev"

// workerRoleEnv：仓库的 agent harness（ratchet）启动开发 worker 时注入的角色标记，
// 非空即表示这次命令跑在一个开发 worker 里，而不是开发者本人的终端。
const workerRoleEnv = "RATCHET_AGENT_ROLE"

// endpointDirRequired 决定「必须显式给地址文件目录」。
// 开发 worker 回落到应用数据目录就会连上开发者正在用的喵剧，往真实项目里写数据、花真钱，
// 所以 worker 没给 MIAOJU_ENDPOINT_DIR 时宁可拒绝执行。
func endpointDirRequired(getenv func(string) string) bool {
	return getenv(workerRoleEnv) != ""
}

func main() {
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(os.Stderr, "无法确定当前目录：%v\n", err)
		os.Exit(2)
	}

	root := app.NewRootCommand(app.Dependencies{
		Stdin:   os.Stdin,
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
		Version: version,
		WorkDir: wd,
		// MIAOJU_ENDPOINT_DIR：指向另一个 cli-endpoint.json 所在目录，让 CLI 连验证用的临时 sidecar
		// （scripts/ratchet/browser-mode.mjs），而不是用户正在用的喵剧。为空时照旧读应用数据目录。
		EndpointDir:         os.Getenv("MIAOJU_ENDPOINT_DIR"),
		EndpointDirRequired: endpointDirRequired(os.Getenv),
	})
	// Ctrl+C 取消 context 而不是直接杀进程：进行中的请求随之中止，run --wait 会提示任务仍在服务端运行，
	// 退出码按契约是 7（用户取消）。第一次 Ctrl+C 之后恢复默认处理，再按一次可以强制退出。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	go func() {
		<-ctx.Done()
		stop()
	}()
	root.SetContext(ctx)
	code := app.Execute(root, os.Args[1:], os.Stderr)
	stop()
	os.Exit(code)
}
