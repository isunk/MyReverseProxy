package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
	"mrp/internal/log"
	"mrp/internal/netutil"
	"mrp/internal/route"
)

// Config 顶层配置：Servers 为按域名分组的虚拟服务器，Nameservers 为上游域名解析用的 DNS 服务器。
type Config struct {
	Servers     []Server `yaml:"servers"`
	Nameservers []string `yaml:"nameservers"`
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

// Load 读取配置并构建路由表，同时返回配置声明的 DNS 服务器。
func Load(path string) (*route.Table, []string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read config: %w", err)
	}
	config, err := Parse(data)
	if err != nil {
		return nil, nil, err
	}
	table, err := buildTable(config)
	if err != nil {
		return nil, nil, err
	}
	return table, config.Nameservers, nil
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
			return nil, fmt.Errorf("servers[%d]: 匹配请求参数 domain 必填", i)
		}
		if err := validateDomainPattern(name); err != nil {
			return nil, fmt.Errorf("servers[%d] domain %q: 匹配请求参数 %w", i, server.Domain, err)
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
			return errors.New(`通配符后缀为空，用 "*" 匹配全部域名`)
		}
		if strings.Contains(name[2:], "*") {
			return errors.New("匹配请求参数：通配符只能作为首段")
		}
		return nil
	}
	if strings.Contains(name, "*") {
		return errors.New("匹配请求参数：通配符只能作为首段")
	}
	return nil
}

// buildServerEntry 归一 server 条目的协议与端口：protocol 省略匹配任意协议，port 为 0 匹配任意端口。
func buildServerEntry(index int, server Server) (*route.Entry, error) {
	protocol := strings.ToLower(strings.TrimSpace(server.Protocol))
	switch protocol {
	case "", route.ProtocolHTTP, route.ProtocolHTTPS:
	default:
		return nil, fmt.Errorf("servers[%d] domain %q: 匹配请求参数 protocol %q 不支持（仅 http/https）", index, server.Domain, server.Protocol)
	}
	port := server.Port
	if port != 0 && !netutil.ValidPortInt(port) {
		return nil, fmt.Errorf("servers[%d] domain %q: 匹配请求参数 port %d 须为 1-65535", index, server.Domain, server.Port)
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
			return nil, fmt.Errorf("%s: 匹配请求参数 prefix 必填", where)
		}
		if !strings.HasPrefix(prefix, "/") {
			return nil, fmt.Errorf("%s: 匹配请求参数 prefix %q 必须以 / 开头", where, prefix)
		}
		if seen[prefix] {
			return nil, fmt.Errorf("%s: 匹配请求参数 prefix %q 重复", where, prefix)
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
				return nil, fmt.Errorf("%s prefix %q: 篡改请求参数 upstream %q: %w", where, prefix, upstream, err)
			}
			r.Target = target
		} else if r.Status == 0 {
			r.Status = 200 // 无 upstream 且未指定状态码时默认 200
		}
		// status 取值须为 200-599（仅当设置了 status）。
		if r.Status != 0 && (r.Status < 200 || r.Status > 599) {
			return nil, fmt.Errorf("%s prefix %q: 覆写响应参数 status %d 须为 200-599", where, prefix, r.Status)
		}
		// 204/205/304 按协议不得携带消息体：204/304 Go 服务端会静默丢弃 body，205 会实际发送，配置了均无效。
		if r.Body != "" && (r.Status == 204 || r.Status == 205 || r.Status == 304) {
			return nil, fmt.Errorf("%s prefix %q: 覆写响应参数 status %d 不得携带 body", where, prefix, r.Status)
		}
		entries = append(entries, r)
	}
	return entries, nil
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
