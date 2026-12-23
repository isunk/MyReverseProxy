package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
	"mrp/internal/log"
	"mrp/internal/netutil"
	"mrp/internal/route"
)

// Config 顶层配置：Servers 虚拟服务器，Hosts 静态域名解析，Nameservers 上游 DNS。
type Config struct {
	Servers     []Server           `yaml:"servers"`
	Hosts       map[string]HostIPs `yaml:"hosts"`
	Nameservers []string           `yaml:"nameservers"`
}

// HostIPs 允许 hosts 值写成单个 IP 字符串或 IP 列表。
type HostIPs []string

func (h *HostIPs) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		var s string
		if err := value.Decode(&s); err != nil {
			return err
		}
		*h = HostIPs{s}
		return nil
	}
	var list []string
	if err := value.Decode(&list); err != nil {
		return err
	}
	*h = HostIPs(list)
	return nil
}

// ResolverConfig 上游解析配置：DNS 服务器与静态 hosts 映射。
type ResolverConfig struct {
	Nameservers []string
	Hosts       map[string][]string
}

// Server 一个虚拟服务器及其路由条目；protocol 与 port 省略时匹配任意取值。
type Server struct {
	Domain   string  `yaml:"domain"`
	Port     int     `yaml:"port"`
	Protocol string  `yaml:"protocol"` // 仅支持 HTTP/HTTPS 反向代理，不提供 TCP/UDP 端口转发。
	Routes   []Route `yaml:"routes"`
}

// Route 路由：prefix 匹配请求；upstream 转发（篡改目标）；status/body 覆写响应。
type Route struct {
	Prefix   string  `yaml:"prefix"`
	Upstream string  `yaml:"upstream"`
	Status   int     `yaml:"status"`
	Body     string  `yaml:"body"`
	Headers  Headers `yaml:"headers"`
}

// Headers 消息头改写：Request 篡改请求头，Response 覆写响应头，同名覆写。
type Headers struct {
	Request  map[string]string `yaml:"request"`
	Response map[string]string `yaml:"response"`
}

// Load 读取配置，构建路由表并返回上游解析配置（DNS 服务器与静态 hosts）。
func Load(path string) (*route.Table, ResolverConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, ResolverConfig{}, fmt.Errorf("read config: %w", err)
	}
	config, err := Parse(data)
	if err != nil {
		return nil, ResolverConfig{}, err
	}
	table, err := buildTable(config)
	if err != nil {
		return nil, ResolverConfig{}, err
	}
	hosts, err := buildHosts(config.Hosts)
	if err != nil {
		return nil, ResolverConfig{}, err
	}
	return table, ResolverConfig{Nameservers: config.Nameservers, Hosts: hosts}, nil
}

// Parse 解析 YAML 配置；开启 KnownFields，未知字段直接报错以免配置写错被静默忽略。
func Parse(data []byte) (*Config, error) {
	var config Config
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&config); err != nil {
		// 空文件与纯注释在 yaml 里都表现为 EOF，透出原始错误会让用户无从定位
		if errors.Is(err, io.EOF) {
			return nil, errors.New("config file is empty")
		}
		return nil, fmt.Errorf("parse config: %w", err)
	}
	return &config, nil
}

// buildTable 把配置构建为按声明顺序排列的域名分组表，同一 domain 值可按 (protocol, port) 组合声明多条。
func buildTable(config *Config) (*route.Table, error) {
	table := route.NewTable()
	for i, server := range config.Servers {
		// 剥离 FQDN 尾点，与请求侧 normalizeDomain 对齐：配置 example.org. 与请求域 example.org 视为同一域。
		name := netutil.NormalizeDomain(strings.TrimSpace(server.Domain))
		if name == "" {
			return nil, fmt.Errorf("servers[%d]: domain is required", i)
		}
		if err := validateDomainPattern(name); err != nil {
			return nil, fmt.Errorf("servers[%d] domain %q: %w", i, server.Domain, err)
		}
		entry, err := buildServerEntry(i, server)
		if err != nil {
			return nil, err
		}
		routes, err := buildRoutes(i, server)
		if err != nil {
			return nil, err
		}
		if err := table.Add(name, entry, routes); err != nil {
			return nil, fmt.Errorf("servers[%d]: %w", i, err)
		}
	}
	return table, nil
}

// validateDomainPattern 校验归一后的 domain 值：通配符仅允许 * 与 *.suffix，其余位置出现 * 视为配置错误。
func validateDomainPattern(name string) error {
	if name == "*" {
		return nil
	}
	if strings.HasPrefix(name, "*.") {
		if name == "*." {
			return errors.New(`suffix is empty, use "*" to match all domains`)
		}
		if strings.Contains(name[2:], "*") {
			return errors.New("wildcard must be the leading label")
		}
		return nil
	}
	if strings.Contains(name, "*") {
		return errors.New("wildcard must be the leading label")
	}
	return nil
}

// buildServerEntry 归一 server 条目的协议与端口：protocol 省略匹配任意协议，port 为 0 匹配任意端口。
func buildServerEntry(index int, server Server) (*route.Entry, error) {
	protocol := strings.ToLower(strings.TrimSpace(server.Protocol))
	switch protocol {
	case "", route.ProtocolHTTP, route.ProtocolHTTPS:
	default:
		return nil, fmt.Errorf("servers[%d] domain %q protocol %q is not supported", index, server.Domain, server.Protocol)
	}
	port := server.Port
	if port != 0 && !netutil.ValidPortInt(port) {
		return nil, fmt.Errorf("servers[%d] domain %q port %d must be 1-65535", index, server.Domain, server.Port)
	}
	return &route.Entry{Protocol: protocol, Port: port}, nil
}

// buildRoutes 构建路由：prefix 必填以 / 开头且不重复；upstream 转发，status/body 覆写响应。
func buildRoutes(index int, server Server) ([]*route.Route, error) {
	seen := map[string]bool{}
	entries := make([]*route.Route, 0, len(server.Routes))
	for j, configured := range server.Routes {
		prefix := strings.TrimSpace(configured.Prefix)
		upstream := strings.TrimSpace(configured.Upstream)
		where := fmt.Sprintf("servers[%d] domain %q route[%d]", index, server.Domain, j)
		if prefix == "" {
			return nil, fmt.Errorf("%s: prefix is required", where)
		}
		if !strings.HasPrefix(prefix, "/") {
			return nil, fmt.Errorf("%s prefix %q must start with /", where, prefix)
		}
		if seen[prefix] {
			return nil, fmt.Errorf("%s prefix %q is duplicated", where, prefix)
		}
		seen[prefix] = true
		r := &route.Route{
			Prefix: prefix,
			Status: configured.Status,
			Body:   configured.Body,
			Headers: route.HeaderRewrite{
				Request:  configured.Headers.Request,
				Response: configured.Headers.Response,
			},
		}
		// upstream 转发；status/body 覆写响应（无 upstream 时即返回内容）。
		if upstream != "" {
			target, err := route.ParseTarget(upstream)
			if err != nil {
				return nil, fmt.Errorf("%s prefix %q upstream %q: %w", where, prefix, upstream, err)
			}
			r.Target = target
		} else if r.Status == 0 {
			r.Status = 200 // 无 upstream 且未指定状态码时默认 200
		}
		// status 取值须为 200-599（仅当设置了 status）。
		if r.Status != 0 && (r.Status < 200 || r.Status > 599) {
			return nil, fmt.Errorf("%s prefix %q status %d must be 200-599", where, prefix, r.Status)
		}
		// 204/205/304 按协议不得携带消息体：204/304 Go 服务端会静默丢弃 body，205 会实际发送，配置了均无效。
		if r.Body != "" && (r.Status == 204 || r.Status == 205 || r.Status == 304) {
			return nil, fmt.Errorf("%s prefix %q status %d must not carry a body", where, prefix, r.Status)
		}
		entries = append(entries, r)
	}
	return entries, nil
}

// buildHosts 归一 hosts：键支持 * 与 *.suffix 通配，值须为合法 IP，返回 pattern -> IP 列表。
func buildHosts(entries map[string]HostIPs) (map[string][]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	hosts := make(map[string][]string, len(entries))
	for rawPattern, ips := range entries {
		pattern := netutil.NormalizeDomain(strings.TrimSpace(rawPattern))
		if pattern == "" {
			return nil, errors.New("hosts: domain key is empty")
		}
		if err := validateDomainPattern(pattern); err != nil {
			return nil, fmt.Errorf("hosts %q: %w", rawPattern, err)
		}
		if _, dup := hosts[pattern]; dup {
			return nil, fmt.Errorf("hosts %q: duplicated after normalization", rawPattern)
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("hosts %q: at least one ip is required", rawPattern)
		}
		normalized := make([]string, len(ips))
		for i, raw := range ips {
			ip := net.ParseIP(strings.TrimSpace(raw))
			if ip == nil {
				return nil, fmt.Errorf("hosts %q: %q is not an ip address", rawPattern, raw)
			}
			normalized[i] = ip.String()
		}
		hosts[pattern] = normalized
	}
	return hosts, nil
}

// Ensure 在配置文件不存在时写入默认配置，已存在则不改动。
func Ensure(path string) error {
	_, err := os.Stat(path)
	if err == nil {
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	if err := os.WriteFile(path, defaultConfig, 0o644); err != nil {
		return err
	}
	log.Info("config created path=%s", path)
	return nil
}
