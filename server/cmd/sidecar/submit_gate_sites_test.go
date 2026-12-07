package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// 提交闸的两道结构性提醒：新增的「建任务点」或「自己读模式的地方」没有登记，就在这里失败。
// 失败信息说明该怎么办：建任务点要接 models.CheckSubmitGate 并补进 submit_gate_test.go 的入口表。

// goSources 返回 server 下全部非测试 Go 源文件（相对 server/ 的路径，正斜杠）。
func goSources(t *testing.T) map[string]string {
	t.Helper()
	root := filepath.Join("..", "..")
	out := map[string]string{}
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			b, rerr := os.ReadFile(p)
			if rerr != nil {
				return rerr
			}
			rel, _ := filepath.Rel(root, p)
			out[filepath.ToSlash(rel)] = string(b)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func filesContaining(srcs map[string]string, needle string) []string {
	var out []string
	for p, s := range srcs {
		if strings.Contains(s, needle) {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

func assertExactly(t *testing.T, what string, got, want []string) {
	t.Helper()
	sort.Strings(want)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("%s 的位置变了。\n现在: %v\n登记: %v\n"+
			"新增建任务点：先接 models.CheckSubmitGate（在建行、冻结、查模型、发请求之前），再把入口补进 submit_gate_test.go 的入口表，最后更新这里的登记。", what, got, want)
	}
}

// 任务行只有登记过的几个地方会写。每一处都在提交闸之后（见 submit_gate_test.go 的入口表）。
func TestTaskCreationSitesAreCovered(t *testing.T) {
	srcs := goSources(t)
	assertExactly(t, "写 generation_tasks 的 SQL", filesContaining(srcs, "INSERT INTO generation_tasks"),
		[]string{"internal/generation/repository.go"})
	assertExactly(t, "generation 仓库的 CreateTx 调用方", filesContaining(srcs, "s.repo.CreateTx("),
		[]string{"internal/generation/service.go", "internal/generation/tx_submit.go"})
	assertExactly(t, "写 canvas_script_tasks 的 SQL", filesContaining(srcs, "INSERT INTO canvas_script_tasks"),
		[]string{"internal/canvasscript/service.go"})
	assertExactly(t, "构造 generation.SubmitInput 的位置", filesContaining(srcs, "generation.SubmitInput{"),
		[]string{"internal/agent/tools_dynamic.go", "internal/canvasgen/service.go"})
	assertExactly(t, "构造 canvasgen.EnqueueInput 的位置", filesContaining(srcs, "canvasgen.EnqueueInput{"),
		[]string{"internal/cliapi/service_run.go", "internal/http/canvas_postprocess_handlers.go", "internal/http/canvasgen_handlers.go"})
	assertExactly(t, "调合规校验 Submit 的位置", filesContaining(srcs, "userID, key, assetType)"),
		[]string{"internal/cliapi/service_seedance.go", "internal/http/seedance_handlers.go"})
}

// 谁读上游模式：只有模式来源本身、设置页的展示、模型目录和装配可以读；其余一律走 models.CheckSubmitGate / ReadGate / GateOf，
// 不各写各的判断（那正是读失败时被当成自填放行的口子）。
func TestUpstreamModeReadersAreRegistered(t *testing.T) {
	srcs := goSources(t)
	var got []string
	for p, s := range srcs {
		if strings.HasPrefix(p, "internal/models/") {
			continue
		}
		if strings.Contains(s, ".UpstreamMode()") || strings.Contains(s, "models.ModeSource)") {
			got = append(got, p)
		}
	}
	sort.Strings(got)
	assertExactly(t, "读上游模式的文件", got, []string{
		"cmd/sidecar/upstream_wiring.go",             // 启动时初始化模式
		"internal/http/settings_general_handlers.go", // 设置页展示当前模式和切换
	})
}
