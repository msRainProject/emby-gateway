# Relay — 实时多源聚合搜索性能基准与兼容性验证报告 (`SEARCH_BENCHMARK.md`)

> 测试日期：2026-11-29  
> 测试环境：本地 Linux 主机，单二进制 `./relay`，7 个已配置真实上游 Emby 服务器（为保护隐私，本文统一脱敏为 `Upstream A` – `Upstream G`），98 个上游媒体库（88 个已映射至 5 个虚拟媒体库、10 个未映射），SQLite 线上数据库在线备份副本（`relay.db`，约 59 MiB，含 34,873 条已有 `item_mappings` 映射）。  
> 隔离措施：所有实测均运行于临时只读备份副本 + 独立本地回环端口（`127.0.0.1:53995` / `127.0.0.1:53996`），**未改动生产数据库、未删除任何账号或历史映射、未触发任何后台全库扫描**。

---

## 1. 测试条件与样本说明

### 1.1 上游网络实时状态（测试期间真实观测）

测试期间 7 个已配置真实上游的网络与授权状态如下（全程保留真实网络条件，未做任何人工屏蔽或身份伪造）：

| 脱敏标识 | 实测实时状态 | 典型单次响应耗时 | 说明 |
|---|---|---|---|
| `Upstream A` | 在线（偶发慢响应） | `228–1,686 ms` | 首轮 `星际穿越` 耗时 `1,686 ms`，真实触发了 `Grace Period (1000 ms)` 提前返回 + 后台补全 |
| `Upstream B` | 拒绝非白名单客户端 (`HTTP 403`) | `0 ms`（冷却跳过） | 压测脚本使用真实 `Client="RelayBench"` / `Client="RelayVerify"`，未伪装播放器身份；`HealthTracker` 自动进入冷却隔离，后续搜索 `0 ms` 零拖累 |
| `Upstream C` | 离线 (`HTTP 530` Cloudflare Tunnel 不可达) | `249–266 ms` / `0 ms`（冷却跳过） | 真实模拟离线故障上游；自动隔离不阻塞整体搜索 |
| `Upstream D` | 在线 | `590–611 ms` | 返回多条匹配与扩展相关条目 |
| `Upstream E` | 在线 | `272–397 ms` | 稳定快速返回 |
| `Upstream F` | 在线 | `482–492 ms` | 稳定返回 |
| `Upstream G` | 在线 | `265–353 ms` | 单次返回高达 50 条（触发单源 `Limit=50` 截断标记） |

### 1.2 测试集与采集方法

- **基准对比脚本**：在相同硬件、相同 7 上游配置、相同 SQLite 备份副本、相同查询词集合与请求间隔（查询间隔 `1.5s`，冷热间隔 `0.25s`）下，依次运行修改前备份二进制与重构后新二进制：
  - **修改前二进制**：`./backups/pre-search-20261129-232648/relay`（重构前线上版本）
  - **修改后二进制**：`./relay`（接入 `internal/search.Coordinator`、每上游 1 请求折叠、Grace Period + 后台补全、NFKC + 简繁折合、相关性排序、已有映射零 SQLite fsync 快路径）
- **基准样本数**：
  - `/emby/Users/{uid}/Items?SearchTerm=...&Recursive=true&IncludeItemTypes=Movie,Series&Limit=50`：**6 组查询 × 冷热各 1 次 = 12 次**（涵盖中文多源电影 `星际穿越`、英文原名 `Interstellar`、同名不同年份 `沙丘`、中文剧集 `绝命毒师`、繁体中文 `星際穿越`、不存在词 `RelayNonExistentTitle99887766`），新版本额外附带后台补全复查及 `POST /api/v1/search/diagnose` 实时无缓存全链路诊断（6 次）。
  - `/emby/Search/Hints?SearchTerm=...&Limit=50`：**2 组查询 × 冷热各 1 次 = 4 次**（`星际穿越`、`沙丘`）。
- **端到端协议兼容性样本**：涵盖 9 大真实链路检查（配置默认值、`/Users/{uid}/Items` + `/Items` + `/Search/Hints` 跨端点 `VirtualItemID` 一致性、同名不同年份防误合并、部分词与单源独占片源、剧集 `Seasons`/`Episodes`、海报/详情/多片源 `PlaybackInfo`/Range `206`/收藏/进度与停止上报、双用户权限与缓存隔离、服务重启后 `VirtualItemID` 稳定性、零后台扫库日志核查）。

---

## 2. 修改前后核心指标实测对比

| 指标 | 修改前（旧版） | 修改后（新版） | 变化幅度 | 说明 |
|---|---:|---:|---:|---|
| **单次全局搜索上游请求数** | **88 次**（每上游 7–16 次） | **7 次**（每上游 1 次） | **-92.0%** | 消除全库未映射导致的按库扇出爆炸，大幅降低上游风控/封号风险 |
| **`/Items` 冷搜索平均延迟** | `6,011.3 ms` | **`1,813.0 ms`** | **-69.8%** (3.3x) | 含首次写入从未见过的新映射落库耗时；映射已入库后的实测无缓存直搜仅 `603–691 ms`（1 慢源触发 Grace 时为 `1,380 ms`） |
| **`/Items` 冷搜索 P50** | `5,247.6 ms` | **`1,706.9 ms`** | **-67.5%** | 显著下降 |
| **`/Items` 冷搜索 P95** | `8,019.0 ms` | **`3,187.9 ms`** | **-60.2%** | 不再被慢上游与 88 路扇出拖垮 |
| **`/Items` 热搜索平均延迟** | `479.9 ms` | **`22.7 ms`** | **-95.3%** (21.1x) | 命中用户权限隔离的聚合结果缓存（P50 `21.1 ms`，P95 `30.8 ms`） |
| **`/Search/Hints` 冷搜索** | `3,947.4 ms` / `3,794.8 ms` | **`564.3 ms` / `540.8 ms`** | **-85.7%** (7.0x) | 改为每上游 1 次携带 `ProviderIds` 的轻量实时搜索 |
| **`/Search/Hints` 热搜索** | `3,798.3 ms` / `3,279.9 ms` | **`21.6 ms` / `19.8 ms`** | **-99.4%** (175x) | 旧版无聚合搜索缓存，热查仍接近 3.8 秒 |
| **繁体查简体缓存命中（`星際穿越`）** | `5,265.2 ms`（冷） | **`29.1 ms`** | **-99.4%** (181x) | NFKC + 简繁折合直接复用同用户 `星际穿越` 已补全缓存快照 |
| **慢/故障上游影响（部分失败日志）** | `432` 条警告 | **`0` 条** | **-100%** | 离线/403 上游自动隔离冷却，慢上游由 Grace Period 截断并转入有界后台补全 |
| **返回结果重复率（`沙丘`）** | `5.26%`（`dup=1`） | **`0.00%`（`dup=0`）** | **清零** | 全 8 组基准查询重复条目均为 `0` |
| **`TotalRecordCount` 真实性** | 虚假全局库计数（无结果仍返回 `29,584`） | 诚实去重计数（无结果返回 `0`） | 修复失真 | 彻底修复跨服实时搜索翻页总数虚假膨胀问题 |
| **进程 CPU 消耗（`cpu_ms_delta`）** | `22,420.0 ms` | **`8,150.0 ms`** | **-63.6%** | 请求扇出与无效反序列化开销大幅削减 |
| **进程内存占用（RSS 峰值 / 结束）** | 峰值 `165.61 MB` / 结束 `102.43 MB` | 峰值 `177.22 MB` / 结束 `68.00 MB` | 持平且回收更低 | 结束态 RSS 反而比旧版低 `34.4 MB` |
| **后台自动扫库次数** | 默认每 15 分钟自动扫库 | **`0` 次** | 防封号加固 | `search.full_library_scan: false` 默认关闭 |

---

## 3. 逐词对比：相关性排序、去重与后台补全实测

### 3.1 逐词延迟与 Top-3 相关性质量对比

| 查询词 | 修改前冷耗时 / Top-1（排序问题） | 修改后冷耗时 / 热耗时 / 无缓存直搜 (`DIAG`) | 修改后 Top-3（相关性排序 + 多源合并） |
|---|---|---|---|
| `星际穿越` | `7,833 ms` / `#1 冰川时代5：星际碰撞`（精准匹配未进前 8！） | `3,221 ms` / `29.7 ms` / `1,380 ms`（Grace 触发） | `#1 星际穿越 (2014, TMDB 157336, 6源)`、`#2 星际穿越中的科学 (2014)`、`#3 星际穿越：诺兰的奥德赛 (2014)` |
| `Interstellar` | `4,645 ms` / `#1 Container Interstellar`（精准匹配未进前 8！） | `1,631 ms` / `14.1 ms` / **`614 ms`** | `#1 星际穿越 (2014, 原名 Interstellar, 6源)`、`#2 Interstellar Stella`、`#3 Interstellar Interference` |
| `沙丘` | `5,230 ms` / `#1 佐杜洛夫斯基的沙丘`、`#2 无主之地`，且 `dup=1`、Dune 2021/1984 年份丢成 `0` | `1,783 ms` / `23.4 ms` / **`614 ms`** | `#1 沙丘 (2021, TMDB 438631, 4源)`、`#2 沙丘 (2019, TMDB 641213, 1源)`、`#3 沙丘 (1984, TMDB 841, 3源)`，`dup=0` |
| `绝命毒师` | `8,081 ms` / `#1 一击2：城市混战`（精准匹配未进前 8！） | `3,088 ms` / `18.8 ms` / **`691 ms`** | `#1 绝命毒师 (2008, TMDB 1396, 5源)`、`#2 绝命毒师：续命之徒 (2019, 5源)`、`#3 绝不折中：绝命毒师最终季制作记录` |
| `星際穿越` | `5,265 ms`（未做简繁折合，重跑 88 请求） | **`29.1 ms`** / `31.1 ms` | 命中同用户已补全缓存，直接返回完整 `53` 条且 `#1 星际穿越 (2014, 6源)` |
| `RelayNonExistentTitle99887766` | `5,014 ms`（返回虚假 `TotalRecordCount=29584`） | `1,126 ms` / `18.8 ms` / **`603 ms`** | `0` 条，`TotalRecordCount=0`（空结果不提前触发 Grace，待全部上游确认） |

> **为什么首轮冷查（`3,088–3,221 ms`）高于随后的无缓存实时直搜（`614–691 ms`）？**  
> 实测定位原因非常清晰：当 `Upstream G` 返回约 40–50 条数据库中**此前从未入库过**的新条目时，首次持久化每条新映射需执行 1 次独立 SQLite WAL `fsync` 事务（约 30–40 ms/次）；而只要条目已存在于 `item_mappings`，重构后新增的**零冗余 fsync 内存重写快路径**立即生效，同一组 7 上游无缓存直搜耗时立刻降至 **`614–691 ms`**。后续如需进一步压低首次发现大批量全新条目时的耗时，可迭代引入单事务批量插入（本次保持增量改动克制，未扩大存储层重构面）。

### 3.2 Grace Period 首次返回完整性 vs 后台补全后完整性

在 `星际穿越` 实测中真实捕捉到了完整的 **Grace Period + 后台补全闭环**：

1. **首个非空响应到达**：`first_response_ms = 302 ms`（`Upstream E` 率先返回），此时才启动 `1000 ms` Grace Period。
2. **Grace Period 到期提前返回**：`total_elapsed_ms = 1,380 ms` 时，`Upstream A` 仍未返回（标记 `pending_background`），主请求不等慢上游立即返回已聚合的 **50 条（`TotalRecordCount=50`，含 `#1 星际穿越`）**。
3. **后台补全原子升级**：约 `380 ms` 后，`Upstream A`（总耗时 `1,686 ms`）与慢条目完成收集，后台协程自动将完整集合写入 SQLite 映射并原子刷新同用户缓存快照（`complete=true`, `background_completed=true`）。
4. **后续请求立即获得补全结果**：`250 ms` 后的热查询与随后的 `星際穿越` 查询均在 **`29 ms`** 内返回升级后的完整 **`53` 条**（新增单源纪录片 `星际穿越中的科学`、`星际穿越：诺兰的奥德赛`、`走进《星际穿越》`），且 `#1 星际穿越` 的 `VirtualItemID`（`26b0b3bb3a5e4372ee81ef7001f03920`）**完全未变**。

### 3.3 误合并率、漏合并率与 `VirtualItemID` 稳定性核查

- **误合并（False Merge）**：实测样本中 **`0` 例**。高危测试集 `沙丘` 中 2021 版（TMDB `438631`）、2019 版（TMDB `641213`）、1984 版（TMDB `841`）三部同名作品严格保持独立 `VirtualItemID`；自动化测试同步验证了 `Director's Cut` / `剧场版` / `特别篇` / `Season 0` / 多集打包 `IndexNumberEnd` 均不会被误合并。
- **漏合并（Missed Merge）**：8 组实测基准中返回集合内部重复率为 **`0.00%`（0 例漏合并）**，跨服多片源均正确收敛至同一 `VirtualItemID`（`星际穿越` 合并 6 源、`绝命毒师` 合并 5 源、`沙丘 (2021)` 合并 4 源、`沙丘 (1984)` 合并 3 源）。
- **`VirtualItemID` 稳定性**：
  - 跨端点一致性：`/Users/{uid}/Items`、`/Items`、`/Search/Hints` 返回完全一致的 `26b0b3bb3a5e4372ee81ef7001f03920`。
  - 跨重启一致性：停止并重启 `./relay` 进程后重新搜索 `星际穿越`，返回 `VirtualItemID` 仍为 `26b0b3bb3a5e4372ee81ef7001f03920`（`identical: true`）。
  - 到达顺序无关性：`TestArrivalOrderIndependenceStableIDDedupRankingAndPagination`（`-race`）验证反转上游到达顺序后，全部条目 ID 与排序结果完全一致。

---

## 4. 真实账号 Emby API 端到端验证结果

> **诚实口径声明**：以下实测均由服务端 HTTP 客户端针对真实 7 上游账号完成协议级验证（`Verified (Mock + Server-Side Live HTTP)`），**不替代**真实播放器 App（Infuse / SenPlayer / VidHub / Emby 官方客户端）在终端设备上的交互验收。

| 验证项目 | 实测结果 | 关键数据 / 证据 |
|---|---|---|
| 默认搜索策略安全基线 (`GET /api/v1/settings`) | **通过 (`200`)** | `search_full_library_scan: false`, `search_grace_period_ms: 1000`, `search_deduplication: true` |
| `/emby/Users/{uid}/Items?SearchTerm=星际穿越` | **通过 (`200`)** | `#1 星际穿越` (`TMDB 157336`), `VirtualItemID=26b0b3bb3a5e4372ee81ef7001f03920` |
| `/emby/Items?SearchTerm=星际穿越` | **通过 (`200`)** | `24.8 ms` 命中缓存，ID 与 `/Users/{uid}/Items` 完全一致 |
| `/emby/Search/Hints?SearchTerm=星际穿越` | **通过 (`200`)** | `520.4 ms`，`#1 星际穿越`，`ItemId` 与 `/Items` 完全一致 (`id_matches_items: true`) |
| 同名不同年份防误合并 (`沙丘`) | **通过 (`200`)** | `2021 (438631)`、`2019 (641213)`、`1984 (841)` 全部保持独立 ID，热查 `23.0 ms` |
| 部分标题模糊搜索 (`流浪`) | **通过 (`200`)** | 返回 20 条，Top-3 为 `流浪君`、`流浪记`、`流浪者` |
| 单源独占作品搜索 (`星际穿越中的科学`) | **通过 (`200`)** | `#1 星际穿越中的科学` 准确召回 |
| 剧集搜索 + 季/集下钻 (`绝命毒师`) | **通过 (`200`)** | `#1 绝命毒师`，`/Shows/{vid}/Seasons` 返回 `6` 季，`/Shows/{vid}/Episodes` 返回 `10` 集 |
| 搜索结果 → 海报加载 (`/Images/Primary`) | **通过 (`200`)** | 成功流式拉取海报字节（`65,536 B` 读取验证） |
| 搜索结果 → 详情页 (`/Users/{uid}/Items/{vid}`) | **通过 (`200`)** | `531.5 ms`，聚合返回 **`7` 个多上游 `MediaSources`** |
| 搜索结果 → 多片源 `PlaybackInfo` | **通过 (`200`)** | `508.7 ms`，聚合返回 **`7` 个可选片源** + 有效 `PlaySessionId` |
| 搜索结果 → 视频流传输 (`Range: bytes=0-1023`) | **通过 (`206`)** | 保持既有 Transport Manager 策略与会话绑定，本次首源实测 `206 Partial Content (proxy_pass)` |
| 收藏 (`FavoriteItems`) & 进度/停止 (`Progress`/`Stopped`) | **通过 (`200`/`204`)** | 收藏开关读写一致；`Progress 204` + `Stopped 204` 正常释放会话配额 |
| 多用户权限与缓存严格隔离 | **通过 (`200`)** | 仅授权 1 个上游的测试账号紧随管理员之后搜索 `星际穿越`，未命中管理员缓存（`523.3 ms` 实时查询），仅返回 **`1` 条**（管理员为 `53` 条） |
| 管理员搜索诊断接口 (`POST /api/v1/search/diagnose`) | **通过 (`200`)** | 返回 7 上游明细、`raw=57`、`deduped=53` 及逐条目匹配依据 |
| 服务重启后 `VirtualItemID` 稳定性 | **通过 (`200`)** | 重启前后 `VirtualItemID` 完全一致 (`identical: true`) |
| 零后台全量扫库验证 | **通过** | 全程日志 `upstream library sync` 命中次数 = **`0`** |

---

## 5. 故障注入与边界条件自动化验证 (`go test -race`)

除上述真实 7 上游观测到的 `HTTP 530` 离线、`HTTP 403` 冷却与慢上游 Grace 触发外，以下故障与并发边界均已由 `go test -race -count=1 ./...` 全部通过（涵盖全部 20 个有测试包）：

- **并发上限与单上游保护**：`TestConcurrentSearchAndBoundedConcurrency` 验证全局信号量与每上游并发上限。
- **首个空结果不提前触发 Grace + 后台补全**：`TestGracePeriodFirstEmptyDoesNotArmEarlyAndBackgroundCompletes` 验证 10ms 空快源绝不提前截断 180ms 有效源，500ms 慢源转入后台补全并保持 `VirtualItemID` 稳定。
- **超时 / 429 `Retry-After` 冷却隔离**：`TestUpstreamTimeoutOfflineAndRateLimitCooldown` 验证超时隔离、429 尊重 `Retry-After`（独立保留不被普通失败覆盖）且二次查询直接 `skipped_cooldown` 零请求。
- **Singleflight 请求合并与客户端取消**：`TestSingleflightRequestCoalescingAndCancellation` 验证同参数并发合并为 1 次上游调用，单个调用方取消不影响其他等待者。
- **Typeahead 覆盖取消**：`TestTypeaheadSupersedeCancelsPriorBackgroundCompletion` 验证同用户连续输入新词时主动取消旧词后台补全。
- **跨用户缓存隔离与变更即刻失效**：`TestCacheUserIsolationAndGenerationInvalidation` 验证不同用户零串缓存、权限/配置变更后旧后台任务无法回写脏缓存。
- **关闭去重仍收敛已有 `VirtualItemID`**：`TestDeduplicationDisabledStillConsolidatesExistingVirtualID` 验证关闭启发式去重时不会输出重复 `Id`。
- **翻页、显式排序覆盖与顺序无关性**：`TestArrivalOrderIndependenceStableIDDedupRankingAndPagination` 验证反转到达顺序 ID 稳定、精准匹配优先于多源模糊匹配、分页无重叠、显式 `SortBy` 正确覆盖。
- **无 Goroutine 泄漏 & 优雅停机拒绝新请求**：`TestNoGoroutineLeakOnCancelAndClose`、`TestCloseRejectsNewSearches`。
- **多源折叠与播放衔接**：`internal/federation/search_test.go`（`TestFederatedSearchCollapsesToOneRequestPerUpstreamAndPreservesPlayback`）、`internal/matcher/matcher_test.go`、`internal/api/api_search_test.go`。

---

## 6. 已知限制与真实客户端手动验收清单

### 已知限制与权衡（如实披露）
1. **Emby 协议一次性响应语义**：标准 Emby 客户端不支持在搜索 HTTP 响应返回后再接收增量推送；Grace Period 截断后的慢上游结果会通过后台补全落库映射并刷新短期用户缓存，惠及下一次同词查询、刷新、详情查看与多片源播放。
2. **全局搜索每上游折叠与未映射库边界**：为将全局搜索从 88 请求压降至 7 请求（防封号），当某上游没有任何 `ignored` 库、隐藏/禁用虚拟库排除或用户 `allowed_libraries` 限制时，全局搜索会折叠为整上游 1 次请求（结果中若命中有明确拒绝/未映射规则的库，会在后处理过滤；若管理员希望严格屏蔽某上游库不出现在全局搜索，请在虚拟库映射页将该库标记为 `ignored`，Relay 将自动回退至严格按已映射库范围查询）。
3. **首次发现大批量全新未映射条目的写入延迟**：单次发现大量从未入库的新条目时，首轮落库仍为逐条写入（约 1.5–3s），后续同一作品的实时直搜已稳定在 `600–700 ms`。

### 待人工终端验收清单（Real Client Verification）
以下客户端尚未在真机上执行重构后手工回归，部署上线后建议按此清单抽检并更新 [COMPATIBILITY.md](COMPATIBILITY.md)：
- [ ] **Emby 官方客户端 / Web**：全局搜索中/英文、简繁输入、快速打字、打开结果详情、切换多版本片源播放与 Seek。
- [ ] **SenPlayer (iOS)**：搜索电影与剧集、切换多片源、检查 302 直连 / Proxy Pass 播放及进度回传。
- [ ] **Infuse / VidHub / Fileball**：验证 `/Search/Hints` 联想提示、搜索分页、海报加载与收藏同步。
