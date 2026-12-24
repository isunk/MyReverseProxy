package ca

import (
	"time"

	"mrp/internal/netutil"
)

// CertValidity 返回缓存中该域名证书的生效/失效时刻，供 MITM 握手失败时打印诊断（区分证书过期 / 设备时钟偏差 / 不信任 CA）。
func (a *Authority) CertValidity(serverName string) (notBefore, notAfter time.Time, ok bool) {
	cert, hit := a.cache.Get(netutil.NormalizeDomain(serverName))
	if !hit || cert.Leaf == nil {
		return time.Time{}, time.Time{}, false
	}
	return cert.Leaf.NotBefore, cert.Leaf.NotAfter, true
}
