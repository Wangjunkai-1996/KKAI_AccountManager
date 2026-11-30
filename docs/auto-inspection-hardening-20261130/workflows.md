# 巡检用途确认、暂停恢复与清退展示

适用基线为 KKAI_AUTH `e6227fc` 工作树。本规格交给负责巡检状态机、SQLite 持久化、管理界面与定向测试的开发者。以下状态转换和验收断言已落地，实际实现、验证结果及存量含混超时记录的处理边界见[实施记录](../auto-inspection-hardening-implementation-20261130.md)。下文现有行为描述以规格基线为准。

## 用途确认何时可以发起登录

当前 `processNextInspection` 对自动范围内符合条件的 Plus 异常调用 `CreateInspectionPlanConfirmation`。请求键为 `inspection-<finding ID>-<source version>`，同一处置代与来源凭据复用同一个批次。确认 worker 在 `ClaimPlanConfirmation` 领取，在账号租约和登录槽内检查代理，再由 `BeginPlanConfirmation` 建立登录尝试，最后调用登录服务。持久批次的 `trigger` 只支持 `manual/workspace`，巡检来源由保留的请求键识别。[创建和复用](../../internal/store/inspection_plan_confirmation.go#L13) · [领取](../../internal/store/plan_confirmations.go#L500) · [开始登录](../../cmd/server/plan_confirmations.go#L201)

两条时序需要一起修正。第一，领取后将范围从 `auto` 切为 `observe`，当前 Begin 返回通用 `ErrPlanConfirmationStale`。服务把条目结算为 `canceled/stopped`，下次开启会读回原条目并把 finding 转为 `requires_action`。第二，排队后详情读取失败或出现身份冲突，观察器可能保留原处置代、把观察状态改为 `unverified`。现有 Claim 和 Begin 仍能凭旧绑定启动这次用途确认。[开始事务](../../internal/store/plan_confirmations.go#L533) · [取消分支](../../cmd/server/plan_confirmations.go#L225) · [取消项回到巡检](../../cmd/server/sub2_inspection.go#L108) · [同代保留策略](../../internal/store/sub2_inspection.go#L284)

### 持久化判定和优先级

| 情形 | 领取前 | 已领取、Begin 尚未建登录尝试 |
|---|---|---|
| 条目、批次、租约、来源版本或已有关联尝试与本 worker 不符 | 沿用任务所有权和领取约束 | 保留原有拒绝规则，过期回调不能结算其他任务 |
| finding 已归档或替换、当前成功凭据版本变化、绑定坐标或确认导入状态变更 | 现有失效扫描将排队的旧项置为 `superseded` | 当前批次仍有效时结束旧来源为 `superseded/version_changed`，后续新观察使用其自己的请求键 |
| 身份仍成立，但范围已退出 `auto`、总开关关闭、观察为 `unverified`，或该远端 ID 存在未确认写回 | 保留 `queued/retry_wait`，领取查询略过该项 | 暂缓原条目，写 `retry_wait` 及到期时间，批次仍为 `active`，本次登录尝试数为 0 |
| 巡检观察器已记录真实存储故障，`inspectionStorageFailed=true` | 独立的巡检领取条件略过 inspection owner；其他来源仍按自己的门禁判断 | 服务在调用 Begin 前再次读取该标志，暂缓原巡检项；仅观察器再次成功持久化才能解除此门禁 |
| 原观察重新核实为可行动，范围与总开关允许，未决写回已清除 | 原条目到期即可领取 | 通过所有已有校验后建立一次新尝试。成功走现有 Free、付费、官方终态分流 |
| 管理员对批次执行 Stop | 未开始项按现有逻辑结束为 `canceled/stopped` | 保持 `stopping` 的优先级，暂缓与 Stop 竞态最终也归为 `canceled/stopped` |

1. **Store 开发**在 `inspectionPlanCurrent` 的执行条件增加已核实观察的正向白名单，可复用巡检普通领取中的 `f.state IN ('pending','retry_wait')`。将同一观察条件加到 `validateInspectionPlanSource` 的创建事务，覆盖巡检已读到详情而尚未建批次时观察又变更的窗口。幂等查重命中仍返回原回执，执行权在 Claim 与 Begin 再判。保留 `inspectionPlanIdentityCurrent` 只检查当前处置代、来源版本和绑定身份，因为领取事务会用它永久归档失效项。观察暂不可核实时要保住同一个条目。[两个现有判定](../../internal/store/inspection_plan_confirmation.go#L41) · [过期项处理](../../internal/store/plan_confirmations.go#L470) · [可行动观察状态](../../internal/store/sub2_inspection_work.go#L108)
2. **Store 与服务端开发**在 Begin 同一事务内先保留 `validatePlanWorkTx` 对 running、批次、来源版本和上次 attempt 的校验。该巡检项再一次性读取“身份仍成立”和“当前可执行”两个布尔量，复用 Claim 使用的 SQL 表达式。身份已失效走 superseded，身份仍成立且当前不可执行时返回巡检专用的暂缓结果。真实数据库错误沿现有错误通路返回。服务端将暂缓结算为 `PlanRetryWait`，持久原因建议为 `inspection_confirmation_deferred`、`next_retry_at=now`。领取 SQL 会在条件恢复前跳过，正常 5 秒唤醒即可续跑。在 `finishPlanItemTx` 中将该原因和已有 `auto_recovery_disabled` 一样排除在登录失败重试计数外。前端为新增原因映射“等待巡检条件恢复”。[事务约束](../../internal/store/plan_confirmations.go#L600) · [停止优先和重试计数](../../internal/store/plan_confirmations.go#L631) · [唤醒与轮询](../../cmd/server/plan_confirmations.go#L56)
3. **服务端开发**保留 Begin 成功提交这个授权时点。若登录已经开始，现有 Finish 按 attempt、所属账号、结果主体及来源版本保存回执，随后付费写回、清退仍需分别核对当前授权。巡检加入其他来源已经拥有的确认项时，沿用 `owner_item_id` 只跟随其结果，执行权属于原 owner。暂停巡检只能阻止巡检拥有的登录。[结果保存](../../internal/store/plan_confirmations.go#L657) · [跟随已有 owner](../../internal/store/inspection_plan_confirmation.go#L19) · [付费交接](../../internal/store/inspection_paid_recovery.go#L19)
4. **服务端与 Store 开发**把观察器存储健康状态接到独立的确认消费者。当前 `inspectionStorageFailed` 仅在 `processNextInspection` 与汇总中读取，已入队的巡检确认不受其约束。给 Claim 增加显式的 `inspectionDispatchAllowed` 布尔输入，在 SQL 的 inspection 分支与既有 `autoEnabled`、`inspectionPlanCurrent` 相与；调用方及定向 fixture 同步传入。不能改通用 `autoEnabled` 来代替，否则会改变 workspace 等其他来源的权限。服务持有账号租约和登录槽、完成可能耗时的代理检查后，在调用 Begin 前再读取一次存储健康标志；不可派发时按 `inspection_confirmation_deferred` 暂缓且不增加登录失败计数。该内存标志不进入 `inspectionPlanIdentityCurrent`，也不把旧项改成永久失效。此门禁针对 inspection owner；巡检跟随的 manual/workspace/image owner 保留自己的规则。Begin 已提交的 attempt 继续保存真实结果，观察器存储故障不能丢掉回执。确认服务不自行清除此标志，也不因恢复接口成功而重置其他暂停状态。[现有标志读取](../../cmd/server/sub2_inspection.go#L35) · [独立确认循环](../../cmd/server/plan_confirmations.go#L56) · [代理与 Begin](../../cmd/server/plan_confirmations.go#L184)

**健康门禁的时序。** 新实例将巡检健康状态初始化为未确认，启动确认 worker 之前即生效。实际实现使用 `inspectionStoreReady=false`，与表示真实故障的 `inspectionStorageFailed` 共同决定派发许可，避免将正常启动误报为存储故障。第一次成功的本地清单发布且本轮无真实存储故障后才改为健康；不要求 Plus 等待全量末页，Free/清退和范围 API 仍使用各自的完整清单门禁。旧实例的完整快照或仅重启不能替代新实例的成功发布。使用一个共享的短互斥锁，保护观察器对健康标志的所有变更，以及确认服务的“最后检查健康 → Begin 事务提交”整个区间。领取时传入的布尔量只是初筛，不能代替最后检查。若故障先发布，Begin 不得创建 attempt；若 Begin 先提交，后续故障不取消它的结果保存。持锁期间不做代理、HTTP 或 OAuth，也不复用覆盖整页网络读取的 `inspectionMu`。观察器先结束失败 SQL／事务并释放数据库资源，再取得健康锁，避免与 Begin 的健康锁→数据库顺序形成死锁。测试 fixture 通过成功发布或明确的健康初始化辅助建立前置，不能用旧快照冒充启动确认。[服务结构](../../cmd/server/sub2_recovery.go#L64) · [启动确认循环](../../cmd/server/plan_confirmations.go#L56)

**重启和预算。** 使用现有任务状态、请求键和表结构。活动的 `queued/running/retry_wait` 条目直接采用新判断。`RecoverPlanConfirmations` 继续先核对实际 attempt、账号资格和身份。已经开始的尝试按原结果收尾，批次进入 `stopping` 时沿用原 Stop 优先级。

- 首次 Claim 后尚未 Begin，且 `attempt_id=0`、该条目无关联登录历史时，以暂缓原因恢复为 `retry_wait`，不增加 `retry_count`。范围仍为 observe、总开关关闭或观察待核实时，可以原项回队等待。
- 已有失败或中断 attempt 的条目再次 Claim 时，旧 attempt 和 `next_retry_at` 仍在，新的 Begin 才会在同一事务替换 attempt 并清空到期时间。重启遇到同一 item／账号的可重试 `failed` 或已结算 `interrupted` attempt、且 `next_retry_at` 仍有值时，保留已结算的原因、到期时间和计数，恢复为 `retry_wait`。结算时显式跳过计数自增，仍沿用 `finishPlanItemTx` 的 Stop 优先级。
- 新 Begin 后的 attempt 应有空的 `next_retry_at`。已有成功 attempt 按原结果收尾，未结算的失败或被启动恢复标为 `interrupted` 的新 attempt 按原逻辑分类及计数。读取不到、归属不符或状态不明确时保留原核对规则，不清空关联来绕过重试预算。新代异常或新来源版本走正常建单流程，切换执行范围继续遵守完整清单门禁。[重启处理](../../internal/store/plan_confirmations.go#L743) · [Claim 保留原 attempt](../../internal/store/plan_confirmations.go#L513) · [Begin 更新 attempt](../../internal/store/plan_confirmations.go#L585) · [中断标记](../../internal/store/store.go#L554) · [范围 API](../../cmd/server/sub2_inspection.go#L550)

### 存量错误取消的明确恢复入口

已持久化的 `canceled/stopped` 不能在升级时一概复活。显式 Stop 在活动批次上持久化 `stopping/stopped`，旧 scope stale 通常产生 `completed` 批次中的 `canceled/stopped`；但旧 Stop 对已经 completed 的调用没有另记停止意图，来源、当前 finding 和 completed 状态都不能证明管理员从未要求停止。因此本次已交付下面的**新增恢复 API**，由管理员逐项明确表达重新排队意图，不做自动全量迁移，不要求新增管理页面。

- **核对入口。** GET `/api/account-recovery/inspection` 的当前明细行新增可选 `confirmation_batch_id`，指向该 finding 原巡检请求键的批次；只跟随其他 owner 时不得把 owner 的批次冒充可恢复的巡检批次。旧 completed 批次不会出现在 active 集合中，必须能由这个增量字段发现，不能仅提供 `confirmation_item_id`。调用者先核对当前行，再 GET `/api/plan-confirmations/{batchID}` 读取精确批次。后者在现有响应上为巡检批次追加可选 `inspection_resume` 对象，字段为 `destination`、`finding_id`、`generation`、`item_id`、`source_version`、`expected_updated_at`、`eligible`、`block_reason`。`expected_updated_at` 是目标 item 持久化 `updated_at` 的毫秒整数，不能使用响应时间代替。当前批次 DTO 尚未暴露这些核对信息；必须实现此增量响应，不能要求调用者猜 ID 或直接修改数据库。该对象只含身份坐标、版本和原因码，不返回密码、令牌或代理认证资料。GET 的 eligible 只是当前提示，POST 在事务内重新校验；它表示可重新排队，observe、总开关关闭、unverified 或内存存储故障门禁本身不构成永久拒绝。
- **提交入口。** POST `/api/plan-confirmations/{batchID}/resume-inspection` 仅接受上述前六个必填字段，`destination` 为非空目的地字符串，其余为正整数。复用既有管理员认证与来源限制、32 KiB JSON 对象限制、重复／未知字段拒绝、尾随数据拒绝以及无查询参数约束。未授权请求不得读写状态；方法、路径和请求体错误沿用现有 400/404/405/413/415 规则。[现有路由与请求体校验](../../cmd/server/plan_confirmations.go#L375)
- **恢复资格。** 请求 destination 必须与当前配置目的地一致。同一事务内核对路径批次及全部期望坐标，request_key 必须严格等于 `inspection-<finding_id>-<source_version>`；batch 必须 completed，且仅有一个 accepted、`canceled/stopped` 的 inspection item，无 `owner_item_id`。当前 finding 必须仍是该目的地／账号／代次，满足 `inspectionPlanIdentityCurrent`，账号非官方终态／废弃且仍具登录资格，沿用巡检创建／Begin 对 outside_scope 使用 `inspectionPlanCredentialsReason` 的现有特例；原绑定和当前成功凭据版本不变。该远端 ID 无 dispatched/unknown 写回，同账号没有另一 active 确认 owner 或活跃普通恢复任务，finding 的 `owner_task_id=0`。item 的 `updated_at` 必须等于请求值。attempt=0 仅在不存在关联登录历史时可接受；否则只接受同账号、同 item 的明确 failed、retryable attempt，且依据其持久错误码和现有重试策略仍可重试。特别保留 `auth_page_timeout` 已有上限，按已经发生的失败和现有计数判断下一次是否仍获准，不能再次把旧失败计数或把待发尝试提前算作失败；不能通过恢复接口重置预算，也不能凭 retryable 一项忽略已耗尽的策略。成功、运行、不明、失配或不可重试 attempt，stopping/stopped 批次、别的来源、绑定已变化及真正人工处理原因均拒绝。不能把 `inspectionPlanCurrent` 整体作为恢复资格，因为暂时处于 observe、关总开关或 unverified 的合格旧项也应先回队等待。
- **原子写入。** 复用现有 SQLite 事务，将原 batch 置 active、清除 finished_at，将原 item 置 retry_wait／`inspection_confirmation_deferred`、next_retry_at=now、清除 finished_at，并令 updated_at 至少大于旧值 1 ms。保留请求键、batch/item/finding ID、代次、来源版本、attempt 关联和全部历史计数，不新增登录或恢复任务。finding 的 `task_state` 只接受 pending、retry_wait，或因 `task_reason IN ('stopped','purpose_confirmation_stopped')` 进入 requires_action。前两种保留原任务状态。第三种改为 retry_wait／`purpose_confirmation_pending`、next_retry_at=now，并递增 claim_version 使旧回调失效。其他值返回冲突。观察 state/reason、绑定证据和历史 attempt 均保留，任一条件或写入失败全事务回滚。提交后仅唤醒既有消费者，由普通 Claim/Begin 再判实际执行权。
- **回执与冲突。** 首次成功返回 200 和现有 batch 响应；批次不存在返回 404；坐标、时间戳、状态、owner、attempt 或预算冲突返回 409，附不含敏感数据的 `block_reason`；真实存储失败返回 503。相同旧请求重复提交返回 409，调用方重新 GET 核对已恢复状态，不自动换新时间戳再提交。这样无需新增幂等表，也不会创建第二个任务。内部 `CreateInspectionPlanConfirmation` 同键复用仍返回原 batch；公开 Create API 继续拒绝 inspection 保留键。为保证 Stop 竞态，仅对上述 inspection 单项 `completed + canceled/stopped` 候选，扩展既有 Stop：再次 Stop 要持久化 batch=stopped 并推进 item.updated_at。Stop 先提交则恢复失败；恢复先提交则 Stop 按 active 批次规则取消；已 Begin 的登录仍按既有 Stop 规则保存结果。其他已完成的成功／失败回执沿原逻辑，不被新接口重开。[批次状态收敛与 Stop](../../internal/store/plan_confirmations.go#L421)

此接口可经已认证的运维 HTTP 调用逐项使用。遇到不符合条件的记录，返回明确阻塞原因并保留原记录，沿既有新代重新观察、原 owner 收尾或人工处理流程继续；不能为凑恢复数量改写账号终态、解除生图暂停、抹掉失败历史或重置计数。

## API 与管理页面

**Plus 身份待核实。** `inspectionRows` 组装 `category=plus`、最新观察 `f.State=unverified` 的行时，主状态使用 `unverified`，原因使用原始 `f.ObservationReason`。查询的 `f.Reason` 可能取自旧 `task_reason`。当行中还带有用途确认项时，可以提供 `confirmation_item_id` 供追踪，确认项的状态、原因和重试时间不得盖过本次观察。若同时有未知写回，主状态仍优先 `write_unknown`，原回执可追踪，按该当前行计 `blocked=1`，未决回执数量继续单列。分类计数与显示优先级分开：当前底层观察 `f.State=unverified` 或现有投影得到 `row.State=unverified`（如确认／任务读取失败）均计 unverified，其余才计 classified；不能因 write_unknown 覆盖主状态就把身份待核实的观察改计已分类。单个身份冲突的当前异常贡献 `errors=1, unverified=1, classified=0`，即使叠加未知写回亦不变；无未知写回时明细直接显示原始冲突或不可读原因。完整盘点始终满足 `errors = classified + unverified`。[两个原因字段](../../internal/store/sub2_inspection.go#L243) · [行组装](../../cmd/server/sub2_inspection.go#L330) · [未决写回优先级](../../cmd/server/sub2_inspection.go#L375)

**清退等待核对。** 清退派发计数已达 4 次又需要继续派发时，持久阶段为 `review_required`，原因为 `dispatch_budget_exhausted`。当前异常的主状态已经携带该阶段。服务端在 `inspectionSummary` 的当前行统计中将它计入 `blocked` 一次。活动清理仍按 `pending/pause_dispatched/delete_dispatched` 计数，`completed` 由可信回执单列。历史行可查看阶段和原因，只对当前异常累计 `blocked`。一个已分类异常可以同时是一个阻塞项。保留完整盘点恒等式 `errors = classified + unverified` 和未完成盘点的 `counts=null`。[派发预算](../../internal/store/inspection_retirement.go#L199) · [当前行汇总](../../cmd/server/sub2_inspection.go#L446) · [清理与生图历史](../../cmd/server/sub2_inspection.go#L487)

**客户端开发**保留两个 GET 接口 `/api/account-recovery/settings` 与 `/api/account-recovery/inspection` 现有 JSON 字段和状态值；上节对 inspection 明细的 `confirmation_batch_id` 和 batch GET 的 `inspection_resume` 均为增量字段，不改变现有调用者读取的字段。渲染行时，仅当主状态及 `cleanup_state` 均为 `review_required`，复用 `inspectionCleanupLabel` 的“等待核对删除结果”。避免同一行重复显示同义主标签和清理分项，同时保留清退原因、下次复查时间和独立的生图状态。遇到 `image_state=review_required` 仍显示个人账号核实文案。总览“需要核实处置条件”复用现有 `blocked` 字段。[清理文案](../../cmd/server/client.js#L956) · [总览](../../cmd/server/client.js#L963) · [分页明细](../../cmd/server/client.js#L1023)

## 实现后的验收

用临时 SQLite、可控的本地登录替身和已有前端 fixture。直接安排调用顺序，避免依赖定时 sleep。API 用例通过正常 GET/PUT/POST，构造恢复范围前先记录同进程的完整盘点；恢复端点经真实管理员中间件测试，不只直调 handler。

| 场景 | 必查结果 |
|---|---|
| 同一个巡检项分别在领取前、领取后 Begin 前、暂缓结算后切到 observe，再切回 auto | 暂停期间该项调用 OAuth 为 0、无新回执，已领取项进入 retry_wait，登录重试预算相同。恢复后原 batch/item 可领取，记录一个新 attempt，重复轮询不重复登录 |
| 领取前及领取后各注入一次 `Binding=nil, State=unverified`，原因取详情超时与身份冲突；稍后重新观察同一绑定 | 原 finding ID 及代次保留。即使仍持有已领取 work，Begin 也不能创建新的登录尝试。原观察恢复后沿原键续跑。另测真实换绑或版本变化后旧项 superseded |
| 处置表仍显示旧任务原因，同时 Plus 确认项已排队或已有 owner；最新观测身份冲突，另测叠加未知写回 | 无未知写回时明细主状态和原因为 `unverified/identity_conflict`；叠加时主状态 write_unknown、blocked=1、未决回执单列且可追踪。两者均贡献 errors=1、unverified=1、classified=0，不重复计阻塞；另保留任务／确认读取失败投影为 unverified 的分类用例。同账号已有其他来源的 owner 可沿自己的规则执行 |
| 显式 Stop 与暂缓结算交错、升级读取既有 canceled/stopped、暂停时进程重启 | Stop 收敛为 stopped，切回 auto 或重启后不复活。重启遇到已有成功 attempt 按原回执收尾。活动暂缓项只在观察恢复、范围允许后继续 |
| inspection owner 在第一次或再次 Claim 后、Begin 前重启；对照已新建 attempt 的中断与成功 | 无 attempt 项先回队，再次 Claim 前已结算的失败／中断项保留原因和到期时间。连续 Claim 后中断不增加计数。新 Begin 后未结算的 attempt 按真实结果处理，成功沿原回执收尾，中断退避按原逻辑仅计一次 |
| 观察器真实 SQLite 写失败时，分别存在排队确认、已领取且处于代理检查中的确认、已经 Begin 的确认 | 前两项新增 OAuth 为 0，原键及计数保留；已 Begin 项正常 Finish。manual/workspace/image owner 仍按各自门禁。用通道分别安排故障先发布／Begin 先提交，断言授权边界无检查后竞态；另一详情仍阻塞时故障标志也已发布。故障后重启、首次发布前仍不能启动巡检确认，成功发布后原项可继续 |
| 旧 completed/canceled/stopped 的合格项，从当前明细 confirmation_batch_id 发现批次，GET 取得 resume 坐标后 POST；分别保持 observe、关总开关或 unverified | active 集合不包含旧批次时仍可完成核对；无自动迁移；显式恢复同一 batch/item/finding，requires_action/stopped 的关联 finding 一并回队，暂时执行门禁继续有效；条件恢复后只产生一次登录。内部 Create 同键返回原批次，公开 Create 不允许伪造 inspection 键；重复 POST 冲突但不重复副作用 |
| 恢复 API 未认证、畸形体、伪造目的地或来源、旧 updated_at、并发 Stop、其他 owner；事务中途写失败 | 未授权/非法请求无写入；业务冲突 409；写失败 503 且整体回滚。Stop 先后两个时序都不被陈旧恢复请求覆盖。stopping/stopped、成功/运行/不明/不可重试 attempt、已耗尽预算、绑定变化、未知写回保持原样；GET 和错误体不含凭据 |
| 暂缓恢复和显式存量恢复后，OAuth 分别返回个人 Free、原工作区付费、官方终态、真实密码/MFA 交互；包含跟随 manual/workspace/image owner | 保留原四种分流。Free 个人新凭据不覆盖旧 Sub2 绑定，生图供应与旧绑定清退独立；官方终态清理凭据并退出供应；真实认证交互保留具体原因。共享 owner 只做一次 OAuth，巡检只跟随结果 |
| paid 确认已成功，观察器先运行／执行器先运行、写前重启、远端身份或调度变化、写回响应丢失 | 复用原 OAuth 结果写原绑定，不重登、不以新 token 本地探测代替远端修复；健康远端或人工暂停禁止旧任务写入；未知回执核对原操作，最终已恢复仍须正确绑定两轮延迟复检 |
| 一个当前 Free/清退异常用尽派发预算；同时构造同账号旧清理代和独立生图状态 | 该当前行 `classified=1, blocked=1`，其对 `cleaning/cleaned/interaction` 的贡献均为 0。历史代不重复计阻塞。前端显示“等待核对删除结果”和原因，生图分项按各自状态显示。完整性未知时统计仍显示未知 |

在已有 `TestInspectionPlanConfirmationPauseBeforeBegin` 中更新期望的错误分类，扩展同键恢复断言。扩展 `TestInspectionPlanConfirmationRecoversInterruptedPaidAccount` 覆盖首次 Claim 和退避后再次 Claim 的重启预算。为 Claim 后到代理检查结束前的时序新增服务测试 `TestInspectionConfirmationExecutionGate`，假登录器计数，在代理检查替身中改变 scope、写入未知观察或设置真实存储失败标志。拟新增 `TestInspectionConfirmationResumeAPI` 覆盖上述 GET 扩展、认证、字段校验、冲突、重复请求、Stop 竞态和事务回滚。现有 API 明细可扩展 `TestInspectionDispositionAPIDistinguishesCurrentFromHistory`，前端复用巡检明细 fixture。`TestInspectionAutoConfirmsPurposeBeforePaidRecovery` 补暂缓及恢复前置，共享 owner 补结果交接。`TestInspectionPaidConfirmation` 全部现有定向用例保留，包含结果复用、写前变更、重启、身份和丢回执。以下为开发完成后的定向命令，新用例须实际定义并执行。[现有暂停覆盖](../../internal/store/inspection_plan_confirmation_test.go#L165) · [既有重启用例](../../internal/store/inspection_plan_confirmation_test.go#L192) · [用途分流集成测试](../../cmd/server/sub2_inspection_plan_test.go#L14) · [API 明细测试](../../cmd/server/sub2_inspection_api_test.go#L124) · [客户端断言](../../cmd/server/client.test.cjs#L626)

```sh
GOPROXY=off go test ./internal/store -run '^Test(InspectionPlanConfirmation|PlanConfirmationReceiptOwnershipAndStop|PlanConfirmationFinishAtomicityAndStop)' -count=1 -timeout=60s
GOPROXY=off go test ./cmd/server -run '^Test(InspectionConfirmationExecutionGate|InspectionConfirmationResumeAPI|InspectionDisposition|InspectionAPIManifestAndUnknown|InspectionPaidConfirmation|InspectionAutoConfirmsPurposeBeforePaidRecovery)' -count=1 -timeout=90s
node cmd/server/client.test.cjs
```
