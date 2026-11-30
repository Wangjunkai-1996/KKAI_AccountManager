# 全量盘点的分页提交与超时隔离

对应上轮两项 P1 和早页重复落库优化。开发基线为 KKAI_AUTH 本地 `e6227fc`。本页保留开发规格，代码已按契约实施并通过定向验证；实际结果见[实施记录](../auto-inspection-hardening-implementation-20261130.md)。下文“当前”描述规格基线，回归断言按修复后的行为编写。

## 当前调用链和复现结果

- `monitor` 配置 Sub2 后用 30 秒预算调用 `observeInspection`，每次读取一页。一个合法列表页上先并发读取异常详情，然后查 SQLite 中本页未决写回的远端 ID，再按需读取健康账号详情。首批详情耗尽预算时，查未决 ID 就拿到了已过期的上下文。上轮本地用临时库和 `httptest` 复现 SQLite 仍能读、`inspectionStorageFailed=true`、清单尝试序号保持 1，导致后续巡检处置入口提前返回。[后台入口](../../cmd/server/sub2_monitor.go#L154) · [观察器](../../cmd/server/sub2_inspection_observer.go#L76) · [领取入口](../../cmd/server/sub2_inspection.go#L29)
- 游标保存累计的远端 ID、异常 ID 和详情分类，每一页都给整个累计结果盖当前时间再落库。末页归档清单异常集合之外的当前记录。期间延迟复检可以在建后继恢复任务的同一事务创建异常代次，并使盘点失效。上轮用两个模拟远端页复现第一页健康、复检新建一条异常、末页覆盖后 `complete=true` 且该异常退出当前列表。[清单提交](../../internal/store/sub2_inspection.go#L158) · [复检事务](../../internal/store/account_recheck.go#L276) · [失效写入](../../internal/store/sub2_inspection_receipt.go#L28)
- 持久层逐页重跑累计异常集上的查询和更新，前页的 `last_seen` 因此被后页重写。按每页 10 个异常、10 页计算，当前逐条处理 550 次，按本页增量后为 100 次。累计 ID JSON 仍用于管理 API、完整对账和最终归档。[当前循环](../../internal/store/sub2_inspection.go#L224) · [处置记录更新](../../internal/store/sub2_inspection.go#L276)

## 提交契约

继续使用 `sub2_inspection_inventory.attempt_seq` 和现有 SQLite 表。观察器走一个明确要求预期序号的内部 store 入口，例如 `RecordInspectionPage(ctx, snap, pageErrorIDs, expectedSeq) (int64, error)`。原有 `RecordInspectionInventory(ctx, snap) error` 完整输入契约可以委托给同一个事务实现，按整个 `ErrorIDs` 进行处置落库，保留历史时间护栏和测试 fixture 的用法。生产的远端分页链路统一走需要预期序号的入口。[Store 现有契约](../../internal/store/sub2_inspection.go#L158) · [完整输入回归](../../internal/store/sub2_inspection_test.go#L104)

| 输入或结果 | 契约 |
| --- | --- |
| `expectedSeq` | 起始页在发起 GET 前读该目的地最新尝试序号，使用只取一列的查询，无行时返回 0。该查询及可选续页预检使用下述独立本地预算，查询失败不发 GET。后续页使用同一游标上一次成功提交返回的序号。 |
| `snap.RemoteIDs` / `snap.ErrorIDs` | 从第一页到本次最后一个合法页的累计 ID。正数、唯一、稳定排序，异常集合包含于远端集合。列表 GET、格式或漂移失败时只携带此前已接受前缀；合法页内的回执落库故障仍可携带该页 ID。 |
| `pageErrorIDs` / `snap.Findings` | 本次合法页的异常 ID 和对应的详情结果。只接受本页切片，检查 ID 无重复、均属于累计异常集合，每条传入的 finding 对应本页一个异常。每个本页异常必须建立或刷新一条当前记录，详情未取得时使用 `unverified/detail_unavailable`。列表失败传空增量；合法页内的回执落库故障保留该页已取得的观察，按失败清单发布。 |
| 提交结果 | 同一事务发布累计 ID、刷新本页异常，完整时再归档累计异常集之外的当前记录。提交成功返回数据库实际新尝试序号。失败时游标不得从该页继续。 |

1. 用 `destination` 与 `expectedSeq` 比较更新。预期 0 时用 `INSERT … ON CONFLICT(destination) DO NOTHING RETURNING attempt_seq`。预期大于 0 时用 `UPDATE … WHERE destination=? AND attempt_seq=? AND attempted_at<? RETURNING attempt_seq`。无返回行映射到现有的 `ErrInspectionStale`。预期 0 只允许插入，预期大于 0 只允许更新匹配行，目标行缺失也视为冲突。有效提交把 `attempt_seq` 加一，只有完整提交才同步 `complete_seq` 并替换最近完整字段。已有 `attempted_at` 的严格递增约束继续生效。[现有写入 SQL](../../internal/store/sub2_inspection.go#L199)
2. 只有成功更新清单行后才执行本页逐条写入，避免冲突时落入归档。归档继续使用累计异常 ID。清单行、页内记录和归档同成同败。`RETURNING` 的结果要等事务提交成功后才能交给观察器，提交错误后清空游标，由下一轮读取数据库实际状态。远端调用位于事务外。[事务及归档](../../internal/store/sub2_inspection.go#L224)
3. 对续页可在发起 GET 前用最新序号做一次便宜的提前退出。遇到不符，丢弃前缀，下次从第一页读取。预检只节省无效请求，仍须在提交事务比较，覆盖响应返回或详情处理中发生的失效。序号按目的地隔离。服务重启后从第一页读取数据库当前序号，包括旧实例或占位行的序号。首次成功写入同时写入新实例 ID，只有本实例最后一页成功后才满足新鲜完整门禁。游标只持有累计 ID、既有分页校验字段和该次已提交序号。移除累计 `findings`。[当前游标](../../cmd/server/sub2_inspection_observer.go#L17)
4. 完善 `recordInspectionRecheckTx` 的失效写入，使没有清单行时也会建立初始失效行。建议将现有更新改为同一事务内的 upsert。插入时 `attempt_seq=1`、`complete_seq=0`、`complete=0`、`failure_code='recheck_observed_error'`，ID JSON 使用 `[]`，实例可用空字符串表示尚无观察器发布，最近完整字段为空。已有行的分支保留最近完整字段和既有 ID，仅标失效并加一。此写入继续与新异常、新恢复任务和父复检状态同成同败。[复检失效](../../internal/store/sub2_inspection_receipt.go#L35) · [后继任务事务](../../internal/store/account_recheck.go#L305) · [清单表](../../internal/store/sub2_inspection.go#L82)

序号示例。第一页读取前看到 8，成功提交后返回 9。延迟复检把 9 改成 10，并将 `complete` 置为 false。第二页使用预期 9 时，提前检查或者事务比较会拒绝它，本轮保留序号 10 和复检新异常。没有清单行时，观察器读到 0，此后有复检写入失效行 1，第一页的首次插入也必须被拒绝。新的轮次重新观察列表，完整清单可以按正常规则归档其已解析的旧异常。

## 一页的执行顺序与失败处理

1. 从当前配置取目的地，初始化或检查游标，读取本页列表。只有页码、总数、条数、单调 ID、范围及状态通过现有校验时才接受本页。分离本页 ID、本页异常 ID 和累计 ID。列表 HTTP 失败或检测到漂移、且生命周期父上下文仍有效时，以零增量发布本次失败，保留上次完整快照和之前已落库的逐条记录。发布成功后从第一页重扫。[分页校验](../../cmd/server/sub2_inspection_observer.go#L37)
2. 在发起任何详情请求前，按本页 ID 查询 `PendingInspectionApplies`，包含历史代次的未决标记。本地查询使用独立 2 秒预算。明确区分观察器生命周期上下文与远端预算：`monitor` 将服务上下文传给 `observeInspection`，在观察器内部派生只供列表和详情 HTTP 使用的共享 30 秒上下文；本地各阶段从同一生命周期父上下文派生。这样调用方显式取消、调用方自己的截止或服务停止会同时终止远端和本地阶段，只有观察器内部的远端 30 秒到期允许继续有界本地处理。取消时清空游标、停止新增工作并等待 worker 退出，保留此前已提交结果和故障标志。不要用 `WithoutCancel` 丢掉服务停止信号。测试可通过内部辅助入口分别传生命周期和短远端预算，无需新增产品配置。[后台调用](../../cmd/server/sub2_monitor.go#L167) · [未决查询](../../internal/store/sub2_inspection_receipt.go#L46) · [现有保存预算](../../cmd/server/sub2_inspection_observer.go#L126)
3. 详情 IDs 为本页异常与本页健康未决 ID 的并集，每个 ID 每页最多一次。可以保留现有的两批调用，先异常详情再健康未决详情，独立处理两组结果。预填异常项为 `unverified/detail_unavailable`，在任务发送和 worker 取到任务后检查远端上下文，远端到期后停止派发并等待已开始的有界本地处理退出。仍应保存列表能证明的远端异常，详情 404、超时或状态变化采用现有原因码。健康的未决 ID 只走原冻结身份的回执核对，缺少可核验证据则保留原未决记录，下个周期再查。[详情并发](../../cmd/server/sub2_inspection_observer.go#L147) · [回执身份保护](../../cmd/server/sub2_recovery_binding.go#L77)
4. 详情 HTTP 成功并通过远端 ID、平台和类型校验后，为该详情的本地处理派生一个独立 2 秒上下文。原任务读取、`confirmInspectionReceipt` 的身份与版本核对及 `ConfirmInspectionRecoveryApply` 的精确 UPDATE 共用该预算；后续绑定、账号和用途分类的本地读取也使用该预算。它们不能继续使用已经到期的远端上下文，也不能为每条 SQL 重新续期。复用现有回执核对逻辑；用最小的内部返回值或错误包装，让观察器区分“未取得核实证据”和“已尝试确认写库但失败”，不能把后者仅转换为 finding 原因而吞掉底层错误。缺少 marker、找不到历史任务或条件不匹配仍按既有正常未确认分支处理，不因此否决独立可核实的账号分类。已有处置执行器等其他调用仍保留各自操作上下文和授权门禁。[详情本地读取](../../cmd/server/sub2_inspection_observer.go#L178) · [原回执核对](../../cmd/server/sub2_recovery_binding.go#L77)
5. 用独立 2 秒预算提交清单。对于合法末页，详情超时影响逐账号分类，完整性由列表决定。任何 worker 识别到首个真实本地持久化故障时就立即通过共同的健康状态入口置 `inspectionStorageFailed=true`，不能等其他远端详情结束。按下表汇总本轮结果；本轮清单提交成功且没有真实存储故障时才清除此标志。若本轮已有回执确认写库错误，尝试发布 `complete=false`、`failure_code=receipt_persist_failed` 和可保存的本页观察，保留上次完整字段，不执行末页归档。无论该次清单写入成功与否都清空游标并返回底层错误。没有提交时不要自行增加序号或覆盖抢先写入的失败码。精确回执可以在清单事务之外先完成，其行级条件仍须匹配原派发，独立于游标是否提交。后续 CAS 冲突或取消不得撤销已经确认的原回执。健康标志的初始化、变更与确认 Begin 的同步边界统一按[账号流程](workflows.md)实施。[清单状态](../../cmd/server/sub2_inspection_observer.go#L128) · [精确回执落库](../../internal/store/sub2_inspection_receipt.go#L70)

| 结果来源 | finding／回执处理 | 存储健康与游标 |
| --- | --- | --- |
| 远端失败、远端预算到期，或详情内普通本地读取错误 | 异常项按现有分支记为 `unverified`，健康未决保持原状态。普通读取错误保留 `receipt_check_failed`、`binding_read_failed`、`account_unavailable` 或 `plan_read_failed`，不得冒充已确认回执。正常无匹配仍遵守上文的未确认分支。 | 不因此设置全局存储故障；合法列表仍可按页提交。 |
| 序号读取、`PendingInspectionApplies`、清单事务的真实 SQLite 错误或独立本地预算耗尽 | 必需的页状态无法可靠处理，返回底层错误；保留最近完整快照。 | 生命周期父上下文仍有效时设置故障标志并清空游标，阻止巡检派发。 |
| 已进入 `ConfirmInspectionRecoveryApply`，确认 UPDATE 返回真实 SQLite 错误或本地截止 | 保留原 `dispatched/unknown` 及冻结身份，不能对外宣称确认成功。精确条件不匹配而影响零行仍是正常未确认，不是存储故障。 | 父上下文仍有效时设置故障标志并清空游标；随后成功的清单提交不能覆盖本轮这一故障。 |
| `ErrInspectionStale` | 保留抢先提交的清单、当前代次与任务。 | 清空游标；若本轮无其他真实存储故障，保持此前故障标志。 |
| 生命周期取消或停止 | 停止新请求及未完成的本地操作，保留已提交的清单和精确回执。 | 清空游标，不把正常取消新增记为存储故障。 |

## API 和处置验收口径

- 合法空末页发布真实零目标。合法末页详情部分或全部超时仍保存每个远端异常的逐条记录。详情无法核实的观察计入 `unverified`。同一行还有未决写回时，明细主状态继续优先展示 `write_unknown`，原观察与未决回执分别统计。在稳定的完整代次中，`finding_ids` 应精确等于 `error_ids`，`errors=classified+unverified`。[汇总规则](../../cmd/server/sub2_inspection.go#L440) · [独立验收](../../scripts/auth_inspection_gate.py#L98)
- 中间页、失败页和复检使快照失效时，最新轮次 `complete=false`，`counts=null`，保留上次完整时间。未决写回和历史处置仍按原代次查询。管理端扩范围、`free/retire` 领取、已有用途/身份/绑定核对继续执行各自的现有门禁。`plus` 及已保存任务各走其持久证据和执行路径。[快照](../../cmd/server/sub2_inspection.go#L320) · [扩范围](../../cmd/server/sub2_inspection.go#L554) · [领取 SQL](../../internal/store/sub2_inspection_work.go#L108)
- 本专项约束的是同一盘点期间本地新证据的写入顺序。Sub2 的偏移分页按当时的远端列表响应建立清单，跨页检测使用既有元数据和 ID 校验，发布继续逐 ID 独立比对。每个真实写回和删除继续通过各自的实时证据检查。[业务写入入口](../../cmd/server/sub2_inspection.go#L67) · [发布核对](../../scripts/auth_inspection_gate.py#L98)

## 定向回归

测试使用 `newMonitorFixture` 或 `newRecoveryFixture`、临时 SQLite、`httptest` 和通道协调顺序。时间用例通过请求上下文信号确认截止，避免用固定 sleep 制造竞争。优先补两处已复现路径及页增量断言，复用现有回归覆盖已存在的行为。

| 建议新增或扩展的测试 | 最小构造及必须断言 |
| --- | --- |
| `TestInspectionObserverRejectsSupersededPage` | 两页，第一页 ID 901 为 active。第一页成功发布后，使用现有 `forceDueRecheck` 与模拟 401 运行复检。分别在发起第二页前、第二页 GET 已出发但未返回时触发。第二页被放弃，复检写入的序号和 `failure_code` 保留，新 finding 仍为 current，后继任务 ID 未改且无存储故障标志。下一次请求从第 1 页开始。 |
| `TestInspectionObserverDetailTimeoutKeepsInventory` | 异常 A 详情阻塞直到仅远端预算截止，异常 B 在截止前获得有效证据，健康 SQLite 正常响应。确保本地尝试序号增加，合法末页发布 complete，A 有 `unverified` 记录，`inspectionStorageFailed=false`，未读回的健康未决仍为原记录。启用对应范围并调用真实 `processNextInspection`，以 B 的领取版本、关联任务或清理意图证明实际获得处置机会，A 不执行。在双页场景另核对续页请求和累计清单。 |
| `TestInspectionObserverReceiptLocalBudget` | 用通道在有效详情解析完成、本地回执开始前使远端预算到期，原任务读取和精确回执确认仍成功。错误任务／版本／绑定标记不能清除原未决。再用 SQL trigger 只拒绝确认回执的 UPDATE、允许清单提交，断言原未决保留、底层错误返回、该页以 `receipt_persist_failed` 提交但不归档或清除 `inspectionStorageFailed`。撤销 trigger 后重新观察，核对原回执被正确确认并恢复健康。 |
| 扩展 `TestInspectionObserverPersistenceFailureMarksOverviewUnknown` | 在现有写失败和恢复场景放入可领取 B，注入失败后实际调用 `processNextInspection`，断言没有新增领取、任务或远端写入；移除故障并成功发布后再调用，确认 B 可继续。补必需本地读取失败与详情普通读取失败两个分支，前者阻止派发，后者只使相应账号待核实。 |
| `TestInspectionObserverRestartAndCancel` | 分别从旧实例已提交前缀、复检先建的失效占位行启动新服务，首 GET 必须为第 1 页并读取已有序号；新实例完整前 `counts=null`、`free/retire` 不可领取，末页成功后恢复门禁。另在列表前、详情阻塞时和本地回执处理中分别取消调用方或服务，等待退出，断言没有新增后续详情请求、游标清空、原故障标志不变、已提交回执不被撤销；父上下文截止同样退出。本测试明确区别于仅远端预算到期仍提交的上一用例。 |
| `TestInspectionObserverOnlyRefreshesCurrentPage` | 两页各含异常，在第二页成功和失败两个分支精确核对前页 finding 的 ID、`last_seen`、代次及未决字段。成功时末页有两条当前 findings、累计清单匹配两页。失败时没有本页增量且保留最近完整快照。用临时 SQL trigger 计写入次数或逐页核对 `last_seen`，早页每趟只刷新一次。 |
| `TestInspectionInventorySequenceGuardsPage` | Store 测试覆盖首次预期 0、首读无行后复检抢先插入、有效续页、预期大于 0 但行缺失、过期序号且时间戳更新。发生冲突时核对全部清单字段和所有 finding 原样。还应插入失败 trigger 模拟更新清单后写 finding 失败，断言整个事务回滚且重试能成功。 |

实现后从项目根目录运行本专项命令。既有用例覆盖列表失败与恢复、真实 SQLite 持久失败、原冻结回执、复发的新代、完整输入 store 入口的重启和试点扩围；新增严格分页入口及生命周期行为由上表直接验收，不能以旧入口的重启测试替代。

```sh
GOPROXY=off go test ./cmd/server -run '^Test(InspectionObserver|InspectionApply|InspectionAPI)' -count=1 -timeout=60s
GOPROXY=off go test ./internal/store -run '^TestInspection(Inventory|UnknownOperationBlocksSuccessor|UnknownOwnerVersionSurvivesInventory|PromotionRequiresLatestHealthyPilot)' -count=1 -timeout=60s
python3 -B scripts/auth_inspection_gate_test.py
```

联调应采用现有临时库及受控远端 fixture。评审时保留实际验证命令、结果，以及复检前后清单序号和 current finding ID 的断言证据。
