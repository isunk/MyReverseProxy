package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"strconv"
	"time"

	"mrp/internal/ca"
	"mrp/internal/frontend"
	"mrp/internal/log"
	"mrp/internal/netutil"
)

const (
	connectEstablished   = "HTTP/1.1 200 Connection Established\r\n\r\n"
	connectBadGateway    = "HTTP/1.1 502 Bad Gateway\r\n\r\n"
	tunnelDialTimeout    = 10 * time.Second
	mitmHandshakeTimeout = 10 * time.Second
)

func (p *Proxy) handleConnect(writer http.ResponseWriter, request *http.Request) {
	protocol, port, domain := targetOf(request)
	client, ok := hijackConn(writer)
	if !ok {
		return
	}
	// serveConnect 未接管（transferred=false）的连接仍在本函数手里，由这里关闭收尾
	if transferred := p.serveConnect(client, protocol, port, domain); !transferred {
		client.Close()
	}
}

func hijackConn(writer http.ResponseWriter) (net.Conn, bool) {
	hijacker, ok := writer.(http.Hijacker)
	if !ok {
		http.Error(writer, "hijack unsupported", http.StatusInternalServerError)
		return nil, false
	}
	client, bufioRW, err := hijacker.Hijack()
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return nil, false
	}
	// 保留 http.Server 内部 bufio.Reader 预读的数据（客户端紧跟 CONNECT 发送的字节）。
	return &frontend.BufferedConn{Conn: client, Reader: bufioRW.Reader}, true
}

// serveConnect 按 CONNECT 目标分发：命中虚拟服务器走 MITM，否则透传隧道。
func (p *Proxy) serveConnect(client net.Conn, protocol string, port int, domain string) (transferred bool) {
	if !p.table.Load().Has(protocol, port, domain) {
		log.Info("tunnel started domain=%s port=%d", domain, port)
		p.tunnel(client, domain, port)
		// 隧道按规范化目标拨号：Host 缺端口补协议默认端口，IPv6 裸地址补括号，否则 SplitHostPort 报错使目标不可达。
		return false
	}
	if p.tlsConfig == nil {
		log.Warn("mitm skipped domain=%s port=%d: no ca certificate", domain, port)
		_, _ = client.Write([]byte(connectBadGateway))
		return false
	}
	log.Info("mitm started domain=%s port=%d", domain, port)
	if _, err := client.Write([]byte(connectEstablished)); err != nil {
		return false
	}
	tlsConn := tls.Server(client, mitmTLSConfig(p.tlsConfig, p.authority, domain))
	// MITM 握手带超时以防慢速客户端挂起；失败时识别客户端未信任 CA 并给出可操作提示
	_ = tlsConn.SetDeadline(time.Now().Add(mitmHandshakeTimeout))
	if err := tlsConn.Handshake(); err != nil {
		var opErr *net.OpError
		remoteAlert := errors.As(err, &opErr) && opErr.Op == "remote error"
		now := time.Now()
		nb, na, ok := time.Time{}, time.Time{}, false
		if p.authority != nil {
			nb, na, ok = p.authority.CertValidity(domain)
		}
		certValid := ok && !now.Before(nb) && now.Before(na)
		nbStr, naStr := "unknown", "unknown"
		if ok {
			nbStr, naStr = nb.UTC().Format(time.RFC3339), na.UTC().Format(time.RFC3339)
		}
		log.Warn("mitm handshake failed domain=%s port=%d server_now=%s cert_not_before=%s cert_not_after=%s cert_now_valid=%v remote_alert=%v err=%v",
			domain, port, now.UTC().Format(time.RFC3339), nbStr, naStr, certValid, remoteAlert, err)
		// 客户端明确拒绝服务端证书：证书仍有效多为未信任 CA/固定证书；证书已过期/未生效则核对时钟与证书有效期
		if remoteAlert && untrustedCAAlerts[opErr.Err.Error()] {
			if certValid {
				log.Warn("mitm handshake failed domain=%s port=%d reason=client does not trust proxy ca certificate hint=install and trust the ca certificate err=%v", domain, port, err)
			} else {
				log.Warn("mitm handshake failed domain=%s port=%d reason=served certificate not valid at server time hint=check device/browser clock and certificate validity cert_not_before=%s cert_not_after=%s server_now=%s err=%v", domain, port, nbStr, naStr, now.UTC().Format(time.RFC3339), err)
			}
		}
		tlsConn.Close()
		return false
	}
	tlsConn.SetDeadline(time.Time{})
	return frontend.ServeSingleConn(frontend.New(p.Handler()), tlsConn)
}

// mitmTLSConfig 为单条 MITM 隧道构造 TLS 配置：SNI 缺失时回退 CONNECT 目标域名再签发。
func mitmTLSConfig(template *tls.Config, authority *ca.Authority, domain string) *tls.Config {
	if template.GetCertificate == nil || authority == nil {
		return template
	}
	connConfig := template.Clone()
	connConfig.GetCertificate = func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		// 客户端对 IP 直连不发 SNI，握手回调拿不到目标，故回退到 CONNECT 目标域名再签发
		if hello.ServerName == "" {
			hello.ServerName = domain
		}
		return authority.GetCertificate(hello)
	}
	return connConfig
}

// untrustedCAAlerts 客户端因校验证书失败（未信任代理 CA）回送的 TLS alert 文本，对齐 crypto/tls 字符串。
var untrustedCAAlerts = map[string]bool{
	"tls: bad certificate":               true,
	"tls: unsupported certificate":       true,
	"tls: unknown certificate":           true,
	"tls: unknown certificate authority": true,
}

// dialTunnel 以隧道超时经 nameservers 拨号目标。
func (p *Proxy) dialTunnel(host string, port int) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), tunnelDialTimeout)
	defer cancel()
	return p.nameservers.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
}

// tunnel 在客户端与目标之间双向搬运字节，不做任何内容检查或改写。
func (p *Proxy) tunnel(client net.Conn, domain string, port int) {
	upstream, err := p.dialTunnel(domain, port)
	if err != nil {
		log.Error("upstream dial failed domain=%s port=%d err=%v", domain, port, err)
		_, _ = client.Write([]byte(connectBadGateway))
		return
	}
	defer upstream.Close()
	if _, err := client.Write([]byte(connectEstablished)); err != nil {
		return
	}
	netutil.Relay(client, upstream)
}
