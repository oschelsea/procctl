package service

import (
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// 任意目录名都必须得到合法的服务名：只含小写字母、数字、连字符与下划线，且带 procctl- 前缀。
func TestProductServiceNameIsAlwaysValid(t *testing.T) {
	valid := regexp.MustCompile(`^procctl-[a-z0-9]([a-z0-9_-]*[a-z0-9])?$`)
	root := string(filepath.Separator)
	for _, name := range []string{"app", "My App", "app.v2", "--app--", "_x_", "a&b|c", "订单系统", "订单-api", "%PATH%", "...", "ÀÉ", "UPPER_case-1", " lead"} {
		if got := productServiceName(filepath.Join(root, "products", name)); !valid.MatchString(got) {
			t.Errorf("productServiceName(%q) = %q", name, got)
		}
	}
	if got := productServiceName(root); !valid.MatchString(got) {
		t.Errorf("root directory: %q", got)
	}
	for name, want := range map[string]string{"UPPER_case-1": "procctl-upper_case-1", "app.v2": "procctl-app-v2"} {
		if got := productServiceName(filepath.Join(root, name)); got != want {
			t.Errorf("productServiceName(%q) = %q, want %q", name, got, want)
		}
	}
}

// 目录名不同的产品要有不同的服务名，否则同一台机器上只能安装其中一个。
func TestNonASCIIProductsGetDistinctServiceNames(t *testing.T) {
	seen := map[string]string{}
	for _, dir := range []string{"订单系统", "支付系统", "订单-api", "支付-api", "api", "product"} {
		name := productServiceName(filepath.Join("products", dir))
		if other, taken := seen[name]; taken {
			t.Errorf("%s and %s both map to %q", dir, other, name)
		}
		seen[name] = dir
		// 服务名在重启、升级后必须保持不变，且只取决于目录名。
		if again := productServiceName(filepath.Join("elsewhere", dir)); again != name {
			t.Errorf("%s maps to both %q and %q", dir, name, again)
		}
	}
}

// 卸载与"是否已登记"的判断都以服务登记的产品目录为准，名字相同不代表是同一个产品。
func TestFindOwnService(t *testing.T) {
	root := t.TempDir()
	mine, theirs := filepath.Join(root, "a", "app"), filepath.Join(root, "b", "app")
	chinese, otherChinese := filepath.Join(root, "订单系统"), filepath.Join(root, "支付系统")
	current := productServiceName(chinese)
	broken := errors.New("access denied")
	for name, tc := range map[string]struct {
		dir      string
		services map[string]string // 服务名 → 登记的产品目录
		err      error
		want     string
		notFound bool
		message  string
	}{
		"registered":                    {dir: mine, services: map[string]string{"procctl-app": mine}, want: "procctl-app"},
		"not registered":                {dir: mine, notFound: true, message: "procctl-app"},
		"same name, other product":      {dir: mine, services: map[string]string{"procctl-app": theirs}, message: theirs},
		"same name, not a procctl one":  {dir: mine, services: map[string]string{"procctl-app": ""}, message: "不是由 procctl install 登记的"},
		"query fails":                   {dir: mine, err: broken, message: "access denied"},
		"non-ASCII directory":           {dir: chinese, services: map[string]string{current: chinese}, want: current},
		"installed by an older version": {dir: chinese, services: map[string]string{"procctl-product": chinese}, want: "procctl-product"},
		"older name belongs to another": {dir: chinese, services: map[string]string{"procctl-product": otherChinese}, notFound: true, message: current},
		"current name preferred to old": {dir: chinese, services: map[string]string{"procctl-product": otherChinese, current: chinese}, want: current},
	} {
		got, err := findOwnService(tc.dir, func(service string) (string, bool, error) {
			dir, ok := tc.services[service]
			return dir, ok, tc.err
		})
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("%s: %q, %v; want %q", name, got, err, tc.want)
		}
		if err != nil && (errors.Is(err, errServiceNotFound) != tc.notFound || !strings.Contains(err.Error(), tc.message)) {
			t.Errorf("%s: unexpected reason: %v", name, err)
		}
	}
}

func TestResolveProductDir(t *testing.T) {
	wd := mustGetwd(t)
	for input, want := range map[string]string{"": wd, ".": wd, "sub/../x": filepath.Join(wd, "x"), wd: wd} {
		if got, err := resolveProductDir(input); err != nil || got != want {
			t.Errorf("resolveProductDir(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
}

// unit 的工作目录与命令行必须指向安装时的产品目录，路径含空格、引号、百分号也不例外。
func TestSystemdUnitWithAwkwardPaths(t *testing.T) {
	dir := `/srv/my "100%" app`
	unit := buildSystemdUnit(dir, dir+"/procctl", dir+"/processes.yml")
	if got, ok := systemdUnitWorkingDirectory(unit); !ok || got != dir {
		t.Errorf("working directory = %q, %v", got, ok)
	}
	want := `ExecStart="/srv/my \"100%%\" app/procctl" "/srv/my \"100%%\" app/processes.yml" --daemon`
	if !strings.Contains(unit, want+"\n") {
		t.Errorf("unit lacks %s:\n%s", want, unit)
	}
	for _, text := range []string{"", "[Service]\nExecStart=/x\n", "WorkingDirectory=\n", "WorkingDirectory=   \n", "#WorkingDirectory=/x\n"} {
		if got, ok := systemdUnitWorkingDirectory(text); ok {
			t.Errorf("%q: working directory = %q", text, got)
		}
	}
}
