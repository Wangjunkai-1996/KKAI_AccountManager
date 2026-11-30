# 自动巡检加固实施与验证记录

2026-11-30。依据[七项开发规格](auto-inspection-hardening-20261130/README.md)完成本地代码实施、三个专业角色交叉审查和定向验证。规格基线为 `e6227fc`；实施期间同一工作区已有其他任务提交至 `40c7c29`，本次改动保留为未提交工作树。未部署、未访问生产、未调用真实 OAuth 或远端删除接口。

## 七项目标的实现与证据

| 原目标 | 实现 | 验证入口与关键断言 |
|---|---|---|
| 1. 清退、关联与导入只采用完整清单 | [共享账号协议](../cmd/server/sub2_account_protocol.go)、[五个普通列表调用方](../cmd/server/sub2_import.go)。统一检查总数、页数、页大小、条数、顺序及 ID；只兼容可证明完整的旧单页。账号与父账号 ID 无损贯穿解码、列表、详情、缓存、绑定和停调度回执。 | `TestSub2OAuthListPagination`、`TestSub2AccountIDPrecision`、`TestSub2AccountIDParser`。漂移时不返回前缀、不创建绑定；错误父 ID/子账号使 DELETE 为零；相邻大 ID `9007199254740995/996` 不混淆；原导入按原操作核对。五个调用方均有实际路径覆盖。 |
| 2. 旧分页不覆盖新复检，早页不重复刷新 | [页事务](../internal/store/sub2_inspection.go)的 `RecordInspectionPage` 以预期 `attempt_seq` 做 CAS；[复检](../internal/store/sub2_inspection_receipt.go)无清单时也建立失效占位。累计 ID 继续用于完整盘点，只有当前页 findings 落库。 | `TestInspectionInventorySequenceGuardsPage`、`TestInspectionObserverRejectsSupersededPage`、`RecheckCreatesInitialFence`、`OnlyRefreshesCurrentPage`。读页前及 GET 进行中插入真实延迟复检，旧页均不能归档新异常；页写失败全事务回滚。 |
| 3. 远端超时与真实存储故障分开 | [观察器](../cmd/server/sub2_inspection_observer.go)远端共用 30 秒预算，本地必需阶段及每条有效详情分别有 2 秒预算，均受服务/调用方取消控制。[回执](../cmd/server/sub2_recovery_binding.go)写库错误单独识别并立即关闭派发门禁。 | 13 个新增 Observer 用例覆盖部分详情超时、续页、实际领取、取消、重启、回执独立预算、写库失败和慢详情并行。正常远端超时仍发布清单及待核实记录；真实回执失败保留旧完整快照和未知回执，不做末页归档。 |
| 4. 绑定反查索引 | [启动迁移](../internal/store/store.go)新增非唯一 `(destination_key, sub2_account_id)` 索引。未改变反查查询和多绑定冲突规则。 | `TestSub2ImportRemoteLookupIndex`：新库、旧库两次重开、1,000 条合成数据、重复映射、跨目的地和 NULL。实际查询计划从只按目的地查找变为两列等值查找；前后记录及结果集合一致。 |
| 5. 暂停同项接续、重启预算和存量恢复 | [确认持久层](../internal/store/plan_confirmations.go)区分身份失效与暂不可执行；[执行器](../cmd/server/plan_confirmations.go)最后健康检查与 Begin 共用短锁。新增受保护的[定向恢复 API](../cmd/server/inspection_confirmation_resume.go)和[恢复事务](../internal/store/inspection_confirmation_resume.go)，复用原 batch/item/finding。 | `TestInspectionPlanConfirmationLatestEvidence`、`RestartBudget`、`Resume*`、`TestInspectionConfirmationExecutionGate`、`ProxyDeadlineDefers`、`StartupHandoff`、`ResumeAPI`、`ResumePageTimeout`。暂停不新增 OAuth、不扣重试；重复恢复、过期坐标、未知尝试和 Stop 竞态受控；原始错误码不能绕过页面超时上限。 |
| 6. 待核实状态限制执行并正确展示 | [确认来源校验](../internal/store/inspection_plan_confirmation.go)在创建/Claim/Begin 使用可行动状态白名单，身份判断独立于暂时门禁；[明细和汇总](../cmd/server/sub2_inspection.go)保留最新观察。 | `TestInspectionDispositionLatestUnknown`：确认回执不覆盖 `unverified`，未知写回仍优先展示；同时 `errors=classified+unverified`。其他 owner 保持执行权，由已有 image/workspace 及新增 manual owner 用例覆盖。 |
| 7. 清退待核对计数和文案 | [汇总](../cmd/server/sub2_inspection.go)将当前 `review_required` 计 blocked 一次；[客户端](../cmd/server/client.js)复用删除核对文案，不重复主标签，保留独立生图状态。 | `TestInspectionDispositionAPIDistinguishesCurrentFromHistory` 及 `client.test.cjs`：清退等待核对与个人账号核实并列正确，历史不重复累计当前阻塞。 |

前三个角色分别负责 Sub2 协议、观察器与持久化、账号流程与 API；主审负责索引、业务范围核对和集成复核。交叉审查发现并修正了代理失败先于暂缓判断、代理截止耗尽本地校验预算，以及旧登录原始错误码绕过恢复预算三个边界。

## 实施细节与兼容性

- 新实例用 `inspectionStoreReady=false` 表示尚未成功发布，用 `inspectionStorageFailed` 表示真实存储故障。两者共同决定 `inspectionDispatchAllowed()`；首次成功本地发布且本轮无存储故障才开放巡检。相较规格复用 Failed 表示启动未知，这个拆分保留相同派发限制，同时避免把正常启动标成数据库故障。`processNextInspection` 和独立确认消费者都采用此门禁。
- 恢复 API 是本次新增功能：先从巡检行的 `confirmation_batch_id` 取得原批次，GET 批次读取 `inspection_resume`；管理员 POST `resume-inspection` 提交 destination/finding/generation/item/source_version/expected_updated_at 六个坐标。校验、恢复及 Stop 防重入在事务中完成，保留 ID、历史和重试计数。恢复只重新排队，不直接登录；未新增管理页面。
- 页面超时策略复用现有服务端分类函数，由纯回调供恢复事务核对持久错误。新巡检确认将已识别的页面超时保存为 `auth_page_timeout`。旧记录若只有 `timeout + HTTP 0 + 非 proxy` 且计数已达上限，无法还原丢失的页面超时证据，返回 `attempt_unconfirmed`，保留原记录供核对；明确 HTTP 408、代理超时及其他可区分错误仍走原分类。没有扫描或批量迁移生产存量。
- 原业务回归保留付费用途确认成功凭据交接原绑定、两轮延迟复检、丢回执接续、Free 供应与旧绑定清退独立、官方终态、所有权、人工暂停/停止、公平轮转、已有绑定继续读取及当前/历史分开统计。
- 旧成功分页 fixture 补了真实 `total`/`page_size`；首次新导入 fixture 修正为本次登录工作区。没有放宽产品身份校验或让不完整列表成为成功样本。

## 实际验证命令和结果

全部命令在项目根目录执行。Go 测试使用临时 SQLite、`httptest` 和替身登录器；`GOPROXY=off`，不访问模块下载服务。仅执行受影响前缀/明确用例，未运行全仓测试、全仓 lint、构建或发布。

分页与无损 ID，包含五调用方和真实 HTTP 解码，竞态检查通过（13.283 秒）：

```sh
GOPROXY=off go test -race ./cmd/server -run '^Test(Sub2OAuthListPagination|Sub2AccountIDPrecision|Sub2AccountIDParser)$' -count=1 -timeout=120s
```

受影响导入/监控/清退回归先运行以下命令（4.834 秒）。唯一失败是旧成功 fixture 缺 `total`，修正该 fixture 后仅重跑失败及相邻用例，通过（0.073 秒）；其余已通过用例未重复。

```sh
GOPROXY=off go test ./cmd/server -run '^Test(Sub2Import|SyncSub2|AccountDelivery|Sub2Monitor|Sub2OAuthListPagination|Sub2AccountID|OfficialSub2CleanupFence|InspectionCleanupCurrentAuthority|Sub2SelectedEgressImportReadback|RecoveryVerifyActualDTO|Sub2RecoveryLogsInAppliesProbesAndRestoresSchedule)' -count=1 -timeout=120s
GOPROXY=off go test ./cmd/server -run '^Test(Sub2ImportPostsAndReconcilesUnGroupedAccount|Sub2ImportUnconfirmedDeadlineAndImmutableRetry)$' -count=1 -timeout=60s
```

恢复/复检回归先运行以下前缀（13.695 秒）。唯一失败是首次新导入 fixture 仍返回旧工作区；修正后定向重跑并覆盖新增 deadline 错误链用例，通过（0.113 秒）。

```sh
GOPROXY=off go test ./cmd/server -run '^Test(RecoveryVerify|RecoveryBinding|Sub2Recheck|Sub2Recovery|Sub2OAuthListPagination/deadline_preserves_error_chain)' -count=1 -timeout=120s
GOPROXY=off go test ./cmd/server -run '^TestRecoveryBindingNewImportParentAndChild$|^TestSub2OAuthListPagination$/^deadline_preserves_error_chain$' -count=1 -timeout=60s
```

观察器、原写回及 API 通过（2.141 秒）；Store 清单及未知写回门禁通过（0.156 秒）：

```sh
GOPROXY=off go test ./cmd/server -run '^Test(InspectionObserver|InspectionApply|InspectionAPI)' -count=1 -timeout=90s
GOPROXY=off go test ./internal/store -run '^TestInspection(Inventory|UnknownOperationBlocksSuccessor|UnknownOwnerVersionSurvivesInventory|PromotionRequiresLatestHealthyPilot)' -count=1 -timeout=90s
```

13 个新增观察器用例分三次完成竞态检查，全部通过（12.958 / 2.557 / 1.887 秒）：

```sh
GOPROXY=off go test -race ./cmd/server -run '^TestInspectionObserver(DetailTimeoutKeepsInventory|ContinuesAfterFirstPageDetailTimeout|OnlyRefreshesCurrentPage|RejectsSupersededPage|RecheckCreatesInitialFence|PersistenceFailureBlocksActualClaim|RestartAndCancel|ReceiptLocalBudget|CancellationStopsDetails|LocalReadFailureBoundaries)$' -count=1 -timeout=90s
GOPROXY=off go test -race ./cmd/server -run '^TestInspectionObserver(AccountIDPrecision|CancelBeforeReceipt)$' -count=1 -timeout=90s
GOPROXY=off go test -race ./cmd/server -run '^TestInspectionObserverReceiptFailureClosesGateBeforeSlowDetail$' -count=1 -timeout=90s
```

索引及原凭据版本迁移通过（0.085 秒），`-v` 输出保存了真实查询计划：

```sh
GOPROXY=off go test ./internal/store -run '^Test(Sub2ImportRemoteLookupIndex|Sub2ImportCredentialVersionMigration)$' -count=1 -timeout=60s -v
```

用途确认、付费凭据接续、未知回执、轮转和忙账号公平性通过（2.282 秒）。随后仅重跑新增/修订的确认边界，最终以下竞态命令包含最后修复和新增恢复/Stop 并发、启动交接测试，分别通过（17.051 / 21.664 秒）：

```sh
GOPROXY=off go test ./cmd/server -run '^Test(InspectionConfirmation|InspectionDisposition|InspectionPaidConfirmation|InspectionAutoConfirmsPurposeBeforePaidRecovery|InspectionWork|InspectionApply|InspectionRotation|InspectionMonitorPersistsChecksBeforeDirectAndDoesNotStarveBusy|PlanConfirmation)' -count=1 -timeout=90s
GOPROXY=off go test -race ./cmd/server -run '^TestInspection(Confirmation|Disposition)' -count=1 -timeout=120s
GOPROXY=off go test -race ./internal/store -run '^TestInspectionPlanConfirmation(LatestEvidence|RestartBudget|Resume|CreationAndOtherOwnerGate)' -count=1 -timeout=120s
```

个人供应兼容性通过（0.586 秒）；独立清单验收脚本通过，包含完整、空、部分、漂移、不同 ID 集合及异常去重：

```sh
GOPROXY=off go test ./internal/store -run '^Test(ImageAccountReviewResumesFreeOnce|ImageAccountReviewHonorsFinalState|ImageAccountReviewJoinsExistingConfirmation|ImageAccountReviewBackfillRespectsControls|ImageSupplyTerminalRetirementBlocksReenroll|ImageSupplyPlanReviewStopsAfterManualPause)$' -count=1 -timeout=60s
python3 -B scripts/auth_inspection_gate_test.py
```

工作流持久层完整受影响前缀及客户端 fixture 通过；最后增加的恢复并发、启动及代理截止用例也分别定向通过（0.716 / 0.805 秒），随后包含于上面的最终竞态检查：

```sh
GOPROXY=off go test ./internal/store -run '^Test(InspectionPlanConfirmation|PlanConfirmation)' -count=1 -timeout=60s
GOPROXY=off go test ./internal/store -run '^TestInspectionPlanConfirmationResume' -count=1 -timeout=60s
GOPROXY=off go test ./cmd/server -run '^TestInspectionConfirmation' -count=1 -timeout=90s
node cmd/server/client.test.cjs
```

最终局部 diff 与 Go 格式检查通过（均无输出），六份本轮文档的相对文件链接及行尾空白检查通过：

```sh
git diff --check -- DOCS_INDEX.md cmd/server internal/store
gofmt -l cmd/server/inspection_confirmation*.go cmd/server/plan_confirmations.go cmd/server/sub2_account_protocol*.go cmd/server/sub2_import*.go cmd/server/sub2_inspection*.go cmd/server/sub2_monitor*.go cmd/server/sub2_recovery*.go cmd/server/delivery_options_test.go cmd/server/sub2_egress_import_test.go internal/store/inspection_confirmation*.go internal/store/inspection_plan_confirmation*.go internal/store/plan_confirmations.go internal/store/sub2_inspection*.go internal/store/sub2_lookup_index_test.go internal/store/store.go
```

## 验证边界

本次结果证明本地受控场景下的实现与规格一致，不代表已上线或经过真实账号验收。Sub2 偏移分页仍不能提供跨请求事务快照，最后列表读取与删除之间的外部并发限制保持原约定。没有测生产频率和整轮耗时，索引证据只说明查询路径改善。

页事务的故障回滚已注入验证；复检 upsert 与后继任务共用同一事务已交叉审查，但未单独注入“upsert 成功后，后继任务 INSERT 失败”场景。未执行全套测试、真实浏览器登录和生产发布门禁；将来发布必须另走项目现行 AUTH 流程。
