# 自动巡检开发规格

适用项目为 KKAI_AUTH，基线为 2026-11-30 的本地 `873c058` 加工作树已有改动。开发对象是历史页“自动检测恢复”、其 SQLite 任务和对应的 AUTH 发布验收。原审查报告保留了现象、源码位置和本地复现命令。[方案与复现](auto-inspection-review-20261130.md)

本规格已按用户最终要求修订：尾部账号参与完整检测与恢复；三类队列公平轮转；旧记录按当前绑定自动兼容，不再要求人工补历史归属证明。当前版本仍校验执行期间的绑定、凭据版本与明确暂停状态，并防止未知写回被重复发送。

## 交付顺序与职责

| 次序 | 开发负责人 | 交付与完成条件 |
| --- | --- | --- |
| 1 | Go 巡检、前端、发布脚本 | 实际采集扫描结果，三个消费者使用相同定义。模拟失败轮无法通过延迟验收，旧页面仍能显示设置。 |
| 2 | SQLite、恢复 worker | 区分暂态读取、已知状态冲突、未知提交，消除一次只读故障导致的停派或永久转人工。 |
| 3 | 绑定与恢复状态机 | 新任务固定绑定身份，复检子任务继承身份。正常、重试、重启和补偿路径均校验。完成存量及降级兼容演练。 |
| 4 | 调度、SQLite | 按绑定轮转，展示数据移出巡检。显式交付、凭据修复与到期复检在持续积压时仍有执行机会。 |

第 2、3 项可以并行开发，合并时共同检查每个可能写远端的错误分支。第 4 项沿用第 1 项的接口，先取得当前覆盖与等待时间的基线。实现和部署分别验收。

## 1. 巡检接口、页面与发布验收

在 `GET /api/account-recovery/settings` 及保存开关的响应中增量提供下列字段。保留旧字段和类型。`running` 继续反映服务是否具备运行条件，`last_scan_at` 继续表示最近一次尝试结束。使用 `monitorMu` 一次发布整轮结果。扫描进行中仍返回上一个已结束轮次，`scanning` 单独反映当前活动。[设置和扫描收尾](../cmd/server/sub2_monitor.go#L20) · [页面入口](../cmd/server/client.js#L883)

| 新字段 | 约定 |
| --- | --- |
| `monitor_instance`、`scan_seq` | 实例启动时生成的不透明标识。每结束一次实际启动的扫描递增轮号。启动初始值为 0，同进程计数单调。 |
| `last_scan` | 初始为 null。之后包含 `outcome`、`targets`、`fresh`、`unknown`、`unattempted`、`changed`、`checks_submitted`、`checks_deferred_busy`。可附固定分类的失败原因。目标枚举失败时，无法确认的计数为 null。 |
| `last_effective_seq`、`last_effective_at` | 初值 0 和 null。仅在轮末满足下面的有效条件时同时更新。时间供人阅读，验收比较同实例轮号。 |

**计数单位。** `targets` 是本轮计划处理的不同绑定。计划完成枚举后，`targets = fresh + unknown + unattempted + changed`。身份与状态可判定的新鲜响应计入 fresh，包括已确认的禁用状态和按原绑定成功落库的可信 404。实际尝试后仍无结论的计入 unknown，尚未派发的计入 unattempted，处理时已撤销或替换的目标计入 changed。最新绑定会获得新的检查机会。未绑定、Free 和既有缺失记录不计入分母。检测批次占用仅影响检测提交数，已单独成功创建的恢复仍可存在。摘要分别显示新建、复用、从失败重新入队的恢复数，按实际插入或成功状态变更归类，避免把 `err == nil` 一律计为新建。[状态同步](../cmd/server/sub2_import.go#L738) · [恢复复用](../cmd/server/sub2_recovery.go#L438) · [检测批次占用](../internal/store/account_checks.go#L380)

**轮次结果与发布口径。** 对本轮计划全部取得有效观测时记 `complete`。若清单枚举完整、确有零个合格绑定，且应执行的外部发现也成功完成或确认没有合格的发现候选，记 `empty`。有未知、未派发或绑定变更时记 `partial`。存储、清单枚举、必要决策或入队发生非预期错误时记 `failed`，即使此前已有成功读取。人工关闭或服务取消记 `interrupted`。检测批次被占用属于可解释的延期。有效轮是 complete、empty，或至少有一个 fresh 且完成了这些有效观测的后续判定与提交处理的 partial。整轮判定预算耗尽、全未知、failed、interrupted 均不能推进有效轮。子阶段远端取数超时可产生 partial，整轮超时不能借已有计数通过。页面同时显示最近有效时间及最近尝试结果，部分覆盖显示数量，旧接口缺字段显示“未提供覆盖数据”。当前展示过滤和错误提示沿用原界面。[现有检测分支](../cmd/server/sub2_monitor.go#L203) · [现有页面](../cmd/server/client.js#L891)

**发布顺序。** 新版服务和配套脚本在同一版候选验证。候选隔离库保持自动恢复关闭，28082 校验开关与字段形状，旧版兼容副本继续原有验证。正式 18082 即时快照要求开关开启、running 为真、实例标识和契约字段合法，记录该快照的 `scan_seq`。延迟快照要求同一实例、最新已结束轮本身有效且 `last_effective_seq == scan_seq > 即时 scan_seq`。基线后曾成功但最近连续失败时不能靠先前成功放行。重启、缺字段或阻塞即失败。旧工具或旧服务的接口结果仅用于其对应版本的验证。[候选隔离](../scripts/auth-stage-release.py#L319) · [正式验收](../scripts/auth-deploy-release.py#L388)

保留 `--delay-seconds` 作为最早延迟采样时间。到点先读 settings，尚在等待下一轮时每 5 秒轻量轮询，最多额外 135 秒（间隔 60、到期重试 30、扫描 30、余量 15）。使用单调时钟及不超过剩余时限的请求超时。最终一次重新采集现有健康、路由相关检查、错误聚合和重启数，证据中的 settings 必须再次满足同一谓词。记录两次轮号、实例、结果和计数。访问失败或耗尽窗口按现有发布失败流程处理。[延迟采样点](../scripts/auth-deploy-release.py#L395)

## 2. 数据库错误与任务续跑

| 发生位置 | 开发约定 |
| --- | --- |
| 候选枚举、逐账号保护查询、只读版本校验 | 区分明确的 `ErrAccountRecoveryVersionChanged`、账号缺失、账号策略阻断与存储错误。轮预算耗尽、SQLite BUSY/LOCKED 等暂态读错结束本轮或延期，退出服务时按取消收尾。其他账号不增加失败计数。数据库关闭、损坏等真实故障沿现有停派路径。 |
| 领取前的暂态失败 | 仅在 `ErrQueueDeferred` 能证明事务未开始时使用“未领取”语义。已领取任务在副作用前遇暂态读错，应按当前任务、状态、版本条件持久延期。若曾停调或已经保存新凭据，保留原阶段和检查点，确保工作不会滞留在运行态。 |
| 写入、提交或提交后的读回失败 | 以独立短上下文读回任务 ID、状态和版本。已入队或已推进则复用。证明未执行且仍满足条件才再次提交。不确定时保留原任务并记录待核对。远端写回、启用或补偿出现未知结果，须同时核对绑定与远端回执。运行中禁止用启动期整库恢复来解单个任务。 |

改动覆盖自动重试、旧任务分类、执行写前、启用前与延迟复检。任何已领取任务都应有可恢复的持久状态，写入该状态本身失败时使用原有停派和重启核对路径。[暂态读分类](../cmd/server/storage_errors.go#L27) · [事务开始边界](../internal/store/queue.go#L9) · [提交后读回](../internal/store/account_recovery.go#L1232) · [业务版本错误](../internal/store/account_recovery.go#L1149) · [重启恢复](../internal/store/account_recovery.go#L236)

## 3. 绑定快照与远端写入

1. **创建。** 普通和显式恢复将已核对的绑定传入建单操作。复用任务已有的账号、目的地和远端 ID，增量保存绑定行 ID、绑定操作号、绑定凭据版本以及下述关联标记证据。绑定版本与任务的源、结果登录版本分别保存。用一次有条件 INSERT 或同一事务检查 `imported`、本地账号、目的地、远端 ID、行 ID、操作号、版本及现有资格、排他条件。条件失效即返回状态已变。重复请求复用原快照。已有绑定的交付复用完整的冻结证据。显式允许创建的交付可能在导入成功后才首次取得目标绑定。确认导入完成、目标与本次交付的导入操作一致后，将已核对的绑定传入创建交付恢复父任务的事务，再次验证并冻结。重复交接复用同一父任务及原快照。延迟复检产生的子任务在事务中复核并继承父快照。[常规建单](../internal/store/account_recovery.go#L301) · [交付证据](../internal/store/account_delivery.go#L50) · [导入确认后的交接](../cmd/server/account_delivery.go#L208) · [复检建单](../internal/store/account_recheck.go#L208)
2. **核对当前关联。** 恢复使用当前目的地、本地绑定、远端 ID、平台、类型和邮箱；当前远端标记存在时仍核对来源账号。原生历史导入操作号与当前远端操作号不等，本身不构成旧任务阻断理由。新任务将建单前实际读到的远端标记保存进任务快照，旧任务首次继续时补齐当前观测。明确无标记保存为空字符串，尚未观察为 NULL。后续新增、消失或替换均与已保存快照比较，不能用新读数覆盖旧快照。已有明确冻结目标的显式交付继续校验其提交目标。新建 linked 关联仍须完整分页、唯一匹配及详情验证。
3. **覆盖副作用。** 入队和领取后复核，在首次停调、登录、凭据写回、重新启用及失败后补偿停调前复核当前任务和绑定。延迟复检在探测前后校验父任务，涉及清理时还沿用原清理授权。只有可确认属于原任务且仍有本次暂停意图时才允许补偿写。无法证明时保留检查点、公开固定原因供核对。Sub2 当前接口没有原子条件写，最后一次查询到写入之间仍有并发窗口。写后必须读回，响应丢失或归属改变时不得对同一远端 ID 盲目重放。[写前复核](../cmd/server/sub2_recovery.go#L740) · [补偿停调](../cmd/server/sub2_recovery.go#L929) · [延迟复检](../cmd/server/sub2_recheck.go#L100)
4. **旧库与存量。** 可空字段只表示旧版本未记录，不作为人工处置条件。旧任务没有快照、linked 记录没有历史标记时，自动按当前可验证绑定继续；在 SQLite 事务内复核最新任务、当前凭据版本、生命周期与远端 ID 唯一映射后保存快照。旧空目的地只在当前映射唯一时补齐。新快照保存后再换绑仍被拒绝。仅因 `binding_evidence_missing` 被旧实现阻断的任务自动重新分类并进入原退避／续跑流程，不需要人工结清或新建任务。已派发写回但结果未知的任务继续核对原写回标记，不因缺历史字段重放写入。
5. **降级。** 用临时旧库验证升级、重复打开、进行中任务及旧二进制读取。旧 binary 能读取新增列仅证明格式兼容。若仍有依赖新归属校验的待执行任务或复检，禁止由旧 worker 接手这些任务。使用发布系统现有停写备份和隔离副本流程，在确认兼容前保留当前版本诊断。[现有兼容副本](../scripts/auth-stage-release.py#L335)

## 4. 扫描公平性与任务调度

- **扫描周期。** 新周期先用独立预算执行应进行的外部发现，再按目的地枚举 `imported` 且远端 ID 有效的合格绑定，成功枚举后的轻量身份清单固定一个周期，按绑定行 ID 升序。在内存保存清单和下一项位置。首版每轮计划包含本周期尚待派发的所有项，实际派发量受时间预算约束，使用已有 8 个 worker。单一派发者按顺序派送，仅在 worker 实际接收后推进位置。到期未发项留待下轮，已尝试未知项允许下周期重访。并发返回乱序不影响位置。清单形成后新增的绑定进入下一周期，途中替换的旧项单计 changed。周期按不同的绑定及操作版本累计新鲜覆盖，页面分别标明本轮和本周期。重启从新周期开始，不承诺跨连续重启的覆盖率。[固定顺序和现有超时](../cmd/server/sub2_import.go#L765) · [已有检测批内轮转](../cmd/server/sub2_monitor_regression_test.go#L16)
- **状态读取与发现。** 复用受约束的账号身份/可信 404 路径。巡检不取展示名或用量，历史页仍展示。为后台外部账号发现单独限时，每个完整轮转周期至少安排一次，启动首轮也安排。仅在存在合格的未绑定付费账号时请求完整远端列表。分页缺失、身份冲突或重复匹配不建关联，后台持续具备发现能力。分隔已绑定状态与发现预算，某次发现耗尽预算后，已绑定轮转仍有派发机会。清单形成前新发现的绑定可在本周期首轮送检。初始零绑定、当轮唯一新关联且需检测的既有用例必须在同一轮创建检测批次。发现失败仍处理已有绑定并显示发现错误，不能据此报告健康空轮。沿用 100 个检测上限和现有冷却。[发现分页](../cmd/server/sub2_import.go#L785) · [原有外部关联用例](../cmd/server/sub2_monitor_test.go#L340)
- **重试选择。** 扩展现有按到期时间、任务 ID 排序的查询。在 SQL 的 LIMIT 之前限定合格 purpose、需人工处置与工作区待复核等条件。保留同目的地最新任务、旧空目的地唯一归属和账号跨目的地互斥。开关关闭时，显式交付仍可成为到期结果。旧失败首次分类、未来重试被新人工操作或终态撤销、工作区恢复分别保留有界检查及进展位置，不能只查询“已到期”代替它们。[到期查询](../internal/store/account_recovery.go#L742) · [原重试职责](../cmd/server/sub2_monitor.go#L312)
- **worker 公平性。** 单一 worker 按恢复、凭据修复、到期复检三类轮换。成功领取后从下一类开始，某类为空即可检查下一类。任务不可抢占，单类持续有任务时继续工作。三类持续有可领取项时，任一类至多等待另外两次成功领取再获机会。复检队列优先最早到期项，保留 30 秒和 30 分钟的到期语义，设置 API 增加 `recheck_overdue_seconds` 并在页面显示最老逾期待办的等待秒数；空队列为 0，查询失败为 null。[worker 入口](../cmd/server/sub2_recovery.go#L152) · [复检领取](../internal/store/account_recheck.go#L145)

## 产品选择

本次开发基线采用现有账号处置规则。页面注明关闭开关后，普通已排队恢复可能继续执行，显式交付和手动操作依其原有流程执行。

两项建议单独决策。其一，仅对新自动恢复统一应用 5 分钟证据有效期，过期先复检，已有任务按版本与检查点续跑。其二，若需关闭时暂停所有尚未开始的普通自动恢复，则新增持久触发来源，在领取及首次副作用前复核，已停调任务可安全收尾。实施前仍按现有策略区分账号生命周期，保留 `error + schedulable=false` 的已知来源歧义。[现行处置](account-reauthorization-plan-20261123.md#L11) · [已有开关语义](../cmd/server/sub2_monitor.go#L310)

## 开发验收矩阵

以下均是实现后的用例。使用临时 SQLite、模拟 Sub2、受控时钟和本地页面 fixture。

| 负责人 | 场景 | 必须观察到的结果 |
| --- | --- | --- |
| Go / 前端 | 枚举零目标、全未知、部分成功、途中库错、人工关停、批次占用、旧接口 | 空轮与全未知有不同结果。库错和中断不会更新有效轮。占用时检测新提交为 0，独立恢复准确计数。旧页面和旧响应可读。 |
| 发布 | 同轮、重启、缺字段、先成功后失败、等待到期无进展、同实例新有效轮 | 前五种不能通过。最后一种满足最早采样和原有健康检查后通过。候选保持关闭，进程时间与 HTTP 截止时间使用可控时钟。 |
| SQLite / worker | 只读超时和锁冲突、明确版本冲突、库关闭、事务提交后查询超时、远端响应丢失 | 暂态恢复后别的账号继续，真实版本冲突阻止写入，库故障停派。已提交任务按 ID 复用，未知写入没有重复远端副作用。 |
| 状态机 | 历史操作号不同、linked 无历史标记、已冻结后标记增删、重启换绑、复检子任务、失败补偿、首次导入交付 | 历史记录按当前绑定正常继续；已固定的当前身份变化阻断写入。父子任务完整继承当前远端标记，补偿前仍校验；写入未知不重复发送。 |
| 存储兼容 | 旧库含完成、已停调、已写未确认和待复检任务，重复升级、兼容读取、旧快照为空 | 旧任务按当前绑定续跑，不补历史证明；重复接纳复用同一快照。未知写回仍不可重放，旧 worker 不得越过新校验处理待办。 |
| 调度 | 慢队首、乱序响应、前后轮换绑／新增、已占用的检测批释放、持续三类积压、关闭恢复时有显式交付 | 连续运行一个周期内所有稳定绑定获一次请求机会，可响应的尾部项有新鲜观测。占用解除后可入队。三类均获执行机会，排位靠后的合格交付仍可领取。 |

定向回归可沿用下列命令。实现人员将新增的对应场景纳入同一范围，记录精确命令、用时和结果。涉及 schema 与旧版兼容的阶段须另外完成上表的临时旧库演练。

```sh
GOPROXY=off go test ./cmd/server -run '^Test(Sub2Monitor|Sub2Recheck|Sub2AutomaticCheck|Sub2Recovery(SettingsRuntimeStatus|Fresh|Rechecks|DeliveryRetryIgnoresAutomaticSwitch))' -count=1 -timeout=90s
GOPROXY=off go test ./internal/store -run '^Test(AccountRecoveryTaskRecoveryOnRestart|Recovery(CheckpointSurvivesRestart|MigrationAddsCheckpointColumns|QueriesStayWithinDestination)|LegacyRecoveryMigrationLeavesAmbiguousDestinationEmpty)$' -count=1 -timeout=60s
node cmd/server/client.test.cjs
python3 -B scripts/auth-deploy-release_test.py
python3 -B scripts/auth-stage-release_test.py
```

## 开发审查记录

2026-11-30，三位开发审查代理核对了相关源码，并复核修订后的同一份规格。

| 方向 | 本次定稿的关键修订 | 结论 |
| --- | --- | --- |
| Go 与 SQLite 调度 | 外部发现先于周期清单，首次唯一关联当轮可送检。乱序返回不推进未派发位置，回归命令覆盖实际延迟复检。 | 规格通过 |
| 账号状态机与存储兼容 | 首次导入交付在创建恢复父任务的事务中冻结绑定，子任务继承。旧记录按当前绑定兼容，补偿停调仍核对执行中绑定。 | 规格通过 |
| 前端、API 与发布验收 | 区分零目标与全未知，正式进程只凭基线后的新有效轮放行，候选环境保留禁用验证。 | 规格通过 |

实施阶段按验收矩阵提交运行证据。两项产品行为选择沿用本规格所列的现行基线。

## 2026-11-30 最终本地实施

此前实现擅自把尾部扫描改成仅观察、又要求补齐历史归属，未符合用户要求。本次已替换这两项实现，并完成重试和 worker 的公平调度。

| 项目 | 当前行为 |
| --- | --- |
| 扫描 | 绑定 ID 稳定快照；8 个并发读取、每轮 10 秒预算，只有实际接收才推进游标。未派发项下轮继续，结果走正常检测和恢复路径。发现独立 3 秒预算，失败不会耗尽已有绑定的读取机会。 |
| 重试 | 先选同目的地最新任务，再在 SQL 的 LIMIT 前过滤到期、自动开关、显式交付、人工动作及工作区待复核；按到期时间及任务 ID 排序，并保存本轮实际尝试位置；到期时间不变的暂时阻塞项也不会永远占住前 100 条。单项远端核对最多 5 秒，超时按原策略退避。 |
| 独立维护 | 旧任务分类、未来重试撤销、工作区恢复保留独立的有界处理和 ID 游标；每批最多 100 项。自动关闭时显式交付继续。入队事务再次校验任务和持久开关，避免慢响应覆盖用户新选择。 |
| 执行队列 | 单 worker 在恢复、凭据修复、到期复检间轮转，领取成功后让给下一类；空队列跳过，存储硬故障或取消后不再领取下一类。 |
| 旧记录兼容 | 缺失历史字段自动按当前绑定接纳；原生历史操作号不同不再单独阻断。旧 `binding_evidence_missing` 任务自动重新分类、退避后续跑，无需人工结清。 |
| 并发与幂等 | 建单保存实际远端观测，子任务完整继承。写前重读持久任务及绑定，检查唯一映射、最新凭据和生命周期；真正变化阻断，结果未知的写回不重复提交。 |
| 界面和发布 | 展示尝试／有效轮、本轮／周期计数和最老到期复检等待秒数；发布继续要求同实例基线之后的新有效轮。离线诊断工具只读，已移除人工结清和收据写入入口。 |

两项独立产品选择仍沿用既有行为：尚未统一修改新恢复的 5 分钟证据窗口，也未将关闭开关改为暂停所有已排队普通任务。该语义已在页面说明。

### 验证记录

服务端受影响功能定向回归通过，15.960 秒；存储定向回归通过，1.508 秒。范围包括巡检、恢复、交付、复检、凭据修复、历史状态读取、绑定兼容和到期选择。随后受影响存储追加验证通过（0.976 秒），并发 race 验证通过（40.838 秒）；UI 检查通过。新增用例确认慢的前 8 项之后，尾部 3 项能进入检测并创建恢复任务；3 类队列在持续积压下各获得执行机会；旧人工历史门槛能自动解除；并发绑定变化及未知写回仍受保护。

```sh
GOPROXY=off go test ./cmd/server -run '^Test(Sub2Monitor|Sub2AutomaticCheck|Sub2ManualCheck|Sub2Recovery|Sub2Recheck|Sub2Scheduler|RecoveryBinding|RecoveryReadFailure|RecoveryVersionRead|AccountDelivery|Sub2Missing|CredentialRepair|SyncSub2|ListSub2AccountStatuses|Sub2AccountStatus|LoginAutomation)' -count=1 -timeout=110s
GOPROXY=off go test ./internal/store -run '^Test(AccountRecovery|Recovery|LegacyRecovery|LegacyDeliveryRecovery|QueueAccountRecovery|WorkspaceRecovery|Sub2Missing|AccountDelivery|AutoRecoverySettings|DueRecovery)' -count=1 -timeout=90s
node cmd/server/client.test.cjs
python3 -B -c 'import runpy, signal; signal.alarm(30); runpy.run_path("scripts/auth-review-recovery_test.py", run_name="__main__")'
git diff --check -- cmd/server internal/store scripts
```

追加定向验证全部通过：到期游标／事务开始前取消 0.060 秒，复检等待指标 0.054 秒，迟到 404 与 linked 交付 race 4.186 秒，缺失状态存储回归 0.233 秒。404 在同一事务比较观察时的 AUTH 版本和远端 ID 唯一映射；执行期间 AUTH 更新或重复映射不会错误取消当前工作。linked 显式交付核对其远端标记，不拿本地生成的 linked ID 与远端操作号比较。

```sh
GOPROXY=off go test -race ./cmd/server -run '^Test(Sub2Monitor|Sub2Scheduler|RecoveryBinding|RecoveryReadFailure|RecoveryVersionRead|Sub2Recovery(SettingsRuntimeStatus|AutomaticCheckpointRetry|DeliveryRetryIgnoresAutomaticSwitch))' -count=1 -timeout=90s
GOPROXY=off go test ./internal/store -run '^Test(AccountRecovery|Recovery|LegacyRecovery|WorkspaceRecovery|DueRecovery|RecheckOverdue)' -count=1 -timeout=90s
GOPROXY=off go test ./internal/store -run '^TestRecovery(DueWindow|RetryDeferredBeforeTransaction)' -count=1 -timeout=30s
GOPROXY=off go test ./internal/store -run '^TestRecheckOverdueSeconds$' -count=1 -timeout=30s
GOPROXY=off go test -race ./cmd/server -run '^Test(Sub2MonitorTrustedMissingRequiresOriginalVersion|RecoveryBindingLinkedDeliveryUsesObservedOperation|Sub2Missing|SyncSub2|AccountDeliveryFrozenBindingStopsBeforeRemoteWrites)$' -count=1 -timeout=60s
GOPROXY=off go test ./internal/store -run '^TestSub2Missing' -count=1 -timeout=60s
```

最后一次服务端命令中的 `Sub2Missing` 与 `SyncSub2` 是前缀而非完整测试名，受末尾 `$` 限制未额外选中这两类；本命令实际覆盖明确列出的迟到 404、linked 交付与冻结交付测试。历史同步和缺失路径已由此前定向回归覆盖。

独立复审的发现均已修复并获得对应本地测试：快照建单与继承、旧空目的地接纳、写前唯一映射、迟到 404、linked 交付、队首暂态失败和领取前取消。只读诊断工具测试通过，0.42 秒，数据库前后字节一致。此前已通过候选及正式发布脚本的定向用例，本次未再修改其逻辑。

**已有存储格式演练。** 本地旧提交 `873c058` 与上一轮工作树的双版本 store 读取器完成旧库创建、新版两次打开、旧版读取升级副本，四次完整性检查为 ok。仅证明格式／启动迁移兼容，没有运行旧业务 worker。本次沿用相同可空列，当前观察字段保存在原 JSON 内，不新增数据库列。

**范围与剩余限制。** 完整套件已跳过。巡检代码已提交 `6000c71` 并推送 `origin/main`，sys1 已发布 `20261129T180546Z-inspection`；候选、正式 OAuth、有效巡检及最终验收见[发布记录](evidence/20261129T180546Z-inspection/release-result.md)。未注入 SQLite 驱动实际 COMMIT 故障，已覆盖提交后读回与并发状态变化。Sub2 未提供原子条件写，末次校验到远端写入仍有窗口，依靠写后核对及禁止重放约束。游标为进程内状态，重启会重新开始周期；单项任务不可抢占，公平轮转不保证精确到秒执行。
