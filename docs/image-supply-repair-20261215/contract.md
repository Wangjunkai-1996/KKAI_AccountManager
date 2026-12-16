# 共享接口与状态判定

[总览](README.md) · [后端](backend.md) · [对账](reconciliation.md) · [前端](frontend.md) · [验收](verification.md)

本页描述目标协议。复用现有路由和 `progress_version=1`。所有新增字段均由服务端生成，保持原请求体、管理权限、请求键、缓存控制和错误码。时间用 UTC 的 RFC 3339 字符串，界面按北京时间显示。数字遵守现有安全整数范围。

## 各入口使用同一份状态

| 入口 | 读取和投影位置 | 必须一致的行为 |
| --- | --- | --- |
| `GET`、`PUT /api/image-supply/settings` | [handleSettings](../../cmd/server/image_supply.go) | 两种响应带同一组诊断。PUT 只接受原有的 `enabled` 和 `expected_revision` |
| `GET /api/image-supply/accounts` | `ListImageSupplyAccounts` 和 `handleAccounts` | 清单、全池汇总和 `as_of` 在一次只读事务中生成。行与 `view=bindings` 顶层 `overview_stale` 使用同一次运行状态采样 |
| `GET /api/free-accounts` | [ListFreeAccounts](../../internal/store/free_accounts.go) 和 [handleFreeAccounts](../../cmd/server/plan_confirmations.go) | Free 及候选行复用 `imageSupplyRow`。同步问题只影响生图属性，保留原资格与计数 |
| `POST /api/image-supply/actions` | `ApplyImageSupplyAction` 和 `handleActions` | 首次 202，重放 200。保留原操作历史，所附 `image_supply` 取当前绑定 |
| `POST /api/image-supply/login-requests` 及其 `/query` | [imageLoginReceipt](../../internal/store/image_batch_login.go) 和 [applyLoginAvailability](../../cmd/server/image_batch_login.go) | 首次受理、重放、错误体 `current`、查询 `items[].receipt`、带时间线的查询全覆盖。缺失请求维持 `found=false` 和空回执 |

### 自动结束与历史

三个层次分别保留。任务状态描述处理进度，`login_progress`、`operation_outcome` 和时间线归原操作，`binding_*`、调度及额度归当前绑定。即使原操作被替代，也不能把新操作的成功或移出写回原操作。

| 拟增字段 | 类型与含义 |
| --- | --- |
| `receipt.login_progress.stopped` | 可选布尔。为真表示本次失败处理已自动结束，`outcome` 为 `failed` 或因证据不足为 `unknown`。无下次重试，无待办 |
| `image_supply.current_task.stopped` | 可选布尔。仅在当前任务就是该停止操作时投影，与批次对同一操作的结论一致 |
| `operation.stopped` | 操作响应中可选布尔。首次和同键重放均由[原操作历史](../../internal/store/image_task_history.go#L35)对应的任务证据生成。绑定已有后续任务时仍读取原操作 |
| `receipt.task_stopped` | 可选布尔。仅在批次请求直接关联已自动结束的独立核对任务时为真，此时 `task_phase=review`。不向该回执填入其他任务的登录进度 |
| `receipt.login_progress.removal` | 可选对象，专指本次失败关联的非永久自动移出。含 `state` 和 `removed_at`，详见[后端确认规则](backend.md) |

同一登录的三条结束路径互斥。普通自动结束标记 `stopped=true`，非永久移出使用 `removal`，既有永久退役使用 `retirement`。后两种均独立保留原失败。旧 JSON 中的内部 `removal` 仍专用于退役，新关联写入内部 `pool_removal`。禁止把内部引用、任务载荷或原始错误直接序列化给页面。

兼容存储状态 `review_required` 配合停止标记时，固定返回 `required_action=none`、`retry_allowed=false`、`next_retry_at=null`（可选字段可省略）。服务降级也不得将其覆盖为 `repair_configuration`。行操作和服务端写入口同步拒绝旧操作的重试。没有标记的历史任务按原始证据解释。矛盾或损坏的扩展不能授予操作权限，也不能证明移出。

一次普通 Free 登录及其后续核对可能共用管理修订。核对最终失败或结果无法确认且无后继时，在同一事务内结束生图核对及精确关联的原登录。原登录保留自己的结果，核对失败只记在核对任务上。共享核对的其他业务不受影响。当前任务、操作重放和批次均按任务 ID 和操作 ID 读取对应证据，禁止按账号或管理修订互填标记。

| 自动结束的操作 | `login` | `apply` | `verify` |
| --- | --- | --- | --- |
| 未交付的登录，`login_progress.outcome=failed` | `failed` | `skipped` | `skipped` |
| 未交付的登录，`login_progress.outcome=unknown` | `unknown` | `skipped` | `skipped` |
| 批次以 `already_running` 关联的独立核对，`task_stopped=true`、`login_progress=null` | `skipped` | `skipped` | `skipped` |

[时间线生成](../../internal/store/image_login_progress.go#L342)先保留已登记步骤，再按上表覆盖未发生的步骤。省略时间线时页面按同表回退。原操作被替代或新绑定成功均不改变上表。保留实际发生过的步骤与时间，禁止合成登录失败或交付时间。

### 暂停的可观察性

本次[同步状态修订](sync-status.md)第一阶段沿用已有字段。开关只读取 `enabled`，服务是否已配置另看 `configured`。接入暂停与后台停写可以同时存在。设置查询成功仅证明本次读取成功，不能据此推断后台正在扫描、已处理页数或预计完成时间。

设置保留 `enabled`、`revision`、`configured`、`paused_reason`、`last_reconciled_at`、`worker_paused` 和 `sync_error`。完整性暂停新增以下可选诊断，缺证据时分别省略。

- `paused_at` 记录连续暂停首次发生的时间。只有完整性暂停仍有效时返回。
- `conflict_reason` 记录最近一次已存冲突的固定子原因。使用 [ReconcileImageAccount](../../internal/store/image_supply.go) 的白名单，未知原因省略。
- `conflict_count` 为从本次暂停开始可完整追溯的独立冲突事件数，正整数。同一事件保存两次只计一次，无法从它推算冲突账号总量。
- `recovery_block_reason` 表示本次暂停最近一次核查未通过的原因。只接受 `cursor_invalid`、`snapshot_unavailable`、`snapshot_changed`、`evidence_incomplete`、`pending_write`、`check_timeout`。首次尚未核查、发生新冲突或解除后省略。它不改变原始冲突记录和同步错误。

最近完整同步成功可以与接入暂停并存。独立核查成功后只解除本次完整性暂停。熔断、开关、配置和工作进程状态各自保留，详见[对账规范](reconciliation.md)。

### 时间字段的使用范围

| 字段 | 可以说明的事实 | 不可推断的结论 |
| --- | --- | --- |
| `last_reconciled_at` | 上一轮完整同步成功提交的时间 | 每条记录都在这一刻更新、暂停已解除 |
| 清单 `as_of` | 服务端读取清单的时刻 | 远端刚完成检查、余额仍有效 |
| `checked_at`、`quota_checked_at` | 当前行对应的检查时间、额度核验时间 | 其他行或整池的观测时间 |
| `paused_at` | 有证据的本次连续完整性暂停起点 | 一次刷新失败或普通同步中断的起点 |

一轮扫描可能只提交了部分行。行内历史值只能标注自身可信的时间，缺少相应时间时写「时间未知」。不得用本地页面刷新时刻、绑定更新时间或整轮成功时间代填。明确的零余额、未知额度和从未取得记录须分别保留。

## 调度快照

在存储层提取同一判断供 `imageLoginReceipt`、`imageSupplyRow`、`imageSupplyOverview` 使用。调用方传入同一读取时点、来源、账号、当前绑定及验证所需身份。汇总目前只选取部分列，补齐校验所需字段，保持一次读取，避免逐账号追加查询。服务层再统一处理进程内的同步错误和工作进程暂停。

1. 核对当前绑定。来源、目标、账号、操作与有效回执一致，期望状态为 `active`，本地和远端都为 `ready`，无永久标志或终态阻断。管理、接受和生效修订一致且为正，凭据修订为正并与本地匹配。沿用各来源的身份验证规则。
2. 核对可用性。保留 `dispatch_block_reason` 的额度、租约、冷却与限流阻断。未知阻断映射为 `unknown`。有效余额为正或满足[未上报额度条件](reconciliation.md)时才具备可用性。观察须与当前修订匹配，已知非阻断性临时观察可保留诊断。身份冲突、终态、无效或未知证据不能提高可用性。
3. 核对快照。未配置、从未完整同步、时间非法、同步超过 3 分钟、`worker_paused=true` 或非空 `sync_error` 时返回 `stale=true` 和 `schedulable=false`。对账缺行或错配的绑定同样降级并排除在当前可用合计之外。无法定位范围时整池待同步，通过现有 `sync_error` 投影固定码 `snapshot_incomplete`，不得仅凭同步时间更新而清除。开关关闭、单纯接入暂停或登录熔断本身不抹除有效的已装快照。新请求能否受理仍遵守各自的准入条件。
4. 新服务的非空 `image_supply` 及批次回执始终输出布尔型 `schedulable`。无有效绑定时为假。新批次回执补齐可选的 `quota_recheck_not_before` 和 `dispatch_block_reason`。清单和批次中的 `quota_mode` 仅在未上报条件成立时返回 `unreported`。旧响应按[页面兼容规则](frontend.md)保守显示。

### 全池汇总与空页

`view=bindings` 及省略 `view` 时的默认绑定清单，响应顶层必须返回布尔值 `overview_stale`，包括搜索无匹配、空库与翻页越界。保持 `overview` 内各项为整数，其他视图不要求新增字段。HTTP 层在清单只读事务结束后、序列化前一次读取运行状态，结合本次配置、覆盖范围和时间判断整池是否失效。将同一结论应用于全部行和汇总。设置请求不能代替此次读取。

- 整池失效时返回 `overview_stale=true`，所有行均撤下当前可调度结论。保留快照数字供历史展示，页面隐藏当前汇总。缺键或类型错误时同样隐藏当前汇总，各行仍依据本行及设置独立判断。
- 仅个别已定位的绑定缺证据时降级对应行，剔除它对可用数、余额、上限和未知数的贡献。其余条件健康时返回 `overview_stale=false`。页面还须核实设置和同轮时间。搜索或分页不改变全池统计口径。
- `ready` 仅统计通过同一可用性判断的绑定。普通 Free 资格、`free_ready`、`free_covered` 和按来源拆分的计数沿用各自口径。永久移出过滤不删历史累计出图。

**合成对照**　固定读取时刻为 `2026-12-15T10:00:00Z`，完整同步在 10 秒前结束。第一条绑定剩余 3、总额 5，附有非阻断性历史超时。第二条为当前有效的 Free 回执，`quota_mode=unreported`、`quota_remaining=null`，两项检查时间均为 `2026-12-15T09:59:00Z`，`quota_reset_at=2026-12-15T10:01:00Z`。第三条有余额且仍在冷却。前两条身份、修订、覆盖均有效且无阻断。

| 仅改变第二条的证据 | `ready` | `quota_remaining` | `quota_total` | `quota_max` | `quota_unknown` | `quota_total_unknown` |
| --- | --- | --- | --- | --- | --- | --- |
| 尚未到重置时刻，或有效回执明确 `quota_reset_at=null` | 2 | 3 | 5 | 3 | 1 | 1 |
| 重置时刻恰好等于读取时刻，或该行缺少核验时间 | 1 | 3 | 5 | 3 | 0 | 0 |

上表按可定位的单行变化复算。若另有全池同步故障，两页都撤下当前可调度提示。数字不能单独证明快照有效。

## 共用回执片段

以下为两个不同原操作的局部响应。实现时用本地 Go 测试生成带完整必填字段的合成样例，再由前端与发布检查消费相应结构。示例中没有真实账号或上游响应。

```json
[
  {
    "task_state": "review_required",
    "required_action": "none",
    "retry_allowed": false,
    "next_retry_at": null,
    "login_progress": {
      "stopped": true,
      "outcome": "failed",
      "reason_code": "timeout",
      "retirement": null
    }
  },
  {
    "relation": "superseded",
    "task_state": "canceled",
    "login_progress": {
      "outcome": "failed",
      "reason_code": "email_verification_required",
      "retirement": null,
      "removal": { "state": "pending", "removed_at": null }
    }
  }
]
```
