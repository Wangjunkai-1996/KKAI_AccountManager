# 套餐复核队列与管理接口

本开发规格供负责 SQLite、服务端和页面联调的开发者使用。下列数据结构、路由和报文均为拟实现契约。历史付费、已知 Free 和缺少 Sub2 绑定的账号共用一个本地套餐复核消费者。付费池原有的 401 恢复继续由原任务负责。复核只读取该任务最终落库的套餐证据。[批准方案](/Users/tokk/Desktop/KKAI_AUTH/docs/free-account-implementation-plan-20261128.md) · [当前付费检测的绑定条件](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_checks.go:384) · [恢复中实际套餐分流](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery.go:643)

## 本地账号列表

`GET /api/free-accounts` 只查询本地 SQLite。按一次只读事务和同一个 UTC `as_of` 计算计数与分页，防止令牌恰好到期时两个结果互相矛盾。按 AUTH ID 去重，允许无绑定记录。参考现有当前凭据版本的查询。已有历史页会向 Sub2 同步账号状态，此接口应直接调用 store。[可信套餐观察](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery.go:1128) · [历史页的远端同步](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/history.go:101)

| 参数 | 拟实现语义 |
|---|---|
| `view` | `free`（默认）或 `candidates`。Free 视图收录最近一次明确可信套餐为 Free 的非终态账号。候选视图收录当前在 Free 归档以外、有历史付费或可核实工作区事件的非终态账号。 |
| `status` | `all / available / needs_reconfirmation / plan_unconfirmed / needs_credentials`。Free 默认 `available`，候选默认 `all`。只有 Free 视图能产生 `available`。 |
| `candidate` | `all / historical_paid / workspace_issue`，默认 `all`。仅候选视图允许非 `all` 值。一个账号命中两种原因也只计一次。 |
| `q` | 去空白后按邮箱字面子串（大小写无关）或完整十进制 AUTH ID 查询。绑定参数，按字面处理 SQL 通配符。 |
| `sort` | `confirmed_desc`（默认，最近明确 Free 时间降序）、`expires_asc`、`email_asc`，未知时间排在已知时间之后。排序值相同时按账号 ID 升序。 |
| `page / page_size` | 正整数，默认 1、25，页大小上限 100。超出总页数返回空数组，保留真实计数。 |

在当前账号全部成功记录中先取最大 ID，再检查该行是否有可信来源 `oauth_login / token_refresh` 和明确 Free。取最新历史结论时只认有定义的 Free 或受支持付费套餐。旧的 `legacy_oauth_login`、单独的 `accounts.plan_type` 可提供人工盘点线索。终态或独立本地废弃直接排除。“Free → 空”留档待确认，“Free → Plus → 空”进入候选。连续确认多次 Free 时，回到本轮连续 Free 的起点找最近一次明确前态。有凭据支持的 Plus/Team/Business 家族前态能标记 `paid_to_free`，首个可追溯观察就是 Free 标记 `first_free`，历史缺口或前态无法证明标记 `unknown`。[登录观察落库](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:1382) · [刷新观察](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery.go:1076) · [历史证据迁移](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:466)

列表的 `expires_at` 取当前成功行新增的 `login_attempts.access_token_expires_at`（可空 INTEGER，UTC Unix 秒），来源限于该 AT 的有效 exp 或同次交换对该 AT 的 expires_in。读侧按版本判定，排除刷新继承的旧账号到期时间和单独的 ID token 到期时间。旧版本缺乏此凭据版本的 AT 到期证据时返回 null。资格是面向当前版本的一次判定。明确 Free、当前完整 AT/RT、AT 到期时间晚于 `as_of`、没有当前授权阻断时为 `available`。仍可使用的账号即使暂缺用于下次重登的登录资料，也可展示为可用且 `can_confirm=false`。需要复核且缺少登录资料时优先 `needs_credentials`。有历史 Free 而本次成功授权的套餐为空、未知或相互冲突时为 `plan_unconfirmed`。其余曾确认 Free 但 AT 已到期、到期未知、OAuth 不全、有同版本撤销或身份阻断时为 `needs_reconfirmation`。候选仅取 `needs_credentials / needs_reconfirmation`。瞬时网络失败保留此前仍有效的证据，错误归属、版本及后续成功须一起判断。复核中通过 `active_item_id` 展示，可与原资格并存。[到期时间语义](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/client.js:2343) · [当前版本的授权失效类型](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_checks.go:129)

`counts.total` 是 `view/q/candidate` 范围内的总数，等于四种资格计数之和。`matched_total` 再应用 `status`，仍在分页之前。`rows` 才应用排序和分页。所有接口中的时间为 RFC 3339 UTC 或 `null`。ID 中账号和逐号项为正整数，批次 ID 为不透明字符串。下例为拟实现列表响应，邮箱为虚构示例。

```json
{
  "success": true, "page": 1, "page_size": 25, "matched_total": 1, "as_of": "2026-11-28T08:00:00Z",
  "counts": {"total": 1, "available": 1, "needs_reconfirmation": 0, "plan_unconfirmed": 0, "needs_credentials": 0},
  "rows": [{
    "account_id": 101, "email": "example@example.test", "credential_version": 57,
    "current_plan": "free", "plan_observed_at": "2026-11-28T07:00:00Z", "last_free_at": "2026-11-28T07:00:00Z",
    "source": "paid_to_free", "eligibility": "available", "expires_at": "2026-11-29T07:00:00Z",
    "has_login_credentials": true, "has_oauth": true, "can_confirm": true,
    "active_item_id": null, "last_result_code": "free", "candidate_reasons": []
  }]
}
```

`current_plan` 仅取当前版本的受支持观察，未知为 `null`，`plan_observed_at` 为这次可信成功记录的完成时间，未取得可信观察时为 `null`。独立的 `last_free_at` 来自最后一次明确 Free。`has_oauth` 指两个加密令牌都存在。`has_login_credentials` 指保存了启动登录所需资料，缺少可选 TOTP 不直接判缺资料。`can_confirm` 由当前本地资格、资料和在途状态计算，提交时重新判定。返回的 `last_result_code` 是最近一次已完成的复核结果或脱敏原因码，未复核过为 `null`。列表使用字段白名单，令牌、密码、TOTP、代理、原始响应和登录 SSE 结果只存在各自原有保护边界。[历史重登的浏览器令牌处理](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/client.js:2987)

## 批次协议

| 拟实现路由 | 行为与响应 |
|---|---|
| `POST /api/plan-confirmations` | JSON 请求 `{"request_key":"review-001","account_ids":[101,102]}`。创建首个回执返回 201。相同请求重放返回 200。两者均含 `success,reused,batch`，批次含逐号回执。 |
| `GET /api/plan-confirmations/{batch_id}` | 200，返回 `{success,batch}`，含逐号项，已结束批次也能读取。 |
| `GET /api/plan-confirmations?state=active` | 200，返回 `{success,batches:[...]}`。返回全部 `active / stopping` 摘要，按创建顺序和 ID 排序，结构同批次但省略 `items`。 |
| `POST /api/plan-confirmations/{batch_id}/stop` | JSON 请求 `{}`。200，返回 `{success,batch}` 最新快照。已停止或已完成时直接返回原结果。 |

使用当前管理登录、同源校验、已配置的管理网关、`Cache-Control: no-store`。POST 只收单个 JSON 对象，最多 32 KiB，拒绝未知字段、多余 JSON、缺失或空账号组。客户端只能提交 `request_key` 和 `account_ids`。服务端产生触发来源、原绑定和授权信息。请求键限定为 1–128 字符的可打印 ASCII 字母、数字、点、下划线或连字符，保留内部 `workspace-` 前缀。账号 ID 必须是正整数，原数组 1–100 项。去重、排序后生成规范化参数摘要，再进行幂等检查。[鉴权与同源](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/admin_auth.go:138) · [路由挂载](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/main.go:201) · [现有 JSON 限制](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/account_checks.go:473) · [现有请求键模式](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_checks.go:298)

所有路由拒绝未列出的查询参数与重复键，包括重复但同值的参数。未知枚举、超过整数范围的 ID/分页、显式空枚举或空页码均返回 400。省略字段使用默认值，搜索词可为空。集合 GET 只接受一次 `state=active`，其他批次路由不接受查询项。JSON 请求拒绝重复成员名、null 和非对象，账号数组内可重复 ID，经规范化只生成一项。

下例为拟实现的提交回执。一个账号已有其他批次在处理时，这次请求可以只生成回执并立即结束。

```json
{
  "success": true, "reused": false,
  "batch": {
    "id": "b-example", "state": "completed", "trigger": "manual", "pause_reason": null,
    "created_at": "2026-11-28T08:05:00Z", "finished_at": "2026-11-28T08:05:00Z",
    "counts": {"requested": 1, "accepted": 0, "already_running": 1, "skipped": 0, "finished": 0, "free": 0, "paid": 0, "plan_unconfirmed": 0, "failed": 0, "requires_action": 0, "canceled": 0, "superseded": 0},
    "items": [{"id": 98, "account_id": 101, "disposition": "already_running", "state": "skipped", "outcome": null, "reason_code": "already_running", "owner_batch_id": "b-earlier", "next_retry_at": null}]
  }
}
```

- 批头 `pause_reason` 是只读派生字段。当自动批次仍 active 且现有自动恢复开关关闭时为 `auto_recovery_disabled`，其他情况为 null。详情与活跃摘要使用同一判断。
- `trigger` 为 `manual / workspace`。`disposition` 为受理时冻结的 `accepted / already_running / skipped`。后两类永久是 `state=skipped`，前者可通过 `owner_batch_id` 查看原批次，均无停止其他任务的权限。普通跳过原因包括 `account_missing / account_terminal / credentials_missing / outside_scope`。
- 自有项在 `queued / running / retry_wait` 时仍在途。成功取套餐为 `state=completed` 且 `outcome=free / paid / plan_unconfirmed`。其余终结状态为 `requires_action / failed / canceled / superseded`，`outcome=null`。每项的 `reason_code` 为机器码或 `null`，例如 `credentials_missing / identity_changed / workspace_issue / interrupted / account_terminal / stopped / version_changed`。普通检测的“账户不可用”描述需要核实原码和来源。稳定主体冲突、再次遇到相同工作区异常均以 `requires_action` 结算。
- `requested = accepted + already_running + skipped`，`finished = free + paid + plan_unconfirmed + failed + requires_action + canceled + superseded`，`accepted − finished` 是自有在途数。`needs_credentials` 的逐号汇总可从 `reason_code=credentials_missing` 计算，属于 `skipped` 或 `requires_action` 的子集。批次结算仅依赖自有项。若全部跳过或重叠，`accepted=0`、`state=completed`。
- 错误采用 `{success:false,code,message}`。400 表示参数错误，404 表示批次不存在，405 表示方法错误，409 `idempotency_conflict` 表示同键异参，413/415 表示体积或类型错误，503 `confirmation_unavailable` 表示存储或消费者初始化失败。受保护路由沿用管理层的 401/403。合法 ID 的逐号资格差异通过回执表达。重连先 GET 已知批次。丢失首次响应时重发相同键和参数，过期管理会话遵循现有重新登录操作。[管理会话处理](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/client.js:1)

## SQLite 记录及事务

两张表表示一个复核队列。批头保存请求生命周期，即使无人受理也有稳定回执。逐号项同时保存选择结果和自有任务状态，无需额外的账号副本或任务关联表。

未显式声明 NULL 的字段统统 NOT NULL，无显式 DEFAULT 的值由同一写事务提供。所有时间戳为 SQLite INTEGER UTC Unix 毫秒，登录历史中的到期时间及完成时间按秒读取后再转换。枚举均加 CHECK，取值为协议定义。索引和外键如下。

| 表 | 冻结字段 |
|---|---|
| `plan_confirmation_batches` | `id TEXT PRIMARY KEY NOT NULL`，`request_key TEXT UNIQUE`，`request_hash TEXT`（规范请求的 SHA-256 小写十六进制），`trigger TEXT`，`state TEXT DEFAULT 'active'`，`created_at INTEGER`，`finished_at INTEGER NULL DEFAULT NULL`。 |
| `plan_confirmation_items` 标识 | `id INTEGER PRIMARY KEY AUTOINCREMENT`，`batch_id TEXT REFERENCES plan_confirmation_batches(id) ON DELETE RESTRICT`，`account_id INTEGER CHECK(account_id>0)` 保存请求原 ID，不设 accounts 外键以保留不存在/已删除记录的回执。`disposition TEXT`，`state TEXT`，`source_version INTEGER CHECK(source_version>=0)`，无成功版本或账号不存在时显式存 0。 |
| 结果、所有者和证据 | `outcome TEXT NULL`、`reason_code TEXT NULL`、`owner_item_id INTEGER NULL REFERENCES plan_confirmation_items(id) ON DELETE RESTRICT`、`workspace_event_id INTEGER NULL REFERENCES account_lifecycle_events(id) ON DELETE RESTRICT`、`attempt_id INTEGER NULL REFERENCES login_attempts(id) ON DELETE SET NULL`，均 DEFAULT NULL。workspace 批次的逐号项持有首发事件 ID，可通过 `owner_item_id` 接收同源手动项的结果。普通手动项的事件字段为空。冻结的原恢复授权和绑定只在持久生命周期事件中保留一份，逐号项通过该外键读取。 |
| 时间与退避 | `retry_count INTEGER DEFAULT 0 CHECK(retry_count>=0)`、`next_retry_at INTEGER NULL DEFAULT NULL`、`created_at INTEGER`、`updated_at INTEGER`、`finished_at INTEGER NULL DEFAULT NULL`。运行恢复只根据状态、实际 attempt 和源版本决定可重试性。`pause_reason` 来自既有持久自动开关，不需独立列。 |
| 每轮登录归属 | 给 `login_attempts` 增加 `plan_confirmation_item_id INTEGER NULL DEFAULT NULL REFERENCES plan_confirmation_items(id) ON DELETE RESTRICT` 并建索引。普通登录保留 NULL。允许一个 item 有多轮 attempt，item 上的 `attempt_id` 始终指向当前轮。 |
| 唯一与领取索引 | `UNIQUE(batch_id,account_id)`、`UNIQUE(attempt_id) WHERE attempt_id IS NOT NULL`、`UNIQUE(account_id) WHERE disposition='accepted' AND state IN ('queued','running','retry_wait')`、`(state,next_retry_at,id)`。 |

批次和逐号回执没有删除路由。账号删除沿用原有的有效任务检查，在途自有项列入此检查。允许删除账号后，其登录历史原有级联行为仍可执行，保留批次和逐号的最终 outcome。被复核引用的生命周期证据作为审计历史保留，采用 RESTRICT，避免可执行的证据在操作期间消失。自动事件键由首发持久事件 ID 派生。工作区、源成功版本、来源与原码、冻结绑定和原恢复授权字段见下文交接，均保存在个人终态擦密之外的安全元数据中。

数据库约束确保只有 accepted 项可有实际 attempt，只有 completed 项能有 outcome。首次受理时按排序后的 ID 在一个写事务创建批头及所有回执，先查相同请求键再查各账号资格。不同键竞争由部分唯一索引兜底，在写事务中识别已有项。SQLite 忙时回滚并重试原事务，避免只受理半批。持久键匹配应先于当前资格、自动开关或出口配置判断。重叠项的停止权归其 `owner_item_id` 对应的原批次。重复键读取原行及其最新进度。[已有事务内幂等复查](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_checks.go:351)

用批次 `active → completed` 或 `active → stopping → stopped` 表示自然结束和显式停止。停止事务只把本批 queued/retry_wait 自有项改为 canceled，并把批头改为 stopping。运行项依据其 attempt 的实际完成结果结算，再清空剩余在途数。无自有运行项的批次可在同一事务 stopped。已 completed/stopped 的批次保留终值。逐号状态、计数查询和批头终结必须共享同一事务或一致快照。

## 后台执行与重启

1. 服务启动先完成库迁移和中断恢复，再启动一个可取消的本地消费者。它读取最早到期且所属批次 active 的自有项，以比较并更新领取。持久队列决定待执行工作，进程内唤醒只用于减少轮询。服务关闭先发取消，等待在途 OAuth 返回并持久化结果，再关闭数据库。
2. 沿用现有按账号互斥的 lease。先申请账号锁，再申请共享全局登录槽，保证同一时刻只有一个入口能处理该账号。领取后重新检查终态、身份、资料、批次、当前成功凭据版本及工作区证据。手动点击捕获的 `source_version` 允许 0（从未成功）。启动 OAuth 前必须与当前版本相等。其他入口先成功则以 `superseded/version_changed` 结束，并重新派生可用清单。占锁冲突释放资源、排在其他账号后短时再试，不消耗一次 OAuth 尝试。[恢复锁](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery.go:928) · [共享槽](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery.go:995)
3. 登录 attempt 的创建、冻结原绑定、写入本项 `attempt_id` 及进入运行状态放在同一事务。拟从 `beginAttemptLocked` 中抽取接受 `tx` 的公共部分。领取标记如已置 running 尚无 attempt，重启可重排。每轮失败或中断先结案旧 attempt，再以新 ID 替换本项的当前 attempt。原登录历史保留。按上述结构在同一事务赋值 `plan_confirmation_item_id`，可定位该项每次尝试。[已有建 attempt 与冻结绑定](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:722)
4. 在事务外选择出口并发起现有 OAuth。按选定账号 ID 从原存储读取资料，用 `WithSingleAttempt` 限制本轮登录，采用项目现有登录超时、邮箱、同次令牌身份和稳定主体校验。出口未配置或不可用按现有分类处理。原账号有绑定时沿用当前出口选择，无绑定时取已保存或项目允许的线路。网络和浏览器阶段不持有 SQLite 写事务，账号 lease 由调用者统一持有并释放。[出口选择](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery_egress.go:157) · [邮箱和套餐检查](/Users/tokk/Desktop/KKAI_AUTH/internal/login/service.go:774) · [稳定主体检查](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/history.go:403)
5. 回包后以独立、短超时的持久化上下文检查 `item.id / state / attempt_id / account_id / source_version` 及账号终态，再用 `finishAttemptTx` 保存凭据和精确套餐观察，在同一事务结算逐号项，必要时登记有权的原恢复续接。CAS 不匹配的迟到结果只保留脱敏原因。停止与回包并发时，持久化成功结果优先。确实取消且无成功结果的 attempt 按中断/取消结算。当前 store 只允许一个数据库连接。上述所有事务内读取和写入均传同一个 `tx` 或兼容查询接口。在事务持锁时另走 `s.db` 会等待自身持有的连接。[SQLite 连接池](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:195) · [共同落库函数](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:1350)

临时网络、上游、限流使用现有错误分类和 `recoveryRetryDelay`，持久化重试次数与下次时间，遵守 Retry-After。manual 与 workspace 项的可重试错误都进入 retry_wait。每轮单次 OAuth 受 WithSingleAttempt 约束，是否领取下一轮由此复核队列按持久证据判断。两类均使用当前 auth_page_timeout 三次失败门槛，耗尽进入 requires_action 并注明原因。身份冲突、出口需人工修复或相同工作区再次异常直接进入 requires_action。账号级终态立即撤销队列资格。内部存储失败暂停领取并保留可恢复状态，不能以网络失败为由重复发出尚未结案的登录。[退避算法](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery.go:1134) · [既有超时上限](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery.go:1262)

终态事务需把新队列纳入取消范围。由本项登录确认个人终态或本地废弃时，在同一事务保存失败 attempt、清密和 `state=failed, reason_code=account_terminal`。具体原因保留在该 attempt 和生命周期事件的已有脱敏错误码中，其他未完成自有项取消。通过当前 attempt 找到所属 item，终态 helper 和调用方只由一处负责结算本项，避免 helper 已取消后调用方又按 running 更新失败、导致整笔终态事务回滚。其他入口确认终态时，同事务取消相应复核项并结算批次。`cancelSub2ForFreeTx` 只取消相关付费任务，当前套餐复核项应正常结算为 completed/free。账号删除入口也要查新队列在途项。[现有统一终态事务](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_policy.go:345) · [Free取消付费任务](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_policy.go:191)

| 重启时本地状态 | 处理 |
|---|---|
| queued / 到期 retry_wait。running 且尚未创建 attempt | 批次仍 active、触发条件和版本成立时重新领取。 |
| 找到已成功落库的本项 attempt | 从该精确记录取得结果，幂等补结算。若已出现较新成功版本，另由列表显示当前版本。续接付费恢复仍必须满足当前版本。 |
| 失败 attempt 已落库 | 依据持久原因和停止标记结算或恢复原退避时间。 |
| attempt 被启动恢复改为 interrupted | 先核查已提交结果、停止、换版及阻断证据。两种触发来源都在源版本匹配且可重试时按退避开始一次新的授权，自动项还须满足开关和工作区证据。遇身份/归属不明进入 requires_action/interrupted。上游已响应但本地未落库的窗口不能还原上次凭据。通过新 attempt 区分每轮授权。 |
| 账号已终态、已删除、源版本被替换，或批次 stopping | 逐项回收，优先结算已经持久保存的结果，剩余项 canceled 或 superseded。最后结算批头。 |

启动顺序需要考虑通用恢复已经把 running 登录改为 interrupted。进程内通知缺失、断网或页面关闭均可从持久状态恢复。[现有中断恢复](/Users/tokk/Desktop/KKAI_AUTH/internal/store/store.go:520) · [已有重启断点测试](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery_test.go:437)

## 工作区事件与付费恢复的交接

队列引用的首发工作区事件位于 `account_lifecycle_events`。首行的 `parent_event_id` 是 NULL，后续不同来源的原始证据各追加一行并通过该字段引用首行，外键为 ON DELETE RESTRICT。首行的不可变冻结字段为 `source_credential_version, workspace_id, destination_key, binding_id, remote_id, operation_id, binding_version`。已有授权时同时冻结 `source_recovery_task_id, recovery_source_version, recovery_result_version, original_schedulable, pause_receipt, remote_marker, remote_updated_at`。无原绑定时远端字段为 NULL，无续接资格时恢复字段为 NULL。绑定和任务编号为审计值，不随原对象删除。恢复任务自身以可空 `account_recovery_tasks.workspace_event_id` 外键（ON DELETE RESTRICT）引用同一首行。表字段类型和纠正事件的单独用途由生命周期规格定义。[生命周期持久证据](/Users/tokk/Desktop/KKAI_AUTH/docs/free-account-development-20261128/lifecycle-and-migration.md)

- 生命周期模块接收受信来源、原机器码、AUTH ID、凭据版本、工作区 ID 和已有的原绑定快照，以首条经核实的事件建立持续工作区异常记录。AUTH 和 Sub2 报告同一账号、版本、工作区的三种订阅/工作区机器码时复用这条记录。保留每个来源和原码以供追查。无法定位账号、工作区或版本时，只显示待核实的原因。
- 自动恢复打开、仍有本地登录资料、持续异常尚未处理时，使用保留请求键 `workspace-<首次事件ID>` 幂等提交，一账号一批。消费前重新核对开关和事件。入队时开关关闭则保留 lifecycle 待处理状态。已入队后关闭时，保留 active 批头及原 queued/retry_wait 项、退避时间和请求键，领取谓词和 OAuth 启动前再次读取持久开关。关闭期间显示批头 pause_reason=auto_recovery_disabled。在途 OAuth 已开始则照常保存实际结果，任何远端续接还要检查当前开关与授权。重新开启即唤醒消费者，优先重查原项、原版本和事件，后续同一问题继续使用原请求。手工复核不受该自动开关控制。新证据与待受理标记同一事务保存，提交后通知消费者。启动、重新开启或唤醒时扫描持久未受理事件并幂等建批。
- 一个手动项已在处理同一账号和版本时，自动批次记录 already_running 并保存事件与所有者项的关联，消费该项的精确结果。若所有者停止、失败或无法证明归属，将工作区事件保留待处理。复核产生的新 attempt 继承原事件上下文，同一工作区再次报告该类异常时结束 requires_action，避免仅凭版本变动重复登录。只有先取得可信结论、确认原持续异常已解除，又出现独立新异常时才创建新事件。
- 所有本地复核以本地保存意图登录。普通复核取得付费时只保存凭据和套餐。当前 Free 时走现有冻结绑定与付费前态举证后才能清理旧 Sub2，对未知套餐则只存本地证据。若工作区异常发生时已有有效的原恢复授权，记录具体 `source_recovery_task_id`、事件与被冻结绑定。成功取得明确付费后，原任务在同一事务核对当前开关、AUTH ID、源版本、精确 attempt、原目的地/工作区、绑定 ID/operation、人工停调状态，并以 CAS 记录自己的新凭据断点。付费 worker 从这个断点走原验证、写回和调度检查。绑定、身份或权限存在差异时保留本地结果并记录原因。人工确认和本地队列始终不能自行创建远端交付权限。[付费断点写入](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery.go:1094) · [恢复前置校验](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery.go:529) · [Free 退池证据](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_policy.go:206)

对允许恢复的原任务，将其置为既有 `unknown` 状态，机读原因为 `workspace_review_pending`，清空自动重试时间。记录进入等待时的阶段、源版本、已有结果版本和受影响原绑定。续接事务比较冻结时的有效版本（优先当时的 result，否则 source），确认本项本次 paid attempt 对应当前最新版本，再把原任务的 `result_credential_attempt_id` 指向它，置 `queued` 并关联原工作区事件。任何未结算的远端写入先核实实际结果。原付费 worker 对带工作区事件的续接先复验同一持续异常、精确 CAS 和恢复资格，再进入已有“已取得结果版本”的快捷分支。远端标记按该次冻结的上一个结果/源版本核实，操作前再读取实际暂停归属、原账号身份和绑定。普通 resume 保留既有判断。[断点提前返回](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery.go:1009) · [远端暂停和标记校验](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery.go:1304)

## 定向验收

下列为开发阶段拟新增或调整的用例，不代表已实现。建议将 store 队列、只读账号查询、HTTP handler 和 worker 各置于各自模块。前端使用独立模块和 `free-accounts.test.cjs`。原有登录和恢复只抽取两边实际共用的事务与校验逻辑。

| 用例组 | 必须经过的实际路径 |
|---|---|
| `TestFreeAccount*` | 当前可信 Free、Free 再未知、Free 再付费再未知、过期、终态、短暂网络失败、同版本撤销、缺登录资料、无绑定、缺失或矛盾的旧元数据。校验 counts 和 matched_total 的筛选口径、稳定分页、响应无凭据、GET 不触发远端。 |
| `TestPlanConfirmation*` | 管理认证/同源/严格 JSON。同键多次、同键异参、全跳过、不同批次交叉、停止重叠批次。两个执行入口争用同账号、释放全局槽、换版、事务中断回滚。三种重启窗口、已保存成功优先、旧回包被拒，按现有重试时间恢复。 |
| `TestWorkspaceAvailability*` | 同一工作区跨 AUTH/HTTP/SSE/Sub2 去重、手动/自动重叠、在途 OAuth 期间关开关仍保存、关后 queued/retry_wait 保留及再开启复用原项、同一持续异常跨版本再次上报、原绑定/人工停调变化、受保护原恢复断点接续、手动本地复核没有交付创建权。 |
| `TestWorkspaceReclassification*` | 与生命周期负责人对照已纠正记录、真实终态及已清凭据的资格。旧断言 `TestPaymentRequiredIsOfficialDeactivation` 和 `TestRecoveryProbePaymentRequiredIsOfficialUnavailable` 须更换为工作区异常预期，保留真实个人封禁及裸 402 用例。[旧 store 用例](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_test.go:51) · [旧恢复用例](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/sub2_recovery_verify_test.go:201) |

已有 `TestRecoveryCheckpointResumeAndCredentialVersionGuard`、`TestLifecycleFreeFrozenBinding` 和 `TestFirstFreeLoginRejectsSubjectChange` 分别提供精确版本、原绑定及主体身份的回归基线。真实付费或 Free 数量由实施时的只读盘点提供。[版本保护](/Users/tokk/Desktop/KKAI_AUTH/internal/store/account_recovery_test.go:223) · [原绑定举证](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_policy_test.go:38) · [主体冲突](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/first_free_login_test.go:157)
