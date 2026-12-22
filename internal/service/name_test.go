package service

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProductServiceName(t *testing.T) {
	cases := []struct {
		dir  string
		want string
	}{
		{`D:/products/productA`, "procctl-producta"},
		{`/opt/my Product`, "procctl-my-product"},
		{"", "procctl-" + filepath.Base(mustGetwd(t))},
	}
	for _, c := range cases {
		if got := productServiceName(c.dir); got != c.want {
			t.Fatalf("productServiceName(%q) = %q, want %q", c.dir, got, c.want)
		}
	}

	// 仅取目录基名生成服务名：不同父路径下的同名目录会映射为同一服务名
	a := productServiceName(filepath.Join("a", "productA"))
	b := productServiceName(filepath.Join("b", "productA"))
	if a != b {
		t.Fatalf("service name should derive from directory basename: %q vs %q", a, b)
	}
}

func mustGetwd(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return wd
}

// 服务名只由目录名生成；确认“本目录已登记为服务”时必须再比对登记的产品目录。
func TestSameProductDir(t *testing.T) {
	base := t.TempDir()
	dirA := filepath.Join(base, "a", "product")
	dirB := filepath.Join(base, "b", "product")
	for _, dir := range []string{dirA, dirB} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if productServiceName(dirA) != productServiceName(dirB) {
		t.Fatal("test setup expects both directories to map to the same service name")
	}
	if sameProductDir(dirA, dirB) {
		t.Fatal("directories with the same basename under different parents are different products")
	}
	if !sameProductDir(dirA, filepath.Join(dirA, "..", "product")) {
		t.Fatal("equivalent spellings of the same directory should match")
	}
	if sameProductDir("", dirA) || sameProductDir(dirA, "") {
		t.Fatal("an empty path never matches")
	}
}
