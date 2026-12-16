# 图服库存代次与分页 API 契约

本文定义图服 `/internal/accounts` 的分页和单账号回执契约。它面向 AUTH 普通号池同步，解决额度或用量变化导致多页扫描反复中断的问题。

## 请求和响应

保持现有管理认证、路由和参数。

```http
GET /internal/accounts?source_instance=auth-prod&after_account_id=100&limit=100
```

列表响应必须包含以下顶层字段。

| 字段 | 类型 | 语义 |
| --- | --- | --- |
| `target_instance` | 字符串 | 本图服实例身份。AUTH 必须与配置目标完全相等 |
| `as_of` | RFC 3339 UTC 时间 | 本页回执投影统一采用的服务端读取时刻 |
| `inventory_revision` | 字符串 | 指定目标和来源的成员及管理身份代次，详见下文 |
| `snapshot_revision` | 字符串 | 当前版本的完整回执内容摘要，兼容保留 |
| `rows` | 数组 | 本页回执，按 `account_id` 严格升序 |
| `next_after_account_id` | 正整数或 `null` | 有下一页时等于本页末行账号 ID。末页必须显式返回 `null` |

每个托管账号行还必须包含正整数 `row_revision` 和非负整数 `usage_revision`。具体语义如下。

| 修订字段 | 语法和版本范围 | 重启或恢复时的规则 |
| --- | --- | --- |
| `inventory_revision` | 32 位小写十六进制 epoch、冒号和 `1` 至 `18446744073709551615` 的 ASCII 十进制序号。AUTH 校验格式并提取 epoch 作为版本域，跨页要求完整字符串相等。 | 普通进程重启保留原值。备份恢复、重建账本、切换存储或版本元数据不可信时，必须先生成未使用过的新 epoch，再开放回执服务。 |
| `row_revision` | `1` 至 `9007199254740991` 的整数，在同一 `(target_instance, source_instance, inventory epoch)` 内由来源级计数器分配。 | 普通重启保留计数器。只有切换到新库存 epoch 才能从 1 重新建立基线。耗尽时停止提供该来源列表并先切换 epoch。 |
| `usage_revision` | `0` 至 `9007199254740991` 的整数，按 `(target_instance, source_instance, inventory epoch, account_id)` 比较。 | 普通重启保留值。新 epoch 的完整扫描成功提交时，AUTH 才为该 epoch 建立新的账本修订基线。 |
| `as_of` | RFC 3339 UTC 时间，仅描述该响应生成投影时的墙钟时间，不是单调版本。 | 服务时钟回拨不会让 AUTH 回退持久状态。较早时间戳只会使 advisory 投影被拒绝并暂时标旧，不能证明持久响应本身较旧。 |

`limit` 取 1 至 100。`after_account_id` 是排他游标，首请求传 0。列表包含来源下的全部托管行，包括已暂停或已移除的托管回执，以维持完整成员视图。过滤只按 `source_instance` 完成，分页不得改变代次所覆盖的集合。

```json
{
  "target_instance": "image-prod-a",
  "as_of": "2026-12-16T02:10:00.123456Z",
  "inventory_revision": "52f0c8af91234e5aa01072bc319bb422:184",
  "snapshot_revision": "2b99b055e4c7742f4e1060385f74682cc8c6a69cf88df6fa99955cbfc5b214dd",
  "rows": [
    {
      "source_instance": "auth-prod",
      "account_id": 101,
      "row_revision": 927,
      "operation_id": "64e88d5d-7c21-4f97-a8e7-18d9a63cbb1a",
      "accepted_revision": 9,
      "active_revision": 9,
      "credential_revision": 3,
      "desired_state": "active",
      "state": "ready",
      "web_user_id": "user-redacted",
      "workspace_id": "workspace-redacted",
      "quota_remaining": 4,
      "quota_checked_at": "2026-12-16T02:10:00Z",
      "checked_at": "2026-12-16T02:10:00Z",
      "usage_revision": 42,
      "successful_images_total": 58,
      "recent_usage": []
    }
  ],
  "next_after_account_id": 101
}
```

示例中的账号、实例、身份和额度均为合成数据。实际响应不得包含访问令牌、刷新令牌、内部租约 ID 或其他凭据。

## 版本与读取时刻的边界

### `row_revision`

这是单行当前回执的持久修订号，与 `inventory_revision` 和 `usage_revision` 分工。它是来源级单调递增的安全整数，写入每条托管账号回执。AUTH 只在相同 `(target_instance, source_instance, inventory epoch, account_id)` 内比较。新建行取得比该 epoch 下来源先前写入更大的修订号，删除后重建也不得复用旧值。耗尽时写入失败并停止提供该来源列表，禁止回绕；维护操作须先切换新 epoch，再从新基线开始。

每次持久化账号回执发生变化都必须推进 `row_revision`，即使该变化只影响一个非库存字段。库存字段变化同时推进 `inventory_revision` 和该行的 `row_revision`。一笔原子事务可以对同一来源推进一次来源计数器，并给所有受影响行写入该次新修订号。无变化的读取、命令重放和单纯时间流逝不推进。

| `row_revision` 覆盖的持久状态字段组 | 字段和依赖 |
| --- | --- |
| 管理与身份 | `operation_id`、`accepted_revision`、`active_revision`、`credential_revision`、`desired_state`、`permanent`、`terminal_blocked`、`source_instance`、`account_id`、`web_user_id`、`workspace_id`、`plan_type` |
| 生命周期与观察 | 持久状态或由持久事实确定的 `state`、`observation`、`checked_at`、`next_check_at` 及终态或需复核证据 |
| 额度和用量账本 | `usage_revision`、`quota_mode`、`quota_remaining`、`quota_total`、`quota_reset_at`、`quota_checked_at`、额度不确定标记、`last_used_at`、`successful_images_total`、`recent_usage`、`cycle_success_ranges` |
| 派发状态的持久依据 | 持久冷却时间、别名和身份占用、活动租约、预约、尝试状态，以及改变该账号 `dispatch_block_reason` 的跨账号冲突事实 |

时间派生投影只包含 `dispatch_block_reason`、按读时刻计算的 `cooldown_until` 和 `quota_recheck_not_before`。这些值按同页 `as_of` 解释，只供保守展示。它们依赖的持久事实仍受 `row_revision` 保护。`state` 可直接使用持久状态或由持久事实确定，例如按额度不确定标记规范化状态。同一行修订下的 `state` 须一致。新增随读取时刻变化的字段须在契约中明确列为时间派生投影。

AUTH 用 `row_revision` 原子排序和合并整组持久回执状态。低修订行不得覆盖当前状态组。高修订行整体替换非账本持久状态，再依 `usage_revision` 独立合并额度和用量账本。相同 `row_revision` 且持久字段相同是幂等重放。相同修订号却有不同持久字段时视为协议错误，保留现值并标记该行同步不完整。普通进程重启必须从持久化的计数器和账号行恢复，不能把行修订号清零。存储恢复、迁移、计数器耗尽或版本元数据丢失导致任何计数器可能回退时，必须在服务列表前切换到从未使用过的新 `inventory_revision` epoch；新 epoch 开始后，`row_revision` 与 `usage_revision` 可在新域内重新编号。AUTH 只在新 epoch 的完整扫描成功后切换基线，并拒绝已切换后到达的旧 epoch 响应。

#### 库存 epoch 切换

切换 epoch 会重置 AUTH 的整池修订比较域。同一来源的扫描须串行化，每轮分配本地扫描代号。首屏或后续页首次发现不同于活动基线的 epoch 时，AUTH 立即中止当前扫描，在处理该页任何行之前持久设置 `inventory_epoch_pending`。这个待实现的门禁阻断新任务领取、派发、批量准入及有外部副作用的 HTTP 业务动作，同时将清单设置为待同步并呈现 `sync_error=snapshot_incomplete`。若门禁写入失败，当前进程停止相关业务动作并拒收候选，重启后先完成一次当前 epoch 的全量扫描，再开放相关入口。

门禁生效后，已在途请求仅可读取或把可安全结算的结果写回旧活动域。其写入事务须核对请求发出时绑定的目标、来源、活动 epoch 和请求代号。AUTH 从游标 0 开始候选扫描，使用新的扫描代号，暂存原始回执并校验所有页的完整版本一致、行及游标有效、明确到达末页。暂存期间不执行会更新绑定、任务或回执生命周期的对账。应用候选前等待在途 worker 和写入退出，并在事务内再次核验活动 epoch、候选 epoch 和扫描代号。已失效扫描、已退役 epoch 或非当前候选的迟到响应一律拒收。

完整候选通过验证后，AUTH 在同一个本地写事务内重验 `ImageSyncGuard`、应用全部候选回执及相关本地绑定和任务状态、处理未见成员、提升活动 epoch、持久记录上一活动 epoch 已退役、更新完整同步时间并清除 `inventory_epoch_pending`。该事务禁止外呼，提交后才开放门禁。候选行按新 epoch 建立 `row_revision`、`usage_revision` 和展示投影基线。暂存失败、扫描无效、guard 失败或本地写入失败时，不提交任何候选变更，门禁继续阻断业务，候选扫描从游标 0 重试。AUTH 重启时恢复持久门禁、活动域和已退役版本域。门禁未清时先重新验证完整候选，再恢复相关业务。已有完整性暂停仍依其独立恢复规则处理。

图服单账号读取、管理命令确认及其他会写入同一本地回执的接口，也须从同一个源端视图返回 `inventory_revision`、`row_revision`、`usage_revision` 和 `as_of`。`PUT` 等写入命令返回其提交结果对应的版本。AUTH 须清点所有进入回执合并的路径，包括 worker 结果，并在同一个本地写事务内核验门禁、目标和来源、响应实带 epoch、请求绑定的 epoch/代号以及行修订。请求启动时的 epoch 只用于校验该请求是否仍有效，响应的实际 epoch 决定修订比较域。单账号响应发现 epoch 切换时只触发门禁及完整候选扫描。缺版本或已退役 epoch 的响应不能写入有版本的回执。服务端执行生图、账号操作等动作时仍须复验最新持久状态和管理修订。页面派发提示仅供保守展示。

`PUT` 请求可携带 `expected_inventory_epoch`，取点读所属的 32 位小写十六进制 epoch。图服在写锁或数据库事务中核验这个条件，切换后以 HTTP 409 和 `inventory_epoch_changed` 拒绝操作。该条件独立于操作幂等标识。AUTH 随后发起新的点读确认代次，并安排完整库存扫描。

### `usage_revision` 与时间字段

`usage_revision` 是每账号额度和用量账本的修订号，用于拒收迟到的额度快照、去重和合并该账号的用量历史。它只在同一 `inventory_revision` epoch 内比较。该 epoch 内从未出现过的账号 ID 在尚无账本变更时可以返回 `0`。同一 epoch 删除后重建同一账号 ID 时，重建行的 `usage_revision` 必须高于该 ID 的旧账本修订。如果无法保证这一点，须先切换 epoch。每次下表字段有持久变化时，源端必须在同一事务递增 `usage_revision` 和 `row_revision`。新 epoch 的账本基线与整池候选快照一起原子接受。

| `usage_revision` 覆盖的额度与用量账本字段 |
| --- |
| `quota_mode`、`quota_remaining`、`quota_total`、`quota_reset_at`、`quota_checked_at`、额度不确定标记、`last_used_at`、`successful_images_total`、`recent_usage`、`cycle_success_ranges` |

源端重建账本基线时，事件序号、事件窗口和账本修订须自洽。AUTH 接受新 epoch 基线时，保留的历史事件不得重复计入新用量。

AUTH 先依 `row_revision` 判断持久状态组能否应用，再依 `usage_revision` 判断账本组能否应用。低 `row_revision` 拒收整组持久状态。同 epoch 下较高 `row_revision` 携带较低 `usage_revision` 时，拒收整行并记录协议错误，保留当前状态和账本，避免将新状态与旧额度拼接。相同 `usage_revision` 且账本字段相同可幂等接受。相同用量修订携带不同账本时，拒收整行并记录协议错误。现代图服必须保证额度或用量账本字段变化同时递增两个修订号。

`as_of` 是每个列表响应的读取投影时刻，一页所有行及时间派生状态共用该值。它是诊断和展示用的墙钟时间，不具备单调排序保证。若收到的 `as_of` 早于 AUTH 已接受的值，只拒绝该行的 advisory 投影更新，不影响符合版本规则的 `row_revision` 或 `usage_revision` 合并；保留旧投影并将其标为过期，界面应保守显示或阻断可派状态，直至收到 `as_of` 不早于已接受值的投影。相同扫描代号、相同 `row_revision` 和相同 `as_of` 却出现不同投影时，只拒绝 advisory 更新并标记投影待同步。`dispatch_block_reason` 非空可用于保守隐藏可派状态，空值不能授权派发。时间派生投影的 `as_of` 不代表额度采样时间。

`checked_at` 表示该账号最近观察时间。`quota_checked_at` 表示当前可用额度证据的采样时间，可能为空或早于 `checked_at`。列表读取时间、统计接口的 `as_of` 或 AUTH 页面刷新时间不能代替额度采样时间，也不能说明整池额度同时更新。

### `inventory_revision`

这是列表覆盖用的成员代次。它针对 `(target_instance, source_instance)`，在该来源托管集合或任何会影响 AUTH 将回执对应到本地管理操作的身份信息发生变化时推进。AUTH 跨页比较完整字符串是否相等，并从格式校验结果中提取 epoch。版本不得编码账号数、邮箱或凭据。

版本形如 `52f0c8af91234e5aa01072bc319bb422:184`。epoch 在同一来源的历史中不得复用。序号使用无前导零的正十进制整数，其取值不超过无符号 64 位上限。序号在同一 epoch 内递增且不得回绕。AUTH 校验 ASCII 格式、范围和 64 字节上限，提取 epoch 作为修订比较域。普通进程重启保留 epoch、序号和各行修订元数据。恢复备份、重建账本、切换存储、修订计数器耗尽或丢失版本元数据时，维护流程须先生成未使用过的新 epoch，再提供回执。切换允许来源级 `row_revision` 与每账号 `usage_revision` 从新基线编号。版本元数据不可信时返回服务错误。

以下变化必须在与记录写入相同的持久化事务中推进来源代次和对应行的 `row_revision`。

| 推进代次 | 例子 |
| --- | --- |
| 成员变化 | 新增托管账号、删除托管账号、账号归属来源变化 |
| 管理操作变化 | `operation_id`、`accepted_revision`、`desired_state` 或 `permanent` 改变，包括已接受但尚未生效的操作 |
| 已安装身份变化 | `active_revision`、`credential_revision`、`web_user_id`、`workspace_id` 或用于账号身份和计划归属判定的 `plan_type` 改变 |
| 生命周期安全变化 | 终态标记改变，或状态在活动、待验证、排空、暂停、需重新授权、需复核、已移除等生命周期类别之间改变 |

单次原子写入可对同一来源推进一次，即使同时改了多行。没有上述字段变化的重放或无操作写入不得推进。若一个管理字段先改变、后在另一笔写入中改回，两个写入都必须推进，不能按当前内容相同复用旧代次。

下列运行数据不得推进 `inventory_revision`。它们若改变持久回执或该账号派发回执依赖的持久事实，仍须推进受影响行的 `row_revision`。

- 生图、拒绝结果、成功计数、`usage_revision`、`recent_usage` 和用量区间。
- `quota_mode`、`quota_remaining`、`quota_total`、`quota_reset_at`、额度不确定标记及额度核验结果。
- `checked_at`、`quota_checked_at`、`next_check_at`、观察、冷却时间和派发阻断原因。
- 活动租约、临时限流或临时网络观察，以及仅由额度变化导致的 `ready` 与 `quota_wait` 转换。

若认证失败、身份冲突或终态结果使生命周期进入需重新授权、需复核或已移除类别，推进来源代次及行修订。普通限流、暂时错误或额度变化导致的持久 `state` 转换只推进行修订。所有能改变 `dispatch_block_reason` 的持久租约、预约、别名或冲突写入都推进行修订，但时间经过导致的 advisory 派发原因变化不推进任何持久版本。

代次只稳定成员与管理身份，不承诺所有行字段跨 HTTP 请求为同一时刻的事务快照。每页仍须从自身一致性视图生成完整行对象。

### `snapshot_revision`

保留现有语义，即对指定来源完整回执列表计算的内容摘要。它可能因用量、额度、观察、时间字段或任何回执内容变化而改变。内容恢复成原值时摘要也可能复用，因此它不是单调代次。

普通 AUTH 分页不得再用 `snapshot_revision` 中断号池扫描。它可用于诊断或需要精确回执内容相等的流程，不能单独证明跨时间的成员连续性、抗回滚能力或恢复完整性。解除完整性暂停须使用独立恢复读取，将 `inventory_revision` 与完整成员集合、恢复相关字段及本地原子复核一并验证。库存版本本身不能单独解除暂停。

## 同一视图与稳定分页

每个 HTTP 请求独立读取，不跨页持有读事务或文件锁。

- 响应中的 `as_of`、`inventory_revision`、`snapshot_revision`、行 `row_revision` 和 `rows` 必须来自同一来源、同一存储读视图。游标过滤只作用于最终 `rows`，不得先分页再计算版本。
- JSON 后端须从同一次原子文件读取中取得账号记录、库存代次和行修订元数据。有关元数据与账号数组须由同一次受锁原子替换写入。
- SQLite 后端须在单个只读事务中读取账本身份、库存代次、行修订、账号记录及生成回执所需的索引数据。版本和本页行必须使用该事务的同一视图。事务在响应构造后结束。
- 每页按正整数 `account_id` 升序排列，使用 `account_id > after_account_id` 做键集分页。行 ID 不得重复或倒退。有下一页时游标必须等于末行 ID。空页只能是首个响应，且游标为 `null`。
- 新 API 的每个列表响应都返回合法的 `as_of`、两个列表版本及每行 `row_revision` 和 `usage_revision`。两种后端须采用相同推进规则。读到缺失或损坏的版本元数据时，返回服务错误并停止同步。

## AUTH 客户端规则

AUTH 必须先检查原始 JSON 对象，再解码为 Go 结构体，确保重复键不会被普通 JSON 解码器合并后漏掉。现代响应的 `inventory_revision` 与 `as_of` 必须各出现一次，每个托管行的 `row_revision` 和 `usage_revision` 必须各出现一次。字段名须精确匹配规范名。重复键、大小写变体、错误类型、空白、格式非法或超范围值都使该响应或行失败。`inventory_revision` 不超过 64 字节。`row_revision` 为 `1` 至 `9007199254740991`，`usage_revision` 为 `0` 至 `9007199254740991`，只与相同 epoch 下的值比较。`as_of` 须为合法 RFC 3339 UTC 时间。不得把库存或行修订写入界面、操作日志或错误文本。

新版 AUTH 对跨页列表要求第一页及每个后续页都带有相同的合法 `inventory_revision`。任一页缺失版本、版本改变、游标非法或响应不完整时，立即放弃本轮覆盖结论。当前活动 epoch 内已成功的幂等逐行合并可以保留，完整扫描时间、覆盖集合及未见成员处理维持原状。若只是同 epoch 序号变化，从游标 0 开始新轮次并保留行修订基线。发现不同 epoch 时，按“库存 epoch 切换”持久设置门禁并暂存完整候选，再一次提交候选的本地变更。若处于完整性暂停，记录 `snapshot_unavailable` 或 `snapshot_changed`，保持暂停。

`row_revision` 管整组持久回执状态的到达顺序，`usage_revision` 管额度和用量账本，`as_of` 标记时间派生投影观察时刻。低行修订、同修订内容冲突，或高行修订与低用量修订同时出现时，保留当前持久回执。`dispatch_block_reason`、按时间计算的 `cooldown_until`、`quota_recheck_not_before` 和按时刻计算的可用性投影只供保守展示。非空 `dispatch_block_reason` 可隐藏可派状态，授权和实际派发由服务端复验。时间戳回拨时保留旧投影并标记过期。

兼容模式只接受尚未升级的图服在首请求明确返回的单页末页。旧回执只能用于尚无本地修订基线的单页引导。缺少版本的多页响应，以及已声明 `inventory_revision` 但缺少新契约其他必填字段的响应，均为同步不完整。有版本的本地行保留原有状态和投影，旧回执不能提交完整覆盖或移除。完整性恢复仍按既有强证据规则处理。

旧 AUTH 收到新图服响应时会忽略新增字段，响应格式保持向后兼容。旧 AUTH 仍按原有 `snapshot_revision` 行为处理分页，所以高频用量变化仍可能打断旧客户端扫描。要获得新分页语义，AUTH 客户端必须先升级为比较 `inventory_revision`。

AUTH 用完整 `inventory_revision` 字符串相等判断分页内的成员与管理身份视图是否稳定，并从已校验格式中提取 epoch 识别行修订比较域；不比较序号大小。`row_revision` 与本地扫描代号保护逐行状态的反序合并，`as_of` 只用于拒绝过期 advisory 投影。任何版本都不能推断额度新鲜、账号可派发、跨页行字段同刻采样或恢复核查通过。所有移除、版本回退和精确回执校验继续使用既有业务规则。

## 实现边界

本协议只增加版本与读取时刻元数据，不增加上游请求，不要求额度同步或生图前重新核验整个号池。实现应复用 JSON 原子写锁和 SQLite 写事务，让库存计数器、行计数器、`usage_revision` 与受影响记录原子提交。SQLite 可用元数据表和集中写入比较或等价事务机制，但不得遗漏账号、用量、额度、观察、租约、预约、别名及其跨账号影响等写路径。HTTP 读取不缓存跨请求的整池回执，不长期保留数据库读事务，也不把逐行状态变化复制到 `inventory_revision`。

上线前须验证双存储的版本推进矩阵、普通重启保持版本、备份恢复或元数据丢失轮换 epoch、跨页额度与用量变化、兼容回执与反序拒收。AUTH 须覆盖翻到后续页才发现切换、所有新业务入口阻断、在途 worker 安全结算、分页和单账号迟到回执拒收、候选扫描途中失败无本地任务及生命周期副作用、事务中途写失败完整回滚、重启保持门禁，以及成功提交后才启用新 epoch。用 2,308 个合成账号度量候选提交的事务规模及持锁时间，并检查事务内未发起 HTTP 或其他外呼。另验收 `as_of` 回拨只拒展示投影、同域高行修订与低用量修订整行拒收，以及列表派发提示无法替代服务端准入检查。本文未指定迁移脚本和测试命令。
