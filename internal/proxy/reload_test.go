package proxy

import (
	"context"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"mrp/internal/testutil"
)

func TestReload_SwitchesRoute(t *testing.T) {
	upA := recordingServer(t, "A")
	upB := recordingServer(t, "B")
	configPath := testutil.ConfigFile(t, "r.yaml", "servers:\n  - domain: api.example.com\n    routes:\n      - prefix: /\n        upstream: "+upA.URL+"\n")
	servers := testNameservers(t)
	proxy, err := New(configPath, NewTransport(servers.DialContext), nil, nil, servers)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	client := proxyClient(startListener(t, proxy))

	if got := requestBody(t, client, "http://api.example.com/x"); !strings.HasPrefix(got, "A:/x") {
		t.Fatalf("before reload: %q", got)
	}
	_ = os.WriteFile(configPath, []byte("servers:\n  - domain: api.example.com\n    routes:\n      - prefix: /\n        upstream: "+upB.URL+"\n"), 0o644)
	if err := proxy.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if got := requestBody(t, client, "http://api.example.com/x"); !strings.HasPrefix(got, "B:/x") {
		t.Fatalf("after reload: %q", got)
	}
}

// status 路由的 Target 为 nil，第二次 reload 走指纹比较分支时不得解引用
func TestReload_StatusRouteFingerprint(t *testing.T) {
	configPath := testutil.ConfigFile(t, "r.yaml", "servers:\n  - domain: api.example.com\n    routes:\n      - prefix: /health\n        status: 200\n        body: OK\n")
	servers := testNameservers(t)
	proxy, err := New(configPath, NewTransport(servers.DialContext), nil, nil, servers)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	client := proxyClient(startListener(t, proxy))
	if got := requestBody(t, client, "http://api.example.com/health"); got != "OK" {
		t.Fatalf("before reload: %q", got)
	}
	if err := proxy.Reload(); err != nil {
		t.Fatalf("unchanged reload: %v", err)
	}
	if got := requestBody(t, client, "http://api.example.com/health"); got != "OK" {
		t.Fatalf("after unchanged reload: %q", got)
	}
	_ = os.WriteFile(configPath, []byte("servers:\n  - domain: api.example.com\n    routes:\n      - prefix: /health\n        status: 200\n        body: Changed\n"), 0o644)
	if err := proxy.Reload(); err != nil {
		t.Fatalf("changed reload: %v", err)
	}
	if got := requestBody(t, client, "http://api.example.com/health"); got != "Changed" {
		t.Fatalf("after changed reload: %q", got)
	}
}

// 热加载失败必须保留旧路由表继续服务，配置修好后恢复切换
func TestReload_InvalidConfigKeepsRoutes(t *testing.T) {
	upA := recordingServer(t, "A")
	upB := recordingServer(t, "B")
	configA := "servers:\n  - domain: api.example.com\n    routes:\n      - prefix: /\n        upstream: " + upA.URL + "\n"
	configB := "servers:\n  - domain: api.example.com\n    routes:\n      - prefix: /\n        upstream: " + upB.URL + "\n"
	configPath := testutil.ConfigFile(t, "r.yaml", configA)
	servers := testNameservers(t)
	proxy, err := New(configPath, NewTransport(servers.DialContext), nil, nil, servers)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	client := proxyClient(startListener(t, proxy))

	if got := requestBody(t, client, "http://api.example.com/one"); !strings.HasPrefix(got, "A:/one") {
		t.Fatalf("before broken reload: %q", got)
	}
	if err := os.WriteFile(configPath, []byte("servers: [broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := proxy.Reload(); err == nil {
		t.Fatal("broken config must fail to reload")
	}
	if got := requestBody(t, client, "http://api.example.com/two"); !strings.HasPrefix(got, "A:/two") {
		t.Fatalf("failed reload must keep old routes: %q", got)
	}
	if err := os.WriteFile(configPath, []byte(configB), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := proxy.Reload(); err != nil {
		t.Fatalf("Reload after fix: %v", err)
	}
	if got := requestBody(t, client, "http://api.example.com/three"); !strings.HasPrefix(got, "B:/three") {
		t.Fatalf("after recovery: %q", got)
	}
}

func TestReload_UnchangedConfigKeepsIdleConnections(t *testing.T) {
	upA := recordingServer(t, "A")
	upB := recordingServer(t, "B")
	config := "servers:\n  - domain: api.example.com\n    routes:\n      - prefix: /\n        upstream: " + upA.URL + "\n"
	configPath := testutil.ConfigFile(t, "r.yaml", config)

	var dials int32
	servers := testNameservers(t)
	dialing := func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := servers.DialContext(ctx, network, address)
		if err == nil {
			atomic.AddInt32(&dials, 1)
		}
		return conn, err
	}
	proxy, err := New(configPath, NewTransport(dialing), nil, nil, servers)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	client := proxyClient(startListener(t, proxy))

	getOnce(t, client, "http://api.example.com/one", "A:/one")
	if got := atomic.LoadInt32(&dials); got != 1 {
		t.Fatalf("dials after first request = %d, want 1", got)
	}
	if err := proxy.Reload(); err != nil {
		t.Fatalf("Reload unchanged config: %v", err)
	}
	getOnce(t, client, "http://api.example.com/two", "A:/two")
	if got := atomic.LoadInt32(&dials); got != 1 {
		t.Fatalf("dials after unchanged reload = %d, want 1 (idle upstream connection was torn down)", got)
	}
	// 真正变更仍需重建路由并拆掉指向旧目标的连接
	if err := os.WriteFile(configPath, []byte(strings.Replace(config, upA.URL, upB.URL, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := proxy.Reload(); err != nil {
		t.Fatalf("Reload changed config: %v", err)
	}
	getOnce(t, client, "http://api.example.com/three", "B:/three")
	if got := atomic.LoadInt32(&dials); got != 2 {
		t.Fatalf("dials after route change = %d, want 2", got)
	}
}

// 路由变更后清掉解析缓存；仅改注释不触发
func TestReload_ClearsDNSCache(t *testing.T) {
	up := recordingServer(t, "upstream")
	_, port, _ := net.SplitHostPort(up.Listener.Addr().String())
	stub := testutil.NewStub(t, map[uint16][]net.IP{1: {net.ParseIP("127.0.0.1")}})
	config := "servers:\n" +
		"  - domain: api.example.com\n" +
		"    routes:\n" +
		"      - prefix: /\n" +
		"        upstream: http://api.mrp.local:" + port + "\n" +
		"nameservers:\n" +
		"  - \"" + stub.Address() + "\"\n"
	servers := testNameservers(t)
	configPath := testutil.ConfigFile(t, "r.yaml", config)
	proxy, err := New(configPath, NewTransport(servers.DialContext), nil, nil, servers)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	client := proxyClient(startListener(t, proxy))

	getOnce(t, client, "http://api.example.com/one", "upstream:/one")
	if got := servers.CacheSize(); got != 1 {
		t.Fatalf("cached entries after first request = %d, want 1", got)
	}
	if got := stub.QueryCount(); got != 2 {
		t.Fatalf("queries after first request = %d, want 2", got)
	}
	// 仅改注释：不重建路由，也不清解析缓存
	if err := os.WriteFile(configPath, []byte("# comment only\n"+config), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := proxy.Reload(); err != nil {
		t.Fatalf("Reload comment-only change: %v", err)
	}
	if got := servers.CacheSize(); got != 1 {
		t.Fatalf("cached entries after comment-only reload = %d, want 1", got)
	}
	// 改上游地址：必须丢弃旧解析结果
	if err := os.WriteFile(configPath, []byte(strings.Replace(config, "api.mrp.local", "api2.mrp.local", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := proxy.Reload(); err != nil {
		t.Fatalf("Reload upstream change: %v", err)
	}
	if got := servers.CacheSize(); got != 0 {
		t.Fatalf("cached entries after upstream change = %d, want 0", got)
	}
	getOnce(t, client, "http://api.example.com/two", "upstream:/two")
	if got := stub.QueryCount(); got != 4 {
		t.Fatalf("queries after upstream change = %d, want 4", got)
	}
}

func TestWatch_HotReload(t *testing.T) {
	upA := recordingServer(t, "A")
	upB := recordingServer(t, "B")
	configPath := testutil.ConfigFile(t, "r.yaml", "servers:\n  - domain: api.example.com\n    routes:\n      - prefix: /\n        upstream: "+upA.URL+"\n")
	servers := testNameservers(t)
	proxy, err := New(configPath, NewTransport(servers.DialContext), nil, nil, servers)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	client := proxyClient(startListener(t, proxy))

	stop := make(chan struct{})
	go proxy.WatchFile(20*time.Millisecond, stop)
	t.Cleanup(func() { close(stop) })
	time.Sleep(50 * time.Millisecond) // 等基线快照落定，且让后续写入错开 mtime 的毫秒级粒度

	if got := requestBody(t, client, "http://api.example.com/x"); !strings.HasPrefix(got, "A:/x") {
		t.Fatalf("before hot reload: %q", got)
	}
	_ = os.WriteFile(configPath, []byte("servers:\n  - domain: api.example.com\n    routes:\n      - prefix: /\n        upstream: "+upB.URL+"\n"), 0o644)

	deadline := time.Now().Add(3 * time.Second)
	for {
		if got := requestBody(t, client, "http://api.example.com/x"); strings.HasPrefix(got, "B:/x") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("配置变更未自动热加载")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// 并发触发 reload（对应 WatchFile ticker 与 SIGHUP 并发的真实场景）：reload 串行化后不互相覆盖，全部结束后再 reload 一次，生效表必须收敛到文件当前内容。
func TestReload_ConcurrentReloadsConverge(t *testing.T) {
	upA := recordingServer(t, "A")
	upB := recordingServer(t, "B")
	configA := "servers:\n  - domain: api.example.com\n    routes:\n      - prefix: /\n        upstream: " + upA.URL + "\n"
	configB := "servers:\n  - domain: api.example.com\n    routes:\n      - prefix: /\n        upstream: " + upB.URL + "\n"
	configPath := testutil.ConfigFile(t, "r.yaml", configA)
	servers := testNameservers(t)
	proxy, err := New(configPath, NewTransport(servers.DialContext), nil, nil, servers)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	client := proxyClient(startListener(t, proxy))

	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for range 20 {
				content := configA
				if i%2 == 1 {
					content = configB
				}
				_ = os.WriteFile(configPath, []byte(content), 0o644)
				_ = proxy.Reload()
			}
		}(i)
	}
	wg.Wait()
	if err := os.WriteFile(configPath, []byte(configB), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := proxy.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if got := requestBody(t, client, "http://api.example.com/x"); !strings.HasPrefix(got, "B:/x") {
		t.Fatalf("after concurrent reloads: %q", got)
	}
}

// 等长改动：轮询靠 size 与 mtime 判断变化，字节数相同也必须靠 mtime 命中
func TestWatch_SameSizeEditReloads(t *testing.T) {
	up := recordingServer(t, "upstream")
	base := "servers:\n  - domain: api.example.com\n    routes:\n      - prefix: /\n        upstream: " + up.URL + "\n        headers:\n          request:\n            Host: "
	configA := base + "h-one\n"
	configB := base + "h-two\n"
	if len(configA) != len(configB) {
		t.Fatalf("测试前提：两份配置须等长，%d vs %d", len(configA), len(configB))
	}

	configPath := testutil.ConfigFile(t, "r.yaml", configA)
	servers := testNameservers(t)
	proxy, err := New(configPath, NewTransport(servers.DialContext), nil, nil, servers)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	client := proxyClient(startListener(t, proxy))

	stop := make(chan struct{})
	go proxy.WatchFile(20*time.Millisecond, stop)
	t.Cleanup(func() { close(stop) })
	time.Sleep(50 * time.Millisecond) // 等基线快照落定，且让后续写入错开 mtime 的毫秒级粒度

	waitBody := func(want string) {
		deadline := time.Now().Add(3 * time.Second)
		for {
			if got := requestBody(t, client, "http://api.example.com/x"); strings.Contains(got, want) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("等待响应包含 %q 超时", want)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	waitBody("|host=h-one")
	_ = os.WriteFile(configPath, []byte(configB), 0o644)
	waitBody("|host=h-two")
}
