# Go 与 SQLite 开发规格

2026 年 12 月 15 日 · 待实施

本规格细化两批方案的第 1、2 项。第 1 项调整数据库启动顺序，按 L3 验证。第 2 项修改共用存储查询，按 L2 验证。两项可以独立实现和复审。 [实施总方案](../tech-debt-optimization-plan-20261215.md)

## 1. 写库前校验已有密钥

### 接入点与启动顺序

Web 服务通过 `initLoginHistory` 调用 `store.Open`，成功后才保存全局存储实例。当前 `Open` 加载密钥并构造 AES-GCM，打开 SQLite，设置单连接和三个 PRAGMA，然后执行基础迁移、巡检表迁移、检测表迁移、恢复任务与交付迁移。普通路径随后收紧 SQLite 文件权限，再用 `verifyKey` 读取或创建标记。其余迁移与中断任务恢复在此之后。 [Web 启动](../../cmd/server/main.go#L177) · [存储接入](../../cmd/server/history.go#L38) · [数据库启动](../../internal/store/store.go#L168)

改动集中在 `internal/store/store.go`。沿用 `dbPath`、`file:`、`:memory:` 的现有 DSN 规则及单连接设置。创建 `Store` 所需的内存状态后，按下列顺序处理。 [路径和初始化](../../internal/store/store.go#L168)

1. 设置现有的连接级 `busy_timeout` 和 `foreign_keys`。从同一连接路径读 `sqlite_schema`，检查 `store_meta`。表存在时查询 `key='encryption_check'`。
2. 有标记时，用现有 AES-GCM 和原始标记明文 `openai-login-store-key-v1` 校验。读失败、损坏和密钥不匹配都要关闭数据库并返回。只有确认缺表或读取行时收到 `sql.ErrNoRows` 才进入初始化分支。
3. 通过检查后启用现有 WAL 设置，继续执行原有迁移和文件权限设置。对于缺少标记的库，在原 `verifyKey` 所处阶段创建标记，沿用已有密文格式和普通 `INSERT`。如果写入发生冲突，按错误处理。已有且有效的标记无需再次写入。
4. 后续迁移、历史状态收敛和中断任务恢复按原有顺序运行。由 `Open` 在错误路径关闭数据库。密钥校验错误保留现有可识别的错误语义，SQLite 读取错误附上操作上下文。

前置检查负责读状态和校验，初始化负责持久化标记。标记缺失的旧库沿用当前兼容路径，缺失标记时无法据此确认用户选择的密钥。旧库兼容用例使用原密钥，并检查原有加密数据仍可读取。错误密钥保护的验收范围是已有标记的库。 `loadKey` 沿用既有密钥文件加载、创建和权限处理。 [密钥文件](../../internal/store/store.go#L304) · [标记表](../../internal/store/store.go#L413) · [标记逻辑](../../internal/store/store.go#L520)

### 回归用例

| 用例 | 最小夹具与断言 |
| --- | --- |
| `TestWrongKeyLeavesDatabaseUnchanged`（新增） | 先用正确密钥创建临时库并关闭。准备缺失的 `sub2_imports_state_updated` 索引和满足原有回填条件的尝试记录，将持久化日志模式设为 `DELETE` 后关闭夹具连接。用错误密钥打开时返回密钥不匹配。用独立 SQLite 连接核对索引仍缺失、记录仍未回填、日志模式仍是 `DELETE`。再以正确密钥打开，验证原迁移确实补建索引并回填该记录，排除夹具未命中迁移条件。 |
| `TestOpenWithMissingEncryptionMarker`（新增） | 用子测试分别构造新库、缺少 `store_meta` 的旧库、表存在但缺少标记行的旧库。旧库夹具保留可用原密钥读取的加密记录。打开后确认原记录可读、标记建立成功，关闭后继续用原密钥重开。 |
| `TestOpenRejectsUnreadableEncryptionMarker`（新增） | 分别提供不可解密的标记和使标记查询失败的表结构。应返回校验或读取错误，缺失索引继续缺失。此项专门覆盖程序误把读取错误或坏密文当作标记缺失的回归。 |
| `TestWrongKeyCannotOpenExistingDatabase`、`TestCredentialsAreEncryptedAndRoundTrip`（现有） | 保留密钥拒绝、凭据往返、密文不含明文和密钥文件权限断言。 |

错误密钥夹具验证应用层的 DDL、DML 和持久化日志模式。SQLite 打开连接后出现锁、临时文件及库文件字节布局变化属于驱动层行为，验收以可查询数据库状态为准。此前的离线探针只直接复现了索引重建，行回填和日志模式由上述回归补齐。 [迁移索引](../../internal/store/store.go#L433) · [业务行回填](../../internal/store/store.go#L510) · [现有密钥测试](../../internal/store/store_test.go#L199)

```sh
go test ./internal/store -run '^(TestWrongKeyCannotOpenExistingDatabase|TestWrongKeyLeavesDatabaseUnchanged|TestOpenWithMissingEncryptionMarker|TestOpenRejectsUnreadableEncryptionMarker|TestCredentialsAreEncryptedAndRoundTrip|TestMigrateDoesNotBackfillUnknownPaidPolicy|TestRecoverInterrupted)$' -count=1 -timeout=30s
```

完成条件是错误密钥在首次数据库写入前失败，正确密钥正常完成迁移，三种初始化输入均能重开。审查时核对 WAL 命令和首个迁移调用都位于前置校验之后。

## 2. 优化账号检测摘要资格查询

### 查询契约

`ListAccountCheckSummaries` 在只读事务中生成按本地账号 ID 索引的映射。第一条 SQL 计算资格，后续查询补充最近任务、最近可见结果、所需人工操作和当前凭据对应的全局冷却。摘要被账号表及两个后台路径共用。改动定位到第一条 SQL 中的绑定资格判定，继续使用同一个事务和现有摘要类型。 [摘要实现](../../internal/store/account_checks.go#L772)

将相关的 `EXISTS` 改为查询合格账号集合，再以 `a.id IN (SELECT i.account_id …)` 判断成员。保留 `i.state='imported'`、`i.sub2_account_id>0` 和现有参数化目标过滤。空目标允许任一目标的合格绑定，指定目标只接受该目标的合格绑定。 `accounts.id` 是主键，`sub2_imports.account_id` 为非空列，多目标重复记录只影响集合内部，结果仍每账号一行。 [账号主键](../../internal/store/store.go#L346) · [绑定表约束](../../internal/store/store.go#L417)

- 本地策略 `free_local`、`official_unavailable` 和 `discarded` 继续排除。账号状态 `deleted`、`deactivated`、`deleted_or_deactivated` 和 `discarded` 继续排除。
- 合格绑定且账号正在登录时，`Eligible=false`，原因为 `login_in_progress`。无有效绑定，或因状态及策略被排除时，原因为 `not_imported`。
- 最近任务和结果继续按既有目标规则补充，含旧批次归属判断。冷却沿用当前凭据版本和既有跨目标规则。 [最近结果与冷却查询](../../internal/store/account_checks.go#L809)

### 直接调用方与回归

| 路径 | 需要覆盖的行为 | 现有用例 |
| --- | --- | --- |
| 账号表 `GET /api/history` | 响应仍提供同样的账号资格和脱敏摘要，原有失败提示与可用状态正常。 | `TestAccountCheckHistorySafeDTO`。 [请求处理](../../cmd/server/history.go#L112) |
| 后台巡检 | 最近任务仍作为排序依据，既有结果复用、冷却与已有检查判定持续生效。 | `TestSub2MonitorReusesFresh401AndHonorsFailureCooldown`。 [巡检调用](../../cmd/server/sub2_monitor.go#L278) |
| 临时清理队列 | 模拟检查失败后，原有目标、资格、冷却及任务占用限制继续生效。 | `TestSub2TempUnschedulableMonitorProbeChanges`。 [队列调用](../../cmd/server/sub2_temp_cleanup_queue.go#L293) |

新增表驱动 `TestAccountCheckSummaryEligibility`，使用临时 SQLite，直接断言完整摘要中的账号 ID、资格和原因。夹具覆盖有当前目标的有效绑定、仅别的目标有绑定、两个目标同时有绑定、无绑定、非 `imported`、远端 ID 为 0 和 NULL、登录中、有有效绑定但被政策或状态排除。指定目标、空目标分别验证，另加入带前后空白的目标以覆盖当前修剪行为。用例断言账号行数，防止重复行或丢失无绑定账号。现有两条冷却用例验证共用摘要的此项行为。 [冷却用例](../../internal/store/account_checks_retry_test.go#L9)

```sh
go test ./internal/store -run '^(TestAccountCheckSummaryEligibility|TestAccountCheckRetryAfterSharedCooldown|TestAccountCheckRetryAfterAcrossDestinations)$' -count=1 -timeout=30s
go test ./cmd/server -run '^(TestAccountCheckHistorySafeDTO|TestSub2MonitorReusesFresh401AndHonorsFailureCooldown|TestSub2TempUnschedulableMonitorProbeChanges)$' -count=1 -timeout=45s
```

### 性能复核

用项目 Go SQLite 驱动和同一临时库比较前后两条 SQL。基准使用 5,000 条合成账号及绑定，包含两个目标。分别以指定目标和空目标执行，先校验按账号 ID 对齐的结果一致，再重复运行并记录中位数。计时包含 SQL 执行与结果读完，记录数据量、绑定分布和查询计划。原审查的单次观测分别为约 2.17 秒到 6.7 毫秒，以及 1.57 秒到 9.8 毫秒。SQLite 驱动、数据分布、缓存都会影响数值，复核看相同条件下是否消除逐行绑定扫描。账号表整体耗时需要单独测量。

完成条件是两类目标参数的资格结果相同，三个调用路径的离线回归通过，并有一份同数据前后对比记录。若查询计划或实测仍显示重复扫描，先复核实际数据和部署用 SQLite 驱动的计划，再决定后续优化范围。
