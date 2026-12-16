# 本地实施记录

## 2026 年 12 月 16 日跨页时间误报

基线为 AUTH `4f0cc5d` 和图服 `de3f3a9`。图服工作树 `codex/image-snapshot-revision` 中的 `_current_receipt` 仅在有实际期限时返回 `quota_recheck_not_before`。不再用读取时间填充空值。AUTH 的版本检查和写入逻辑未改动。

| 合成用例 | 结果 |
| --- | --- |
| 26 行，末行无余额和复查计划，时钟推进一秒 | 修正前首页版本变化。修正后 JSON 与 SQLite 的两页均保持原内容和版本，未知余额仍受阻。设置具体期限后版本变化 |
| SQLite，1,154 行 47 页和 2,308 行 93 页，每页推进一秒，库内数据保持不变 | 两种规模各 3/3 轮通过。按顺序核对所有编号、游标、版本和明确的末页 |
| 两种规模均在读完第 44 页后，分别把倒数第二行余额从 3 改为 2，再删除末行 | 两次写入均使第 45 页实时版本变化。另一个本地只读事务按每批 25 条读完，仍看到余额 3 和末行。新查询读到余额 2 且末行已消失 |

跨页对照直接调用图服查询函数。固定视图使用临时 SQLite 的编号与余额列，未实现跨 HTTP 请求的固定快照。持续变更下的普通对账仍可能中断。原 S6 模拟测试主动改变真实计划字段，结论不受此次修正影响。未连接生产环境，未使用真实账号，未运行全量套件。

在 AUTH 目录下，原评估脚本先复现了时钟误报。下方命令中的[同名脚本](../../scripts/image-snapshot-assessment.py)已改为修复后的回归断言。脚本与 Go 定向检查均通过。

```sh
env PYTHONPATH=/Users/tokk/.codex/worktrees/image-snapshot-revision/chatgpt-web-image/src /Users/tokk/Documents/Codex/chatgpt-web-image/.venv/bin/python -B scripts/image-snapshot-assessment.py
env GOTOOLCHAIN=local GOPROXY=off go test ./cmd/server -run '^TestImageSupplySync(Summary|PaginationDiagnostics)$' -count=1 -timeout=60s
git diff --check -- docs/image-supply-repair-20261215/implementation-status.md
```

在图服工作树下，第一条命令修正前失败、修正后通过，第二条命令 4 项通过。两次测试均有 Starlette TestClient 依赖弃用警告。差异检查通过。

```sh
env PYTHONPATH=src /Users/tokk/Documents/Codex/chatgpt-web-image/.venv/bin/python -B -m pytest -q -p no:cacheprovider tests/test_http_managed.py::test_missing_recheck_deadline_does_not_change_list_revision
env PYTHONPATH=src /Users/tokk/Documents/Codex/chatgpt-web-image/.venv/bin/python -B -m pytest -q -p no:cacheprovider tests/test_http_managed.py::test_private_receipt_queries_use_read_only_snapshot tests/test_http_sqlite_readonly_api.py::test_factory_reads_sqlite_and_rejects_all_business_writes tests/test_http_quota_recheck.py::test_receipt_and_claim_share_an_active_legacy_alias tests/test_http_quota_recheck.py::test_verified_zero_with_elapsed_reset_uses_unknown_reset_backoff
git diff --check -- src/cgimg/http_managed.py tests/test_http_managed.py
```

## 2026 年 12 月 16 日独立账面统计

[统计范围和刷新规则](sync-status.md)适用于图服 SQLite 与 AUTH 的只读汇总。原逐条业务对账及 S6 单独验收。

- 图服的合成并发用例在读取事务里观察到 7 个账号、已记录余额 8，期间发生的删除与扣减在下一份报告中体现为 6 个账号、余额 4。两轮均有 4 个余额未知。1,154 和 2,308 条合成数据分别连续读取三轮，每次都核对末条变化，响应均小于 512 字节。以上数字不代表线上耗时或数据量。
- AUTH 的八个并发读取只发起一次远端查询。来源、目标、时间、重复字段及额度异常不能产生成功报告。模拟限流保留旧时间和数值。页面测试覆盖未知余额、零余额、统计刷新失败、超时、离开页面和迟到响应。初次页面测试因新增查询改变了模拟定时器顺序而失败，等待独立查询完成后复测通过。
- 在合成页面上核对 320、375、1280 像素宽度。账面统计显示时间，业务对账不完整时仍隐藏可派额度。没有使用真实账号、生产服务或全量套件。

AUTH 定向检查通过。

```sh
env GOTOOLCHAIN=local GOPROXY=off go test -race ./cmd/server -run '^TestImage(Statistics|SupplySnapshotSettings|SupplySyncPaginationDiagnostics)' -count=1 -timeout=60s
node --test cmd/server/free-image-supply.test.cjs
gofmt -l cmd/server/image_statistics.go cmd/server/image_statistics_test.go cmd/server/main.go
git diff --check
```

图服工作树 `codex/image-snapshot-revision` 定向检查共 6 项通过，存在 Starlette TestClient 依赖弃用警告。

```sh
env PYTHONPATH=src /Users/tokk/Documents/Codex/chatgpt-web-image/.venv/bin/python -B -m pytest -q -p no:cacheprovider tests/test_http_sqlite_statistics.py tests/test_http_sqlite_readonly_api.py::test_factory_reads_sqlite_and_rejects_all_business_writes tests/test_http_managed.py::test_private_receipt_queries_use_read_only_snapshot
env PYTHONPATH=src /Users/tokk/Documents/Codex/chatgpt-web-image/.venv/bin/python -B -m pytest -q -p no:cacheprovider tests/test_http_sqlite_statistics.py::test_statistics_large_ledger
git diff --check
```

## 2026 年 12 月 16 日同步状态修订

基线 `4f0cc5d`。[专项验收](verification.md)使用本地合成数据，未接触真实账号和生产环境。第一阶段已在本地实现。第二阶段补充了跨页防误解除保护，保留原普通同步规则和三分钟窗口。S6 尚未通过。

- S1–S2。按北京时间 10:28:19 起每 5 秒一次，共模拟 25 次快照不完整。开关、接入暂停、后台停写和上次完整同步分别展示。恰好 180 秒有效，超出 1 毫秒后撤下当前合计和可用标记。历史额度区分正数、零、未知与暂无记录。
- S3–S4。清单和设置并行读取，保存开关后复用刷新入口。设置先恢复时旧数据仍标为历史。清单先报告局部失效时先撤下对应行和旧合计，待同轮设置返回后采用服务端汇总。确认后、重试原提交和资料续办都重新检查有效性。隔离浏览器使用合成响应，在 320、375 和 1280 像素宽度检查清单、按钮、合计和颜色。
- S5。启动单列 `first_scan_pending`，普通扫描结束每轮一条脱敏摘要。1,154 行先完整扫描 47 页，随后两轮均在第 45 页发现版本变化，每轮已处理 44 页、1,100 行，完整同步时间保持不变。稳定后读完 47 页，提交成功才更新时间。另测错误游标、超时、冲突、本地变化、提交失败、取消与迟到响应。

### S6 防误解除保护与图服离线复核

[图服离线对照](../../scripts/image-snapshot-assessment.py)使用参考工作树 `de3f3a9` 的查询实现、临时 JSON 文件和独立 SQLite 库。26 条合成记录中仅末条处于 `quota_wait`，余额和下次检查时间均为空。固定时间时首页、末页摘要相同。只把时钟推进一秒，末条仅 `quota_recheck_not_before` 发生变化。首页 25 条内容相同，首页摘要随末条变化。两种存储结果一致。另在内存回执中改变后还原生效修订，原摘要随之恢复。

[AUTH 保护](../../cmd/server/image_recovery_snapshot.go)保留了原有分页与复读诊断，在提交恢复证据前按实际游标区分单页和跨页。当前协议下任何跨页结果都无法证明期间未发生关键变化。跨页成功读完时返回 `snapshot_unavailable`，已发现的换版、超时等保留原原因。页面显示「无法确认跨页期间关键数据未变，保留暂停」。不影响已有开关和普通同步成功时间。

| 合成场景 | 读取结果 | 本地完整性暂停 |
| --- | --- | --- |
| 25 条单页，稳定 | 逐条匹配 | 解除并写一条审计 |
| 26 条跨页，稳定 | 两种模型都读完并通过首页复读 | 均保留，无解除审计 |
| 内容摘要，七组反例 | 仍有四组内容相同而通过读取 | 误解除由 4/7 降至 0/7 |
| 模拟可靠版本，七组反例 | 七组均观察到换版 | 误解除 0/7 |
| 末页后出现终态，复读旧副本 | 读完旧副本 | 误解除由 1/1 降至 0/1 |
| 末页后出现终态，复读最新视图 | 拒绝换版 | 保留，无解除审计 |

服务级测试中，两页稳定清单正常推进普通同步时间。独立核查另读两页并复读首页，保留原暂停与冲突计数。短分页即使总计只有三条，也无法获得单页证明。1,154 和 2,308 条的持续展示变化组仍各中断三轮，模拟可靠版本组仍各读完三轮。当前保护无法让稳定跨页通过恢复正对照，也没有解决普通同步持续换版。未核实线上图服版本、具体中断原因或真实故障恢复。

### 本次定向复核

以下命令均通过。图服参考工作树的独立环境缺少依赖，使用同一项目主目录的已有 Python 环境，并指定参考源码路径。没有安装依赖、改动图服或运行全量套件。

```sh
env PYTHONPATH=/Users/tokk/.codex/worktrees/image-snapshot-revision/chatgpt-web-image/src /Users/tokk/Documents/Codex/chatgpt-web-image/.venv/bin/python -B scripts/image-snapshot-assessment.py
env GOTOOLCHAIN=local GOPROXY=off KKAI_RUN_S6_ASSESSMENT=1 go test ./cmd/server -run '^TestImageRecovery(Snapshot(Expired|Restart)?|S6(Evidence|Cost)Assessment)$|^TestImageSupply(Sync(PaginationDiagnostics|RoundOrdering)|SnapshotSettings)$' -count=1 -timeout=60s -v
env GOTOOLCHAIN=local GOPROXY=off go test ./cmd/server -run '^TestImageSupplySyncPaginationDiagnostics$' -count=1 -timeout=60s -v
node --test cmd/server/free-image-supply.test.cjs
gofmt -l cmd/server/image_recovery_snapshot.go cmd/server/image_recovery_snapshot_test.go cmd/server/image_recovery_s6_test.go
gofmt -l cmd/server/image_supply_sync_test.go
git diff --check
```

### S6 增加保护前的评估基线

以下为增加保护前的历史结果。该阶段仅测试 AUTH 客户端和临时数据库，远端变化由合成响应模拟。

[合成评估](../../cmd/server/image_recovery_s6_test.go)使用同一读取客户端，对比整份响应内容的摘要和测试给定的版本。后者假定数据源能区分关键变化和展示变化，且能识别存储历史的变化。下表均复读最新视图。误解除指发生了按 S6 应拒绝的事件，临时 SQLite 仍清除了完整性暂停并写入审计。

| 模型 | 1,154 行完成 | 2,308 行完成 | 反例接受整组证据 | 反例误解除 |
| --- | ---: | ---: | ---: | ---: |
| 内容摘要 | 0/3 | 0/3 | 4/7 | 4/7 |
| 模拟可靠版本 | 3/3 | 3/3 | 0/7 | 0/7 |

**持续变化。** 每次请求前切换所有行的下次检查时间，含末页后复读。内容摘要组每轮都在第 2 页报 `snapshot_changed`，未到末页。两种规模连续三轮失败的读取耗时分别合计 4.052 和 3.068 毫秒，不含轮间等待。模拟可靠版本组每轮分别读取 48 和 94 次，耗时 20.091～21.105 和 39.892～40.700 毫秒。逐条对照预期成员和字段，六轮均覆盖末页。此处只测独立核查读取，未测普通同步持续运行。

**关键变化。** 每例在独立临时库准备 26 条已暂停的合成记录，按顺序执行本地核查开始、跨页读取、核查提交，再读回暂停和审计。两组稳定对照均正常完成并各写一次审计。七个反例均收到末页，拒绝时丢弃整组数据。两种模型均拒绝了等量替换成员、末页可见终态、末页后复读前发生终态。关键修订改后还原、重启、切库和备份恢复若返回相同内容，内容摘要组发生四次误解除。模拟可靠版本组在首次读到变化时全部拒绝。重启、切库和恢复由事件标签模拟，未操作实际图服。

**单独验证复读来源。** 同为模拟可靠版本，第 26 条在末页返回后进入终态。复读旧副本仍接受 26 条并误解除 1 次，复读最新视图则拒绝，误解除 0 次。这对实验单列，不计入七例。旧副本的证据只到生成时。若版本保证成立，连续证据覆盖首次读取至最后一次有效复读，无法覆盖复读结束到本地提交之间的远端变化。

### S6 资源和兼容边界

每组单独运行一个 macOS 测试进程。读取耗时含首页复读。Go 堆增量取第二遍读取时各请求边界的 HeapAlloc 采样最大值减基线。最大常驻内存取 `/usr/bin/time -l` 的进程峰值，包含运行时、测试数据、编码、两遍读取与逐条校验。

| 行数 | 每行事件 | 页数 | 首遍字节 | 最大页字节 | 含复读字节 | 读取毫秒 | 堆增量字节 | 最大常驻字节 |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1,154 | 0 | 47 | 640,742 | 13,975 | 654,479 | 22.784 | 4,222,456 | 30,130,176 |
| 1,154 | 64 | 47 | 6,163,786 | 133,625 | 6,297,173 | 136.282 | 34,962,160 | 78,479,360 |
| 2,308 | 0 | 93 | 1,285,804 | 13,975 | 1,299,541 | 42.137 | 6,317,648 | 34,177,024 |
| 2,308 | 64 | 93 | 12,331,892 | 133,625 | 12,465,279 | 268.711 | 71,752,760 | 136,511,488 |

[本地提交](../../internal/store/image_recovery_check_test.go)单独测量普通扫描的 `CompleteImageSupplySync`。1,154 和 2,308 条简化绑定各缺末条回执，分别耗时 1.092 和 2.186 毫秒。两次均准确保存唯一缺口、扫描时间和原暂停。仅计覆盖核对和提交事务，未计逐行处理、网络、图服投影与存储。所有数值均为本地单次观测，线上中断时长、峰值和实际误解除次数未知。

旧目标单页可缺版本，跨页缺版本、游标非法、缺页、重复行、复读失败或超时均拒绝。单页 1,048,576 字节通过，多 1 字节即报 `evidence_incomplete`。存储测试覆盖过期扫描、未决写入、核查中新增写入、本地并发变化与迟到扫描。远端核查失败只更新诊断。审计写失败或审计后设置保存失败均保留原设置，不留下解除审计。

### 第二阶段基线复核命令

各项定向命令均通过。S6 评估会如实记录反例，命令成功只表示观测完成且对照断言通过。未运行全量套件。下列资源测量按独立进程执行。

```sh
env GOTOOLCHAIN=local GOPROXY=off KKAI_RUN_S6_ASSESSMENT=1 go test ./cmd/server -run '^TestImageRecovery(S6(Evidence|Cost)Assessment|Snapshot(Expired|Restart)?)$' -count=1 -timeout=60s -v
env GOTOOLCHAIN=local GOPROXY=off KKAI_RUN_S6_ASSESSMENT=1 go test ./cmd/server -run '^TestImageRecoveryS6EvidenceAssessment$/(content|versioned_fixture|frozen_copy_control)$' -count=1 -timeout=60s -v
env GOTOOLCHAIN=local GOPROXY=off KKAI_RUN_S6_ASSESSMENT=1 go test ./cmd/server -run '^TestImageRecoveryS6CostAssessment$/^response_limit$' -count=1 -timeout=60s -v
env GOTOOLCHAIN=local GOPROXY=off KKAI_RUN_S6_ASSESSMENT=1 go test ./internal/store -run '^TestImageRecoveryS6CommitAssessment$' -count=1 -timeout=60s -v
env GOTOOLCHAIN=local GOPROXY=off go test ./internal/store -run '^TestImageRecoveryCheckFences$/(stale_scan|new_pending|settings_failure_after_audit)$' -count=1 -timeout=60s -v
env GOTOOLCHAIN=local GOPROXY=off go test ./internal/store -run '^TestImageRecoveryCheckFences$/(audit_failure|pending|changed|different_set|terminal|later_scan)$' -count=1 -timeout=60s -v
env GOTOOLCHAIN=local GOPROXY=off go test ./internal/store -run '^TestImageRecoveryCheckFences$/^remote_' -count=1 -timeout=60s -v
env GOTOOLCHAIN=local GOPROXY=off KKAI_RUN_S6_ASSESSMENT=1 go test -exec '/usr/bin/time -l' ./cmd/server -run '^TestImageRecoveryS6CostAssessment$/^rows_1154_events_0$' -count=1 -timeout=60s -v
env GOTOOLCHAIN=local GOPROXY=off KKAI_RUN_S6_ASSESSMENT=1 go test -exec '/usr/bin/time -l' ./cmd/server -run '^TestImageRecoveryS6CostAssessment$/^rows_1154_events_64$' -count=1 -timeout=60s -v
env GOTOOLCHAIN=local GOPROXY=off KKAI_RUN_S6_ASSESSMENT=1 go test -exec '/usr/bin/time -l' ./cmd/server -run '^TestImageRecoveryS6CostAssessment$/^rows_2308_events_0$' -count=1 -timeout=60s -v
env GOTOOLCHAIN=local GOPROXY=off KKAI_RUN_S6_ASSESSMENT=1 go test -exec '/usr/bin/time -l' ./cmd/server -run '^TestImageRecoveryS6CostAssessment$/^rows_2308_events_64$' -count=1 -timeout=60s -v
gofmt -l cmd/server/image_recovery_s6_test.go internal/store/image_recovery_check_test.go
git diff --check
```

### 第一阶段复核命令

以下定向测试与评估均已执行。评估退出成功只代表对照检查通过、观测完成。未运行全量套件。

```sh
node --test cmd/server/free-image-supply.test.cjs
node --test cmd/server/client.test.cjs
node --test cmd/server/image-supply-quota.test.cjs
go test ./cmd/server -run '^TestImageSupply(Sync|ListPage)' -count=1 -timeout=90s
env GOTOOLCHAIN=local GOPROXY=off KKAI_RUN_S6_ASSESSMENT=1 go test ./cmd/server -run '^TestImageRecoveryS6(Evidence|Cost)Assessment$' -count=1 -timeout=60s -v
```

## 2026 年 12 月 16 日恢复补充

以下补充更新原记录中的 C3/C4 边界。独立核查成功后，现已在同一事务内清除完整性暂停及其诊断，并把恢复时间、原暂停时间与固定原因码、冲突代次/次数、核对回执数量加密保存到现有 `store_meta`。每代只写一条独立审计记录；审计写失败时整笔恢复回滚，不新增表或迁移。

已结算且身份、操作和全部修订匹配的回执，按持久 `installed` 结果证明过去的安装：结果的接受/生效修订须匹配，凭据修订须为正且不超过当前版本。后续 `ready`、`quota_wait`、`reauth_required`、`review_required` 是当前健康状态，变化不再否定已经完成的同一安装。未知状态、未完成验证、身份/修订矛盾继续阻止恢复。

没有历史结果的旧任务保留原精确状态匹配及 `ready`/`quota_wait` 兼容；不补造历史，不借此允许重新授权或审核状态变化。明确矛盾的历史结果不能回落到兼容分支。恢复核查不修改绑定、历史或任务，不授予可调度性，也不放宽首次安装及自动重登的证据要求。

完整性暂停期间继续保存失效观察，但暂不创建增加管理修订的自动重授权任务，避免新意图阻止核查、核查又阻止任务执行。恢复后的普通扫描再按原可信失效证据与去重规则入队。缺少观察身份的失效账号仍不可调度、不自动重登。永久/终态标记、缺行、未决写入、过期快照和并发代次检查仍生效。

本轮新增状态矩阵、旧回执兼容、历史结果与修订反例、暂停恢复至重新授权的完整生命周期、身份/修订保护、审计失败回滚、重复完成不重复审计和持久回执不变检查。定向验证命令如下；发布结果另由当次 release 的验收证据记录，以下历史实施表不代表本次线上状态。

```sh
env GOTOOLCHAIN=local GOPROXY=off go test -race ./internal/store -run '^Test(ImageRecovery|ImageSupply|ImageOperationHistory|ImageDirectReauthorization|ImageBatchLoginQuotaUnknownRuntime)' -count=1 -timeout=90s
env GOTOOLCHAIN=local GOPROXY=off go test -race ./cmd/server -run '^Test(ImageRecoverySnapshot|ImageSupplySync)' -count=1 -timeout=90s
git diff --check
```

## 原始实施记录

2026 年 12 月 16 日。依据[验收矩阵](verification.md)对照基线 `104acfe` 和候选 `80795e1`。原 16 个文件均有对应改动，原始暂存保持不变。本记录只描述 AUTH 工作区，不代表已发布。

| 场景 | 本地结果 | 验证边界 |
| --- | --- | --- |
| A1–A3 | 已验证失败停止、熔断并发、资料续办、普通 Free 独立核对和历史重放 | 登录和核对分别保留证据，停止后无重试或人工待办 |
| B1–B3 | 已验证本轮邮箱阶段失败、申请回滚、未发送、404、错操作、精确回执、重放、旧任务隔离与原指令重试 | 使用结构化合成失败，未通过真实服务验证上游错误归类。申请仅影响生图绑定，保留主档 |
| C1、C5 | 验证了冲突去重、历史字段、配置变化、游标、缺行和 7 组并发交错 | 使用通道控制顺序，未运行竞态检测器 |
| C2 | 已区分可重放中断和存储故障，停写后定期只读核查 | 未实现故障后自动恢复写入，未验证进程崩溃前未持久化的暂停 |
| C3、C4 | 已实现独立只读核查、跨页版本和末次复读、本地精确回执和代次校验 | 当前实现保留完整性暂停。未实现自动解除和解除审计。仅在模拟响应中验证版本协议，目标端未修改 |
| D1–D3 | 已验证既有绑定的额度快照、未知与零、前后周期、时间边界及历史保留 | 直登首次安装仍执行原有校验。未上报额度不能单独确认首次安装 |
| E1、E2、F1 | 验证了清单、空页、状态提示、原操作时间线、重置显示和发布脚本校验 | 使用页面夹具与脚本合成数据，未做线上验收 |

## 定向复核命令

两组 Go 测试均通过。停写检查调整后又单独复验了对应的存储与服务端用例。三组页面测试初跑 29/30，修正清单变量遮蔽后单独复测清单通过，随后两页合计 15/15 通过。客户端测试和 Python 检查分别通过 1 项、6 项。格式与差异检查无输出。未运行仓库全量测试、真实登录或部署。

```sh
env GOTOOLCHAIN=local GOPROXY=off go test ./internal/store -run '^Test(ImageBatchLogin|ImageDirect|ImageLogin|RetireImageLogin|ImageSupply|ImageOperationHistory|ImageAccountReview|ImageRemoteAccount|ImageQuota|ImageRemoval|ImageRecoveryCheck)' -count=1 -timeout=90s
env GOTOOLCHAIN=local GOPROXY=off go test ./cmd/server -run '^Test(ImageDirect|DirectImageLoginFailure|ImageBatchLogin|ImageSupply|FreeAccountAPIReadOnly|ImageRecoverySnapshot)' -count=1 -timeout=90s
env GOTOOLCHAIN=local GOPROXY=off go test ./internal/store -run '^TestImageRecoveryCheck' -count=1 -timeout=90s
env GOTOOLCHAIN=local GOPROXY=off go test ./cmd/server -run '^Test(ImageSupply|ImageDirect|DirectImageLoginFailure)' -count=1 -timeout=90s
go test ./cmd/server -run '^TestImageSupplySyncRoundOrdering$' -count=1 -v
go test ./cmd/server -run '^TestDirectImageLoginFailureAutomaticallyLeavesPool$' -count=1 -timeout=90s -v
node --test cmd/server/free-image-supply.test.cjs cmd/server/image-batch-login.test.cjs cmd/server/image-supply-quota.test.cjs
node --test cmd/server/free-image-supply.test.cjs
node --test cmd/server/free-image-supply.test.cjs cmd/server/image-batch-login.test.cjs
node --test cmd/server/client.test.cjs
python3 -B scripts/auth-free-release-check_test.py
gofmt -l cmd/server/image_recovery_snapshot.go cmd/server/image_recovery_snapshot_test.go cmd/server/image_snapshot_test.go internal/store/image_pool_removal_test.go internal/store/image_recovery_check.go internal/store/image_recovery_check_test.go internal/store/image_removal.go internal/store/image_removal_test.go internal/store/image_stop_test.go internal/store/image_supply_diagnostics.go internal/store/image_supply_diagnostics_test.go cmd/server/image_batch_login.go cmd/server/image_batch_login_test.go cmd/server/image_supply.go cmd/server/image_supply_client.go cmd/server/image_supply_sync_test.go cmd/server/image_supply_test.go cmd/server/plan_confirmations.go internal/store/credential_repair.go internal/store/image_batch_login.go internal/store/image_batch_login_test.go internal/store/image_login_progress.go internal/store/image_login_terminal_test.go internal/store/image_supply.go internal/store/image_supply_test.go internal/store/image_task_history.go internal/store/image_usage.go internal/store/plan_confirmations.go
git diff --check
git status --porcelain=v1 -uall
git rev-parse --short 'stash@{0}'
```
