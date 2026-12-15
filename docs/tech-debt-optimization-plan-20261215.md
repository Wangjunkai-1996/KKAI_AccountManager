# KKAI_AUTH 两批技术债优化实施方案

2026 年 12 月 15 日 · 已在本地实现

审查以本地 `main` 的 `43a570b` 和当时的未提交改动为基线。下文的代码现状、耗时和复现结果记录实施前的本地离线检查。

各角色的改动边界、回归矩阵和实测结果见 [两批优化开发规格与验收记录](tech-debt-development-20261215/README.md)。

## 实施顺序

| 批次 | 工作项 | 主要收益 | 预计改动范围 |
| --- | --- | --- | --- |
| 第一批 | 1. 先验证已有数据库密钥 | 用错密钥时保护还原库和旧库 | SQLite 启动与迁移顺序，L3 |
| 第一批 | 2. 优化账号检测摘要查询 | 降低账号表刷新中的重复查询开销 | 共用存储查询及直接调用方，L2 |
| 第一批 | 3. 补齐供应列表发布检查 | 发布检查能发现总数与首页行数不符 | Python 检查脚本和模拟用例，L3 |
| 第二批 | 4. 账号表刷新失败时保留快照 | 避免选中项、详情和缓存随坏响应清空 | 账号表脚本及其交互夹具 |
| 第二批 | 5. 详情优先显示，费用独立加载 | 主详情显示速度由详情请求决定 | 详情渲染、费用卡片和交互用例 |
| 第二批 | 6. 清理废弃 Go 入口、HTML 和 JS | 减少遗留入口及发布维护成本 | 孤立文件清理，旧 JS 路由与发布清单联动 |

第一批按 1、2、3 分开审查和验证，便于区分数据库启动、查询和发布检查的影响。第二批按 4、5、6 推进。第 4、5 项共用 `client.js` 和交互测试，按顺序落地。第 6 项涉及现有静态资源路由和发布清单，放到单独的改动中处理。开始每项前先核对相关文件的已有差异，特别是供应列表检查脚本和前端文件。

## 第一批

### 1. 在写库前校验已有密钥

`Store.Open` 先设置 WAL 并执行迁移，随后才调用 `verifyKey`。迁移会建表、建索引，也有业务行回填。临时库探针移掉一个待补建的索引，再用错误密钥打开库。程序返回密钥不匹配，但索引已经重建。现有测试只断言返回错误。 [启动顺序](../internal/store/store.go#L196) · [旧数据回填](../internal/store/store.go#L510) · [现有密钥测试](../internal/store/store_test.go#L232)

#### 实施

1. 在 `PRAGMA journal_mode = WAL`、迁移和任务恢复之前，以只读查询判断 `store_meta` 是否存在。存在时读取 `encryption_check`，沿用已有标记格式和解密验证。
2. 标记已存在且密钥不匹配、密文损坏或查询失败时关闭数据库并返回对应错误。只有确认表或标记缺失时，才进入兼容分支。
3. 新库和无标记旧库沿用现有初始化时机创建标记。无标记旧库缺少用于先验验证的校验标记，兼容场景使用其原密钥验收。标记读取与创建分开，确保前置路径只读。 [现有标记逻辑](../internal/store/store.go#L520)

#### 验收

- 用有校验标记的临时库准备待补建索引和待回填记录。错误密钥必须被拒绝，索引仍缺失，记录字段与原持久化日志模式保持原值。随后用正确密钥打开，索引与回填正常完成。
- 正确密钥能打开已有库，凭据加密存取可往返。新库能初始化标记。旧库分别覆盖缺少 `store_meta` 与存在表但缺少标记的情况。
- 已有标记损坏或读取失败应报错，避免被误判为缺失标记。

以下命令在补充具名回归后执行。测试全部使用临时库。

```sh
go test ./internal/store -run '^(TestWrongKeyCannotOpenExistingDatabase|TestWrongKeyLeavesDatabaseUnchanged|TestOpenWithMissingEncryptionMarker|TestCredentialsAreEncryptedAndRoundTrip)$' -count=1 -timeout=30s
```

`TestWrongKeyLeavesDatabaseUnchanged` 和 `TestOpenWithMissingEncryptionMarker` 为拟新增用例。

### 2. 优化账号检测摘要的资格查询

账号表刷新会调用 `ListAccountCheckSummaries`，其中第一条查询用相关 `EXISTS` 为每个账号查找匹配绑定。使用项目 Go SQLite 驱动和 5,000 条合成记录，比较原语句与候选语句。配置目标时单次观测从约 **2.17 秒降到 6.7 毫秒**，空目标时从约 **1.57 秒降到 9.8 毫秒**，两种配置下各 5,000 行结果均一致。这是单条语句和结果读取的耗时，完整接口耗时待测。 [查询](../internal/store/account_checks.go#L772) · [账号表调用点](../cmd/server/history.go#L122)

#### 实施

把这条查询的相关子查询改为集合匹配 `a.id IN (SELECT i.account_id …)`。保留已导入状态、有效远端 ID、可选目标过滤和账号终态及策略条件。绑定表的 `account_id` 为非空列。维持现有 DTO 和后续摘要查询。这个改写可在现有 schema 上完成。 [约束](../internal/store/store.go#L417)

#### 验收

- 合成数据覆盖无绑定、仅其他目标有绑定、同一账号在两个目标均有绑定、导入失败、远端 ID 为零或空、账号终态、`free_local`、以及登录中的状态。
- 分别比较有目标和空目标下的逐账号摘要，检查资格、排除原因和现有冷却状态。账号表的安全 DTO 回归继续通过。
- 用项目驱动在同一份较大合成数据上重复比较原查询和候选查询，记录样本量、目标参数和单条 SQL 中位数。若要对整个账号表刷新作性能声明，单独测端到端耗时。

`TestAccountCheckSummaryEligibility` 为拟新增用例。以下定向检查覆盖共享存储逻辑和账号表接口。后台巡检及临时清理队列也使用此摘要，以相同的资格和冷却断言覆盖查询结果。

```sh
go test ./internal/store -run '^(TestAccountCheckSummaryEligibility|TestAccountCheckRetryAfterSharedCooldown|TestAccountCheckRetryAfterAcrossDestinations)$' -count=1 -timeout=30s
go test ./cmd/server -run '^TestAccountCheckHistorySafeDTO$' -count=1 -timeout=30s
```

### 3. 发布检查验证生图供应列表首页

发布检查请求 `/api/image-supply/accounts?view=bindings&page_size=1`，验证了汇总指标，但只检查分页字段是否存在。通过用例中的 `total=1` 和 `rows=[]` 已经证明矛盾响应会被放行。存储层用同一个只读事务生成总数和该页数据。 [发布检查](../scripts/auth-free-release-check.py#L184) · [模拟响应](../scripts/auth-free-release-check_test.py#L80) · [分页实现](../internal/store/image_supply.go#L1207)

#### 实施

1. 验证 `page` 和 `page_size` 都是严格整数且均为 1，`total` 为非负整数，`rows` 为数组且长度等于 `min(total, page_size)`。按服务端输出检查 `as_of` 时间戳。
2. 按 `ImageSupplyRow` 校验五个字段 `account_id`、`email`、`source_version`、`image_supply`、`image_actions`。账号 ID 为正整数，邮箱为字符串或 `null`，来源版本为非负整数。按 DTO 的可空结构校验 `image_supply`，复用现有 `validate_image` 校验嵌套元数据和动作列表。
3. 检查错误只包含检查项和失败原因。通过输出继续使用汇总统计，避免在发布记录里暴露邮箱、账号行或响应正文。 [列表 DTO](../internal/store/image_supply.go#L817) · [现有嵌套校验](../scripts/auth-free-release-check.py#L61)

#### 验收

合法空库、合法非空首页通过。总数为正但首页为空、行数过多、错误页码、布尔或负数总数、无效行结构和额外字段都失败。测试数据使用独立的模拟 DTO，保留「通过输出无个人信息」的断言。

```sh
python3 -B scripts/auth-free-release-check_test.py
```

## 第二批

### 4. 账号表收到异常响应时保留上次快照

`loadHistorySnapshot` 把 JSON 解析失败转换为普通对象，再把缺少有效列表的响应当作空数组。HTTP 200 时，这会先覆盖缓存，再清理已选项和详情。Go 接口成功响应为 `{success: true, data: [...]}`，空库也返回数组。 [前端刷新](../cmd/server/client.js#L803) · [Go 响应](../cmd/server/history.go#L156) · [空列表初始化](../internal/store/store.go#L1247)

#### 实施

处理 HTTP 状态并校验 JSON 和成功响应结构，之后才更新列表及相关状态。把交互测试夹具和本地视觉夹具改为服务端成功契约。如果确认仍有需支持的旧响应格式，按实际调用方明确列出，并给每种格式补测试。失败时向用户显示读取错误，保留最后一次有效快照与选择。有效响应继续发出 `auth-history-changed`，供账号检测面板更新。 [交互夹具](../cmd/server/client.test.cjs#L151) · [视觉夹具](../cmd/server/history-ui-fixture.cjs#L25) · [事件消费者](../cmd/server/account-checks.js#L613)

#### 验收

预置列表、跨页选中项、筛选条件、打开的详情和已有费用缓存。分别模拟非 JSON、`success:false`、缺少 `data`、`data` 非数组及 HTTP 失败。页面保留旧快照，显示失败状态，异常分支不发成功事件。下一次合法刷新能恢复，`success:true, data:[]` 正常显示空态并按现有规则清理过期状态。

```sh
node --test cmd/server/client.test.cjs
```

### 5. 账号详情先显示，费用卡片独立加载

详情请求和费用请求可以并发，但主详情在渲染前等待费用。费用请求配置了 12 秒超时。现有测试还要求费用未完成时显示整窗加载提示。主详情渲染会清理凭据显示并重写详情 DOM，所以费用回包只宜更新自己的卡片。 [详情加载](../cmd/server/client.js#L3132) · [费用请求](../cmd/server/client.js#L1980) · [详情渲染](../cmd/server/client.js#L3307) · [原回归用例](../cmd/server/client.test.cjs#L934)

#### 实施

两个读取继续并发。详情成功后立即显示主体并结束详情请求的计时，费用卡片先显示已缓存值或加载状态。费用完成后仅替换费用区域，复用现有缓存、新鲜度和失败回退逻辑。主详情的成功与失败分支，以及费用回写，都验证当前弹窗账号与请求控制器。费用回写沿用绑定版本判断，避免绑定变动后显示过时数据。

#### 验收

- 延迟费用响应时，主详情和历史记录先显示。费用成功后只更新费用卡片，金额、时间和用量正常。费用失败时显示待核对或上次数据，保留明确的已知零值。
- 费用回写时当前焦点、凭据区节点和凭据的显示状态保持原样。关闭详情时原有凭据清理和焦点恢复仍有效。
- 切换账号、关闭后重开同一账号、旧详情请求晚失败时，旧响应不能覆盖当前详情。详情接口失败或超时仍显示明确错误。

```sh
node --test cmd/server/client.test.cjs
```

### 6. 分步清理约 2,100 行废弃入口

`main_fixed.go` 有 `go:build ignore`，约 1,020 行。旧 `batch.html` 约 726 行，两者的仓库内路径引用出现在历史发布证据里。当前页面不加载约 378 行的 `free-accounts.js`，但 Go 仍嵌入并提供该资源，发布检查仍校验哈希，专用测试还在执行这套旧前端。 [旧 Go 入口](../cmd/server/main_fixed.go#L1) · [旧页面](../cmd/server/batch.html#L6) · [当前页面脚本](../cmd/server/index.html#L2749) · [旧资源路由](../cmd/server/main.go#L245) · [哈希清单](../scripts/auth-free-release-check.py#L14)

#### 实施

1. 按文件名和路由核对当前运行脚本、部署入口、工具调用和已知外部消费者。确认无活动依赖后，先移除旧 Go 和 HTML 文件。历史 `SOURCE.json` 与旧版发布证据按原版本保留。
2. 确认旧 JS 无活动消费者后，在同一个改动里移除文件、Go 嵌入、静态 JS 路由、仅针对旧脚本的测试与当前发布哈希条目。保留仍在用的 `/api/free-accounts` JSON 路由和当前前端。若查到活动消费者，记录具体入口并先处理其迁移。 [JSON 路由](../cmd/server/main.go#L250) · [旧脚本专用测试](../cmd/server/free-accounts.test.cjs)
3. 用真实 HTML 的脚本引用对照当前静态资源路由、嵌入和发布清单。回滚或验证旧发布时，使用那个版本的资产及与之匹配的清单。

#### 验收

实际 HTML 加载的脚本均可获得并通过哈希检查。已认证的旧 JS 请求返回 404，当前 JSON 路由继续返回原有契约。当前页面能显示结果和空态。旧路径若仍被搜到，引用都可以解释为历史证据或明确保留的兼容入口。 [路径兜底行为](../cmd/server/main.go#L682)

```sh
node --test cmd/server/free-image-supply.test.cjs
python3 -B scripts/auth-free-release-check_test.py FreeReleaseCheckTests.test_static_manifest_matches_registered_scripts
```

旧 JS 路由删除时，用本地测试进程验证已认证请求的 404 及当前 JSON 路由。若新增具名 Go 路由回归 `TestRetiredFreeAccountsScriptRoute`，用下列命令验证。

```sh
go test ./cmd/server -run '^TestRetiredFreeAccountsScriptRoute$' -count=1 -timeout=30s
```

## 验收记录

- 每项实施后记录实际改动、定向命令和结果。测试用本地临时库、合成数据和模拟 HTTP。
- 第一批完成以错误密钥无迁移写入、摘要结果等价、矛盾首页被发布检查拒绝为准。
- 第二批完成以坏响应保留快照、主详情独立于费用显示、旧入口清理后当前路由与发布清单一致为准。
- 审查阶段复现了错误密钥先改库和矛盾首页被放行。修复后的本地回归及 SQL 测量见 [本地实施记录](tech-debt-development-20261215/README.md#本地实施记录)。
