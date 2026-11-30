# Relay — 视频传输兼容性实测报告 (Transport Compatibility Matrix)

> **真实性与脱敏声明（Honesty & Redaction Policy）**：本报告全部实测指标均来自 **2026-11-29 21:35–21:36 (UTC+8)** 在独立隔离测试端口（`127.0.0.1:53999` + `./data/relay.db` SQLite 在线备份副本，未触碰生产数据库）对 7 个真实上游 Emby 服务器的受控小流量实测（单次探测 `Range: bytes=0-65535`，路径对比 `Range: bytes=0-1048575`，严格 `<= 1 MiB`）。
> - 为保护隐私，本文档已将真实站点名称、源站域名与 CDN 域名脱敏为匿名占位符（`Upstream A`–`Upstream G` / `*.example.com` / `*.example.net`），且不记录任何 AccessToken、密码、Cookie 或短期签名值。
> - 本机测试仅能证明「服务端可发出合法 302/307」以及「服务端出口访问 CDN 返回 206」，**无法直接证明独立外部客户端网络（如家庭宽带 Mac/Windows/iPhone/Apple TV）直连 CDN 的实际播放成功率**，因此以下隔离探测表中 `客户端实际直连` 均诚实标记为 **`未验证`**。

---

## 1. 7 个真实上游兼容性总表（域名已脱敏）

| 上游代号 | 上游源站（脱敏） | 基础认证 | PlaybackInfo | 初始状态码 | 是否 CDN 重定向 | 是否安全直连 URL | Range 状态 | IP 绑定线索 | 服务端 302 测试 | 客户端实际直连 | 推荐传输模式 | 失败 / 回退原因与说明 |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| **Upstream A** | `http://upstream-a.example.com:80` | 通过 | 通过（`mkv` 剧集/电影） | `302` | **是**（1 跳 → `http://cdn-a.example.net/stream?keys=DeviceId,dir,key,md5,server,userid`） | **是**（无长期凭据，无额外认证头） | `206`（`bytes 0-65535/974879433`，`Accept-Ranges: bytes`） | 否（服务端无认证请求 206；同源请求严格校验上游配置的 `client_identity` UA） | **通过**（端到端返回 `302`，`bytes_sent=0`，二次 Range Seek 复用绑定） | **未验证**（需独立出口播放器实测；另注意目标为 `http://`，HTTPS 网页播放器可能受混合内容限制） | `auto`（可直连） | 无；修复 `DoStreamHop` 同源保留上游 `client_identity` UA 后稳定触发安全 CDN 302 |
| **Upstream B** | `https://upstream-b.example.com:443` | 通过 | 通过（`mkv`/`mp4` 影片） | `302` | **是**（1 跳 → `https://cdn-b.example.net/d/...?keys=sign`） | **是**（HTTPS 短期签名，无长期凭据，无额外认证头） | `206`（`bytes 0-65535/1818912259`，`Accept-Ranges: bytes`） | 否（服务端无认证请求 206） | **通过**（端到端返回 `302`，`bytes_sent=0`，二次 Range Seek 复用绑定） | **未验证**（需独立出口播放器实测云盘签名是否绑定服务端出口 IP） | `auto`（可直连） | 无；完整通过 HTTPS 跨源 CDN 302 与无认证 206 验证 |
| **Upstream C** | `https://upstream-c.example.com:443` | 通过 | 通过（`mkv` 影片） | `206` | 否（源站直出流） | 否 | `206`（`bytes 0-65535/1480070802`） | 否 | 不适用（回退 Proxy Pass） | **未验证** | `proxy`（`auto` 自动回退） | 源站直接返回 `HTTP 206` 视频流，未提供 CDN 或自签名重定向；`Smart Auto` 直接复用该已打开响应进入 Proxy Pass（零重复请求） |
| **Upstream D** | `https://upstream-d.example.com:443` | 通过 | 通过（`mkv` 剧集） | `206` | 否（源站直出流） | 否 | `206`（`bytes 0-65535/394864383`，`Accept-Ranges: bytes`） | 否 | 不适用（回退 Proxy Pass） | **未验证** | `proxy`（`auto` 自动回退） | 源站直接返回 `HTTP 206` 视频流，无 CDN 重定向；`Smart Auto` 零重复请求平滑回退 Proxy Pass |
| **Upstream E** | `https://upstream-e.example.com:8443` | 通过 | 通过（`mkv` 影片） | `206` | 否（源站直出流） | 否 | `206`（`bytes 0-65535/1854054396`，`Accept-Ranges: bytes`） | 否 | 不适用（回退 Proxy Pass） | **未验证** | `proxy`（`auto` 自动回退） | 源站直接返回 `HTTP 206` 视频流，无 CDN 重定向；`Smart Auto` 零重复请求平滑回退 Proxy Pass |
| **Upstream F** | `https://upstream-f.example.com:443` | 通过 | 通过（`mkv` 影片） | `302` → `403` | 否（同源重定向至 `https://upstream-f.example.com/<redacted>?keys=api_key`） | **否（拦截）**（含上游长期 `api_key`，安全策略严禁暴露给客户端，路径自动脱敏为 `/<redacted>`） | `403`（未返回媒体流） | **疑似（true）**（同源内部跟随后源站/CDN 网关返回空体 `403`） | **拦截（安全拒绝直连）** | **未验证** | `proxy` | 1）重定向 URL 暴露上游长期 `api_key`，Relay 拒绝向客户端发出；2）内部跟随回源仍被上游返回 `HTTP 403`（疑似出口 IP/风控策略），`Smart Auto` 强制保持 Proxy Pass |
| **Upstream G** | `https://upstream-g.example.com:443` | 通过 | **失败**（连续检测 8 个最新条目均返回 0 个 `MediaSources`） | `0`（未到拉流阶段） | 否 | 否 | 未测到 | 否 | 不适用 | **未验证** | `proxy` | `System/Info` 与 `GetItems` 均成功，但 `PlaybackInfo` 对最新 `vl-*` 条目返回空 `MediaSources`；保留 Proxy Pass |

---

## 2. 端到端播放与短时重定向绑定验证（Phase 4，服务端视角）

通过真实 Emby 客户端 API 流程（`POST /emby/Items/{VirtualItemId}/PlaybackInfo` → `GET /emby/Videos/{VirtualItemId}/stream` `Range: bytes=0-65535` → 二次 Seek `Range: bytes=65536-131071` → `POST /emby/Sessions/Playing/Stopped`）在隔离测试实例上验证：

| 测试上游 | 首次状态码 | 安全响应头 | Relay 传输字节 (`bytes_sent`) | 二次 Seek 状态码 | 内存短时绑定复用 | 会话记录模式 |
| --- | --- | --- | --- | --- | --- | --- |
| **Upstream A** | `302 Found` | `Cache-Control: private, no-store`, `Referrer-Policy: no-referrer` | `0 B` | `302 Found` | **是 (`true`)** | `cdn_redirect` (`authorized CDN redirect (HTTP 302, hops=1)`) |
| **Upstream B** | `302 Found` | `Cache-Control: private, no-store`, `Referrer-Policy: no-referrer` | `0 B` | `302 Found` | **是 (`true`)** | `cdn_redirect` (`authorized CDN redirect (HTTP 302, hops=1)`) |

---

## 3. 网络路径与 RX/TX 流量对比验证（Phase 5，1 MiB 受控样本）

在同一影片、同一请求范围 `Range: bytes=0-1048575`（`1,048,576 B = 1 MiB`）下，对比 **强制 `proxy` 模式** 与 **`auto`（CDN 302 直连）模式** 的 Relay 进程实测与 `/proc/net/dev` 网卡计数器增量：

### 3.1 Upstream A（`Range: bytes=0-1048575`）

| 观测维度 | Proxy Pass 模式 (`transport_mode=proxy`) | Smart Auto 直连模式 (`transport_mode=auto`) | 差异说明 |
| --- | --- | --- | --- |
| HTTP 响应码 | `206 Partial Content` | `302 Found` | `auto` 仅返回 302 跳转头，不拉取视频体 |
| 请求耗时 | `2043 ms` | `634 ms` | 省去 1 MiB 双向转发耗时 |
| 客户端从 Relay 读取媒体字节 | `1,048,576 B` (`1.00 MiB`) | `0 B` | 媒体流量 100% 脱离 Relay |
| Relay 会话记录 `bytes_sent` | `1,048,576 B` | `0 B` | 与实测完全一致 |
| `lo` 网卡增量（本机客户端↔Relay） | RX `1,110,915 B` / TX `1,110,915 B` | RX `1,691 B` / TX `1,691 B` | 仅信令头约 1.6 KiB |
| `eno1` 外网网卡增量（Relay↔上游/CDN） | RX `891,387 B` / TX `26,738 B` | RX `3,491 B` / TX `1,796 B` | Proxy 模式需经服务器拉入再发出（双向 2x 计费）；Redirect 模式外网仅 ~3.5 KiB 信令 |

### 3.2 Upstream B（`Range: bytes=0-1048575`）

| 观测维度 | Proxy Pass 模式 (`transport_mode=proxy`) | Smart Auto 直连模式 (`transport_mode=auto`) | 差异说明 |
| --- | --- | --- | --- |
| HTTP 响应码 | `206 Partial Content` | `302 Found` | `auto` 返回 `https://cdn-b.example.net/d/...?keys=sign` |
| 请求耗时 | `1005 ms` | `351 ms` | 首包跳转耗时降低 65% |
| Relay 会话记录 `bytes_sent` | `1,048,576 B` | `0 B` | 0 视频字节经过 Relay |
| `lo` 网卡增量（本机客户端↔Relay） | RX `1,091,558 B` / TX `1,091,558 B` | RX `1,595 B` / TX `1,595 B` | 仅 HTTP 302 信令 |
| `eno1` 外网网卡增量（含主机后台底噪） | RX `422,694 B` / TX `9,234 B` | RX `0 B` / TX `0 B` | Proxy 实际经外部连接拉取媒体，Redirect 为 0 媒体流量 |

> **诚实说明**：上述 `/proc/net/dev` 读数采集于开发宿主机（存在少量后台系统/代理流量底噪，且测试客户端运行在本机 `127.0.0.1` 故客户端侧字节计入 `lo`）。实际部署于双向计费 VPS 且客户端位于外部网络时，Proxy 模式会产生「上游→VPS（Inbound 1x）+ VPS→客户端（Outbound 1x）= 2x 双向流量」，而 Redirect 模式下 VPS 仅承担几 KiB 的 302 信令流量。

---

## 4. 外部客户端实机直连验证命令（Mac / Windows 最小命令）

> 以下步骤**仅使用你自己的 Relay 本地账号密码与短期本地会话**，不会暴露任何上游 Emby 凭据。请在独立出口的 Mac/Windows 终端执行，以真实验证外部客户端跟随 302 直连 CDN 时是否受 IP 绑定影响。

### macOS / Linux（bash / zsh）

```bash
# 1. 配置你的 Relay 网关地址与本地账号（不要填入上游密码）
export RELAY_URL="http://<your-relay-host>:8096"
export RELAY_USER="<your-relay-username>"
read -s -p "Relay local password: " RELAY_PASS; echo

# 2. 登录 Relay 获取本地 Emby Token 与 UserId
AUTH_JSON=$(curl -sS -X POST "$RELAY_URL/emby/Users/AuthenticateByName" \
  -H "Content-Type: application/json" \
  -H 'X-Emby-Authorization: MediaBrowser Client="VerifyCLI", Device="MacBook", DeviceId="verify-mac-01", Version="1.0"' \
  -d "{\"Username\":\"$RELAY_USER\",\"Pw\":\"$RELAY_PASS\"}")
export TOKEN=$(echo "$AUTH_JSON" | python3 -c "import sys,json; print(json.load(sys.stdin)['AccessToken'])")
export UID_LOCAL=$(echo "$AUTH_JSON" | python3 -c "import sys,json; print(json.load(sys.stdin)['User']['Id'])")

# 3. 填入任意一部由支持 CDN 直连的上游提供的 VirtualItemID（可从 Relay Web UI 媒体库页查看）
export ITEM_ID="<VirtualItemID>"

# 4. 请求 PlaybackInfo 获取 PlaySessionId 与 DirectStreamUrl
PB_JSON=$(curl -sS -X POST "$RELAY_URL/emby/Items/$ITEM_ID/PlaybackInfo?UserId=$UID_LOCAL&IsPlayback=true" \
  -H "X-Emby-Token: $TOKEN" -H "Content-Type: application/json" \
  -d "{\"UserId\":\"$UID_LOCAL\",\"IsPlayback\":true}")
export PS_ID=$(echo "$PB_JSON" | python3 -c "import sys,json; print(json.load(sys.stdin)['PlaySessionId'])")
export STREAM_PATH=$(echo "$PB_JSON" | python3 -c "import sys,json; print(json.load(sys.stdin)['MediaSources'][0]['DirectStreamUrl'])")

# 5. 第一步（不跟随跳转）：确认 Relay 返回 302/307 且仅看 Location 主机（不打印完整签名）
curl -sS -D - -o /dev/null -H "X-Emby-Token: $TOKEN" -H "Range: bytes=0-65535" "$RELAY_URL$STREAM_PATH" \
  | awk 'BEGIN{IGNORECASE=1} /^HTTP\/|^Location:|^Cache-Control:|^Referrer-Policy:/ {if(/^Location:/){sub(/\?.*/,"?<redacted>")} print}'

# 6. 第二步（跟随 302 仅拉取前 64 KiB）：确认外部客户端本地出口直连 CDN 返回 HTTP 206 且 65536 字节成功
curl -sS -L --max-redirs 5 -r 0-65535 -w "\nfinal_http=%{http_code} size_download=%{size_download} remote_ip=%{remote_ip}\n" \
  -o /dev/null -H "X-Emby-Token: $TOKEN" "$RELAY_URL$STREAM_PATH"

# 7. 释放测试播放会话
curl -sS -X POST "$RELAY_URL/emby/Sessions/Playing/Stopped" \
  -H "X-Emby-Token: $TOKEN" -H "Content-Type: application/json" \
  -d "{\"ItemId\":\"$ITEM_ID\",\"PlaySessionId\":\"$PS_ID\",\"PositionTicks\":0}"
```

### Windows（PowerShell）

```powershell
$RELAY_URL = "http://<your-relay-host>:8096"
$RELAY_USER = "<your-relay-username>"
$RELAY_PASS = Read-Host "Relay local password" -AsSecureString
$BSTR = [System.Runtime.InteropServices.Marshal]::SecureStringToBSTR($RELAY_PASS)
$PLAIN = [System.Runtime.InteropServices.Marshal]::PtrToStringAuto($BSTR)

$auth = Invoke-RestMethod -Method Post -Uri "$RELAY_URL/emby/Users/AuthenticateByName" `
  -Headers @{ "X-Emby-Authorization" = 'MediaBrowser Client="VerifyCLI", Device="WinPC", DeviceId="verify-win-01", Version="1.0"' } `
  -ContentType "application/json" -Body (@{ Username=$RELAY_USER; Pw=$PLAIN } | ConvertTo-Json)
$TOKEN = $auth.AccessToken; $UID_LOCAL = $auth.User.Id; $PLAIN = $null

$ITEM_ID = "<VirtualItemID>"
$pb = Invoke-RestMethod -Method Post -Uri "$RELAY_URL/emby/Items/$ITEM_ID/PlaybackInfo?UserId=$UID_LOCAL&IsPlayback=true" `
  -Headers @{ "X-Emby-Token" = $TOKEN } -ContentType "application/json" -Body (@{ UserId=$UID_LOCAL; IsPlayback=$true } | ConvertTo-Json)
$PS_ID = $pb.PlaySessionId; $STREAM_PATH = $pb.MediaSources[0].DirectStreamUrl

# 跟随 302 仅拉取 64 KiB 并打印最终 HTTP 状态与直连目标 IP（对比是否为 CDN IP 而非网关 VPS IP）
curl.exe -sS -L --max-redirs 5 -r 0-65535 -w "`nfinal_http=%{http_code} size_download=%{size_download} remote_ip=%{remote_ip}`n" `
  -o NUL -H "X-Emby-Token: $TOKEN" "$RELAY_URL$STREAM_PATH"

# 释放测试播放会话
Invoke-RestMethod -Method Post -Uri "$RELAY_URL/emby/Sessions/Playing/Stopped" `
  -Headers @{ "X-Emby-Token" = $TOKEN } -ContentType "application/json" `
  -Body (@{ ItemId=$ITEM_ID; PlaySessionId=$PS_ID; PositionTicks=0 } | ConvertTo-Json) | Out-Null
```

> **验收判定**：若步骤 6 输出 `final_http=206 size_download=65536` 且 `remote_ip` 为 **CDN 边缘节点 IP（而非网关 VPS IP）**，同时 Relay 管理后台「播放会话」页中该会话显示 `CDN 直连` 且 `已传输 0 B`，即可确认外部客户端直连有效。若出现 `403`，请在管理后台将该上游的传输模式切换为 `Proxy Pass`（或将受影响的播放器名称加入全局设置中的「禁用直连客户端」列表）。

---

## 5. 2026-12-01 复测：header-auth 302 冲突与 PlaybackInfo 直链下发

> 本轮在开发机对生产库只读副本做 `Range: bytes=0-65535` 实测（不打印 token / 完整 URL）。结论只描述行为，不把未上机的 SenPlayer 播放标成已验证。

| 上游 | 无认证头 Range | 转发 `X-Emby-Token` | Smart Auto `/Videos/stream` | 说明 |
| --- | --- | --- | --- | --- |
| **A**（HTTP CDN 302） | `206` | CDN 忽略额外头 | `cdn_redirect` 302 | 原有直连路径仍可用 |
| **C / D / E**（源站 `206` + `?api_key=`） | `206` | `401`/`403` | query-auth → `direct` 302；header-auth → Proxy Pass | HTTP 302 无法剥离自定义头 |
| **F**（跨源 VOD `?api_key=`） | `206` | `401` | 同上 | 与 C/D/E 同类冲突 |
| **B / G**（CDN 签名、无长期 `api_key`） | `206`/`200` | 目标忽略额外头 | `cdn_redirect` | 个别条目 `404`（strm 缺失）不改变协议结论 |

**代码变更**：`PlaybackInfo` 在 Smart Auto 能证明 query-auth Range 成功时，把选中 `MediaSource.DirectStreamUrl`/`Path` 改写为该绝对 origin/CDN URL。SenPlayer 等 header-auth 播放器把它当新媒体请求打开，不再把 Relay 的 `X-Emby-Token` 跟到源站。`/Videos/stream` 仍保留 302 / Proxy Pass 回退。`allow_token_redirect` 仍是源站 tokenized URL 的显式 opt-in。客户端实机直连仍标 **未验证**。

