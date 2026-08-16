package config

import (
	"os"
	"testing"
)

// TestPlaceholderEmptyDefault 验证 ${KEY:} 语法（冒号后为空）使用空字符串作为默认值，
// 而不是报错"无法解析占位符"。
func TestPlaceholderEmptyDefault(t *testing.T) {
	os.Unsetenv("NONEXIST_KEY_FOR_TEST")

	r := NewPlaceholderResolver()
	result, err := r.Resolve("prefix_${NONEXIST_KEY_FOR_TEST:}_suffix")
	if err != nil {
		t.Fatalf("${KEY:} 应使用空默认值而非报错: %v", err)
	}
	if result != "prefix__suffix" {
		t.Fatalf("result = %q, want %q", result, "prefix__suffix")
	}
}

// TestPlaceholderWithDefault 验证 ${KEY:default} 正常使用默认值。
func TestPlaceholderWithDefault(t *testing.T) {
	os.Unsetenv("NONEXIST_KEY_FOR_TEST2")

	r := NewPlaceholderResolver()
	result, err := r.Resolve("value=${NONEXIST_KEY_FOR_TEST2:mydefault}")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != "value=mydefault" {
		t.Fatalf("result = %q, want %q", result, "value=mydefault")
	}
}

// TestPlaceholderNoDefault 验证 ${KEY} 无默认值且环境变量不存在时报错。
func TestPlaceholderNoDefault(t *testing.T) {
	os.Unsetenv("NONEXIST_KEY_FOR_TEST3")

	r := NewPlaceholderResolver()
	_, err := r.Resolve("${NONEXIST_KEY_FOR_TEST3}")
	if err == nil {
		t.Fatal("${KEY} 无默认值且环境变量不存在时应返回错误")
	}
}

// TestPlaceholderFromEnv 验证占位符优先从环境变量解析。
func TestPlaceholderFromEnv(t *testing.T) {
	os.Setenv("TEST_PLACEHOLDER_ENV", "hello")
	defer os.Unsetenv("TEST_PLACEHOLDER_ENV")

	r := NewPlaceholderResolver()
	result, err := r.Resolve("${TEST_PLACEHOLDER_ENV:fallback}")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result != "hello" {
		t.Fatalf("result = %q, want %q", result, "hello")
	}
}
