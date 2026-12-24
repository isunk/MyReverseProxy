package ca

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"sync"
	"time"

	"mrp/internal/cache"
	"mrp/internal/log"
	"mrp/internal/netutil"
	"mrp/internal/singleflight"
)

const maxCachedCerts = 512

var (
	// certTTL 证书有效期。默认 2 分钟（临时测试值，便于快速触发证书过期问题）；生产用 MRP_CERT_TTL=24h 覆盖。
	certTTL = 2 * time.Minute
	// certRenewBefore 缓存比证书提前续签的余量（证书有效期 1/12）：24h→2h，2min→10s。
	certRenewBefore = certTTL / 12
	// sessionResumeMargin 恢复会话时要求证书剩余有效期的最小余量（证书有效期 1/12）：24h→2h，2min→10s。
	sessionResumeMargin = certTTL / 12
)

func init() {
	if v := os.Getenv("MRP_CERT_TTL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			certTTL = d
			certRenewBefore = d / 12
			sessionResumeMargin = d / 12
		}
	}
}

var serialLimit = new(big.Int).Lsh(big.NewInt(1), 128)

// validityTag 标识 SessionState.Extra 中由本模块写入的“绑定证书到期时刻”条目：mrp + 版本号，避免与其他层冲突。
var validityTag = []byte{'m', 'r', 'p', 0x01}

// Authority 按握手目标名（SNI 或构造的 hello）用持有的 CA 现场签发服务端证书，结果按域名缓存。
type Authority struct {
	cert     *x509.Certificate
	key      crypto.Signer
	cache    *cache.Cache[*tls.Certificate]
	inflight singleflight.Group[*tls.Certificate]

	cipherOnce sync.Once
	cipher     *sessionCipher
	cipherErr  error
}

func New(cert *x509.Certificate, key crypto.Signer) *Authority {
	return &Authority{
		cert:  cert,
		key:   key,
		cache: cache.New[*tls.Certificate](maxCachedCerts, certTTL-certRenewBefore),
	}
}

// GetCertificate 按客户端 SNI 取证书：命中缓存即返回，同域名并发握手合并为一次签发。
func (a *Authority) GetCertificate(hello *tls.ClientHelloInfo) (cert *tls.Certificate, err error) {
	serverName := netutil.NormalizeDomain(hello.ServerName)
	if serverName == "" {
		return nil, errors.New("sni is missing, cannot sign certificate")
	}
	if cached, ok := a.cache.Get(serverName); ok {
		return cached, nil
	}
	call, leader := a.inflight.Begin(serverName)
	if !leader {
		return call.Wait()
	}
	// 兜底：sign panic 被 net/http 层 recover 后若不注销 inflight，该域名的握手会永久阻塞在 wait 上。
	defer func() { a.inflight.Finish(serverName, call, cert, err) }()
	// 双检：Get 未命中到取得 leader 之间，可能已有上一轮签发完成并写入缓存
	if cached, ok := a.cache.Get(serverName); ok {
		return cached, nil
	}
	cert, err = a.sign(serverName)
	if err == nil {
		a.cache.Put(serverName, cert)
	}
	return cert, err
}

// ClearCache 清空已签发证书缓存，热加载后调用以丢弃旧状态
func (a *Authority) ClearCache() {
	a.cache.Clear()
}

// sign 现场签发单个域名的证书：密钥不复用，NotBefore 回拨一小时，证书链带 CA 根证书。
func (a *Authority) sign(serverName string) (*tls.Certificate, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return nil, err
	}
	current := time.Now()
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: serverName},
		NotBefore:    current.Add(-time.Hour),
		NotAfter:     current.Add(certTTL),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	// 名字为 IP 字面量时按 IP SAN 签发：客户端校验 https://<ip> 走 IPAddresses 而非 DNSNames
	if ip := net.ParseIP(serverName); ip != nil {
		template.IPAddresses = []net.IP{ip}
	} else {
		template.DNSNames = []string{serverName}
	}
	der, err := x509.CreateCertificate(rand.Reader, template, a.cert, &priv.PublicKey, a.key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{
		Certificate: [][]byte{der, a.cert.Raw},
		PrivateKey:  priv,
		Leaf:        leaf,
	}, nil
}

// certNotAfter 返回缓存中该域名证书的到期时刻，供会话票证绑定证书有效期使用。
func (a *Authority) certNotAfter(serverName string) (time.Time, bool) {
	cert, ok := a.cache.Get(serverName)
	if !ok || cert.Leaf == nil {
		return time.Time{}, false
	}
	return cert.Leaf.NotAfter, true
}

// ticketCipher 惰性构建票证加解密器：New 无法返回错误，故把可能失败的初始化推迟到首次使用并把错误向上返回，避免 panic。
func (a *Authority) ticketCipher() (*sessionCipher, error) {
	a.cipherOnce.Do(func() {
		a.cipher, a.cipherErr = newSessionCipher()
	})
	return a.cipher, a.cipherErr
}

// wrapSession 完整握手后把会话状态连同所用证书的到期时刻一起加密成票证；取不到证书到期时刻则写 0，令后续不再恢复。
func (a *Authority) wrapSession(cs tls.ConnectionState, ss *tls.SessionState) ([]byte, error) {
	c, err := a.ticketCipher()
	if err != nil {
		return nil, err
	}
	notAfter := time.Time{}
	if name := netutil.NormalizeDomain(cs.ServerName); name != "" {
		if na, ok := a.certNotAfter(name); ok {
			notAfter = na
		}
	}
	setValidity(ss, notAfter)
	plain, err := ss.Bytes()
	if err != nil {
		return nil, err
	}
	return c.seal(plain)
}

// unwrapSession 解票证并校验绑定证书仍有效：证书过期、临期或无法识别时返回 (nil, nil) 走完整握手，绝不恢复过期证书会话。
func (a *Authority) unwrapSession(identity []byte, _ tls.ConnectionState) (*tls.SessionState, error) {
	c, err := a.ticketCipher()
	if err != nil {
		return nil, nil // 票证器不可用时一律不恢复，退回完整握手
	}
	plain, err := c.open(identity)
	if err != nil {
		return nil, nil // 解密失败（篡改/旧密钥）一律不恢复，但不断开连接
	}
	ss, err := tls.ParseSessionState(plain)
	if err != nil {
		return nil, nil
	}
	notAfter, ok := readValidity(ss)
	if !ok || !time.Now().Add(sessionResumeMargin).Before(notAfter) {
		return nil, nil // 无有效期信息或证书已过期/临期，不恢复，强制完整握手签发新证书
	}
	return ss, nil
}

// Load 加载 CA 证书与私钥并构建签发能力：explicitPair 为 true 跳过存在性检查。
func Load(certPath, keyPath string, explicitPair bool) (*tls.Config, *Authority, error) {
	if !explicitPair {
		certExists := fileExists(certPath)
		keyExists := fileExists(keyPath)
		if !certExists && !keyExists {
			log.Warn("ca certificate missing cert=%s: mitm disabled", certPath)
			return nil, nil, nil
		}
		if certExists != keyExists {
			return nil, nil, fmt.Errorf("cert and key must exist as a pair cert=%s key=%s", certPath, keyPath)
		}
	}
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return nil, nil, err
	}
	caCert, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, nil, err
	}
	if !caCert.IsCA {
		return nil, nil, errors.New("ca certificate is not a ca, cannot sign certificates")
	}
	signer, ok := pair.PrivateKey.(crypto.Signer)
	if !ok {
		return nil, nil, errors.New("private key type is not supported")
	}
	authority := New(caCert, signer)
	tlsConfig := &tls.Config{
		GetCertificate: authority.GetCertificate,
		NextProtos:     []string{"http/1.1"},
		MinVersion:     tls.VersionTLS12,
		// 会话恢复时联动校验绑定证书：WrapSession 打包票证时写入证书到期时刻，UnwrapSession 恢复前校验其是否仍有效。
		WrapSession:   authority.wrapSession,
		UnwrapSession: authority.unwrapSession,
	}
	return tlsConfig, authority, nil
}

// sessionCipher 用进程内 AES-256-GCM 密钥加解密会话票证：WrapSession 的返回值明文过网，必须自行加密并认证。
type sessionCipher struct {
	aead cipher.AEAD
}

func newSessionCipher() (*sessionCipher, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("ca: seed session ticket key: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("ca: init session ticket cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("ca: init session ticket gcm: %w", err)
	}
	return &sessionCipher{aead: aead}, nil
}

func (c *sessionCipher) seal(plain []byte) ([]byte, error) {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("ca: generate session ticket nonce: %w", err)
	}
	return c.aead.Seal(nonce, nonce, plain, nil), nil
}

func (c *sessionCipher) open(data []byte) ([]byte, error) {
	ns := c.aead.NonceSize()
	if len(data) < ns {
		return nil, errors.New("session ticket too short")
	}
	return c.aead.Open(nil, data[:ns], data[ns:], nil)
}

// setValidity 先移除旧的同名条目再追加，避免会话多次续期后 Extra 无限增长；零值写入 0，表示签发时未取到到期时刻。
func setValidity(ss *tls.SessionState, notAfter time.Time) {
	kept := ss.Extra[:0:0]
	for _, e := range ss.Extra {
		if !bytes.HasPrefix(e, validityTag) {
			kept = append(kept, e)
		}
	}
	buf := make([]byte, len(validityTag)+8)
	copy(buf, validityTag)
	if !notAfter.IsZero() {
		binary.BigEndian.PutUint64(buf[len(validityTag):], uint64(notAfter.UnixNano()))
	}
	ss.Extra = append(kept, buf)
}

// readValidity 从 Extra 中读出绑定证书的到期时刻；为 0 表示签发时未取到，视为不可恢复。
func readValidity(ss *tls.SessionState) (time.Time, bool) {
	for _, e := range ss.Extra {
		if bytes.HasPrefix(e, validityTag) && len(e) == len(validityTag)+8 {
			nanos := int64(binary.BigEndian.Uint64(e[len(validityTag):]))
			if nanos == 0 {
				return time.Time{}, false
			}
			return time.Unix(0, nanos), true
		}
	}
	return time.Time{}, false
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
