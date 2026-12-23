# My Reverse Proxy

作为一个客户端侧部署的代理服务，同时支持对 HTTP/HTTPS 请求的自定义反向代理。

## 功能

- **自定义反向代理**：匹配规则支持域名（含通配符 `*` / `*.suffix`）、端口与路径前缀；可篡改请求头与 Host、覆写响应头与状态码/响应体，支持短路响应与静态文件托管
- **HTTPS 解密**：自签 CA 按目标域名动态签发证书，命中域名的 HTTPS 流量解密后路由；其余域名保持端到端加密，内容不可见
- **SOCKS5 代理**：与 HTTP 代理共用单端口，无认证 CONNECT 字节透传到任意 TCP 目标，UDP ASSOCIATE 中继 UDP 数据报
- **DNS 代理解析**：上游域名解析支持指定 DNS 服务器，按序故障切换
- **配置热加载**：路由与 DNS 配置修改即时生效
- **抓包**：把 MITM 解密后的 HTTPS 与直连明文 HTTP 记录为 HAR，默认关闭；开启后以 CDP 端点接入 chrome://inspect 在 Chrome DevTools 网络面板实时查看，或写入 `.har` 文件离线分析
- **多端部署**：覆盖 Android / HarmonyOS / Windows / Linux，PC 可借道设备网络出口

## 原理

代理监听单一端口，同时接收明文 HTTP、HTTPS 与 SOCKS5 流量。请求进入后，代理从请求内容解析目标域名与协议，匹配 `servers` 中对应的 server（protocol 与 port 为可选匹配条件，省略匹配任意），再按路径前缀选择路由。`domain` 支持通配符 `*`（匹配任意域名）与 `*.suffix`（匹配单层子域），多个 server 命中时按 `servers` 声明顺序取第一个。

- **HTTP**：绝对形式请求取 URL 主机、源形式请求取 Host 头作为目标域名，按域名与路径前缀匹配路由，转发至配置的上游
- **HTTPS**：客户端以 CONNECT 请求进入，CONNECT 目标即请求域名，按域名是否命中配置分为两种模式：
    - **MITM（命中域名）**：客户端发来带 SNI 的 TLS ClientHello，代理用自签 CA 现场签发 SAN 为该 SNI 的证书代替目标完成握手，客户端因信任导入的 `ca.crt` 校验通过；代理得到明文 HTTP 后按域名与路径前缀匹配路由，解析上游域名后转发，可篡改 Host 与消息头。CA 无需预登记拦截域名，新增域名即签即用；未提供 CA 时命中域名的 CONNECT 返回 502
    - **tunnel（未命中域名）**：代理与目标建立 TCP 连接并回 200 后，客户端与目标端到端协商 TLS，证书链逐字节原样，代理只搬运字节，内容不可见，无需 CA 参与
- **SOCKS5**：从连接首字节 `0x05` 区分，无认证 CONNECT 字节透传到任意 TCP 目标、UDP ASSOCIATE 中继 UDP 数据报（绑定本机回环），不查路由表、不做 MITM；详见[流量处理与协议兼容性](#流量处理与协议兼容性)

配置即开关：`servers` 登记域名即对该域名 MITM，删掉回落 tunnel，热加载即时生效；留空即全量 tunnel。

```mermaid
sequenceDiagram
    participant App as App
    participant mrp as mrp
    participant DNS as DNS 服务器
    participant Up as 配置的上游
    participant Tgt as 原始目标

    alt MITM：命中配置域名
        App->>mrp: "CONNECT api.target-app.com:443"
        mrp->>App: "200 Connection Established"
        App->>mrp: TLS 握手（SNI: api.target-app.com）
        mrp->>mrp: 自签 CA 现场签发该域名证书
        mrp-->>App: TLS 握手完成
        App->>mrp: 明文 HTTP 请求
        mrp->>mrp: 按域名与路径前缀匹配路由
        mrp->>DNS: 解析上游域名（结果缓存）
        DNS-->>mrp: 上游地址
        mrp->>Up: 转发请求（篡改请求头/Host，覆写响应）
        Up-->>mrp: HTTP 响应
        mrp-->>App: 加密回传响应
    else tunnel：未命中配置域名
        App->>mrp: "CONNECT www.example.com:443"
        mrp->>Tgt: 建立 TCP 连接（失败回 502）
        mrp->>App: "200 Connection Established"
        Note over App,Tgt: 客户端与目标端到端 TLS，证书链保持原始
        App->>mrp: 加密流量
        mrp->>Tgt: 原样搬运字节
        Tgt-->>mrp: 字节流回传
        mrp-->>App: 原样回传
    else SOCKS5：无认证 CONNECT
        App->>mrp: "SOCKS5 握手（0x05，无认证）"
        mrp-->>App: "选中无认证（0x00）"
        App->>mrp: "CONNECT host:port"
        mrp->>Tgt: 建立 TCP 连接
        mrp-->>App: "SOCKS5 成功（0x00）"
        Note over App,Tgt: 字节透传，不查路由表、不做 MITM
        App->>mrp: 任意 TCP 流量
        mrp->>Tgt: 原样搬运字节
        Tgt-->>mrp: 字节流回传
        mrp-->>App: 原样回传
    else SOCKS5：UDP ASSOCIATE
        App->>mrp: "UDP ASSOCIATE 请求"
        mrp->>mrp: 绑定 127.0.0.1 临时端口
        mrp-->>App: "成功 + 中继地址（127.0.0.1:port）"
        App->>mrp: "SOCKS5 UDP 头 + 数据报"
        mrp->>Tgt: 转发 UDP 数据报（按目标建会话）
        Tgt-->>mrp: 数据报回传
        mrp-->>App: "SOCKS5 UDP 头 + 数据报"
        Note over App,Tgt: 不查路由表、不做 MITM，空闲超时释放会话
    else 明文 HTTP
        App->>mrp: "GET http://api.target-app.com/v1/hello"
        mrp->>mrp: 按 Host 头匹配路由
        mrp->>DNS: 解析上游域名
        DNS-->>mrp: 上游地址
        mrp->>Up: 转发请求
        Up-->>mrp: HTTP 响应
        mrp-->>App: 原样返回
    end
```

## 流量处理与协议兼容性

mrp 在同一个监听端口按「入口 → 判据 → 处置方式」归类，协议能力只取决于处置方式的本质。

### 处置方式

| 入口 | 判据 | 处置方式 | 内容可见性 |
|------|------|----------|-----------|
| 明文 HTTP | 非 CONNECT 的 HTTP 请求 | L7 解析后路由 / 改写 / 透传 | 明文可见 |
| HTTPS·MITM | CONNECT 且命中 `servers` | 终止客户端 TLS，内层按 HTTP/1.1 解析后转发，与上游重建 TLS | 明文可见 |
| TCP 隧道 | CONNECT 且未命中，目标任意端口 | 字节透传（443 的 CONNECT 即 HTTPS·隧道特例） | 端到端加密 |
| SOCKS5 CONNECT | 首字节 `0x05`，无认证 CONNECT | 字节透传 | 端到端加密 |
| SOCKS5 UDP ASSOCIATE | 首字节 `0x05`，无认证 UDP ASSOCIATE | UDP 数据报中继（绑定回环） | 端到端加密 |
| UDP（其余） | —— | 不介入 | —— |

六类入口收敛为三种处置本质：

- **字节透传**：代理对已建立的两端做 `io.Copy` 双向搬运，不解析内容、协议无关、无需 CA。TCP 隧道、HTTPS·隧道、SOCKS5 CONNECT 三者能力完全一致。
- **HTTP 解析**：代理按 HTTP/1.1 语义解析后转发，可路由与改写。明文 HTTP 与 MITM 内层能力一致，受 HTTP/1.1 约束。
- **UDP 中继**：代理按 SOCKS5 UDP 头解析数据报头后原样搬运负载，协议无关、无需 CA，与 TCP 字节透传等价但按数据报而非字节流。
- **不介入**：未匹配任何规则、走 UDP 的 QUIC / HTTP/3 等完全不经代理。

### 协议能力

字节透传列记「端到端透明」表示代理不感知该特性、由客户端与目标自行协商；HTTP 解析列才是代理真正处理的行为。SOCKS5 列仅含已实现的 CONNECT（TCP）与 UDP ASSOCIATE（UDP 中继），UDP 中继不依赖客户端与目标的 UDP 兼容性。

| 协议 / 特性 | 字节透传（隧道·SOCKS5） | HTTP 解析（明文·MITM） |
|-------------|------------------------|------------------------|
| HTTP/1.x 常规请求、keep-alive | 端到端透明 | 支持 |
| 分块编码 chunked | 端到端透明 | 支持 |
| WebSocket（`ws` / `wss`） | 端到端透明 | 支持（Upgrade 透传） |
| 服务端推送 SSE | 端到端透明（实时） | 支持（SSE 自动即时刷新） |
| TLS 证书链 | 端到端原样 | 被自签证书替换 |
| 证书固定 pinning | 支持 | 失败（自签证书与固定值不匹配） |
| 客户端证书 mTLS | 支持 | 失败（客户端证书不交付上游） |
| gRPC（依赖 HTTP/2） | 支持 | 失败（内层仅 HTTP/1.1） |
| HTTP/2 | 支持 | 降级为 HTTP/1.1 |
| HTTP/3（QUIC） | 不介入 | 不介入 |
| 任意 TCP（SSH/MySQL/RDP/SMTP） | 支持 | 不适用 |
| 任意 UDP（DNS/RTP/自定义） | UDP ASSOCIATE 支持，其余不介入 | 不适用 |

### 边界与注意点

- **字节透传为何全绿**：隧道 / SOCKS5 只搬运字节，证书链、客户端证书、gRPC、HTTP/2、任意 TCP 协议端到端原样可用。
- **HTTP 解析的收敛点**：MITM 内层 `NextProtos` 只有 `http/1.1`，普通 HTTP/2 站点降级为 HTTP/1.1（站点可用、多路复用丢失），gRPC 强依赖 h2 而失败。
- **MITM 的证书代价**：自签证书与固定值不匹配、也不交付客户端证书，pinning 与 mTLS 在 MITM 下失败；tunnel 下两端都端到端正常。
- **TCP 命中陷阱**：CONNECT 到任意端口时，若目标域名登记了 `servers`（未限定 `port`），会被当作 HTTPS 走 MITM，非 TLS 的纯 TCP 协议会因 TLS 握手失败。解法：给该 server 加 `port: 443`（或实际 HTTPS 端口），使非该端口的 CONNECT 走隧道；纯 TCP 协议应确保其目标域名不登记在 `servers`。
- **SOCKS5**：与 HTTP 共用端口、从首字节 `0x05` 区分，无认证 CONNECT 字节透传、UDP ASSOCIATE 中继 UDP（中继 socket 绑定 `127.0.0.1` 临时端口，仅本机客户端可达），不查路由表、不 MITM；BIND 返回命令不支持（`0x07`）；IP 直连按 IP 拨号、不经域名解析；UDP ASSOCIATE 的 FRAG 非零数据报丢弃，会话空闲 30s 自动释放。
- **UDP 中继**：SOCKS5 UDP ASSOCIATE 按数据报原样搬运，不解析内容、无需 CA；QUIC/HTTP/3、UDP DNS 等未匹配规则的 UDP 仍直连出口；QUIC 不通时客户端回退 TCP 的 HTTP/1.1 / HTTP/2，再按上表处理。
- **仅 HTTP/HTTPS 配置**：配置只支持 `servers`（http/https 反向代理）、`hosts`（静态域名解析）与 `nameservers`，不提供 TCP/UDP 端口转发（无 `forwards` 段）；CONNECT 隧道与 SOCKS5 字节透传是运行时能力，不经路由表、无需配置。

## 使用流程

### 1. 生成并导入 CA

仅 MITM 需要，纯 tunnel 可跳过。

```bash
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 \
  -keyout ca.key -out ca.crt -nodes -days 3650 \
  -subj "/CN=DeviceProxy CA" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,digitalSignature"
```

- **Android**：设置 → 加密与凭据 → 安装 CA 证书。Android 7.0+ 应用默认只信系统证书，需应用侧 `network_security_config` 的 `trust-anchors` 加入 `user`；Root 设备可装为系统证书：

  ```bash
  HASH=$(openssl x509 -subject_hash_old -in ca.crt | head -1)

  # adbd 以 root 运行并重新挂载 /system 为可写
  adb root && adb remount
  adb push ca.crt /system/etc/security/cacerts/${HASH}.0
  adb shell chmod 644 /system/etc/security/cacerts/${HASH}.0
  ```

- **HarmonyOS**：开发者模式（或 Root）推送系统证书目录：

  ```bash
  HASH=$(openssl x509 -subject_hash_old -in ca.crt | head -1)
  cp ca.crt ${HASH}.0
  hdc file send ${HASH}.0 /etc/security/certificates
  ```

- **Windows**：`certutil -user -addstore Root ca.crt`
- **Linux**：`sudo cp ca.crt /usr/local/share/ca-certificates/mrp-ca.crt && sudo update-ca-certificates`，临时用 `curl --cacert ca.crt`

### 2. 编写配置

首次运行自动创建 `mrp.yaml`（含注释模板）。

```yaml
# 静态域名解析，优先于 nameservers；删除本字段不启用
hosts:
  lfcontentcenterdev.hwcloudtest.cn: 10.20.30.40
  "*.inner.example.com":
    - 10.0.0.5
    - 10.0.0.6
# 上游域名解析用 DNS；删除本字段按系统默认解析
nameservers:
  - "114.114.114.114"
  - "8.8.8.8"
# protocol / port 只参与虚拟服务器匹配，省略匹配任意；mrp 只监听 --port
servers:
  - domain: api.target-app.com
    routes:
      - prefix: /v1/
        upstream: https://api.our-server.com/v1/
        headers:
          request:
            Authorization: "Bearer token"
            Host: api.our-server.com
          response:
            Access-Control-Allow-Origin: "*"
      - prefix: /assets/
        upstream: ./dist
      - prefix: /
        upstream: http://192.168.1.50:8080
  - domain: admin.target-app.com
    routes:
      - prefix: /health
        status: 200
        body: OK
      - prefix: /
        upstream: http://127.0.0.1:9000
  - domain: "*.target-app.com"   # 通配符：覆盖 *.target-app.com 单层子域
    routes:
      - prefix: /
        upstream: http://127.0.0.1:9000
```

- `servers[].domain`【匹配请求】：域名匹配（HTTPS 取 CONNECT 主机、HTTP 取 Host 头）；支持 `*` / `*.suffix`，多 server 按声明顺序先命中先生效
- `servers[].protocol` / `port`【匹配请求】：限定协议与端口，省略匹配任意
- `routes[].prefix`【匹配请求】：路径前缀，以 `/` 开头，最长匹配
- `routes[].upstream`【篡改请求】：转发目标（URL / `host:port` / 本地目录）；请求改写指向该上游，路径剥去 prefix 拼接
- `routes[].headers.request`【篡改请求】：篡改请求头（同名覆写）；Host 只能写在此处
- `routes[].headers.response`【覆写响应】：覆写响应头（同名覆写）
- `routes[].status`【覆写响应】：覆写状态码，200-599（省略默认 200），204/304 不带 `body`
- `routes[].body`【覆写响应】：覆写响应体
- `hosts`【DNS 解析】：静态域名→IP，优先于 `nameservers`；键支持 `*` 与 `*.suffix`（任意层级子域）通配，值可为单个 IP 或 IP 列表
- `nameservers`【DNS 解析】：上游 DNS，按序故障切换，省略用系统 DNS

设备上系统 DNS 常不可用，应保留显式 `nameservers`。配置修改自动热加载（轮询变更或 `SIGHUP`）：路由、`hosts` 或 `nameservers` 变化时重建转发并清空 DNS 与已签发证书缓存；CA 仅启动时加载一次。

### 3. 启动

从 [Releases](https://github.com/isunk/MyReverseProxy/releases) 下载对应平台二进制（`latest` 为预发布包，`v*` 为正式版），在 `--port` 指定端口监听，加载工作目录下的 `ca.crt` / `ca.key`：

```bash
# Linux / HarmonyOS / Android
./mrp-linux-arm64

# Windows
mrp-windows-amd64.exe
```

参数：

| 参数 | 默认值 | 说明 |
|------|--------|------|
| `--port` | `9000` | 唯一代理监听端口，须与客户端代理端口一致 |
| `--config` | `mrp.yaml` | 路由配置文件，缺失自动创建 |
| `--cert` / `--key` | `ca.crt` / `ca.key` | CA 证书与私钥，缺省时无法 MITM |
| `--log` | `info` | 日志级别：debug / info / warn / error |
| `--dns-timeout` / `--dns-ttl` | `1s` / `30s` | 单次 DNS 解析超时、解析结果缓存时长（`0` 关闭缓存） |
| `--capture` | 空（关闭） | 抓包目标：`host:port` 以 CDP 接入 chrome://inspect 实时查看（仅端口号时监听所有网卡）；`.har` 路径离线写文件。三种之外的取值直接报错 |

Windows 也可双击 `mrp.hta` 部署面板：内置固定 CA 免 openssl，提供 CA 导入、进程启停（含带实时抓包的启动）、系统代理设置，及 Android(adb) / HarmonyOS(hdc) 设备的安装、启动、配置同步与卸载，设备工作目录 `/data/local/mrp`。

### 4. 验证

```bash
# 显式代理：命中配置域名则 MITM 后转发
curl -x http://127.0.0.1:9000 --cacert ca.crt https://api.target-app.com/v1/hello

# 显式代理：未命中则透传隧道
curl -x http://127.0.0.1:9000 https://www.example.com/

# 直连：域名解析到监听端口，按 Host 头路由
curl --resolve api.target-app.com:9000:127.0.0.1 http://api.target-app.com:9000/v1/hello
```

日志打印 `domain` / `protocol` / `port` / `path` / `status` / `elapsed`，CONNECT 标记 `mitm started` / `tunnel started`；上游不可达返回 502。

### 5. 设备对接代理

mrp 运行在设备本机（代理填 `127.0.0.1`）或 PC（填 PC 局域网 IP），端口须与代理一致。

**Android：**

```bash
adb shell mkdir -p /data/local/mrp
adb push mrp-linux-arm64 ca.key ca.crt mrp.yaml /data/local/mrp/
adb shell chmod +x /data/local/mrp/mrp-linux-arm64

# 前台运行输出日志
adb shell "cd /data/local/mrp && ./mrp-linux-arm64"

# 全局代理指向本机，取消改 :0
adb shell settings put global http_proxy 127.0.0.1:9000
```

**HarmonyOS：**

```bash
hdc shell mkdir -p /data/local/mrp
hdc file send mrp-linux-arm64 ca.key ca.crt mrp.yaml /data/local/mrp/
hdc shell "chmod +x /data/local/mrp/mrp-linux-arm64 && cd /data/local/mrp && ./mrp-linux-arm64"

# 全局代理指向本机，取消改 0
hdc shell network-cfg set http_proxy 127.0.0.1:9000
```

Windows 系统代理：`netsh winhttp set proxy 192.168.1.100:9000`（取消 `reset proxy`），浏览器走 WinINET（设置 → 网络和 Internet → 代理）；Linux 会话代理：`export http_proxy=http://192.168.1.100:9000 https_proxy=http://192.168.1.100:9000`。

### 6. PC 借道设备网络出口

mrp 运行在设备上，PC 建立端口转发后将代理指向 `127.0.0.1:<端口>`，流量改从设备出口发出，上游 DNS 解析也在设备侧完成。

```bash
# Android（HarmonyOS 用 hdc fport tcp:9000 tcp:9000）
adb forward tcp:9000 tcp:9000
```

- 留空 `servers` 即全量 tunnel，PC 侧无需导入 CA
- 转发随设备连接存活，断开或重连后需重新执行
- 无视系统代理的应用需 Proxifier 类工具强制接管，改 hosts / DNS 无法改变其流量出口

## 抓包

联调时把代理可见的明文交互记录为 HAR 1.2。抓包默认关闭，给 `--capture` 传值即开启，按取值分两种方式：

- **实时调试**：`--capture :9222` 以 CDP 目标接入 chrome://inspect，在桌面 Chrome 原生 DevTools 网络面板实时查看，无需自建面板
- **离线文件**：`--capture capture.har` 写入设备本地文件，事后用 Charles / Fiddler，或 Chrome DevTools（F12 → Network → 导入 HAR）分析

取值只允许三种，其它取值直接报错退出：以 `.har` 结尾（大小写不敏感）视为离线文件路径；`host:port` 作为 CDP 监听地址（仅给端口号时补全为监听所有网卡）；空值关闭抓包。

```bash
# 实时调试（远程 Chrome 用设备 IP 发现）
./mrp-linux-arm64 --capture :9222

# 离线抓包
./mrp-linux-arm64 --capture capture.har

# 实时调试换端口 / 仅本机
./mrp-linux-arm64 --capture 0.0.0.0:9100
./mrp-linux-arm64 --capture 127.0.0.1:9222
```

### 接入 chrome://inspect 实时查看

1. mrp 运行时 `--capture <host:port>`；`:9222` 已监听所有网卡，`host` 填 `127.0.0.1` 则仅本机
2. 桌面 Chrome 地址栏打开 `chrome://inspect`，点「Discover network targets」→「Add」
3. 填入 `<设备IP>:<端口>`（如 `192.168.1.100:9222`），列表出现「mrp proxy traffic」目标
4. 点目标的「inspect」弹出 DevTools，切到 **Network** 面板即可实时看全部接口请求/响应

### 记录范围与限制

- 记录范围只含 mrp 可见的明文：MITM 解密后的 HTTPS 内层请求与客户端直连的明文 HTTP；tunnel 端到端加密字节不产生记录
- body 单个请求/响应最多记 1 MiB 前缀，超出截断并在 entry 里标注原始大小
- 离线文件每次运行截断同名文件从头记录，累计最多 256 MiB，达到后停止追加
- 实时会话在内存中保留最近 5000 条、累计 body 最多 64 MiB，超出按最旧丢弃

正常退出（SIGINT/SIGTERM）自动补全离线文件 JSON 尾部；进程被强杀时文件缺少末尾的 `]}}`，可手动补全或重新开始抓包。记录含 `Authorization` 等敏感头与业务数据，安全由使用者自行管理；在线调试端点无鉴权且 `:9222` 监听所有网卡，暴露到公网前请自行评估鉴权或改用 `127.0.0.1:<端口>`。

## 从源码构建

Go 1.25+：

```bash
go build -o mrp ./cmd/mrp

# 交叉编译静态二进制
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o mrp-linux-arm64 ./cmd/mrp
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o mrp-windows-amd64.exe ./cmd/mrp

go test ./...
go test -race ./internal/ca/ ./internal/proxy/
```

## 性能

以下为回环环境下的基准数据（linux/amd64，双核），用于横向比较各协议路径的相对开销。客户端、上游与 mrp 共用这 2 核，吞吐为 CPU 受限的稳态值；绝对数值在目标设备（Android/Arm）上需重新测量。

- 请求类（HTTP / HTTPS tunnel / HTTPS MITM）：上游返回 4 KiB 静态响应，连接复用（keep-alive），每档并发测量 3 秒
- 中继类（TCP / UDP）：TCP 每连接双向流式搬运、UDP 1400 B 数据报双向回显，各测量 3 秒
- mrp 以 `--log error` 运行，排除逐请求日志开销；CPU 为 mrp 进程占用（单核算 100%，双核上限 200%）；内存为峰值 RSS

| 协议模式 | 并发 | 吞吐 | P50 | P99 | CPU | 内存 |
|---|--:|---:|---:|---:|---:|---:|
| HTTP（明文代理） | 1 | 6.8k req/s | 0.14ms | 0.26ms | 71% | 14MB |
| HTTP（明文代理） | 4 | 16.0k req/s | 0.17ms | 1.73ms | 93% | 15MB |
| HTTP（明文代理） | 16 | 15.9k req/s | 0.71ms | 5.16ms | 91% | 16MB |
| HTTP（明文代理） | 64 | 15.8k req/s | 3.68ms | 11.4ms | 95% | 26MB |
| HTTPS tunnel（端到端透传） | 1 | 13.2k req/s | 0.07ms | 0.12ms | 36% | 26MB |
| HTTPS tunnel（端到端透传） | 4 | 23.2k req/s | 0.11ms | 1.96ms | 55% | 26MB |
| HTTPS tunnel（端到端透传） | 16 | 24.7k req/s | 0.49ms | 4.62ms | 54% | 26MB |
| HTTPS tunnel（端到端透传） | 64 | 23.5k req/s | 2.32ms | 8.36ms | 49% | 27MB |
| HTTPS MITM（解密转发） | 1 | 6.1k req/s | 0.16ms | 0.29ms | 73% | 24MB |
| HTTPS MITM（解密转发） | 4 | 13.4k req/s | 0.20ms | 2.32ms | 92% | 22MB |
| HTTPS MITM（解密转发） | 16 | 14.6k req/s | 0.79ms | 5.22ms | 94% | 25MB |
| HTTPS MITM（解密转发） | 64 | 13.5k req/s | 4.18ms | 13.2ms | 96% | 42MB |
| TCP（SOCKS5 CONNECT 中继） | 1 | 3.4 GB/s | - | - | 96% | 42MB |
| TCP（SOCKS5 CONNECT 中继） | 4 | 4.1 GB/s | - | - | 120% | 42MB |
| TCP（SOCKS5 CONNECT 中继） | 8 | 4.2 GB/s | - | - | 124% | 42MB |
| TCP（SOCKS5 CONNECT 中继） | 16 | 4.3 GB/s | - | - | 127% | 42MB |
| TCP（SOCKS5 CONNECT 中继） | 32 | 3.1 GB/s | - | - | 90% | 42MB |
| UDP（SOCKS5 UDP 中继） | 1 | 562 MB/s | - | - | 72% | 41MB |
| UDP（SOCKS5 UDP 中继） | 4 | 910 MB/s | - | - | 63% | 35MB |
| UDP（SOCKS5 UDP 中继） | 16 | 970 MB/s | - | - | 63% | 39MB |
| UDP（SOCKS5 UDP 中继） | 32 | 981 MB/s | - | - | 61% | 44MB |

结果解读：

- 字节透传吞吐最高，TCP 在并发 8–16 达到约 4.3 GB/s 上限（双向合计），受 CPU 与系统调用数限制；并发加到 32 反而因竞争回落到 3.1 GB/s
- HTTP 与 MITM 在并发 4 后趋于饱和（约 16k / 14.6k req/s），瓶颈是单请求的 L7 解析与转发开销，网络回环不构成限制
- HTTPS tunnel 高于明文 HTTP：隧道只搬字节、不解析 HTTP，mrp 的 CPU 占用仅约一半
- HTTPS MITM 低于 tunnel 约 40%：客户端解密、上游二次 TLS、反向代理三层叠加的固有代价
- MITM 会固定会话票证密钥，使客户端跨连接的 TLS 会话恢复生效：冷连接（无 keep-alive）单连接握手约 1.26ms 降到 0.90ms，短连接应用收益明显；上表为 keep-alive 稳态数值，不受此优化影响

## 项目结构

```
cmd/mrp/        入口：命令行解析、信号处理、构建代理实例
internal/
  config/       YAML 配置结构与解析
  route/        路由表、前缀匹配、路径改写（含编码保真）
  proxy/        反向代理核心：请求转发、CONNECT 隧道、SOCKS5（CONNECT+UDP ASSOCIATE）、MITM 编排、热加载、抓包
  frontend/     单端口监听与协议嗅探（HTTP/SOCKS5）、单连接复用（MITM 内层服务）
  netutil/      通用网络原语：BufferPool、双向 Relay、ServeListener（Accept 退避）
  ca/           自签 CA 按名字现场签发证书（域名 SAN / IP SAN），并发合并
  capture/      HAR 抓包：增量写盘、body 截断、文件上限，内存会话（带序号的增量订阅）
  inspect/      CDP 端点（/json 发现 + WebSocket），供 chrome://inspect 接入实时流量
  dns/          上游 DNS 解析与故障切换、结果缓存
  cache/        通用并发缓存
  singleflight/ 泛型并发合并（ca 签发与 dns 解析共用）
  log/          控制台日志（级别过滤、按级别着色）
  testutil/     跨包共享测试替身
```
