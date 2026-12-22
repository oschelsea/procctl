package cli

import (
	"fmt"
	"io"
	"sort"

	"procctl/process"
)

// reloadActionOrder 输出重载结果时各类处理的先后与标签。
var reloadActionOrder = map[process.ReloadAction]struct {
	rank  int
	label string
}{
	process.ReloadAdded:     {0, "新增"},
	process.ReloadChanged:   {1, "变更"},
	process.ReloadRemoved:   {2, "删除"},
	process.ReloadUnchanged: {3, "未变"},
}

// PrintReloadResults 输出配置重载的逐进程结果，返回处理失败的进程数。
// 交互模式的 reload 命令与 procctl reload 共用，保证两处输出一致。
func PrintReloadResults(w io.Writer, results []process.ReloadResult) int {
	ordered := append([]process.ReloadResult(nil), results...)
	sort.SliceStable(ordered, func(i, j int) bool {
		left, right := reloadActionOrder[ordered[i].Action].rank, reloadActionOrder[ordered[j].Action].rank
		if left != right {
			return left < right
		}
		return ordered[i].Name < ordered[j].Name
	})
	failed, untouched := 0, 0
	for _, result := range ordered {
		outcome := reloadOutcome(result)
		if result.Err != nil {
			failed++
			outcome = "失败: " + result.Err.Error()
		}
		if outcome == "" {
			untouched++
			continue
		}
		fmt.Fprintf(w, "  [%s] %-24s %s\n", reloadActionOrder[result.Action].label, result.Name, outcome)
	}
	switch {
	case untouched == len(ordered):
		fmt.Fprintf(w, "配置没有变化，%d 个进程均未受影响\n", untouched)
	case untouched > 0:
		fmt.Fprintf(w, "其余 %d 个进程配置未变，未受影响\n", untouched)
	}
	if failed > 0 {
		fmt.Fprintf(w, "有 %d 个进程处理失败（新配置已生效，详情见上方与控制器日志）\n", failed)
	}
	return failed
}

// reloadOutcome 描述一个进程的处理结果；未变更且未被动过的进程返回空串，由调用方汇总计数。
func reloadOutcome(result process.ReloadResult) string {
	switch result.Action {
	case process.ReloadAdded:
		if result.Started {
			return "已启动"
		}
		return "已加入管理，未启动（未启用或 autoStart 为 false）"
	case process.ReloadChanged:
		if result.Started {
			return "已按新配置重新启动"
		}
		return "新配置已生效，保持停止"
	case process.ReloadRemoved:
		return "已停止并移出管理"
	case process.ReloadUnchanged:
		if result.Started {
			return "作为依赖已启动"
		}
		return ""
	default:
		return "未知的处理方式: " + string(result.Action)
	}
}
