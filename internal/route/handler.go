package route

import (
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"

	"mrp/internal/log"
	"mrp/internal/netutil"
)

// HeaderRewrite 消息头改写：Request 篡改请求头，Response 覆写响应头，同名覆写。
type HeaderRewrite struct {
	Request  map[string]string
	Response map[string]string
}

// setHeaders 设置消息头，同名覆写；Host 为特殊头，须由调用方写入 req.Host。
func setHeaders(header http.Header, values map[string]string) {
	for name, value := range values {
		if http.CanonicalHeaderKey(name) == "Host" {
			continue
		}
		header.Set(name, value)
	}
}

// hostHeader 取出配置中的 Host（大小写不敏感）。
func hostHeader(values map[string]string) (string, bool) {
	for name, value := range values {
		if http.CanonicalHeaderKey(name) == "Host" {
			return value, true
		}
	}
	return "", false
}

func (r *Route) buildHandler(transport *http.Transport) http.Handler {
	// 无 upstream：直接以 status/body 响应（status 默认 200）。
	if r.Target == nil {
		status := r.Status
		if status == 0 {
			status = http.StatusOK
		}
		return newStatusHandler(status, r.Body, r.Headers.Response)
	}
	var inner http.Handler
	if r.Target.Root != "" {
		inner = newStaticHandler(r.Target.Root, r.Prefix, r.Headers.Response)
	} else {
		inner = r.buildProxy(transport)
	}
	// 有 upstream：转发后用 status/body 覆写（未设置则原样返回）。
	if r.Status == 0 && r.Body == "" {
		return inner
	}
	return &overrideHandler{inner: inner, status: r.Status, body: r.Body}
}

// overrideHandler 在真实响应上覆写状态码与/或响应体。
type overrideHandler struct {
	inner  http.Handler
	status int
	body   string
}

func (h *overrideHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	ow := &overrideWriter{ResponseWriter: writer, status: h.status, body: h.body, skipBody: request.Method == http.MethodHead}
	h.inner.ServeHTTP(ow, request)
	ow.finish()
}

// overrideWriter 覆写响应：改状态码；body 非空时丢弃原响应体、写出覆写体。
type overrideWriter struct {
	http.ResponseWriter
	status    int
	body      string
	skipBody  bool
	wroteHead bool
	hasBody   bool
}

func (w *overrideWriter) WriteHeader(code int) {
	if w.wroteHead {
		return
	}
	w.wroteHead = true
	w.hasBody = w.body != ""
	out := code
	if w.status != 0 {
		out = w.status
	}
	if w.hasBody {
		header := w.Header()
		header.Del("Content-Encoding")
		header.Del("Transfer-Encoding")
		header.Set("Content-Length", strconv.Itoa(len(w.body)))
		if header.Get("Content-Type") == "" {
			header.Set("Content-Type", "text/plain; charset=utf-8")
		}
	}
	w.ResponseWriter.WriteHeader(out)
}

func (w *overrideWriter) Write(p []byte) (int, error) {
	if !w.wroteHead {
		w.WriteHeader(http.StatusOK)
	}
	if w.hasBody {
		return len(p), nil // 丢弃真实响应体，finish 统一写覆写体
	}
	return w.ResponseWriter.Write(p)
}

func (w *overrideWriter) finish() {
	if !w.wroteHead {
		w.WriteHeader(http.StatusOK)
	}
	if w.hasBody && !w.skipBody {
		_, _ = io.WriteString(w.ResponseWriter, w.body)
	}
}

// Unwrap 让 http.ResponseController（Flush 等）能触达底层 writer。
func (w *overrideWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (r *Route) buildProxy(transport *http.Transport) *httputil.ReverseProxy {
	proxy := &httputil.ReverseProxy{
		Rewrite:      r.rewriteRequest,
		Transport:    transport,
		BufferPool:   netutil.BufferPool,
		ErrorHandler: UpstreamErrorHandler,
	}
	// 没有响应头覆写时不挂载钩子，避免每次响应空跑
	if len(r.Headers.Response) > 0 {
		proxy.ModifyResponse = func(response *http.Response) error {
			setHeaders(response.Header, r.Headers.Response)
			return nil
		}
	}
	return proxy
}

// OutboundURL 给出篡改后发往上游的完整 URL：换 scheme/host、剥前缀拼接上游基路径。
func (r *Route) OutboundURL(inboundURL *url.URL) *url.URL {
	base := r.Target.URL
	outbound := *inboundURL
	outbound.Scheme = base.Scheme
	outbound.Host = base.Host
	if base.RawQuery == "" || inboundURL.RawQuery == "" {
		outbound.RawQuery = base.RawQuery + inboundURL.RawQuery
	} else {
		outbound.RawQuery = base.RawQuery + "&" + inboundURL.RawQuery
	}
	outbound.Path, outbound.RawPath = buildOutPath(inboundURL, r.Prefix, base)
	return &outbound
}

// rewriteRequest 换上游 scheme/host 并按配置剥前缀，RawPath 同步重建保证 %2F 等编码原样转发。
// Host 是 Go 特殊头：只有写进 req.Host 才会真正发往上游，故从 headers.request.Host 透传，而非写 Header 映射。
func (r *Route) rewriteRequest(request *httputil.ProxyRequest) {
	request.Out.URL = r.OutboundURL(request.In.URL)
	if host, ok := hostHeader(r.Headers.Request); ok {
		request.Out.Host = host
	}
	setHeaders(request.Out.Header, r.Headers.Request)
}

// UpstreamErrorHandler 上游不可达时回 502，不向客户端透出传输层错误，按实际拨号目标记录。
func UpstreamErrorHandler(writer http.ResponseWriter, request *http.Request, err error) {
	log.Error("upstream failed upstream=%s err=%v", request.URL.String(), err)
	writer.WriteHeader(http.StatusBadGateway)
	_, _ = io.WriteString(writer, "502 Bad Gateway")
}

type staticHandler struct {
	root            http.Dir
	prefix          string
	responseHeaders map[string]string
}

func newStaticHandler(root, prefix string, responseHeaders map[string]string) *staticHandler {
	return &staticHandler{root: http.Dir(root), prefix: prefix, responseHeaders: responseHeaders}
}

// ServeHTTP 以本地目录为根托管静态文件：目录命中回退 index.html，不生成目录列表。
func (h *staticHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	setHeaders(writer.Header(), h.responseHeaders)
	relPath := strings.TrimPrefix(strings.TrimPrefix(request.URL.Path, h.prefix), "/")
	file, err := h.root.Open(relPath)
	if err != nil {
		http.NotFound(writer, request)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		http.NotFound(writer, request)
		return
	}
	if !info.IsDir() {
		http.ServeContent(writer, request, info.Name(), info.ModTime(), file)
		return
	}
	index, err := h.root.Open(relPath + "/index.html")
	if err != nil {
		http.NotFound(writer, request)
		return
	}
	defer index.Close()
	indexInfo, err := index.Stat()
	if err != nil || indexInfo.IsDir() {
		http.NotFound(writer, request)
		return
	}
	http.ServeContent(writer, request, indexInfo.Name(), indexInfo.ModTime(), index)
}

type statusHandler struct {
	status          int
	body            string
	responseHeaders map[string]string
}

func newStatusHandler(status int, body string, responseHeaders map[string]string) *statusHandler {
	return &statusHandler{status: status, body: body, responseHeaders: responseHeaders}
}

func (h *statusHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	setHeaders(writer.Header(), h.responseHeaders)
	if h.body != "" {
		if writer.Header().Get("Content-Type") == "" {
			writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
		}
		writer.Header().Set("Content-Length", strconv.Itoa(len(h.body)))
	}
	writer.WriteHeader(h.status)
	if request.Method != http.MethodHead && h.body != "" {
		_, _ = io.WriteString(writer, h.body)
	}
}
