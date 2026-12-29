package cli_test

import (
	"testing"

	"procctl/cli"
	"procctl/internal/app"
)

// 同一个操作在交互模式与后台模式下应有相同的时间：stop-all 按依赖层逐层停止，预算太短会中途放弃。
func TestShellBudgetsMatchBackgroundMode(t *testing.T) {
	if cli.ProcessOpTimeout != app.RPCProcessOpTimeout || cli.StopAllTimeout != app.RPCStopAllTimeout || cli.ReloadTimeout != app.RPCReloadTimeout {
		t.Errorf("shell budgets %s/%s/%s differ from RPC budgets %s/%s/%s",
			cli.ProcessOpTimeout, cli.StopAllTimeout, cli.ReloadTimeout,
			app.RPCProcessOpTimeout, app.RPCStopAllTimeout, app.RPCReloadTimeout)
	}
}
