# 共享契约 · AUTH 管理接口与状态

[总览](README.md) · [后端](backend.md) · [前端](frontend.md) · [验收](testing.md)

本页定义 AUTH 内部协议。现有 Sub2 请求见[后端边界](backend.md#上游调用边界)。前端只请求 AUTH。字段变化须同时更新本页、页面样例和测试夹具。

## 路由和访问边界

在 [main.go](../../cmd/server/main.go) 的同一 mux 注册具体路径，复用 `admin.wrap`、`corsMiddleware`、`respondJSONStatus` 和既有管理员会话。Origin 检查与管理员认证都保留。写入仅接受同源 JSON POST，限制请求体 64 KiB，拒绝未知字段、尾随 JSON 和方法混用。返回 `Cache-Control: no-store`。不把 Sub2 密钥、用户资料或上游错误原文交给浏览器。

| 方法和路径 | 用途 | 副作用 |
|---|---|---|
| GET `/api/plus-activation` | 设置、覆盖、运行状态、汇总 | 仅读本地 |
| GET `/api/plus-activation?account_ids=41,42` | 同上，附指定账号的本地状态 | 每次最多 100 个 AUTH ID，复用 [parseRecentAccountCostIDs](../../cmd/server/sub2_cost.go) |
| POST `/api/plus-activation/settings` | 启停全局策略 | 持久化并通知调度器，关闭后禁止新的发送意图 |
| POST `/api/plus-activation/accounts` | 单个或批量授权、移除、撤销暂停例外、申请只读复核 | 只写本地，HTTP 处理器不直接探测 |

不带 ID 时省略 `items`，不得一次返回全池。带 ID 时每个去重 ID 都有结果，失效或未知 ID 返回不可操作的占位项。账号 ID 是 AUTH 的正整数，时间用 UTC RFC3339（可为空），时长用整秒，整数百分比统一为 0–100。所有例子均为合成数据。

## 查询示例

```json
{
  "success": true,
  "scope": "dest-v1",
  "as_of": "2026-12-20T00:02:00Z",
  "settings": {"enabled": true, "revision": 7, "model": "gpt-6-luna", "weekly_stop_percent": 95, "auto_include": true, "default_allow_paused": true},
  "runtime": {"running": true, "blocked_reason": null, "in_flight": 0, "due": 1, "oldest_due_seconds": 40},
  "coverage": {"bound_plus": 20, "included": 12, "eligible": 9, "paused_without_grant": 2, "blocked": 1, "unknown": 0},
  "today": {"day": "2026-12-20", "sent": 4, "confirmed": 2, "failed": 0, "pending": 1, "uncertain_active": 1, "already_active": 3, "skipped_by_reason": {"weekly_guard": 1}},
  "items": [
    {"account_id": 41, "binding_version": "b41-v3", "included": true, "manually_excluded": false, "allow_paused": false, "phase": "waiting", "reason": null, "outcome": "confirmed", "egress": "configured", "observed_at": "2026-12-20T00:01:55Z", "reset_at": "2026-12-20T05:00:50Z", "next_check_at": "2026-12-20T05:00:50Z", "last_probe_at": "2026-12-20T00:00:48Z", "confirmed_at": "2026-12-20T00:01:55Z"},
    {"account_id": 42, "binding_version": "b42-v2", "included": true, "manually_excluded": false, "allow_paused": false, "phase": "blocked", "reason": "paused", "outcome": null, "egress": "unknown", "observed_at": "2026-12-20T00:01:58Z", "reset_at": null, "next_check_at": "2026-12-20T00:03:00Z", "last_probe_at": null, "confirmed_at": null}
  ]
}
```

- `revision` 是目的地下策略版本，任何授权或全局配置实际改变时递增，纯状态观察不改变，自动同步实际改变范围也递增。切换目的地后旧 scope 失效，已有版本不能跨目的地生效。初始读取不得依赖已开启巡检。
- `binding_version` 是服务端生成的非敏感、不透明的绑定版本，覆盖目的地、绑定操作、远端 ID、凭据版本和工作区。客户端只回传。缺少有效绑定时为 null，`phase=excluded`、`reason=binding_changed`。单纯换凭据后重新校验同一身份，不重建周期。
- `auto_include` 和 `default_allow_paused` 描述默认范围。用 `manually_excluded` 区分手动排除与尚未同步。默认值不覆盖管理员停止或按账号设置的例外。
- `enabled` 表示意图，`running` 表示可以执行。任一阻塞明确显示，不能写成正在自动激活。候选实例、无配置、权限缺口、存储暂停分别用 `isolated`、`unconfigured`、`permission`、`storage`。全局关闭时仍显示最后已知结果。
- `coverage` 基于本地已知资料，非实时授权保证。有效已绑定 Plus 主账号数为 `bound_plus`，其中已加入数为 `included`。后四项只统计已加入者，互斥且相加等于加入数。按明确禁止、缺暂停授权、未知、通过依次归类。开关关闭不改变范围。未知与缺失不得补为 0。

## 写入示例

开启前重新读取范围，要求确认真实请求。所有写入必须回传查询中的 `scope`（不透明的当前目的地标识，禁止直接传地址）。不匹配时整单 409。关闭提交 `scope` 和 `enabled=false`，允许版本过期时直接停用当前目的地的调度，服务端仍须校验当前会话和目的地。已关闭时重复关闭返回相同结果。

```json
{"scope":"dest-v1","enabled":true,"expected_revision":7,"acknowledge_usage":true}
```

账号动作均提交当前预览的版本。使用服务器回传的不透明值，不接受外部账号 ID、代理、模型、提示词、布尔字段组合及通配符。

```json
{"scope":"dest-v1","action":"allow_paused","expected_revision":7,"acknowledge_usage":true,"targets":[{"account_id":42,"binding_version":"b42-v2"}]}
```

| action | 条件与动作 |
|---|---|
| `include` | 仅当前唯一有效 Plus 主账号。恢复默认参与并允许暂停时激活。已加入者保持原设置 |
| `exclude` | 持久排除该目的地下的本地账号，移除当前目标。即使尚未同步加入，也能对有效绑定设置排除。保留发送事实与未决记录 |
| `allow_paused` | 已参与的有效账号恢复暂停时激活，删除 scheduled_only 偏好。无需先观察到暂停 |
| `revoke_paused` | 保存 scheduled_only，暂停时跳过。恢复调度后可激活，再次暂停仍跳过 |
| `recheck` | 仅运行中、当前身份、待人工核对的已发周期；排入只读核验，不能清发送标记或产生新的模型请求 |

`include` 与 `allow_paused` 必须确认用量。下面的响应演示另一次双账号提交。单次 1–100 个唯一目标。空、重复、超限、版本缺失或动作非法整单拒绝。全局版本冲突整单 409；单行换绑或不符合条件跳过该行。写入前在同一短事务中校验，基础设施失败全部回滚。变更与操作摘要一起提交。重复提交同一旧版本时重新读取，不盲重放。成功写设置返回 `success,enabled,revision`；账号操作按请求顺序返回结果。

```json
{"success":true,"revision":8,"changed":1,"unchanged":0,"skipped":1,"results":[{"account_id":41,"result":"changed","reason":null},{"account_id":42,"result":"skipped","reason":"binding_changed"}]}
```

错误示例。会话过期由现有管理员边界处理，前端兼容非 JSON 拒绝响应。

```json
{"success":false,"code":"revision_conflict","message":"配置已变更，请刷新后重新确认。"}
```

400 参数错误，401/403 认证或来源拒绝，405 方法错误，409 配置冲突，413 请求过大，415 类型不符，503 存储或服务不可用。明确失败与写入结果未知分开显示。

## 可见状态和统计

| phase | 页面含义 | 后续动作 |
|---|---|---|
| `excluded` | 未加入或绑定已失效 | 不发 |
| `waiting` | 已知重置点，等待到期 | 到时检查 |
| `due` | 已到期或首次核对 | 领取并复核 |
| `observing` | 样本不足 | 只查额度 |
| `sending` | 已登记发送意图 | 重启后仅核验 |
| `verifying` | 等待确认倒计时 | 只查额度 |
| `blocked` | 暂缓，显示原因 | 到下次检查时间或授权改变时复核 |
| `review` | 自动核验仍无结论 | 可申请只读复核 |

`reason` 为空或使用以下分组。前端用本地文案表，未知码显示“状态待核对”。

- `quota_auth` 表示额度接口明确返回上游账号鉴权失败。只凭此字段无法判断是否已进入恢复队列。按同目的地最新任务读取实际执行状态。
- `busy` 包含任务互斥、租约竞争等情形。被取代的待复查不占用。统计当前原因时不要累加当日跳过数。
- 资格类：`binding_changed`、`not_plus`、`disabled`、`paused`、`busy`、`limited`、`weekly_guard`、`credit_risk`。
- 出口类：`egress_conflict`、`egress_unavailable`、`egress_changed`。独立字段 `egress` 枚举 `unknown/configured/verified_same/conflict/unavailable/changed`。只有请求级有效证据可用 `verified_same`。
- 证据类：`sample_needed`、`quota_unknown`、`quota_auth`（上游单账号鉴权失败，暂缓五分钟）、`permission`（管理权限异常，停止派发）、`probe_failed`、`send_unknown`、`unconfirmed`、`storage`。不会把 403 一律归给上游账号。

`outcome` 记录最近周期结果，和当前阶段分开。无结果为 null。按上海时区自然日统计，以首次发送意图时间归属派发日，跨日核验更新原日，同周期只计一次。为防崩溃漏记，`sent` 是持久化派发意图数，页面标为“已派发”，不当作成功请求数。它等于 `confirmed`（成功终态且固定窗口）、`uncertain_active`（窗口运行但来源未明）、`pending`（核验中或待核对）、`failed`（明确失败且核验未见新窗口）之和。确认率为 confirmed / sent，分母为零显示“—”。`already_active` 为派发前发现已启动，单列。跳过原因按当日身份、周期、原因去重，可重叠，不并入派发数。到期积压只统计当前可领且已到期的工作，最老等待在无到期项时为 null。
