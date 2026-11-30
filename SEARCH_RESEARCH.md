# Relay — 多源聚合搜索架构研究报告 (`SEARCH_RESEARCH.md`)

> 研究日期：2026-11-29  
> 研究范围：4 个公开 GitHub 仓库的真实源码与文档核查，结合 Relay 现有代码架构评估，确定最小必要且无许可证冲突的增量重构方案。

---

## 1. 参考项目核查总览与许可证审查

| 项目 | 仓库地址 | 可访问性 | 核查 Commit | 开源范围 | 许可证 | 代码复用策略 |
|---|---|---|---|---|---|---|
| **Emby-In-One** | `https://github.com/ArizeSky/Emby-In-One` | 可访问 | `92bb2c6d9ca8f0d0374bb9b5c92380046c18c7db` | 完整 Go 后端 + 前端源码（802 文件） | **GPL-3.0** | 强传染性 Copyleft：**严禁复制源码**，仅借鉴架构思路并由 Relay 独立实现 |
| **Cinetry** | `https://github.com/gstory0404/Cinetry` | 可访问 | `58247dc0a193e62b0513867a99d634a53ffc504b` | 仅公开 `README.md` 与分发资源（6 文件），**无业务源码** | 未声明（闭源分发仓库） | 仅参考其公开文档中的产品理念，绝不编造内部实现 |
| **Plezy** | `https://github.com/edde746/plezy` | 可访问 | `b3d4e66da12e340c8653c777f85aef5bb777ad97` | 完整 Flutter/Dart 客户端源码（3342 文件） | **GPL-3.0** | 强传染性 Copyleft：**严禁复制源码**，仅借鉴并发调度、相关性打分与取消语义 |
| **MediaBridge** | `https://github.com/dlushu/MediaBridge` | 可访问 | `14ae641bbcc95cb27b45e74423c3a45ece4fd4ae` | 完整 Node.js 后端源码 + ADR 文档（222 文件） | **AGPL-3.0** | 网络强传染性 Copyleft：**严禁复制源码**，仅借鉴标题 NFKC 归一化、双层缓存与可解释匹配思路 |

> **合规结论**：上述 3 个开源项目均采用 GPL-3.0 / AGPL-3.0 协议，Cinetry 为闭源仓库。Relay 所有新增与重构模块均采用 **Clean-Room 独立实现**，不复制任何第三方代码片段或专有规则表。

---

## 2. 各参考项目深度技术分析

### 2.1 ArizeSky/Emby-In-One（Go Emby 聚合网关 — 重点研究）

#### 核查的关键源码文件
- `internal/backend/aggregation.go`（231 行）：并发聚合执行器、Grace Period 计时、后台排空（`drainBackgroundResults`）与确定性排序（`orderedAggregationResults`）。
- `internal/backend/aggregation_policy.go`（35 行）：`globalTimeout`（默认 15s）与 `gracePeriod` 参数限制策略。
- `internal/backend/media.go`（194 行）：媒体聚合路由入口与单/多上游调度。
- `internal/backend/media_items.go`（665 行）：`/Users/{uid}/Items`、`/Search/Hints` 等聚合实现与分页处理。
- `internal/backend/media_items_merge.go`（487 行）：跨服务器去重（`providerIdentityMatch`、`mergeItems`）、元数据质量优选与海报继承（`copyPrimaryImageFields`）。
- `internal/backend/media_items_scan.go`（195 行）：目录扫描与本地过滤兜底逻辑。
- `internal/backend/id_rewriter.go`（145 行）与 `internal/backend/query_ids.go`（151 行）：请求与响应中的虚拟 ID 重写。
- `internal/backend/idstore.go`（1195 行）：基于 SQLite WAL 的内存+持久化双向 ID 映射、`idWriteBatch` 批量单事务提交、`AdditionalInstance` 关联。
- `internal/backend/media_playback.go`（407 行）：`PlaybackInfo` 按需聚合 `OtherInstances` 多版本片源。
- `internal/backend/catalog_browse_snapshot.go`（447 行）与 `catalog_snapshot.go`（630 行）：有界目录浏览快照（5 分钟 TTL、32 MiB 内存上限）。
- `internal/backend/identity.go`（512 行）：客户端身份透传与持久化（注意：Relay 坚持自身按 `(user, device, upstream_account)` 严格隔离的授权模型，不采用全局 `latestCaptured` 复用）。

#### 10 个核心机制问题逐项核实结论

1. **如何同时请求多个上游服务器？**  
   `aggregation.go` 通过为每个上游任务启动独立 goroutine 并发查询（`executeAggregationTasks`），结果写入带缓冲的 `resultCh`。每个任务运行在独立派生的 `bgCtx`（带 `globalTimeout` 上限）中，避免单个请求结束即粗暴取消所有慢上游。
2. **Grace Period 从什么时候开始计算？**  
   在 `aggregation.go` 中，`graceTimer` 在收到第一个成功响应（`err == nil`）时启动，并在 `graceTimer.C` 到期后立即返回当前已收集结果。
3. **如何处理第一个返回结果为空的情况？（发现可改进缺陷）**  
   **实测源码缺陷**：`aggregation.go:93` 判断条件为 `if graceTimer == nil && len(collected) > 0`，只要第一个上游返回成功（哪怕该上游 `Items` 数组长度为 0），就会立即启动 Grace Period！如果一个空结果快上游在 50ms 返回，而真正有片源的上游需要 1.5s，客户端可能提前拿到空结果。  
   **Relay 改进方案**：Grace Period **必须仅在收到第一个非空有效结果（`len(items) > 0 && err == nil`）后才开始计时**；空结果或失败结果绝不触发宽恕期倒计时。
4. **如何处理部分上游超时？**  
   单上游错误/超时仅记录失败并从聚合中隔离，不影响其他已返回上游；若所有上游全部失败则返回明确错误；若请求 context 提前取消（客户端断开），主等待立即退出，不阻塞 HTTP worker。
5. **如何实现后台补全？**  
   Grace Period 到期后，主请求将尚未返回的 `resultCh` 交给 `drainBackgroundResults` 后台 goroutine 继续消费（受 `bgCtx` 的 `globalTimeout` 限制，并通过应用级 `bgWorkWG` 与 `workCtx` 管理，确保 `App.Close()` 时优雅退出不泄露 goroutine）。收集到的慢上游结果会调用 `registerBackgroundIDs` 通过单次 SQLite `idWriteBatch` 事务落库映射与追加实例关联。
6. **后台补全结果如何被 Emby 客户端获取？**  
   Emby 标准 HTTP 协议是一次性请求/响应，**已返回的响应无法再向客户端推送增量条目**。Emby-In-One 后台补全主要完成两件事：（1）将迟到上游的 `OtherInstances` 写入 `IDStore`，使后续打开详情页或 `PlaybackInfo` 时立即可见慢上游片源；（2）在目录浏览场景配合独立快照缓存。但 Emby-In-One 的 `drainBackgroundResults` 本身并未更新短期搜索结果缓存——**Relay 将在此基础上增强**：后台补全完成后同时原子更新用户权限隔离的短期搜索缓存快照，使客户端下次同词搜索或刷新立即获得完整结果。
7. **如何保证虚拟媒体 ID 不因搜索结果变化而改变？**  
   一方面，`orderedAggregationResults` 在合并前按上游配置顺序而非到达顺序排序，消除网络抖动导致的归并顺序漂移；另一方面，`idstore.go` 在内存与 SQLite 中持久化 `(original_id, server_id) <-> virtual_id` 及 `id_additional_instances`，合并时优先复用已存在的 `virtual_id`，并采用 `idWriteBatch` 单事务批量提交避免逐行 fsync。
8. **如何实现多个媒体版本合并？**  
   搜索/列表阶段（`media_items_merge.go`）只做作品身份归并（`TMDB/IMDb/TVDB` 或 `Name+Year` 匹配、剧集按 `SeriesVirtualID+Season+Episode` 归并）与元数据优选（优先级 > 中文简介 > 更长简介 > 海报字段补全），**不在搜索阶段逐条请求 `PlaybackInfo`**。真正进入播放时由 `media_playback.go` 按需并发查询 `OtherInstances` 汇总 `MediaSources`。
9. **如何处理搜索分页和 `TotalRecordCount`？**  
   在合并去重后统一执行全局排序与 `StartIndex`/`Limit` 切片；对于大目录分页，引入 `catalog_browse_snapshot.go` 的短时冻结快照避免翻页漂移。但实测实时跨库搜索中，当各上游均被单页 `Limit` 截断时，无法凭单次拉取得知精确全局总数——必须在实现中诚实处理 `TotalRecordCount` 与窗口扩展。
10. **如何避免重复请求及缓存污染？**  
    使用独立浏览快照缓存（带 5 分钟 TTL、32 MiB 内存上限），且在 `media_items_merge.go` 中通过显式 ProviderId 冲突校验避免把同名不同年份的电影误合并污染 ID 映射。但 `Emby-In-One` 在跨 provider 类型（如 A 仅有 TMDB、B 仅有 IMDb）时的拒绝策略略偏激进，容易导致漏合并；Relay 应仅在**同一外部 ID 体系值冲突**时硬拒绝，无冲突时允许进入标题+年份核验。

---

### 2.2 gstory0404/Cinetry（闭源多服务器 Emby 客户端）

#### 核查事实
- 仓库 Commit `58247dc0a193e62b0513867a99d634a53ffc504b` 共包含 6 个文件，仅 `README.md` 提供文字说明，**不包含客户端或搜索实现源码**。
- **已确认的设计理念**（来自 `README.md`）：
  - 强调“纯本地客户端，**不扫库**，仅通过接口获取当前页面展示所需数据”，直接契合 Emby 服务器防封号需求。
  - 支持多 Emby 服务器统一管理、跨服务器实时聚合搜索、搜索结果聚合展示与多片源一键切换。
- **无法确认的内部实现**（严禁猜测）：
  - 并发模型、超时/宽恕期参数、标题去重算法、缓存结构与分页实现均未公开源码，无法核实。
- **对 Relay 的价值**：印证了“**禁止强制全量扫库、按需实时查询**”是 Emby 生态多服聚合的核心生存法则。

---

### 2.3 edde746/plezy（Flutter 多媒体服务器客户端）

#### 核查的关键源码文件
- `lib/services/data_aggregation_service.dart`（1044 行）：`searchAcrossServers`（L831–L914）、每服务器独立截止时间（`_withinServerDeadline`）、`findByExternalIdsAcrossServers` 与 `findTitleCopiesAcrossServers`。
- `lib/providers/multi_server_provider.dart`（377 行）：多服务器在线状态与 Profile 级可见服务器隔离（`visibleServerIds`）。
- `lib/mixins/debounced_media_search.dart`（222 行）：500ms 防抖、单调递增 `_searchGeneration` 代际防乱序、查询变更主动触发 `onSearchInvalidated`。
- `lib/screens/search_screen.dart`（633 行）：`AbortController` 主动中止旧搜索请求，防止快速打字造成并发请求雪崩与旧结果覆盖新结果。
- `lib/utils/search_relevance.dart`（179 行）：基于 NFKC + `\p{L}\p{N}\p{M}` 的分层相关性打分（精确=1000 > 前缀=900+紧密度 > 子串=800+紧密度 > 全词匹配=700+相似度 > 部分词匹配=400+相似度 > 模糊匹配），并对 `title (1.0) / sortTitle (0.98) / originalTitle (0.96)` 加权。
- `lib/media/media_item_merge.dart`（134 行）：非降级副本合并（`mergeLibraryCopy` 不因后续降级响应丢失已有版本信息）与确定性副本排序。
- `lib/utils/media_version_resolver.dart`（34 行）：列表/搜索行保持轻量，点击播放或版本选择时再按需调用 `fetchItem` 获取完整 `mediaVersions`。

#### 优缺点评估
- **优点**：相关性排序清晰且不依赖外部引擎；单服务器超时严格隔离；搜索与详情/播放版本解耦无 N+1；支持客户端主动取消。
- **局限**：作为客户端应用，无服务端持久化稳定 `VirtualItemID`，也无服务端 Grace Period + 后台补全与多用户权限缓存体系。

---

### 2.4 dlushu/MediaBridge（Node.js Emby 兼容聚合网桥）

#### 核查的关键源码文件
- `server/modules/agg/match.js`（561 行）与 `docs/adr/0082-title-normalization-nfkc.md`（115 行）：Unicode **NFKC 优先归一化**（统一全角数字/冒号/罗马数字与空白）、保留日文假名与韩文字符的字母数字提取、剥离分辨率/编码/更新话术噪声，同时**严禁剥离区分不同作品的限定词（如 `特别篇`、`剧场版`、`电影版`）**；输出可解释的 `score` 与 `matchReason`。
- `server/modules/agg/source-bridge.js`（250 行）：并发搜索 + `searchInFlight` 在途请求合并（等效 Singleflight），避免重复打击慢源。
- `server/modules/agg/cache.js`（112 行）与 `docs/adr/0032-cache-two-levels.md`（60 行）：将所有影响结果的参数纳入 Cache Key（改配置即自然失效），并按源记录聚合耗时统计，严禁缓存带时效的临时直链。
- `server/modules/emby/service.js`（L1874–L2141）：`/Users/{uid}/Items?SearchTerm=...` 按客户端分页窗口动态计算上游拉取页数（避免 `Items.Count < Limit` 被客户端误判为最后一页），并如实返回本地掌握的 `TotalRecordCount`。
- `docs/adr/0003-local-title-scoring.md`、`0004-no-same-site-dedup.md`、`0005-continuation-fetch.md`、`0041-any-provider-id-multi-value.md`：纯本地评分不依赖外部 TMDB 反查、同站不丢多清晰度副本、`AnyProviderIdEquals` 多值 OR 语义。

#### 优缺点评估
- **优点**：NFKC 归一化对中日英混排脏标题鲁棒性极高；在途请求合并、参数入 Key 与可解释匹配依据非常适合诊断面板。
- **局限**：其核心定位是无媒体库的影视站点插件网桥，默认缺乏真实 Emby `ProviderIds` 主键体系，因此过度依赖模糊 LCS 标题打分（0.85 阈值可能把短片名近名作品误归为同一部）——Relay 的上游是真实 Emby 服务器，**绝不能照搬低阈值模糊合并**，必须坚持 `ProviderIds > 精确标准化标题+年份` 的保守身份原则。

---

## 3. 现有 Relay 搜索架构实测核查（修改前现状）

基于对当前代码（`internal/federation/`、`internal/metadata/`、`internal/matcher/`、`internal/storage/`、`internal/library/`、`internal/emby/`）及线上数据库（`./data/relay.db`，7 个启用上游、98 个上游库、88 个已映射库、5 个虚拟库）的完整检查，逐项核实以下问题是否真实存在：

| 检查项 | 现状判定 | 代码与实测证据 |
|---|---|---|
| 串行搜索多个上游 | **不存在** | `fanoutTargets` / `fanoutUpstreams` 已采用 Goroutine 并发（信号量上限 8） |
| **必须等待所有上游返回** | **真实存在（严重）** | `internal/federation/virtual_libraries.go:581` 调用 `wg.Wait()`，必须等全部目标返回或各自超时（最高 15–30s）才响应，无 Grace Period 与后台补全 |
| 单个上游超时导致整个搜索失败 | **不存在（部分容错已有）** | `queryTargetsLive` / `mergeFanoutQueryResults` 已忽略部分失败，仅当全部失败时报错；但单上游慢响应会**严重拖慢整体延迟** |
| **上游请求次数爆炸** | **真实存在（极严重）** | 线上 7 个上游各有 1–2 个未映射库（如短剧/播放列表/演唱会），导致 `collapseAuthorizedTargets`（`virtual_libraries.go:244`）**全部折叠失败**；且 `GetItems` 根本未调用折叠函数！单次全局搜索会发出高达 **88 次上游 HTTP 请求**（单服务器 7–16 次/词），既慢又增加封号风险 |
| **相同影视作品重复展示** | **部分存在** | `GetSearchHints` 直接调用上游 `/Search/Hints`（缺少 `ProviderIds` 与 `OriginalTitle`），导致跨服中英文片名或无年份条目无法去重；`matcher.NormalizeTitle` 未做 NFKC、简繁归一、年份/画质标签清洗 |
| **搜索结果排序不合理** | **真实存在** | `GetSearchHints` 传入 `sortFn = nil`（按上游返回顺序拼接）；`GetItems?SearchTerm=...` 在未传 `SortBy` 时走默认空排序而非相关性排序，精确匹配可能被淹没 |
| 虚拟媒体 ID 不稳定 | **基本不存在（已有持久化，可加固）** | SQLite `virtual_items` + `item_mappings` 已持久化 `VirtualItemID`；但需要加固外部 ID 后补充实逻辑，并确保聚合前按确定性上游顺序归并 |
| **搜索依赖全量媒体库同步 / 后台自动扫库** | **真实存在（高风险）** | `canServeFromLocalIndex` 仅当全部目标 `status='completed'` 时生效；更重要的是 `internal/server/server.go:229` 无条件启动 `StartPeriodicSync`，每 15 分钟扫库一次，且 `library/service.go:534` 会把非 `completed` 状态静默降级为**全量扫描**，直接触发防封号风险 |
| **每次搜索重复请求所有上游** | **部分存在** | 虽有 `internal/cache`（15s–30s TTL + Singleflight），但缓存按“单上游+单库”拆分且无统一聚合结果缓存、无失败冷却与 429 指数退避，离线或限流上游每次搜索仍被重复请求 |
| 同一作品无法合并多个片源 | **基本已具备（需与搜索打通）** | `GetItem` 与 `ResolvePlayback` 已支持多上游 `MediaSources` 按需探测与聚合（无搜索阶段 N+1）；需保证实时搜索写入的多上游 `item_mappings` 无缝对接该链路 |
| 搜索结果分页不准确 | **部分存在** | `queryTargetsLive` 用 `rawTotalSum - dupCount` 估算跨服截断总数，可能偏高或与实际可翻页集合不完全一致；且 `buildFanoutPageQuery` 未针对搜索窗口动态调优 |
| 搜索结果与实际播放源不一致 | **低风险（需持续回归验证）** | 均通过持久化 `VirtualItemID -> item_mappings` 关联；若因未去重产生重复 ID，用户点击某条可能只看到单一上游片源 |

---

## 4. 方案取舍：值得借鉴 vs 不适合 Relay

### 值得借鉴并独立实现的机制
1. **每上游单次并发搜索 + 有界信号量**（综合 Emby-In-One / Plezy / MediaBridge）：当用户在某上游无显式 `allowed_libraries`、无 `ignored` 冲突库及隐藏虚拟库排除时，将全局搜索折叠为 **每上游 1 次 `/Users/{uid}/Items?SearchTerm=...&Recursive=true&Fields=ProviderIds,OriginalTitle,...`**（请求数从 88 降至 7，降幅 92%），同时让 `/Search/Hints` 也获得 `ProviderIds` 与 `OriginalTitle` 用于高质量跨服去重。
2. **修正后的 Grace Period + 有界后台补全**（改进自 Emby-In-One）：**仅在收到首个非空结果后**才启动 Grace Period（默认 1000ms）；到期立即返回已聚合结果，剩余慢上游在带全局截止时间（`total_timeout_ms`）与有界并发槽位的后台协程中继续完成，落库稳定 `VirtualItemID` 并原子更新用户权限隔离的搜索缓存快照。
3. **NFKC + 简繁折合 + 保守 Canonical Identity**（综合 MediaBridge ADR-0082 与 Relay 现有 `internal/matcher`）：先 NFKC、简繁折合、去除清晰度/封装噪声（`4K`/`REMUX`/`HDR`/`DV`/`1080P` 等）及附带年份，严格保留版本区分词（`导演剪辑版`/`剧场版`/`特别篇`/`加长版`等）；匹配优先级严格为 `无冲突外部 ID (TMDB > IMDb > TVDB) > 标准化原始标题+年份+类型 > 标准化本地标题+年份+类型`，且显式外部 ID 冲突一票否决（杜绝 `Dune 1984` 与 `Dune 2021` 误合并）；完善电视剧 `Series -> Season -> Episode` 及特别篇（Season 0）/ 多集打包（`IndexNumberEnd`）保护。
4. **纯本地分层相关性排序**（借鉴 Plezy `search_relevance.dart`）：先去重合并，再按 `精确标题 > 精确原标题 > 前缀 > 子串 > 全词 > 部分词` 统一排序，绝不因片源多就将无关条目排在精确匹配前；支持客户端显式 `SortBy`/`SortOrder` 覆盖。
5. **用户权限隔离的短期聚合缓存 + Singleflight + 上游健康冷却/429 退避**（借鉴 MediaBridge ADR-0032 & `source-bridge.js`）：缓存 Key 包含用户 ID、授权与映射代际指纹、归一化查询词、类型、虚拟库范围、排序与分页参数，账号/权限/映射变更即刻失效；尊重上游 `429 Retry-After`，绝不通过切换身份/设备/IP 绕过限流。
6. **默认关闭全量自动扫库（`full_library_scan: false`）**（借鉴 Cinetry 不扫库原则）：停用默认后台周期全库扫描，仅保留按需搜索与现有轻量映射持久化。

### 不适合 Relay（明确不采纳）的机制
- **Emby-In-One 的全局 `latestCaptured` 客户端身份共享**：违反 Relay 严格的按 `(user, device, upstream_account)` 隔离原则。
- **Emby-In-One 对首个空结果启动 Grace Period**：会导致空快源过早截断有结果的慢源。
- **MediaBridge 的低阈值（0.85）LCS 模糊合并与不设作品身份硬拒**：Relay 面向真实 Emby 媒体库，宁可低置信度保持独立，也绝不把近似片名误合并破坏收藏与观看进度。
- **引入外部搜索引擎 / Redis / 强制全库预同步**：违背 Relay 单二进制 + SQLite + 防封号轻量化架构原则。

---

## 5. 最小必要重构范围与协议限制说明

### 增量重构边界
- **保留并复用**：现有 `internal/storage`（SQLite `virtual_items` / `item_mappings` / `media_sources`）、`internal/transport`（Direct Redirect / CDN Redirect / Proxy Pass）、`internal/proxy`、`internal/quota`、`internal/device`、`internal/auth`、`internal/federation` 的 `GetItem` / `GetSeasons` / `GetEpisodes` / `ResolvePlayback` 链路。
- **新增 / 增强**：
  1. `internal/config`：新增 `SearchConfig`（含 `full_library_scan: false` 默认值）。
  2. `internal/library` & `internal/server`：尊重 `full_library_scan: false`，停止默认后台周期扫库并禁止非 `completed` 状态静默降级全量扫描。
  3. `internal/matcher`：增强 NFKC、简繁折合、噪声标签/内嵌年份清洗、版本词保护、多集打包（`IndexNumberEnd`）与可解释匹配依据（`Reason`）。
  4. `internal/search`（新包）：实现 `Coordinator`、上游健康冷却与 `429 Retry-After` 退避、Singleflight、Grace Period + 有界后台补全、Canonical Deduplication、相关性排序与分页、用户权限隔离短期 LRU+TTL 缓存、以及实时诊断结构。
  5. `internal/federation`：将 `GetItems`（携带 `SearchTerm` 时）与 `GetSearchHints` 接入 `search.Coordinator`，并在账号/权限/虚拟库映射变更时失效搜索缓存。
  6. `internal/api` & `web/`：在现有设置页新增聚合搜索参数配置与轻量级真实后端“搜索诊断”工具。

### Emby 协议固有局限（如实说明）
1. **一次性 HTTP 响应限制**：标准 Emby 客户端（官方 App、Infuse、SenPlayer 等）不支持通过 SSE/WebSocket 向已返回的搜索响应追加条目。因此 Grace Period 到期后迟到的慢上游结果将由后台补全写入持久化 ID 映射与短期用户缓存，惠及下一次同词搜索、客户端刷新、详情查看及多片源播放解析。
2. **有界拉取下的全局总数限制**：在不全量扫库的前提下，单次跨服实时搜索各上游仅拉取当前窗口所需条数（初始 `max_results_per_upstream`，翻页时自动随 `StartIndex + Limit` 受控扩展），无法得知上游内部未拉取的精确全局去重总数。Relay 将基于实际合并去重集诚实计算 `TotalRecordCount`（不将部分未补全结果或单页结果伪装成跨服全库总数），并在诊断接口中明确标出 `complete` / `background_pending` / `truncated` 状态。
