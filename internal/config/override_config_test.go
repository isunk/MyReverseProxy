package config

import (
	"testing"

	"mrp/internal/testutil"
)

// upstream 与 status/body 不再互斥：配了 upstream 也可带 status/body 作为响应覆写。
func TestLoadUpstreamWithStatusBody(t *testing.T) {
	content := "servers:\n  - domain: a.example.com\n    routes:\n      - prefix: /\n        upstream: http://up-a\n        status: 418\n        body: teapot\n"
	table, _, err := Load(testutil.ConfigFile(t, "r.yaml", content))
	if err != nil {
		t.Fatalf("upstream + status/body should load: %v", err)
	}
	picked, ok := table.Pick("", 0, "a.example.com", "/")
	if !ok {
		t.Fatal("route not found")
	}
	if picked.Target == nil {
		t.Fatal("upstream should be parsed into Target")
	}
	if picked.Status != 418 || picked.Body != "teapot" {
		t.Fatalf("status/body override should be carried: status=%d body=%q", picked.Status, picked.Body)
	}
}
