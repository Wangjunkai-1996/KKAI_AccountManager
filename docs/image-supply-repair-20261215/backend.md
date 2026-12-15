# 登录失败与移出确认

[方案总览](README.md) · [接口契约](contract.md) · [同步与对账](reconciliation.md) · [页面展示](frontend.md) · [验收](verification.md)

本页定义拟实现的无人值守规则。登录失败、移出申请、目标确认分别记录。本次操作停止后即结束，不派给人员、不等待操作、不自动重开。停止重试本身不授权移出。

## 基线与变更范围

- 主线 `104acfe` 的 [RecordImageLoginFailure](../../internal/store/image_supply.go#L235) 会因部分明确拒绝或同一操作两次有记录的安全验证失败而废弃主档并触发永久移除。[旧验收记录](../image-batch-login-progress-20261212/verification.md#L12) 描述这一历史规则，已完成的退役记录保留原义。
- 草案 `80795e1` 的 `cmd/server/image_supply.go` 第 340–358 行对直登任务共用一个移出分支，覆盖返回 `PlanRequiresAction` 和达到次数上限的失败。`internal/store/image_supply.go` 第 1714–1726 行在入队时即记为已移出。原登录任务被取消，失败证据仍可能是 `unknown`。
- 本次保留草案中两个场景的业务边界。达到安全验证停止条件时由系统结束本次操作。仅具备本轮明确邮箱验证证据的直登失败允许申请非永久移出。该范围仅适用于生图供应，不修改其他渠道的账号生命周期。

## 失败裁决顺序

[loginFailure](../../cmd/server/image_supply.go#L315) 传递规范化的错误码、阶段、状态及是否可重试。[executeLogin](../../cmd/server/image_supply.go#L263) 的 `credentials_missing` 和 [`credentials_incomplete`](../../cmd/server/image_supply.go#L298) 直接结算，须走同一停止判定。两者缺少同轮网页登录失败证据时记 `unknown`，不得从上次失败补证。账号忙、关停中断、来源变化和存储故障仍按各自路径处理。

| 条件 | 本次操作与绑定 | 可产生的移出任务 |
| --- | --- | --- |
| 任务已被替代、领取代次失效、输入被修改或管理员已变更意图 | 返回过期结果，保留新状态 | 无 |
| 当前账号有经核实的官方删除或停用证据 | 继续由 [RetireImageLoginAccount](../../internal/store/image_login_terminal.go#L14) 独立校验身份、版本并结算 | 沿用永久移除及 `retirement` |
| `direct_image` 同一操作第二次有效安全验证失败 | 自动停止，原操作仍为 `current`，不可调度 | 无 |
| `direct_image` 本轮确认 `email_verification_required`，阶段为 `email`，不可重试且无临时响应或冲突证据 | 原操作保留失败，绑定进入 `removing` | 仅一项自动、非永久移出 |
| 原有 `auth_free` 的 `account_unavailable` 符合一次性自动核对条件 | 保存原登录结果，按下文独立核对。次数已用尽时自动停止 | 无 |
| 其他失败，包括输入错误、身份冲突、普通 401、超时及网络错误 | 沿用已有有限等待。命中保护、确定失败或预算耗尽时自动停止 | 无 |

仅用同一账号、同一操作下去重的 `image_login_failure` 事件计算挑战次数，要求阶段 `challenge` 且代码 `cloudflare_challenge`。首次仍遵循已有等待规则。总尝试数只约束总预算。先超时再遇首次挑战，计数为 1，预算用尽时自动停止。中断、重复回调和其他操作的事件均不增加本次计数。

邮箱验证正例应提供真实结构的合成证据。只有 `PlanRequiresAction`、错误文案、无阶段的分类桩、错误阶段、可重试标志或临时 HTTP 响应均不足以移出。除已核实的官方终态外，上表各分支均保留 AUTH 主档及登录资料，不授予 Sub2 清理权限。

## 事务与竞态

1. 在同一数据库事务内复用 [checkImageTaskTx](../../internal/store/image_supply.go#L1462) 的身份及修订检查，核对源和目标实例、绑定、操作、管理修订、输入版本、领取代次、当前 `running` 的未发送 `login` 任务及 `active` 意图。`credentials_missing` 的本地停止须能处理[缺少登录资料](../../internal/store/image_supply.go#L1510)本身。移出仍须完整校验任务和最新成功版本。直登的通用校验允许普通登录历史前进，旧失败不能据此移出更新后的绑定。
2. 复用 [登录证据](../../internal/store/image_login_progress.go#L69) 和现有按操作、尝试去重的生命周期事件。仅在本轮开始和失败证据匹配时写入最终 `outcome=failed`，保留原原因、时间和挑战计数。证据缺失或相互矛盾时以 `outcome=unknown` 自动停止，禁止移出。重复提交不得覆盖先前结论或重复计数。
3. 停止分支复用 [SettleImageTask](../../internal/store/image_supply.go#L1635) 的条件更新和失败结算，与停止标记一次提交。移出分支在原任务仍有效时通过 [enqueueImageTaskTx](../../internal/store/image_supply.go#L574) 生成新操作，保留原任务的 `canceled`、`superseded` 关系与失败证据。提取事务内共用逻辑，禁止先提交停止再申请移出。
4. 将新任务 ID、操作 ID、实际管理修订写入原任务的 `login_progress_json.pool_removal`。沿用 4096 字节上限，旧 `login_progress_json.removal` 专供永久退役。失败结算、移出任务、关联及申请事件共同提交，任何一步失败全部回滚。入队只记申请中，提交成功后再唤醒控制任务。网络请求不进入数据库事务。

**本轮同时触发熔断时仍须完成本地结算。** 保留[原熔断计数](../../internal/store/image_supply.go#L325)和去重，已计数或已熔断只跳过重复计数。达到停止条件时把失败、熔断变更和停止标记同事务提交。仅本地收尾复用 `checkImageTaskTx` 的非写出校验，保留领取代次、输入和意图检查，避免[再次检查](../../cmd/server/image_supply.go#L324)把本轮熔断转成 [`retry_wait`](../../cmd/server/image_supply.go#L226)。熔断继续约束后续调度，不解锁、不追加尝试，也不授权移出。

现有[控制协议](../free-image-supply-development-20261129/contract.md#L37)允许非永久移出沿用 `operator_remove`。本地须保留 `automatic=true`、`permanent=false`、原失败来源和精确关联。管理员移除、付费计划移除或官方退役都不能用作本次自动移出的证据。

## 无人值守停止

未交付的登录任务自动结束时在 `login_progress_json` 持久化 `stopped=true`，对外投影为 `receipt.login_progress.stopped=true`。沿用 `task_state=review_required` 兼容存储，清空 `next_retry_at` 和本次临时载荷。该操作在批次内直接计为已结束。受控移出与永久退役单独结算。旧数据缺少标记时按原规则读取，禁止仅凭 `review_required` 批量改判。进度损坏、版本矛盾时阻止该操作续办，不能将解析失败当作放行依据。

- **读取**　[imageLoginReceipt](../../internal/store/image_batch_login.go#L333) 和 [currentImageTask](../../internal/store/image_supply.go#L804) 对停止操作固定返回 `required_action=none`。批次同时返回 `retry_allowed=false`，清单当前任务返回 `image_supply.current_task.stopped=true`。在 `retryImageLogin`、`imageActions` 和实际动作入口共用停止判定，关闭重试及关联修复入口，保留独立的暂停、移除和终态保护。
- **写入**　[submitImageLoginRequest](../../internal/store/image_batch_login.go#L427) 同键同内容仅返回原回执，同键不同内容仍拒绝。换键重试旧操作、直接请求 `retry` 或经[资料修复](../../internal/store/credential_repair.go#L230) 衔接旧操作同样不得重新入队。独立的新业务请求按原准入和修订校验处理，不能改写旧结果。
- **资料修复**　[ReconcileImageCredentialRepairs](../../internal/store/credential_repair.go#L380) 目前会将 `review_required` 映射为 `requires_action`。先识别精确关联的自动停止任务。仅对仍指向该任务、修订未变的生图续办记录，复用其终止态 `canceled`，清空 `manual_action` 和下次重试时间，原因写「本次生图任务已自动结束」。保留已保存的资料，避免套用「已被后续操作替代」的旧说明。核对重复运行、重启和迟到结果都不会改写后续修订或其他业务流程。
- **后台**　[enqueueImageAccountReviewsTx](../../internal/store/image_supply.go#L1704) 的即时调用与扫描都排除停止操作。开关变化、完整同步、自动补偿、[套餐变更](../../internal/store/image_supply.go#L625)、重启恢复和任务领取均不能让停止操作重新执行。保留现有绑定，避免被当作未接入账号回填。新控制意图和停止标记按操作及修订区分，避免误伤其他任务。

### 普通 Free 的一次性核对

[enqueueImageReviewTx](../../internal/store/image_supply.go#L2029) 为 `review` 创建独立任务和操作，与原 `login` 共用管理修订。本节只处理 `auth_free` 因本地 `account_unavailable` 发起的核对。入队时关联原登录任务和操作 ID。首次符合条件时保留原登录证据及既有核对资格，不能提前写停止标记阻断这次核对。核对期间原登录无待办、无重试入口，关联资料续办也不能派生待办。

- [CreateImagePlanConfirmation](../../internal/store/image_supply.go#L2054) 跟踪原核对或已加入的同账号、同来源版本的拥有者。仍在处理时沿用已有等待。核对成功且已有后继任务时保留后继。后继登录再次失败且核对次数用尽时，只结算该次登录，不再发起核对。
- 核对最终失败或结果无法确认且无后继时，按领取代次结算当前 `review`，在该任务的 `result_json` 追加 `stopped=true`、结束时间和安全原因。同一事务结束精确关联的原登录，保留原证据并写入登录停止标记。两项均清空重试时间，关闭生图待办、资料续办和重试入口。不得按共用修订批量改写、补造失败事件或移出。
- 仅由生图发起的[核对项](../../internal/store/plan_confirmations.go#L642)在正常结算和重启恢复时，将原本需要处理的终止失败归为 `PlanFailed`，保留原因。共享核对只读取拥有者结果，不改写其他流程。
- 因失败或无法确认而自动停止的核对作为当前任务时返回 `image_supply.current_task.stopped=true`。批次请求若以 `already_running` 精确关联该核对，返回 `task_phase=review`、可选布尔 `receipt.task_stopped=true`、`required_action=none` 和 `retry_allowed=false`。该回执的 `login_progress` 为 `null`，未发生的 `login`、`apply`、`verify` 均为 `skipped`。关联原登录的请求仍按原登录证据返回。

## 旧任务和发送前保护

[ClaimImageTask](../../internal/store/image_supply.go#L1415) 在自动供应关闭后仍可能领取移出任务。[旧重试](../../internal/store/image_supply.go#L1323) 能把原任务改为 `automatic=0`，也能沿用原意图创建新任务。对直登、非永久的 `operator_remove` 逐项核实最初来源，包含标志已被改写的任务。仅凭自动标志、存在动作回执或收到 `retry` 请求都不能认定为独立的管理员移除。

- 管理员移除须有独立可核实的原始 `remove` 指令，精确指向同一绑定和操作。自动移出须有精确 `pool_removal` 关联和原始失败依据。来源缺失或相互矛盾时保留原记录并自动隔离，禁止按原因猜测来源、回填历史或批量取消。
- [现有动作回执](../../internal/store/image_supply.go#L1361)只保存请求摘要和有效任务引用，不能独立区分原始动作。新版本在首次受理明确的 `remove` 时，随该回执在同一事务内持久化不可改写的动作类型，用 `effective_task_id` 核对绑定和操作。重放不补写历史来源，`retry` 回执不能作为独立指令。需另建重试任务时保留可追溯至原指令的关联，不能把重试记作新的移出授权。
- 对未发任务，在重试改写前、领取及 [MarkImageTaskSent](../../internal/store/image_supply.go#L1616) 事务中复核来源、修订和意图。自动移出还要核对原输入版本和最新成功版本。证据不足或已失效时阻止发送并移出可领取集合，记录固定原因。禁止通过重试重建、改写来源或反复占用队首。
- 已标记发送、结果不明或已被替代的候选只读核对原操作。失去依据时禁止补发、删除任务或自动恢复绑定。无证据时保持隔离，后续仅按系统取得的精确证据更新历史，不产生待办。重启后再次执行相同检查，保留独立的管理员指令和永久退役流程。

## 查询与确认

### 原操作和时间线

[动作重放](../../internal/store/image_supply.go#L1269) 和[批次重放](../../internal/store/image_batch_login.go#L470) 按原请求的 `effective_task_id` 取回原操作。[imageOperationHistory](../../internal/store/image_task_history.go#L73) 按该操作的停止证据返回可选布尔 `operation.stopped`，保留原阶段、原因和 `operation_outcome`。即使后来被替代或重新接入，也不得从当前绑定推断旧操作的停止或成功。响应附带的 `image_supply.current_task.stopped` 只描述当前任务。

[imageLoginTimeline](../../internal/store/image_login_progress.go#L301) 在兼容状态的等待逻辑之前处理停止。仅对未交付的 `login`，当 `login_progress.stopped=true` 时按原证据显示 `login=failed` 或 `login=unknown`，两者均为 `apply=skipped`、`verify=skipped`。不补造浏览器步骤和时间，不覆盖已发送、已验收、复用绑定或独立核对的历史。

### 非永久移出

在 [imageLoginReceipt](../../internal/store/image_batch_login.go#L333) 和 [projectImageLoginProgress](../../internal/store/image_login_progress.go#L241) 中按原操作关联投影可选的 `receipt.login_progress.removal`。无关联时省略对象。保持原 `outcome=failed` 和失败原因，非永久移出不生成 `retirement`。字段语义见[接口契约](contract.md)。

| `state` | 依据 | `removed_at` |
| --- | --- | --- |
| `pending` | 精确关联有效，任务仍待执行或等待确认 | `null` |
| `confirmed` | 同一来源、目标、账号及绑定下，关联任务 ID、操作 ID 和修订全部一致。自动非永久移出已发送，目标回执为 `removed`，接受和生效修订均等于该任务修订 | 首次有效确认的 UTC 时间 |
| `unconfirmed` | 已有关联但记录损坏、关联不匹配、任务被阻止或最终无法确认 | `null` |

复用 [ReconcileImageAccount](../../internal/store/image_supply.go#L1790) 和 [ReconcileSupersededImageTask](../../internal/store/image_task_history.go#L160) 的精确回执与归档机制。首次确认只记录一次。迟到的匹配回执可补齐历史，不能覆盖新绑定。普通 404、列表缺项、同账号其他移除、旧快照及更高修订均不能确认本次移出。新状态与历史结论在[页面展示](frontend.md)中分开。

## 本地验收锚点

- 在 [TestImageDirectChallengeRetry](../../cmd/server/image_batch_login_test.go#L177) 保留草案首次等待与二次停止断言。新增超时后首次挑战、两次相同回调、跨操作挑战、连续网络故障。均断言没有移出任务。
- 覆盖两条直接结算路径、同轮熔断、缺证据时间线、重启、损坏进度、换键重试和新操作成功后的旧键重放。断言停止不重开，熔断不清除，原历史和当前任务各自准确。
- 扩展[普通 Free 一次性核对](../../internal/store/image_account_review_test.go#L95)及[共享核对](../../internal/store/image_account_review_test.go#L195)，覆盖核对失败与后继登录再次失败。核对仅一次，无生图待办、无隐式移出，不改共享拥有者。
- 在草案 `cmd/server/image_supply_test.go` 的 `TestDirectImageLoginFailureAutomaticallyLeavesPool` 补齐同轮邮箱验证证据。覆盖阶段错误、429、重复结算、更新资料、入队后关联写入失败、重启及发送前意图改变。
- 扩展[登录终态测试](../../internal/store/image_login_terminal_test.go)和[操作历史测试](../../internal/store/image_task_history_test.go)。对照旧重试改为 `automatic=0`、重建移出任务与独立管理员移除，验证未知来源不误发，两类移出不串用，错操作或错修订不确认，迟到回执不改新绑定。仅用临时数据库、合成事件和本地模拟回执。完整矩阵见[验收](verification.md)。
