# Relay Emby Federation Gateway — 无损迁移与 AI 部署手册

> **给执行部署的 AI Agent 的说明**：本迁移包已从原主机**停服并完成 SQLite WAL 落盘校验（`PRAGMA wal_checkpoint(TRUNCATE)` + `PRAGMA integrity_check = ok`）**后打包。请严格按本文档完成无损迁移，**不要重新初始化数据库，不要重新生成 `master.key`，不要运行 `setup-admin`，不要输出任何密钥或上游凭据内容**。

---

## 1. 迁移包内容清单

解压目录 `relay-migration-20261130/` 包含：

| 路径 | 说明 | 迁移注意事项 |
|---|---|---|
| `bin/relay-linux-amd64` | 静态链接 `linux/amd64` 单二进制（已内置前端，无 glibc 依赖） | `x86_64` 主机直接选用 |
| `bin/relay-linux-arm64` | 静态链接 `linux/arm64` 单二进制（已内置前端，无 glibc 依赖） | `aarch64` / `arm64` 主机直接选用 |
| `data/relay.db` | SQLite 生产数据库（已完成 WAL 落盘，Schema 版本 `0005_single_catalog_roles.sql`） | **核心状态文件，严禁清空或覆盖** |
| `data/master.key` | AES-256-GCM 外部主密钥（用于解密库内 7 个上游账号凭据） | **核心密钥，权限必须严格为 `0600`，严禁重新生成** |
| `data/relay.local.yaml` | 原主机运行配置文件 | 迁移到 `/etc/relay/relay.yaml` 时需更新路径/监听配置 |
| `deploy/relay.service` | 已加固的 `systemd` 服务单元模板 | 默认适配 `/opt/relay` + `/etc/relay` + `/var/lib/relay` |
| `deploy/nginx.conf` | 流媒体安全的 Nginx HTTPS 反代模板 | 含禁用缓冲及长超时参数 |
| `deploy/Caddyfile` | 流媒体安全的 Caddy v2 反代模板 | 含 `flush_interval -1` |
| `src/` | 精简源码 + 预构建 `web/build`（无 `node_modules`、无 `.git`） | 仅在非 `amd64/arm64` 特殊平台需重编译时使用 |
| `SHA256SUMS` | 关键二进制与数据文件校验和 | 解压后优先执行校验 |
| `DEPLOY_HANDOFF.md` | 本部署手册 | — |

### 源库状态基准（用于迁移后核对无损一致）

- **Relay Server ID**：`f58b1aef122f4e633d22b32be72a2135`
- **架构版本**：Single Catalog · Multi-Source Playback（默认主展示源为 `1111`，已关闭后台周期全量扫库，默认调度策略 `balanced`）
- **核心表记录数基准**：
  - `users`: `1`
  - `upstreams`: `7`（`1111` 为唯一 `primary_catalog=1`，其余 6 个均为 `search_enabled=1, playback_enabled=1`）
  - `upstream_accounts`: `7`
  - `user_permissions`: `7`
  - `devices`: `3`
  - `device_authorizations`: `21`
  - `virtual_items`: `28206`
  - `item_mappings`: `35371`
  - `media_sources`: `936`
  - `playback_history`: `23`
  - `schema_migrations`: `5`（最新为 `0005_single_catalog_roles.sql`）

---

## 2. 安全红线（部署前必读）

1. **严禁通过明文渠道传输压缩包**：必须使用 `scp` / `rsync -e ssh` / SFTP 等加密方式上传至新服务器，且压缩包权限应为 `0600`。
2. **严禁覆盖或丢失 `master.key`**：`master.key` 与 `relay.db` 一一绑定；若启动日志出现 `generated new external AES-256 master key`，说明 `master_key_file` 路径配错，请立即停服修正路径并恢复包内原 `master.key`。
3. **严禁修改 `master.key` 权限为宽权限**：必须为 `0600`（属主为运行用户），否则 Relay 会拒绝启动。
4. **严禁在反向代理中开启视频缓冲或短超时**：视频播放（`Range` / `206`）与后台 SSE（`/api/v1/events`）必须关闭缓冲并配置长读超时（`>= 3600s`）。
5. **严禁将 `trusted_proxies` 设为 `0.0.0.0/0`**：仅填写实际反代所在 IP/CIDR（本机反代保持 `127.0.0.1/32` 和 `::1/128` 即可）。
6. **禁止日志或回复中打印 `master.key` 内容、密码、Token 或私有上游域名**。

---

## 3. 推荐部署流程（Linux + `systemd` 标准目录）

> 若新主机无 `systemd` 或希望单目录便携运行，请直接跳至 **第 4 节**。

### Step 1：校验并解压迁移包

```bash
set -euo pipefail
WORK_DIR="/tmp/relay-migrate"
rm -rf "$WORK_DIR" && mkdir -p "$WORK_DIR"
chmod 700 "$WORK_DIR"

# 将 <ARCHIVE_PATH> 替换为上传到新机器上的压缩包绝对路径
tar -xzpf "<ARCHIVE_PATH>" -C "$WORK_DIR"
cd "$WORK_DIR/relay-migration-20261130"

# 1. 校验关键文件 SHA256
sha256sum -c SHA256SUMS

# 2. 校验 SQLite 完整性（如目标机安装了 sqlite3）
if command -v sqlite3 >/dev/null 2>&1; then
  sqlite3 -readonly ./data/relay.db "PRAGMA integrity_check;"
fi
```

### Step 2：创建系统用户与目录并安装对应架构二进制

```bash
set -euo pipefail
cd /tmp/relay-migrate/relay-migration-20261130

# 创建无登录权限的系统运行用户（若已存在则跳过）
id -u relay >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin relay

install -d -m 0755 -o root  -g root  /opt/relay
install -d -m 0750 -o root  -g relay /etc/relay
install -d -m 0750 -o relay -g relay /var/lib/relay

# 按 CPU 架构自动选择静态二进制
ARCH="$(uname -m)"
case "$ARCH" in
  x86_64|amd64)
    BIN_SRC="./bin/relay-linux-amd64"
    ;;
  aarch64|arm64)
    BIN_SRC="./bin/relay-linux-arm64"
    ;;
  *)
    echo "Unsupported prebuilt arch: $ARCH — compile from ./src with: CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /opt/relay/relay ./cmd/relay" >&2
    exit 1
    ;;
esac

install -m 0755 -o root -g root "$BIN_SRC" /opt/relay/relay
/opt/relay/relay --version
```

### Step 3：无损恢复数据库与主密钥（严格保留权限）

```bash
set -euo pipefail
cd /tmp/relay-migrate/relay-migration-20261130

# 确保目标目录无旧的 WAL/SHM 残余
rm -f /var/lib/relay/relay.db-wal /var/lib/relay/relay.db-shm

install -m 0600 -o relay -g relay ./data/master.key /var/lib/relay/master.key
install -m 0640 -o relay -g relay ./data/relay.db   /var/lib/relay/relay.db
```

### Step 4：生成 `/etc/relay/relay.yaml`

根据目标机器的访问方式二选一调整 `listen_addr` 与 `public_url`：

- **方案 A（保持端口直连，例如 `0.0.0.0:53888`，无需 Nginx/Caddy）**：
  - `listen_addr: "0.0.0.0:53888"`（或用户指定的监听端口）
  - `public_url: ""`（或 `http://<新服务器IP>:53888`）
- **方案 B（推荐生产：本机 Nginx / Caddy HTTPS 反代）**：
  - `listen_addr: "127.0.0.1:53888"`（若直接套用 `deploy/nginx.conf` / `deploy/Caddyfile`，请确保反代上游端口与此处一致）
  - `public_url: "https://<你的域名>"`
  - `trusted_proxies: ["127.0.0.1/32", "::1/128"]`

```bash
cat > /etc/relay/relay.yaml <<'EOF'
server:
  listen_addr: "0.0.0.0:53888"
  public_url: ""
  server_name: "Relay Gateway"
  read_header_timeout: "15s"
  idle_timeout: "120s"
  shutdown_timeout: "20s"

storage:
  db_path: "/var/lib/relay/relay.db"

security:
  master_key_file: "/var/lib/relay/master.key"
  trusted_proxies:
    - "127.0.0.1/32"
    - "::1/128"
  mask_log_ips: true
  login_rate_limit_per_min: 15
  session_idle_timeout: "3m"
  web_token_ttl: "72h"
  emby_token_ttl: "720h"

logging:
  level: "info"
  format: "text"

metrics:
  flush_interval: "15s"

cache:
  default_ttl: "60s"
  max_entries: 4096
EOF

chown root:relay /etc/relay/relay.yaml
chmod 0640 /etc/relay/relay.yaml
```

> **提示**：如部署前已有反向代理配置，请务必核对 `listen_addr` 端口与反代上游端口一致；如直接暴露 `53888`，请同步放行对应防火墙端口（`ufw allow 53888/tcp` 或安全组规则）。

### Step 5：安装并启动 `systemd` 服务

```bash
set -euo pipefail
cd /tmp/relay-migrate/relay-migration-20261130

install -m 0644 -o root -g root ./deploy/relay.service /etc/systemd/system/relay.service
systemctl daemon-reload
systemctl enable --now relay
systemctl status relay --no-pager
```

### Step 6（可选）：配置 Nginx 或 Caddy HTTPS 反代

- 若使用 **Nginx**：参考包内 `deploy/nginx.conf`，将 `relay.example.com`、证书路径以及 `upstream relay_backend` 端口（如 `127.0.0.1:53888`）替换后执行 `nginx -t && systemctl reload nginx`。
- 若使用 **Caddy v2**：参考包内 `deploy/Caddyfile`，替换域名与反代端口后执行 `caddy validate && systemctl reload caddy`。

---

## 4. 备选：单目录便携部署（无 `systemd` / 非 root 环境）

如果新主机不方便配置 `systemd` 或希望保持原主机一样的单目录结构：

```bash
set -euo pipefail
TARGET_DIR="$HOME/relay"
mkdir -p "$TARGET_DIR"
tar -xzpf "<ARCHIVE_PATH>" -C "$TARGET_DIR" --strip-components=1
cd "$TARGET_DIR"

sha256sum -c SHA256SUMS

case "$(uname -m)" in
  x86_64|amd64) cp -f ./bin/relay-linux-amd64 ./relay ;;
  aarch64|arm64) cp -f ./bin/relay-linux-arm64 ./relay ;;
  *) echo "Unsupported arch $(uname -m), build from ./src" >&2; exit 1 ;;
esac

chmod 0755 ./relay
chmod 0600 ./data/master.key ./data/relay.db ./data/relay.local.yaml
rm -f ./data/relay.db-wal ./data/relay.db-shm

# 启动（保持后台常驻）
setsid nohup ./relay -config ./data/relay.local.yaml >> ./data/relay.log 2>&1 </dev/null &
```

---

## 5. 部署后强制验收清单（AI 必须逐项验证）

请在新主机上逐项执行以下检查（假设监听端口为 `53888`，如已修改请同步替换）：

```bash
set -euo pipefail
PORT=53888
DB_PATH="/var/lib/relay/relay.db" # 单目录部署时改为 ./data/relay.db

# 1. 服务健康检查 -> 必须返回 {"status":"ok"}
curl -fsS "http://127.0.0.1:${PORT}/healthz" && echo

# 2. Emby 公开信息 -> Id 必须仍为 f58b1aef122f4e633d22b32be72a2135
curl -fsS "http://127.0.0.1:${PORT}/emby/System/Info/Public" && echo

# 3. 管理后台 SPA 页面 -> 均应返回 200
for p in /admin/upstreams /admin/settings /admin/sessions; do
  code="$(curl -sS -o /dev/null -w '%{http_code}' "http://127.0.0.1:${PORT}${p}")"
  echo "GET ${p} -> HTTP ${code}"
done

# 4. 启动日志核查（必须无 master key 新生成警告、无解密报错、无后台扫库日志）
if systemctl is-active --quiet relay 2>/dev/null; then
  journalctl -u relay -n 30 --no-pager | sed -E 's#https?://[^[:space:]"'\'']+#<REDACTED_URL>#g'
fi

# 5. 数据库无损记录核对（若安装了 sqlite3）
if command -v sqlite3 >/dev/null 2>&1; then
  sqlite3 -readonly "$DB_PATH" "PRAGMA integrity_check;"
  sqlite3 -readonly "$DB_PATH" "SELECT name, enabled, primary_catalog, search_enabled, playback_enabled FROM upstreams ORDER BY primary_catalog DESC, priority ASC;"
fi
```

### 验收通过标准

1. `/healthz` 返回 `200` 且内容为 `{"status":"ok"}`。
2. `/emby/System/Info/Public` 的 `Id` 为 `f58b1aef122f4e633d22b32be72a2135`（无损一致）。
3. 启动日志**未出现** `generated new external AES-256 master key`、`RELAY FIRST-RUN SETUP REQUIRED`、`decrypt` 错误或周期性扫库日志。
4. `upstreams` 仍为 7 个上游，且 `1111` 为唯一 `primary_catalog=1`。
5. 验证完成后**务必清理临时解压目录与上传的迁移压缩包**：
   ```bash
   rm -rf /tmp/relay-migrate
   rm -f "<ARCHIVE_PATH>"
   ```

---

## 6. 迁移后常见问题排查

- **新服务器出口 IP 变化导致部分上游 403 / 无法直连**：
  - 登录后打开 Web 管理后台 `/admin/upstreams` 对各上游点击诊断；若某个上游限制了地区/出口 IP，可在对应上游的设置中配置 `outbound_proxy_url` 或在 `Transport` 页重测 `Smart Auto`。
- **播放器客户端切换（Infuse / SenPlayer）**：
  - 因 `server_id`、用户 Token、设备授权及 `virtual_items` 均完整保留，客户端只需把原服务器地址改为新服务器地址/域名（或直接切 DNS），无需重新绑定 7 个上游，既有播放进度与收藏均保留。
- **需要从源码重编译（如迁移至其他架构）**：
  - 包内 `src/` 已包含完整 Go 源码与预构建 `web/build`（无需 Node.js），安装 Go 1.24+ 后在 `src/` 目录执行：
    ```bash
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /opt/relay/relay ./cmd/relay
    ```
