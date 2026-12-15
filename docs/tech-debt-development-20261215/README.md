# KKAI_AUTH 两批优化开发规格

2026 年 12 月 15 日 · 已在本地实现

六项工作来自 [两批优化实施方案](../tech-debt-optimization-plan-20261215.md)。实施方案记录问题与审查证据。以下开发规格规定改动入口、接口契约、回归场景和完成条件。开发前以当前工作区为准核对路径和测试，保留已有未提交改动。

## 实施与交接

| 顺序 | 交付项 | 实施角色 | 复核重点 | 开发规格 |
| --- | --- | --- | --- | --- |
| 1 | SQLite 写入前验证已有密钥标记 | Go 后端 | 错误密钥触发无写入拒绝，新库与无标记旧库用例 | [Go 后端](backend.md) |
| 2 | 优化账号检测摘要资格查询 | Go 后端 | 两种目标参数下结果一致，调用方行为和单条 SQL 测量 | [Go 后端](backend.md) |
| 3 | 校验生图供应列表的第一页 | 测试与发布 | 正总数空页被拒绝，合法空页通过，检查输出保持脱敏 | [测试与发布](release.md) |
| 4 | 账号表异常刷新保留有效快照 | 前端 | 区分坏响应与真实空库，验证失败不会发布成功事件 | [前端](frontend.md) |
| 5 | 详情主体独立于费用请求显示 | 前端 | 费用迟到时只更新卡片，验证焦点、凭据及请求归属 | [前端](frontend.md) |
| 6 | 清理已废弃的 Go、HTML 与 JS 入口 | 测试与发布、前端、Go 后端 | 现役 HTML、静态路由和发布清单一致，原 JSON 路由仍可用 | [测试与发布](release.md) |

第 1、2 项共享存储包，按各自改动边界验证。第 4、5 项共用账号表脚本和交互夹具，先稳定刷新契约，再调整详情异步渲染。第 3、6 项会碰到同一个发布脚本与测试文件，先验证分页断言，再更新静态清单。第 6 项先核查调用，仍有活动依赖的文件可独立留待处理。

## 代码审查与验收

| 复核角色 | 通过条件 |
| --- | --- |
| Go 后端 | 在临时库中证明用错密钥时索引、待回填行及持久化日志模式保持原值。正确密钥成功启动。对查询逐账号比较原资格、排除原因和冷却摘要。 |
| 前端 | 用真实成功响应形态覆盖首次失败、已有快照失败、真实空列表和恢复。延迟费用响应时，主体可用，费用回写后仍是同一个详情实例。 |
| 测试与发布 | 合法正例和此前会放行的反例都经过正式检查函数。静态资产测试覆盖真实页面、注册路由和哈希清单，保留历史版本证据。 |

每项交付记录变更文件、刻意保留的兼容行为、执行的定向命令及结果。性能记录区分单条 SQL 和完整账号表接口。用本地临时库、合成数据和模拟 HTTP 构造回归。验证范围按项目已有规则选择，未执行的场景记为验证缺口。

## 本地实施记录

上面的开发规格保留实施前的代码位置和验收条件。退役文件的引用用于说明审查时的基线。

| 项 | 实施结果 | 定向验证 |
| --- | --- | --- |
| 1 | 在 WAL 设置和迁移前校验已有标记。无标记的旧库仍可用原密钥初始化，此时启动前无法凭标记校验密钥。 | 错误密钥未触发索引重建、记录回填或日志模式切换。新库、无标记旧库及标记损坏用例通过。 |
| 2 | 将资格筛选改为绑定账号集合查询，保留目标过滤、排除原因和冷却规则。 | 指定目标和空目标的资格结果一致，摘要及三个直接调用路径的回归通过。 |
| 3 | 校验供应列表首页的元数据、行数和字段。 | 合法空页和合法单行通过。在正式检查入口复现并拒绝 `total=1` 且 `rows=[]`，错误输出不含合成账号字段。 |
| 4 | 按 Go 响应契约接收快照。失败时保留最近有效内容并锁定依赖新鲜数据的操作。 | 覆盖首次失败、坏响应、真空列表、会话过期和删除后刷新失败。 |
| 5 | 主详情独立完成加载。费用回包只重绘费用卡片，并沿用绑定缓存。 | Node 用例覆盖绑定变化、读取超时和同账号重开。真实 Chrome 用合成数据确认费用回包后焦点、凭据节点及已显示的值均保留。 |
| 6 | 删除废弃 Go 入口、HTML、旧 JS 及其静态路由和专用用例。保留 `/api/free-accounts` JSON 路由和历史发布清单。 | 当前仓库和本地运行手册未发现现役调用。临时 Go 实例的首页与五个脚本哈希匹配，匿名静态请求为 401，登录后旧 JS 为 404，两个 JSON 路由为 200。 |

性能复核使用 Go SQLite 驱动（SQLite 3.51.2）和 5,000 条合成账号，每账号一条绑定，两个目标各占一半。每 13 条设为失败，每 11 条设远端 ID 为 NULL。两种目标参数下，SQLite 都改用 `LIST SUBQUERY` 和布隆过滤器执行资格筛选。两条 SQL 均读取全部结果，五次测量中位数在指定目标时由 **2.670 秒降至 6.495 毫秒**，空目标时由 **1.886 秒降至 7.329 毫秒**。完整的 `GET /api/history` 耗时尚未测量。

### 定向命令与结果

以下项目检查通过。Go 命令在 `GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off` 下运行。

```sh
go test ./internal/store -run '^(TestWrongKeyCannotOpenExistingDatabase|TestWrongKeyLeavesDatabaseUnchanged|TestOpenWithMissingEncryptionMarker|TestOpenRejectsUnreadableEncryptionMarker|TestCredentialsAreEncryptedAndRoundTrip|TestMigrateDoesNotBackfillUnknownPaidPolicy|TestRecoverInterrupted)$' -count=1 -timeout=30s
go test ./internal/store -run '^(TestAccountCheckSummaryEligibility|TestAccountCheckRetryAfterSharedCooldown|TestAccountCheckRetryAfterAcrossDestinations)$' -count=1 -timeout=30s
go test ./cmd/server -run '^(TestAccountCheckHistorySafeDTO|TestSub2MonitorReusesFresh401AndHonorsFailureCooldown|TestSub2TempUnschedulableMonitorProbeChanges)$' -count=1 -timeout=45s
go test ./cmd/server -run '^(TestFreeAccountAPIReadOnly|TestAdminLoginAndSessionBoundary)$' -count=1 -timeout=30s
node --check cmd/server/client.js
node --test cmd/server/client.test.cjs
node --test cmd/server/free-image-supply.test.cjs
python3 -B scripts/auth-free-release-check_test.py
python3 -B scripts/auth-free-release-check.py --print-asset-manifest
git diff --check
```

`node --test cmd/server/client.test.cjs cmd/server/account-checks.test.cjs` 的账号检测面板用例通过。客户端用例发现分页测试夹具的错误，修正后用上面的独立命令复验通过。

临时检查均通过。Go SQL 对比通过 `go test -overlay "$probe_overlay" ./internal/store -run '^TestAccountSummaryEligibilityTimingProbe$' -v -count=1 -timeout=90s` 完成。实际路由通过 `python3 -B /tmp/kkai-auth-20261215-routing-smoke.py` 验证。真实浏览器通过 `node -` 读取内联 Playwright 脚本，运行本机 Chrome 和合成 HTTP 夹具。

验证使用本地临时实例和合成数据。全量套件未运行，仓库和本地运行手册之外的旧静态 URL 消费者未核实。
