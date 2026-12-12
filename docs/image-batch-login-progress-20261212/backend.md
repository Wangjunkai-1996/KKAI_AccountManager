# 服务端、数据与接口契约

## 回执的归属

`POST /api/image-supply/login-requests` 逐行受理，`POST /api/image-supply/login-requests/query` 读取最多 100 个请求键，并返回同一数据库快照的 `as_of`。当前查询按请求行 `r.effective_task_id` 找原操作 `t`，并独立读取当前绑定。继续使用此关系、原请求键、修订检查与重放流程。

| 信息 | 权威位置 | 页面语义 |
| --- | --- | --- |
| 受理和复用 | `disposition` 及请求行 | `accepted` 为新增受理，`already_bound` 显示复用，`already_running` 显示跟踪已有任务。复用行不计为本行发起的网页登录 |
| 本次网页登录 | 原有效操作的进度证据 | `succeeded` 为已经持久化的网页登录成功，`failed` 为有终态证据的网页登录失败。失败后的待重试仍是 `unknown` |
| 本次生图验收 | 原操作的 `operation_outcome` 和观察时间 | `installed`、`validation_failed` 等反映目标证据。原任务被替代后保留已经确认的结果 |
| 现在能否生图 | 当前绑定的 `binding_operation_id`、当前状态、版本、额度及检查时间 | 独立显示当前号池。新的有效状态可以与本次登录结论不同 |

代码入口为 [imageLoginReceipt、QueryImageLoginRequests](../../internal/store/image_batch_login.go) 和 [管理 API](../../cmd/server/image_batch_login.go)。

## 增量字段

旧字段及原有枚举维持兼容。新区块独立校验，畸形或未知扩展只让该区块降级。新服务的查询响应顶层增加 `progress_version: 1`。每条回执增加以下字段。空值显示为「未记录」或「待核对」，由外层阶段和事实区分。

| 字段 | 类型和来源 |
| --- | --- |
| `login_progress` | 可空对象。本行关联的原操作摘要 |
| `login_progress.outcome` | `unknown \| succeeded \| failed`。只有持久化证据能给终态 |
| `login_progress.browser_attempt` | 可空正整数，原操作进入浏览器执行的尝试序号。旧操作缺完整顺序时保持空值 |
| `login_progress.browser_stage` | 可空阶段代码，见下文白名单。从当前有效 claim 的观察获取 |
| `login_progress.challenge_failures` | 可空非负整数，来自本操作记录的安全验证失败数。它与浏览器尝试序号各自独立 |
| `login_progress.reason_code`、`observed_at` | 可空允许名单原因及对应 UTC 时间。待重试到期时间沿用外层 `next_retry_at` |
| `login_progress.retirement` | 可空对象，字段为 `reason_code`、`retired_at`、`removal_state` 和可空 `removed_at`。`removal_state` 取 `pending \| confirmed \| unknown` |
| `timeline` | 可空对象，仅详情选择的键返回。含四阶段证据和当前或最近一次有证据的浏览器尝试子步骤，时间 UTC |

查询请求可附 `timeline_request_key`。它必须通过原请求键格式校验并属于同一组 `request_keys`。现有 `imageFields` 要求列出字段均存在，新增可选键时要单独验证必填项和允许字段。沿用重复键、未知键、空值、大小、管理员、同源和 `no-store` 约束。查询按输入顺序返回 `found` 和回执，保持 AUTH SQLite 只读。按有效操作和退役关联做集合读。详细节点只输出一行，避免为列表中每个账号加远端请求或单独点查。旧服务没有 `progress_version` 时发原查询。发生新旧版本切换并收到扩展字段不受支持的请求格式错误时，按原键无扩展重查一次。

统一的 `timeline` 形状用 `steps` 以 `admission`、`login`、`apply`、`verify` 为键。各节点为 `{state, observed_at, reason_code}`，状态取 `done \| running \| waiting \| failed \| pending \| skipped \| unknown`。`browser_steps` 为观察顺序的有界列表，元素由 `stage`、`state` 和可空 `observed_at` 组成，`state` 沿用大节点的枚举。已观察到的节点才进入列表。所有非空时间采用 RFC 3339 UTC。无证据时只返回已知节点或 `unknown`。浏览器子步骤允许 `browser`、`authorize`、`email`、`password`、`mfa`、`oauth`、`consent`、`token`。这些代码只映射成界面上的步骤名称。跳过可选步骤和节点状态使用真实执行证据。

下面是两个回执中的 `login_progress` 示例。原回执里的目标操作结果和号池字段仍一起返回。

```json
[
  {
    "outcome": "unknown",
    "browser_attempt": 1,
    "browser_stage": null,
    "challenge_failures": 1,
    "reason_code": "cloudflare_challenge",
    "observed_at": "2026-12-12T09:51:38Z",
    "retirement": null
  },
  {
    "outcome": "failed",
    "browser_attempt": 2,
    "browser_stage": null,
    "challenge_failures": 2,
    "reason_code": "cloudflare_challenge",
    "observed_at": "2026-12-12T09:50:19Z",
    "retirement": {
      "reason_code": "cloudflare_challenge",
      "retired_at": "2026-12-12T09:50:19Z",
      "removal_state": "confirmed",
      "removed_at": "2026-12-12T09:50:23Z"
    }
  }
]
```

## 持久化与并发

给 `image_tasks` 增加一个可空、固定结构且有界的 `login_progress_json`，只在有效操作行写入，用现有 `migrateImageSupply` 事务和列存在检查。旧行保持 NULL、按粗阶段显示。JSON 由代码定义枚举和时间字段，允许后续增加兼容字段。限定最多保存最近一次浏览器尝试的步骤摘要、挑战失败计数及退役关联。历史登录失败事件继续由现有事件表保存。先验证旧库重开、迁移可重复执行，以及真实前版二进制的受保护读取。参见 [migrateImageSupply](../../internal/store/image_supply.go) 和 [现有增量迁移](../../internal/store/image_batch_login.go)。

| 节点 | 写入和读回规则 |
| --- | --- |
| 登记入队 | 使用任务 `created_at`。已有任务的入队时间属于原操作。如显示本次关联登记时间，读取原请求行的 `created_at` |
| 网页登录开始 | `executeLogin` 通过账号租约、浏览器槽位、网络和任务校验后，在调用现有登录方法前短事务登记实际浏览器尝试。现有 `MarkImageLoginStarted` 早于代理校验，`attempts` 继续用于既有预算。旧操作若无法确定真实序号，展示当前阶段和已确认的验证次数 |
| 浏览器内部 | 在现有单次登录上下文挂 `login.WithProgress`。允许名单和观测时间组成当前 claim 的有界内存快照。回调只拷贝值，数据库、远端请求和自由文本均在回调范围外。识别旧阶段结尾和新阶段开始，保留最近一次观测。页面只读融合当前 claim 的快照。进度辅助失败降级为粗阶段 |
| 登录成功或失败 | `SaveImageLoginResult` 事务成功后才写入成功证据。已记录尝试失败且还会重试时保持未知，在既有结算事务存观察摘要。只有网页登录明确结束且产生失败证据才记 `failed`。`review_required` 可出现在多个阶段，由原证据定性 |
| 生图交付与验收 | `MarkImageTaskSent` 只说明发送检查点。精确匹配操作及修订的目标接收确认后才记交付完成。取首次确认的时间。任务被替代后，点查仍可把精确接收确认写入原操作证据，当前绑定由其自身回执决定。旧回执若仅能证明已接收，时间留空。现有 `ReconcileImageAccount` 和 `imageReceiptResult` 确认验收结果，保留真实观察时间 |
| 重启、资料修改及任务替代 | 使用现有任务恢复。活跃观测按 `task_id + operation_id + claim_generation` 及绑定修订入读，只有仍属于当前 login claim 才有效。CAS 继续核对账号、来源、输入修订和管理修订。同一操作因新输入版本回到登录时，仅保留与有效资料修订一致的成功结论，当前结论随现有业务事务恢复为待确定。原有生命周期审计继续留存。退出、超时和 supersede 清掉对应内存快照 |

现有回调在跟踪器锁内调用，进度快照禁止阻塞浏览器。成功、失败和退役的持久证据与业务写入用同一个受保护的事务。查询只取经过校验的快照，跨阶段读到的不一致进度忽略。所有载荷只含枚举、时间、计数和相关操作标识。密码、OTP/TOTP、令牌、邮箱输入内容、网页、Cookie、URL 和原始错误均在进度投影之外。[executeLogin](../../cmd/server/image_supply.go) · [WithProgress](../../internal/login/progress.go) · [网页错误与任务存储](../../internal/store/image_supply.go) · [操作回执](../../internal/store/image_task_history.go)

## 退役和永久移出的双重证据

1. `RecordImageLoginFailure` 继续以 `image-login-failure:<operation_id>:<attempts>` 去重，挑战计数仅统计该操作的 `image_login_failure / challenge / cloudflare_challenge` 事件。被领取、中断或只走代理前置的次数与该统计无关。沿用现有 60 秒及更长 `Retry-After` 的重试调度。
2. 第二次符合条件时，现有事务写入 `login_discarded`、清密并建立永久移除任务。在同一事务里将触发操作与其绑定对应的移除任务 ID、操作 ID 和管理修订关联，保留退役时间。仅有明确关联才给 `pending`。旧数据缺少关联时回退为 `unknown`，除非已存精确证据。
3. 读取被关联任务的精确永久移除确认。匹配来源、目标、绑定、操作 ID、管理修订，且目标已接受并生效到该修订，回执为 `removed`、`permanent` 且终态屏障已生效，才输出 `confirmed`。晚到旧结果或任意同账号的手工移除回执不用于结算。已落库的移除任务结果可用来复核此证据。现有结果记录包含确认时间和生效修订。已确认结论归原退役关联，后续替代不改写它。
4. 继续使用现有生命周期和永久屏障。该分支的安全验证失败继续保持无 Sub2 远端清理授权。永久移除阶段的已故障或未确定结果继续由现有对账推进，页面展示最后确知状态。

源码依据见 [RecordImageLoginFailure、retireImageBindingsTx、目标回执校验](../../internal/store/image_supply.go) 和 [finalizeTerminalUnavailableTx](../../internal/store/lifecycle_policy.go)。
