package dns

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"mrp/internal/cache"
	"mrp/internal/log"
	"mrp/internal/netutil"
	"mrp/internal/singleflight"
)

const (
	nameserverDefaultPort = "53"
	dialerTimeout         = 5 * time.Second
	keepAlive             = 30 * time.Second
	AttemptTimeout        = time.Second
	TTL                   = 30 * time.Second
	maxCached             = 512
)

// Resolver 持有可热更新的 DNS 服务器列表并注入拨号链路，结果按 TTL 缓存。
type Resolver struct {
	current        atomic.Pointer[state]
	attemptTimeout time.Duration
	ttl            time.Duration
	udpDialer      *net.Dialer
	tcpDialer      *net.Dialer
	system         *net.Resolver
	cache          *cache.Cache[[]string]
	hosts          atomic.Pointer[hostsTable]

	inflight singleflight.Group[[]string] // 合并同域并发解析：TTL 过期瞬间多个请求只发一次 DNS 查询
}

type state struct {
	addresses []string
	resolvers []*net.Resolver
}

// hostsTable 静态域名解析表：精确、*.suffix（单层子域）通配、* 兜底；后缀越长越优先。
type hostsTable struct {
	exact    map[string][]string
	wildcard []wildcardHost
	catchAll []string
}

type wildcardHost struct {
	suffix string
	ips    []string
}

func buildHostsTable(hosts map[string][]string) *hostsTable {
	t := &hostsTable{exact: make(map[string][]string, len(hosts))}
	for pattern, ips := range hosts {
		switch {
		case pattern == "*":
			t.catchAll = ips
		case strings.HasPrefix(pattern, "*."):
			t.wildcard = append(t.wildcard, wildcardHost{suffix: pattern[2:], ips: ips})
		default:
			t.exact[pattern] = ips
		}
	}
	slices.SortStableFunc(t.wildcard, func(a, b wildcardHost) int { return len(b.suffix) - len(a.suffix) })
	return t
}

func (t *hostsTable) lookup(host string) ([]string, bool) {
	if t == nil {
		return nil, false
	}
	if ips, ok := t.exact[host]; ok {
		return ips, true
	}
	for _, w := range t.wildcard {
		label, ok := strings.CutSuffix(host, "."+w.suffix)
		if ok && label != "" && !strings.Contains(label, ".") {
			return w.ips, true
		}
	}
	if t.catchAll != nil {
		return t.catchAll, true
	}
	return nil, false
}

func hostsSignature(t *hostsTable) string {
	if t == nil {
		return ""
	}
	var b strings.Builder
	keys := make([]string, 0, len(t.exact))
	for k := range t.exact {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte(':')
		b.WriteString(strings.Join(t.exact[k], ","))
		b.WriteByte(';')
	}
	for _, w := range t.wildcard {
		b.WriteString("*.")
		b.WriteString(w.suffix)
		b.WriteByte(':')
		b.WriteString(strings.Join(w.ips, ","))
		b.WriteByte(';')
	}
	if t.catchAll != nil {
		b.WriteString("*:")
		b.WriteString(strings.Join(t.catchAll, ","))
	}
	return b.String()
}

func New(attemptTimeout, ttl time.Duration, entries []string) (*Resolver, error) {
	addresses, err := normalizeNameservers(entries)
	if err != nil {
		return nil, err
	}
	set := &Resolver{
		attemptTimeout: attemptTimeout,
		ttl:            ttl,
		udpDialer:      &net.Dialer{Timeout: dialerTimeout},
		tcpDialer:      &net.Dialer{Timeout: dialerTimeout, KeepAlive: keepAlive},
		system:         &net.Resolver{PreferGo: true},
		cache:          cache.New[[]string](maxCached, ttl),
	}
	set.hosts.Store(buildHostsTable(nil))
	set.current.Store(&state{addresses: addresses, resolvers: set.buildResolvers(addresses)})
	return set, nil
}

// Update 用新的服务器列表重建解析器，返回列表是否实际变化。
func (r *Resolver) Update(entries []string) (bool, error) {
	addresses, err := normalizeNameservers(entries)
	if err != nil {
		return false, err
	}
	current := r.current.Load()
	if slices.Equal(current.addresses, addresses) {
		return false, nil
	}
	r.current.Store(&state{addresses: addresses, resolvers: r.buildResolvers(addresses)})
	r.cache.Clear()
	// 变化详情用 Debug 级：启动时 main 已打 Info 级 nameservers 日志，热加载由上层总日志覆盖。
	log.Debug("nameservers updated addresses=%s", describeAddresses(addresses))
	return true, nil
}

// UpdateHosts 替换静态 hosts 映射，返回是否变化；hosts 在缓存与 DNS 之前生效，无需清缓存。
func (r *Resolver) UpdateHosts(hosts map[string][]string) (bool, error) {
	next := buildHostsTable(hosts)
	if hostsSignature(r.hosts.Load()) == hostsSignature(next) {
		return false, nil
	}
	r.hosts.Store(next)
	log.Debug("hosts updated entries=%d", len(hosts))
	return true, nil
}

// Addresses 返回当前生效服务器地址的副本，避免外部修改内部状态。
func (r *Resolver) Addresses() []string {
	return slices.Clone(r.current.Load().addresses)
}

// Describe 渲染当前生效服务器列表用于日志展示。
func (r *Resolver) Describe() string {
	return describeAddresses(r.Addresses())
}

// DialContext 拨向指定地址：IP 字面量直接拨号跳过 DNS，域名经 dialHost 解析后拨号。
func (r *Resolver) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if net.ParseIP(host) != nil {
		return r.connect(ctx, network, address)
	}
	return r.dialHost(ctx, network, host, port)
}

// Resolve 返回 host 的解析目标（host:port），与 DialContext 共用同一解析链路；供非 TCP 通道（SOCKS5 UDP）解析目标。
func (r *Resolver) Resolve(ctx context.Context, host string, port int) ([]string, error) {
	portText := strconv.Itoa(port)
	if net.ParseIP(host) != nil {
		return []string{net.JoinHostPort(host, portText)}, nil
	}
	targets, _, err := r.lookup(ctx, host, portText)
	return targets, err
}

// dialHost 先取缓存的解析结果，未命中才发 DNS 查询，再逐个尝试解析出的地址。
func (r *Resolver) dialHost(ctx context.Context, network, host, port string) (net.Conn, error) {
	targets, fromCache, err := r.lookup(ctx, host, port)
	if err != nil {
		return nil, err
	}
	conn, lastError := r.connectAny(ctx, network, targets)
	if conn != nil || !fromCache {
		return conn, lastError
	}
	r.dropCached(host, port) // 缓存的地址已连不上：视为解析结果过期，丢弃后立即重解析一次
	fresh, _, err := r.lookup(ctx, host, port)
	if err != nil {
		return nil, err
	}
	return r.connectAny(ctx, network, fresh)
}

func (r *Resolver) connectAny(ctx context.Context, network string, targets []string) (net.Conn, error) {
	var lastError error
	for _, target := range targets {
		conn, err := r.connect(ctx, network, target)
		if err == nil {
			return conn, nil
		}
		lastError = err
	}
	return nil, lastError
}

func (r *Resolver) connect(ctx context.Context, network, address string) (net.Conn, error) {
	return r.tcpDialer.DialContext(ctx, network, address)
}

// lookup 未命中缓存则合并同域并发解析（首个请求发起 DNS 查询，其余等待同一结果）并写入缓存。
func (r *Resolver) lookup(ctx context.Context, host, port string) (targets []string, fromCache bool, err error) {
	if ips, ok := r.hostsFor(host); ok {
		return joinHostPorts(ips, port), false, nil
	}
	key := net.JoinHostPort(host, port)
	if cached, ok := r.cache.Get(key); ok {
		return cached, true, nil
	}
	call, leader := r.inflight.Begin(key)
	if !leader {
		targets, err = call.WaitContext(ctx)
		return targets, false, err
	}
	// 兜底：resolve panic 时转为错误返回并注销 inflight，
	// 避免同域并发解析永久阻塞在 Wait、单次解析异常不中断进程。
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("dns resolve %s panic: %v", key, recovered)
		}
		r.inflight.Finish(key, call, targets, err)
	}()

	targets, err = r.resolve(ctx, host, port)
	if err != nil {
		return nil, false, err
	}
	r.cache.Put(key, targets)
	return targets, false, nil
}

// hostsFor 命中静态 hosts 时返回其 IP 列表（键大小写不敏感、去尾点）。
func (r *Resolver) hostsFor(host string) ([]string, bool) {
	return r.hosts.Load().lookup(netutil.NormalizeDomain(host))
}

// joinHostPorts 把 IP 列表拼成 host:port 候选。
func joinHostPorts(ips []string, port string) []string {
	targets := make([]string, len(ips))
	for i, ip := range ips {
		targets[i] = net.JoinHostPort(ip, port)
	}
	return targets
}

// dropCached 丢弃缓存的解析结果，缓存地址全部连不上时调用以触发立即重解析。
func (r *Resolver) dropCached(host, port string) {
	r.cache.Evict(net.JoinHostPort(host, port))
}

// resolve 按配置顺序尝试 DNS 服务器，单次尝试超时后切换下一台。
func (r *Resolver) resolve(ctx context.Context, host, port string) ([]string, error) {
	var lastError error
	for _, resolver := range r.current.Load().resolvers {
		attempt, cancel := context.WithTimeout(ctx, r.attemptTimeout)
		ips, err := resolver.LookupIPAddr(attempt, host)
		cancel()
		if err == nil && len(ips) > 0 {
			return formatTargets(ips, port), nil
		}
		// 兜底防御：err 为 nil 却无地址时不能向上返回 (nil, nil)，
		// 否则调用链会产出 nil 连接与 nil 错误，击穿 transport 的错误处理。
		if err == nil {
			err = fmt.Errorf("dns lookup %q returned no addresses", host)
		}
		lastError = err
	}
	return nil, lastError
}

func formatTargets(ips []net.IPAddr, port string) []string {
	// 与 net.Dialer 对双栈网络的排序一致：IPv4 在前，避免无 IPv6 路由时每轮先失败一次
	slices.SortStableFunc(ips, func(a, b net.IPAddr) int {
		if (a.IP.To4() != nil) == (b.IP.To4() != nil) {
			return 0
		}
		if a.IP.To4() != nil {
			return -1
		}
		return 1
	})
	targets := make([]string, len(ips))
	for i, ip := range ips {
		targets[i] = net.JoinHostPort(ip.String(), port)
	}
	return targets
}

// ClearCache 清空解析缓存，配置变更后调用以丢弃旧解析结果。
func (r *Resolver) ClearCache() {
	r.cache.Clear()
}

// CacheSize 返回当前缓存的解析条目数，用于观测解析缓存是否生效。
func (r *Resolver) CacheSize() int {
	return r.cache.Size()
}

// buildResolvers 按地址构建解析器，每台 DNS 服务器一台，供 resolve 依次尝试。
func (r *Resolver) buildResolvers(addresses []string) []*net.Resolver {
	if len(addresses) == 0 {
		return []*net.Resolver{r.system}
	}
	resolvers := make([]*net.Resolver, len(addresses))
	for i, address := range addresses {
		resolvers[i] = &net.Resolver{PreferGo: true, Dial: r.dialServer(address)}
	}
	return resolvers
}

// dialServer 固定拨向指定 DNS 服务器，忽略系统 resolv.conf 给出的服务器地址。
func (r *Resolver) dialServer(address string) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, _ string) (net.Conn, error) {
		return r.udpDialer.DialContext(ctx, network, address)
	}
}

// describeAddresses 渲染当前服务器列表用于日志：空列表表示按系统默认 DNS 解析。
func describeAddresses(addresses []string) string {
	if len(addresses) == 0 {
		return "system"
	}
	return strings.Join(addresses, ",")
}

func normalizeNameservers(entries []string) ([]string, error) {
	addresses := make([]string, 0, len(entries))
	for _, entry := range entries {
		address, err := normalizeNameserver(entry)
		if err != nil {
			return nil, err
		}
		addresses = append(addresses, address)
	}
	return addresses, nil
}

func normalizeNameserver(entry string) (string, error) {
	host := strings.TrimSpace(entry)
	port := nameserverDefaultPort
	if parsedHost, parsedPort, err := net.SplitHostPort(host); err == nil {
		host = parsedHost
		port = parsedPort
	}
	if ip := net.ParseIP(host); ip == nil {
		return "", fmt.Errorf("dns nameserver %q is not an ip address", entry)
	}
	if _, ok := netutil.ParsePort(port); !ok {
		return "", fmt.Errorf("dns nameserver %q port must be 1-65535", entry)
	}
	return net.JoinHostPort(host, port), nil
}
