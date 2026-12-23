package config

import (
	"testing"

	"mrp/internal/testutil"
)

// hosts 支持单 IP 与 IP 列表两种写法，键保留用于解析匹配。
func TestLoadHosts(t *testing.T) {
	content := "servers: []\nhosts:\n  api.test.com: 10.0.0.1\n  \"*.inner.test.com\":\n    - 10.0.0.5\n    - 10.0.0.6\n"
	_, resolverConfig, err := Load(testutil.ConfigFile(t, "hosts.yaml", content))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := resolverConfig.Hosts["api.test.com"]; len(got) != 1 || got[0] != "10.0.0.1" {
		t.Fatalf("api.test.com = %v, want [10.0.0.1]", got)
	}
	if got := resolverConfig.Hosts["*.inner.test.com"]; len(got) != 2 || got[0] != "10.0.0.5" || got[1] != "10.0.0.6" {
		t.Fatalf("*.inner.test.com = %v, want [10.0.0.5 10.0.0.6]", got)
	}
}

// 非法 IP 应加载失败。
func TestLoadHostsInvalidIP(t *testing.T) {
	content := "servers: []\nhosts:\n  api.test.com: not-an-ip\n"
	if _, _, err := Load(testutil.ConfigFile(t, "hosts-bad.yaml", content)); err == nil {
		t.Fatal("invalid ip should fail to load")
	}
}

// 域名键归一：大小写、尾点统一。
func TestLoadHostsNormalizesKey(t *testing.T) {
	content := "servers: []\nhosts:\n  \"API.Test.COM.\": 10.0.0.1\n"
	_, resolverConfig, err := Load(testutil.ConfigFile(t, "hosts-norm.yaml", content))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := resolverConfig.Hosts["api.test.com"]; len(got) != 1 || got[0] != "10.0.0.1" {
		t.Fatalf("normalized key missing, got %v", resolverConfig.Hosts)
	}
}

// hosts 值也支持行内 flow 列表写法 [ip, ip]，与块列表等价。
func TestLoadHostsInlineList(t *testing.T) {
	content := "servers: []\nhosts:\n  \"*.flow.test.com\": [10.0.0.5, 10.0.0.6]\n"
	_, resolverConfig, err := Load(testutil.ConfigFile(t, "hosts-inline.yaml", content))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := resolverConfig.Hosts["*.flow.test.com"]; len(got) != 2 || got[0] != "10.0.0.5" || got[1] != "10.0.0.6" {
		t.Fatalf("inline list = %v, want [10.0.0.5 10.0.0.6]", got)
	}
}
