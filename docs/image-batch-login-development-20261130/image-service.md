# 生图服务接收、验收与对账

生图服务负责人维护已授权账号的身份核验、凭据续期、额度和终态处置。两种 AUTH 来源复用同一个 `(source_instance, account_id)` 绑定。来源标签、请求键、资料修订、批量页回执和本地操作历史由 AUTH 保存。目标现有协议已覆盖本次所需的接收及生效证据，当前交付范围是 AUTH 适配及跨仓契约测试。[总方案](../image-batch-login-plan-20261130.md) · [既有跨仓契约](../free-image-supply-development-20261129/contract.md)

## 从目标读到的证据

| 接口 | 语义 |
| --- | --- |
| `PUT /internal/accounts/{source_instance}/{account_id}` | 私有管理鉴权先于解析命令。只接受配置来源、正账号 ID、匹配的 `expected_target_instance`、UUID 操作号、正安全整数版本和匹配的意图／原因／永久位。目标入库后首次返回 202，精确重放返回 200。 |
| `GET /internal/accounts` 点查 | 查询参数为 `source_instance` 和 `account_id`。成功返回 `target_instance` 和 `row`。符合授权范围且本地没有绑定时 `row=null`。存储不可用、鉴权失败及实例不匹配须走错误分支。 |
| 同路径列表 | 参数为 `source_instance`、`after_account_id`、`limit`，单页最多 100 项。使用响应游标 `next_after_account_id`。本地快照读取不触发上游网络验证。 |

管理 Key 与公共图片 Key 独立，来源标识由配置约束。目标 PUT 的 JSON 总量上限为 **64 KiB**，AUTH 浏览器管理请求的上限为 **32 KiB**。目标封闭命令体拒绝未知、重复字段。活动绑定只接受既有三个凭据字段，暂停与移除命令拒绝携带凭据。密码和 TOTP 属于 AUTH 输入边界。初次接入、恢复及重授权继续采用目标已有的原因枚举。AUTH 侧复用 `imageSupplyClient.point/list/put` 的读写边界。[管理路由](</Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_management_api.py>) · [命令校验](</Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_managed_schema.py>) · [AUTH 客户端](../../cmd/server/image_supply_client.go)

| 目标字段 | AUTH 的使用方式 |
| --- | --- |
| 外层 `target_instance` 与行内 `source_instance`、`account_id` | 确认管理会话、来源及主账号。 |
| `operation_id`、`accepted_revision`、`desired_state`、`permanent` | 归属目标已接收的最高管理意图。 |
| `active_revision`、`credential_revision`、`state`、`terminal_blocked` | 核对真正生效的操作、凭据代数和本地永久屏障。管理接收版本可高于已生效版本。 |
| `web_user_id`、`workspace_id`、`plan_type` | 归属已验证的网页身份与个人工作区。目标不在回执中返回邮箱；期望邮箱在验收时由目标自行比对。 |
| `quota_remaining`、`quota_reset_at`、`checked_at`、`next_check_at` | 归属当前绑定的观察。未知与零分别显示。 |
| `observation` | 固定字段为 `id`、`kind`、`stage`、`source_endpoint`、`observed_web_user_id`、`http_status`、`code`、`managed_revision`、`credential_revision`、`checked_at`。出现认证错误和终态时需核对其端点、身份、管理及凭据版本。 |
| 使用量扩展 | `quota_total`、`last_used_at`、`usage_revision`、`successful_images_total`、`recent_usage`、`cycle_success_ranges` 来自目标过滤快照。批量结果页按自身 DTO 取用。 |

目标 GET 与 PUT 都经公开回执白名单投影。AUTH 请求键、原受理决定、结果归属及替代关系在 AUTH 侧翻译，保持目标现有未知字段拒绝行为。[回执定义](</Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_managed_schema.py>) · [使用量投影](</Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_managed_usage.py>) · [AUTH 对账类型](../../internal/store/image_supply.go)

## 接收、排空与验收

1. `receive` 在同一文件锁内比较来源键、版本、操作及持久 HMAC 指纹。同版本同操作同内容返回原回执。该分支不会覆盖已经轮换的凭据。低于已接收版本返回 `stale_revision`，同版异操作或异载荷、用同一现操作号提交更高版本返回 `operation_conflict`。永久屏障阻止重新启用。
2. 启用命令持久保存待验收状态。旧租约尚有效时为 `draining`，排空后进入 `pending_validation`。暂停撤销租约并保留活动凭据；移除清理活动与暂存凭据，保留版本、回执及适用的永久屏障。
3. `inspect` 在验收阶段使用已交付的候选网页身份访问凭据，读取用户身份、默认账号和图片能力。`parse_proof` 要求可核对的网页用户及邮箱、明确 Free 套餐和工作区 ID。现有解析允许 Free 默认账号省略 `account_structure`；显式工作区结构与个人不一致会被拒绝。`image_gen` 额度记录须唯一，剩余额度须为合法非负整数。
4. `complete_validation` 在有效验收租约下比较期望邮箱、已固定的网页用户及工作区，以及本地重复身份。成功才安装凭据并推进 `active_revision` 和 `credential_revision`。正额度为 `ready`，零额度为 `quota_wait`；额度证据缺失进入复核，不能记作零。

源码依据见[命令接收](</Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_managed.py>)、[租约校验](</Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_managed_lease.py>)、[身份和额度解析](</Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_upstream.py>)及[验收结算](</Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_managed_outcome.py>)。

## 令牌续期和错误归属

目标的 `refresh_if_due` 在生成或维护时检查现有访问凭据的到期时间，必要时使用已授权的刷新凭据续期。`rotate` 在锁内核对租约、活动管理版本及原凭据版本，持久写入后推进凭据版本。AUTH 的管理版本与目标凭据版本各有用途，单纯 RT 轮换不产生新的管理命令。管理回执只返回轮换后的版本。[正常续期](</Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_upstream.py>) · [轮换落盘](</Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_managed_lease.py>)

| 观察发生处 | 真实处理与验收口径 |
| --- | --- |
| 初次验收临时网络、限流或集成错误 | 保留候选并退避。身份冲突、付费、套餐或额度不明等确定性验收失败进入 `review_required`，候选被清理。初次无可信身份时疑似官方终态也交复核。 |
| 已安装凭据有确定认证失效 | 可信账号请求的 401、明确撤销或刷新端 `invalid_grant` 可以形成 `auth_invalid`，置 `reauth_required`。AUTH 查当前绑定、生效版本、凭据版本及身份后归档。管理 Key 返回 401 属于独立的集成故障。 |
| 已安装凭据遇限流、临时错误或集成错误 | 目标可用 `quota_wait` 表示退避。AUTH 同时检查观察及实际额度，只有明确零额度时展示等待额度，其余显示暂缓及固定原因。 |
| 可信个人官方终态 | 已核验用户、工作区、Free 身份及可信个人端点同时成立时，目标清凭据，置 `terminal_blocked=true` 并停止调度。工作区停用和一般网络故障保持独立分类。AUTH 对主档的清理仍需本地生命周期证据。 |

上述行为来自已安装和首次验收两条真实分支。并行存在较高版本待验收时，旧租约的普通认证失效按排空规则归档，迟到结果不能覆盖新凭据。[错误分类](</Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_upstream_transport.py>) · [观察落盘与屏障](</Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_managed_outcome.py>)

## 最高回执的能力边界

目标保留每个来源绑定的**最高已接收操作**。点查不是历史操作搜索。对旧操作查到空行或较低版本，仅表示此刻目标无相应提交证据，存在迟到请求的可能。目标确认更高版本后，较低版本的迟到 PUT 会被版本检查拒绝。此时若原操作缺少生效证据，AUTH 保留 `superseded_unconfirmed`；若早已证实安装，保留已记录的 `installed`。旧操作的一次成功验收不能代表后来绑定的状态，当前额度归属本次查到的绑定快照。

因此原操作的最小历史证据需要在 AUTH SQLite 本地持久化。目标实现已提供接收上限、幂等、租约保护和较高修订屏障。当前未发现要求扩展目标协议或修改目标存储的缺口。[目标最高回执](</Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_managed.py>) · [AUTH 对账](auth-service.md)

目标返回的 `row:null` 表示指定来源账号在目标快照缺席，和 AUTH 本地批量查询的 `found=false,receipt=null` 含义不同。目标接受更高版本时能证明管理意图的先后，无法复原早先未采集的生效观察。`result_json`、`breaker_trial`、`relation`、`superseded_pending` 和 `continuation_target` 均为 AUTH 侧字段或状态。AUTH 的单号诊断使用已有无密回执核验精确操作，目标不检查试验权限，也不接收资料修复请求。[AUTH 管理返回及诊断契约](contract.md)

## 跨仓隔离验收

用合成身份和预设管理回执运行契约测试，分别固定在验收前、验收后、凭据轮换后和较高版本接收后观察结果。覆盖 T02 的正／零／未知额度，T07 的发送检查点先行、响应丢失及旧 PUT 重放，T08 的排空时暂停／移除，T09 的同版本失效去重，T10、T11 的首次验收复核与既有身份终态，以及 T13 的凭据轮换。验证目标回执保持字段白名单，AUTH 本地重新加载后仍能解释某一原操作的真实结果和当前绑定之间的关系。[现有目标测试](</Users/tokk/Documents/Codex/chatgpt-web-image/tests/test_http_managed.py>) · [AUTH 现有测试](../../internal/store/image_supply_test.go)
