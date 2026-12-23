package dns

import (
	"context"
	"slices"
	"testing"
)

func newHostsTestResolver(t *testing.T) *Resolver {
	t.Helper()
	r, err := New(AttemptTimeout, TTL, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return r
}

func resolveHosts(t *testing.T, r *Resolver, host string, port int) []string {
	t.Helper()
	targets, err := r.Resolve(context.Background(), host, port)
	if err != nil {
		t.Fatalf("Resolve(%q): %v", host, err)
	}
	return targets
}

// 精确匹配 + 多 IP 顺序保留 + 大小写不敏感（hosts 命中不发 DNS）。
func TestHosts_ExactMultiIP(t *testing.T) {
	r := newHostsTestResolver(t)
	if _, err := r.UpdateHosts(map[string][]string{"api.test.com": {"10.0.0.1", "10.0.0.2"}}); err != nil {
		t.Fatal(err)
	}
	got := resolveHosts(t, r, "API.Test.com", 443)
	want := []string{"10.0.0.1:443", "10.0.0.2:443"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

// 通配优先级：精确 > 最长 *.suffix > 更短 *.suffix > *；*.suffix 匹配单层子域（与 servers[].domain 一致）。
func TestHosts_WildcardAndPriority(t *testing.T) {
	r := newHostsTestResolver(t)
	if _, err := r.UpdateHosts(map[string][]string{
		"exact.test.com": {"10.0.0.7"},
		"*.test.com":     {"10.0.0.9"},
		"*.b.test.com":   {"10.0.0.8"},
		"*":              {"10.0.0.1"},
	}); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"exact.test.com": "10.0.0.7:80", // 精确优先
		"a.test.com":     "10.0.0.9:80", // *.test.com 单层子域
		"a.b.test.com":   "10.0.0.8:80", // 最长后缀 *.b.test.com（单层标签 a）
		"a.b.c.test.com": "10.0.0.1:80", // 多层级不命中任何 *.suffix → 兜底 *
		"other.org":      "10.0.0.1:80", // 兜底 *
	}
	for host, want := range cases {
		got := resolveHosts(t, r, host, 80)
		if len(got) != 1 || got[0] != want {
			t.Fatalf("%s: got %v want [%s]", host, got, want)
		}
	}
}

// UpdateHosts 变化检测：相同不报变化，改动报变化。
func TestHosts_UpdateChangeDetection(t *testing.T) {
	r := newHostsTestResolver(t)
	if changed, _ := r.UpdateHosts(map[string][]string{"a.test.com": {"1.1.1.1"}}); !changed {
		t.Fatal("first update should report change")
	}
	if changed, _ := r.UpdateHosts(map[string][]string{"a.test.com": {"1.1.1.1"}}); changed {
		t.Fatal("identical hosts should not report change")
	}
	if changed, _ := r.UpdateHosts(map[string][]string{"a.test.com": {"2.2.2.2"}}); !changed {
		t.Fatal("changed ip should report change")
	}
}

// IPv6 目标用 JoinHostPort 加方括号。
func TestHosts_IPv6Formatting(t *testing.T) {
	r := newHostsTestResolver(t)
	if _, err := r.UpdateHosts(map[string][]string{"v6.test.com": {"::1"}}); err != nil {
		t.Fatal(err)
	}
	got := resolveHosts(t, r, "v6.test.com", 443)
	if len(got) != 1 || got[0] != "[::1]:443" {
		t.Fatalf("got %v", got)
	}
}
