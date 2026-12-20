# Free 生图供应接口契约

本文件约定两仓之间的私有协议和 AUTH 管理页面接口。实现前先以同一组脱敏 JSON fixture 验证 Go 与 Python 的字段、状态码和版本语义。内部函数与落库结构见各角色文档。

## 服务间协议 v1

目标实例 ID、来源实例 ID 使用部署时显式设定并持久保留的 ASCII 标识，长度 1–64，允许字母、数字、下划线、连字符。重启或正常升级保持原值。AUTH 账号 ID 是正整数，路由使用十进制，不拿邮箱作绑定主键。目标用 `(source_instance, account_id)` 定位记录，并校验已核验的网页身份。实例变化暂停新接入和自动恢复，需按备份对账流程核实。来源只接受部署配置的 AUTH 实例。

目标管理路由要求独立 Bearer Key。凭据请求使用 `application/json`，上限 64 KiB，拒绝未知字段、重复字段和类型错误。响应设置 `Cache-Control: no-store`。鉴权或参数错误返回固定 JSON `{ "code": "…" }`，禁止框架在响应和日志中回显请求体。AUTH HTTP 客户端禁用重定向，固定回环入口和预期目标实例。配置交接只使用受权限保护的密钥文件。

### 写入期望状态

`PUT /internal/accounts/{source_instance}/{account_id}`。

```json
{
  "expected_target_instance": "image-sample",
  "operation_id": "bd11ab00-9761-48a6-9e6c-167afdae760e",
  "managed_revision": 3,
  "desired_state": "active",
  "reason": "reauthorize",
  "permanent": false,
  "credentials": {
    "access_token": "<redacted>",
    "refresh_token": "<redacted>",
    "expected_email": "sample@example.test"
  }
}
```

`operation_id` 为任务创建时固定的 UUID。`managed_revision` 由 AUTH 按来源绑定单调递增，从 1 开始，允许有间隔。目标可收到版本 4 而未收到已取消的版本 3。所有输入 ID 和版本上限为 JavaScript 安全整数 `9007199254740991`，严格拒绝布尔值和小数。`0` 仅用于契约中明确的初始版本、已删除主档或分页边界。凭据完整载荷包括 AT、RT、预期邮箱，分别为非空字符串。首版身份核验使用同次受控登录和目标 `/me`，无需传 ID Token。若阶段 0 证明还需要 ID Token，先修改本契约与两仓 fixture。

| `desired_state` | `reason` | 语义 |
| --- | --- | --- |
| `active` | `enroll`, `reauthorize`, `resume` | 必须带新网页登录凭据并完成目标验收。`permanent=false`。 |
| `paused` | `operator_pause`, `plan_unconfirmed` | 禁止新调度，丢弃待验收凭据。已生效的凭据可保留，暂停期间不使用或刷新。恢复必须取得新授权。 |
| `removed` | `operator_remove`, `plan_paid`, `official_terminal`, `source_deleted` | 清除活动和待验收凭据。仅 `official_terminal`、`source_deleted` 要求 `permanent=true`。前两类可按 AUTH 的显式操作或新可信降级事件重新接入。 |

停调或移除命令省略 `credentials`。人工移除后的再次接入必须显式操作。转付费移除后的再次接入要求新的可信付费转 Free，或者 Free 已重新确认后的显式接入。缺少绑定的停调、移除也要持久化版本，防止较旧命令随后创建记录。终态拒绝任何后续启用。

| HTTP | 含义 |
| --- | --- |
| `202` | 新命令已持久接收。响应带目标状态行，后续验收或停调进度从 GET 查询。 |
| `200` | 同版本、同 `operation_id`、同规范化载荷重放。返回该操作回执和当前状态。 |
| `400`, `413`, `415`, `422` | 参数、大小、类型或状态组合无效。 |
| `401` | 管理密钥未通过。作为单一集成故障处理。 |
| `403` | 该来源无管理权限。 |
| `409` | `target_instance_mismatch`、`stale_revision`、`operation_conflict`、`binding_conflict` 或 `terminal_binding`。停止盲重试，先读回状态或等待人工核对。 |
| `429`, `503`, 传输失败 | 以次序无关的同一操作核对和重试。读取 `Retry-After`，不创建新的 OAuth 任务。 |

目标在锁内比较 `accepted_revision`，先校验操作身份及规范化载荷摘要，再返回重放回执。用目标本地持久密钥计算 HMAC-SHA256，规范输入为路径中的来源键、账号 ID 与已解析请求对象，递归按字段名排序、省略字段保持省略、UTF-8 无额外空白。保留原始凭据字符串，身份比对另做邮箱规范化。按相同解析、验证和编码例程处理首次与重放，摘要不下发。摘要密钥与管理 Key 分开，管理 Key 轮换时保留摘要密钥。摘要密钥不可用时拒绝写入并对账，目标保留本地状态供读回。过时版本不可覆盖，当前版本重放不重置已轮换的 RT、额度或状态。

### 读取状态与核对回执

`GET /internal/accounts?source_instance=auth-sample&account_id=850` 点查，返回 `{target_instance, row}`，缺失用 `row: null`。列表用 `GET /internal/accounts?source_instance=auth-sample&after_account_id=0&limit=100`，返回 `{target_instance, rows, next_after_account_id}`。`limit` 取 1–100，下一页为空用 `null`，键集按账号 ID 升序。每页读取同一个锁内快照，跨页变动在后续对账周期补偿。分页漏见、不完整页或 GET 失败永远不能作为移除、成功或全池失效证据。列表响应只读目标本地数据。

| 状态行字段 | 类型及规则 |
| --- | --- |
| `source_instance`, `account_id` | 来源键。AUTH 必须校验。 |
| `accepted_revision`, `operation_id`, `desired_state`, `permanent` | 目标最高接收命令及状态，可在尚未应用时查到。 |
| `active_revision` | 当前运行屏障对应的管理版本。首次验收前为 0。暂停、移除应用后也推进此字段，即使无活动凭据。 |
| `credential_revision` | 生图服务生成的凭据版本，新凭据安装和实际刷新均递增，停调或移除保留最后值。仅绑定内有意义。 |
| `terminal_blocked` | 目标已持久禁止该来源绑定重新启用。目标先观察到个人终态时可为 `true`，即使最高接收命令的 `permanent` 仍为 `false`。 |
| `state` | `pending_validation`, `draining`, `ready`, `quota_wait`, `paused`, `reauth_required`, `review_required`, `removed`。 |
| `web_user_id`, `workspace_id`, `plan_type` | 已核验身份/工作区/套餐，可空。`plan_type` 必须显式观察，缺失用 `null`。直接接入的验收以已核验的网页身份和生图能力为准，套餐仅作为观察信息。 |
| `quota_remaining`, `quota_reset_at`, `checked_at`, `next_check_at` | 整数额度或 `null`。时间统一 RFC 3339 UTC 或 `null`。零额度与未知严格区分。 |
| `observation` | 最近待处理的持久结构化证据，或 `null`。普通健康检查不得覆盖尚未解决的失效和终态证据。 |

`observation` 字段为 `{id, kind, stage, source_endpoint, observed_web_user_id, http_status, code, managed_revision, credential_revision, checked_at}`。`id` 使用 UUID。`stage` 为 `identity`, `plan`, `quota`, `refresh`, `generate`, `poll`, `download`。`source_endpoint` 只允许 `web_me`, `web_accounts`, `web_conversation_init`, `web_generation`, `web_poll`, `web_download`, `web_oauth_refresh`, `local_validation`，使用固定枚举，禁止原始 URL。`observed_web_user_id` 来自该证据对应的经核验身份，两字段缺少证据时用 `null`。`http_status` 可空。事件自身错误分类不改变管理 API 的 HTTP 成功状态。`kind` 为 `auth_invalid`, `official_terminal`, `workspace_issue`, `plan_unconfirmed`, `plan_paid`, `identity_conflict`, `rate_limit`, `transient`, `integration_error`。失效证据对应出错的实际 Token 和版本。同一 `(来源键, active_revision, credential_revision)` 至多产生一次自动重新授权，`id` 仅用来追溯观察。待验收观察对应待验收的管理版本，由该交付任务处理。`official_terminal` 必须同时匹配当前绑定、个人网页身份、可信端点和当前生效的两种目标版本。初次验收、证据不足或未获得可信个人作用域时，标为 `review_required` 交 AUTH 核实。

目标先确认个人终态时，在同一写入中设置 `terminal_blocked=true` 和 `state=removed`，清密并持久保留证据及其生效版本，即使有更高版本正在等待验收。`accepted_revision` 和 `operation_id` 保留为最后接收的命令，`active_revision` 和 `credential_revision` 保留供 AUTH 核对证据。AUTH 后续发出更高版本永久移除命令，才结算其移除任务。在排空期间，已有活动版本上的普通 401 不创建并行恢复任务，符合上述门禁的个人终态仍优先封禁。低频检查的账号等待时间使用 `next_check_at`，与管理 HTTP 接口自身的 `Retry-After` 分开。

固定 `code` 从 `upstream_401`, `token_revoked`, `invalid_grant`, `account_deleted`, `account_deactivated`, `payment_required`, `subscription_expired`, `deactivated_workspace`, `plan_missing`, `plan_conflict`, `paid_plan`, `identity_mismatch`, `quota_unknown`, `quota_exhausted`, `upstream_429`, `upstream_403`, `upstream_timeout`, `upstream_5xx`, `invalid_client` 中选取。新增原因须同时更新两仓 fixture。目标只能把当前个人账号、可信端点及已核验身份的终态归入 `official_terminal`。未识别错误仅提供安全兜底分类。

PUT 超时、进程重启和任何结果不明先点查。AUTH 核验目标实例、来源和预期版本，同版本操作已接收则继续等验收。点查明确无该操作时才重发冻结的请求。更高版本需重新检查本地意图。AUTH 仅在 `accepted_revision`、`operation_id`、`active_revision` 均与本任务一致，且状态为 `ready` 或 `quota_wait` 时确认接入完成。`paused`、`removed` 同样需要状态和版本匹配。临时验证错误留在 `pending_validation` 等待目标重试。与待验收版本一致的 `review_required` 是未通过验收的回执。目标清除候选凭据，AUTH 点查确认后清除该操作的暂存密文。同一负向回执不再自动排队，人工重试需要新授权。

如新凭据已生效但在 AUTH 读回前变为 `reauth_required`，准确匹配接收版本、操作 ID、生效版本及当前失效观察后，AUTH 在同一事务结束该已应用交付、清除暂存载荷，再按失效凭据版本登记恢复。页面保持“授权失效”，无需先显示“可生图”。若目标已进入终态，则优先结算移除。

## AUTH 管理页面协议

路由继续经过现有管理员会话和同源保护。所有写操作 JSON，状态读取完全走本地 SQLite，不从浏览器触发目标请求、上游登录或 Sub2 同步。版本和理由以后端为准。所有管理响应只返回安全字段。

| 方法及路径 | 请求及回执 |
| --- | --- |
| `GET /api/image-supply/settings` | 返回 `{enabled, revision, configured, paused_reason, last_reconciled_at}`。`enabled` 初始 `false`。`configured` 表示本地配置齐全，另用 `paused_reason` 表示远端配置冲突或登录熔断。 |
| `PUT /api/image-supply/settings` | `{enabled, expected_revision}`。设置为当前值可幂等读回。版本不符且值不同时返回 `409`。关闭后未启动的自动登录暂停领取，已运行的自动授权可加密保存结果，尚未发出的自动 active PUT 等待开启。已发出且结果不明的操作继续只读核对，重发等待开启。人工操作和安全停调或移除仍可执行。开关切换本身不执行历史迁入。 |
| `GET /api/free-accounts` | 在现有各行增加 `image_supply` 和 `image_actions`。在同一读快照中补充，Free 资格算法、分页和计数规则沿用当前实现。 |
| `GET /api/image-supply/accounts` | `page`, `page_size`, `q`, `view=bindings` 或 `view=backfill`。返回 `{rows,total,page,page_size,as_of}`。`bindings` 可显示主档已移除、待停调或 AUTH Token 已到期的绑定。`backfill` 只显示当前满足自动供给前态及资料条件的候选和可执行性。只读查询。 |
| `POST /api/image-supply/actions` | `{request_key,account_id,action,expected_revision,expected_source_version}`。首次为 `202`，同键同意图重放为 `200`，回执 `{operation_id,account_id,image_supply,image_actions}`。冲突为 `409`，附固定原因码。 |

`image_supply` 是 `{revision,state,reason,quota_remaining,quota_reset_at,checked_at,next_retry_at,updated_at,stale}` 或 `null`。`revision` 是本地管理员操作比较版本，初次无绑定为 0。健康观察本身不增加本地控制版本，改变允许操作或意图的持久变更必须增加它。Free 页现有 `credential_version` 对应 `expected_source_version`，另一个列表的行明确包含 `{account_id,email,source_version,image_supply,image_actions}`，主档删除后 `email` 为 `null`、`source_version` 为 0。`image_actions` 为后端给出的允许操作数组，使用 `enroll`, `retry`, `pause`, `resume`, `remove`, `backfill`。`image_supply.state` 取 `queued`, `logging_in`, `delivering`, `validating`, `ready`, `quota_wait`, `reauth_required`, `recovering`, `retry_wait`, `review_required`, `paused`, `removing`, `removed`。浏览器显示标签，服务端保留 `reason` 和真正状态。

同一 `request_key` 只用于同一账号、动作、控制版本和源版本。动作接受后在同一事务创建可查任务回执，后续按原键返回原操作。先查原回执，再校验当前版本。无原回执时，校验最新来源、人工暂停、终态、资料及并发任务。`pause`、`remove` 对过期源版本返回冲突，在刷新后允许对历史绑定执行，不要求 Codex 当前 Token 有效。主档已不存在时源版本传 `0`，仅可保留或补办停调与移除。`retry` 对待人工项需要纠正原因后显式触发，服务端根据已有任务决定重新授权或续交付。`resume` 需要新的网页授权。对停调、移除操作的返回不能把排队当成已生效。

已供应账号因 `plan_unconfirmed` 被系统暂停，且 AUTH 之后可信确认 Free 时，自动开关开启可登记一次新的 `resume` 授权。人工暂停或手动移除保持原意图。若网页身份或套餐仍与 AUTH 冲突，延续现有的单次复核记录并转为需处理，等待人工核对。

存量迁入使用候选预览和显式 `backfill` 操作。页面按账号独立提交幂等操作，批次选中最多 100 个，逐项回显接受、冲突和待核对。任何已接受项立即由后台持有，重新打开页面从绑定列表看到其进度。当前页断开可能使尚未提交的项仍未开始，续交沿用原请求键。普通开关与 Free 查询均不隐式执行迁入。
