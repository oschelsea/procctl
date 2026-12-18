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
