# 生图批量登录共享开发契约

> 2026-11-30 状态更新：本地代码与定向联调已完成，详见[实施记录](implementation.md)。下文保留设计规格和验收要求；真实登录、出图、发布与实际回退构建尚未验收。

本文冻结 AUTH 页面、HTTP服务和存储之间拟实施的字段与状态。当前源码只具备原生图供应接口，下述 `login-requests` 两个路由及新增字段待开发。总体范围见[实施方案](../image-batch-login-plan-20261130.md)。如实现需要修改字段或状态，先在本契约和相应角色文档同步，再更新对应测试。

**一行输入对应一个受理请求，一个账号在一个目标中复用一个绑定。** 前端批次只组织输入与回执。稳定绑定键继续使用 `(source_instance, target_instance, auth_account_id)`，网页登录仍由 AUTH已有 worker调用。目标端管理协议使用现有 `imageSupplyClient`。[客户端](../../cmd/server/image_supply_client.go) · [存储结构](../../internal/store/image_supply.go)

| 概念 | 唯一含义 |
| --- | --- |
| `request_key` | 页面生成的一次受理意图，前缀为 `image-login-`，后接规范小写 UUIDv4。连接重试保持该键 |
| `operation_id` | AUTH持久生图任务的真实操作号，多个请求键可关联同一操作 |
| `enrollment_source` | `auth_free` 或 `direct_image`，首次建立绑定时确定 |
| `managed_revision` | 当前请求所关联操作的供应意图版本 |
| `control_revision` | 当前绑定的管理员操作比较版本，页面重试的 `expected_revision` 对应此值 |
| `input_credential_revision` | 登录资料变更版本，仅由服务端维护，任务捕获快照 |
| `source_auth_version` | 普通 OAuth成功记录ID，可以为零，普通来源按旧资格判断 |
| `credential_revision` | 生图端已经安装或轮换的凭据版本 |
| `binding_operation_id` | 当前目标快照所报告的操作号，额度、目标观察和状态时间归属于该快照 |

**受理接口需要完成持久登记后才返回成功。**

`POST /api/image-supply/login-requests` 使用现有 `admin.wrap`、`corsMiddleware` 和 `confirmationBody`。内容类型为 JSON，最大 32 KiB，拒绝未知字段、重复字段、数组顶层、`null`顶层及额外内容。整数使用严格非负整数解析，上限沿用 `imageMaxInteger`。管理员会话、CSRF和跨站拒绝沿用现有规则。[路由与包装](../../cmd/server/main.go) · [管理员边界](../../cmd/server/admin_auth.go) · [严格请求解析](../../cmd/server/plan_confirmations.go)

| 请求字段 | 规则 |
| --- | --- |
| `request_key` | 必填，符合本接口保留前缀及 UUID形式，普通 actions拒绝该前缀 |
| `email` | 必填字符串，去两端空白后规范为小写，复用邮箱验证 |
| `password` | 必填字符串，服务端保留已提交字节，长度复用资料维护的 8–4096字节边界。现有页面解析时的裁剪行为维持一致 |
| `totp_secret` | 必填字符串，允许空串，非空沿用 `ValidateTOTPSecret`。空串对旧号表示使用已保存值，对新号表示无TOTP |
| `expected_operation_id` | 新失败重试时必填，与下项成组出现，普通首次提交省略 |
| `expected_revision` | 新失败重试时必填，严格整数，对应刚读取的当前 `control_revision` |

配置负责决定源与目标实例、网络及管理密钥。请求输入不增加这些选项。首次提交示例采用测试域名和占位资料。

```json
{
  "request_key": "image-login-91928c61-021c-45c4-94f1-f8e350df12a6",
  "email": "example@example.test",
  "password": "<本行密码>",
  "totp_secret": ""
}
```

受理处理顺序固定如下。

1. 校验请求结构和字段，读取同键回执。摘要一致则返回原回执，摘要不一致返回冲突。回执读取可在系统暂停时继续，数据库失败返回503。
2. 新失败重试先比较原操作与当前控制修订。比较条件不符时返回409和当前安全状态。
3. 在短事务内确认当前绑定的终态、人工意图和系统门禁，再关联健康绑定或有效在途任务。这个分支写关联回执，不获取网页登录长期持有的账号租约。
4. 仅因自动开关关闭而停住的未发送自动任务，可由本次主动操作原子转为手动继续。保留操作号、资料快照、尝试次数与退避，不重置失败预算。
5. 新建或重试需要写账号资料／创建任务时，获取规范邮箱对应的账号所有权，再在事务中重做上述检查。资料一致或新号建档成功后创建任务与回执行，一次提交。
6. 新请求已明确指向一个失败操作时，失败任务必须仍是当前可重试操作，服务器再次判断 `retry_allowed`。新键和新操作共同提交，过期页面不会改写后续操作。

原 `UpsertCredentials` 和普通 `BeginAttempt` 的覆盖逻辑不能直接代替此事务。缺少输入的旧主档通过资料维护补齐，官方清密或人工退役的账号遵守终态保护。[真实写入口](../../internal/store/store.go)

**回执区分原操作的结果与绑定的当前观察。**

成功响应统一为 `{ "success": true, "replayed": false, "receipt": {...} }`，新任务登记返回202，关联或同键重放返回200。`replayed` 由本次请求决定，`disposition` 从原回执行读取且保持原值。

| `receipt`字段 | 类型与语义 |
| --- | --- |
| `request_key`, `account_id`, `operation_id` | 请求归属，账号ID为正整数 |
| `email` | 规范邮箱，主档已移除时为`null` |
| `disposition` | `accepted`、`already_bound`、`already_running` |
| `enrollment_source` | 原操作捕获的绑定来源 |
| `managed_revision` | 原操作的意图版本 |
| `task_state` | 原操作当前持久状态 |
| `task_phase` | 原操作阶段，`login/apply/verify/review`；历史缺证为`null`，与`task_state`合并判断进度 |
| `task_reason` | 原操作最近一次状态变更的安全诊断码，来自拟新增的`last_reason`；无诊断为`null`，未知诊断归一为`unknown_error` |
| `operation_outcome` | `unknown`、`installed`、`paused`、`removed`、`validation_failed`、`superseded_unconfirmed` |
| `operation_reason`, `operation_observed_at` | 原操作结果中的固定原因和证据时间，可为`null` |
| `relation`, `superseded_by_operation_id` | `current`／`superseded`，被替代时给出当前替代操作号，无法归属时号为`null` |
| `control_revision` | 当前绑定的控制修订，用于下一次显式操作 |
| `binding_operation_id`, `binding_state` | 当前目标快照的操作号及状态，尚无目标快照时可为`null` |
| `binding_managed_revision` | 当前本地绑定意图版本，可能高于目标快照版本 |
| `accepted_revision`, `active_revision`, `credential_revision` | 当前目标快照版本，尚无值时为0 |
| `quota_remaining`, `quota_reset_at`, `checked_at` | 当前目标快照的额度与时间，可为`null` |
| `observation_kind`, `observation_code` | 目标当前固定错误分类，均可为`null` |
| `retry_allowed`, `image_actions`, `required_action` | 服务端计算的当前允许动作和资料／身份处理提示 |
| `stale`, `next_retry_at` | 快照过期标记及该任务的已知重试时间 |
| `next_check_at` | 目标快照已知的下次检查时间，可为`null` |

`required_action` 固定为`none`、`edit_credentials`、`review_identity`、`review_plan`、`view_supply`、`repair_configuration`。`image_actions` 复用现有`enroll/retry/pause/resume/remove/backfill`语义，按来源过滤实际可用动作。`retry_allowed` 专指本请求操作可以从批量页发起新登录意图，已被替代、在途、终态和系统暂停都返回`false`。页面收到未知状态时显示待核对并禁用写操作。

当前绑定已被新操作替代时，旧操作的`installed`结果仍表示那次确实通过验收。`binding_operation_id` 属于目标快照。如果 `binding_managed_revision` 高于 `accepted_revision`，显示「新意图待目标确认」与上次快照。暂停、恢复或移除等具体状态根据最新目标回执展示。

新增 `image_tasks.result_json TEXT NOT NULL DEFAULT '{}'`，只在真实操作行保存`outcome/reason/observed_at/accepted_revision/active_revision/credential_revision`六个安全字段。精确验收回执、明确负向验收或更高版本确认后才写入。历史空对象返回`unknown`，已有`installed`等确证结果在后续替代中保留。额度永远通过当前绑定显示。请求 receipt行的`reason`保存最初`disposition`，它与真实任务的`reason`用途不同。[存储开发约定](auth-storage.md)

真实任务的既有`reason`用于`enroll/reauthorize`等意图，不能改作失败原因。当前`SettleImageTask`仅把诊断写入绑定，故新增`image_tasks.last_reason TEXT`，由实际操作状态变更事务同步保存。新尝试开始及成功进入下一阶段时清理旧临时诊断，被替代后保留原任务诊断。历史行保持`null`，不能从当前绑定倒推。`task_reason`解释本地失败或等待，`operation_reason`解释已采集的目标结果；二者均只返回固定白名单码。[现有结算写入](../../internal/store/image_supply.go)

**批量查询只有本地读操作。**

`POST /api/image-supply/login-requests/query` 使用同样的鉴权、严格JSON和32 KiB上限。请求为 `{ "request_keys": ["image-login-..."] }`，允许1–100个互不重复的合法请求键。输入顺序就是返回顺序。请求键非法或重复返回400，数据库失败整次返回503。

一次查询在同一个本地只读事务中读取回执行、原操作、当前绑定和必要主档，给出同一快照的`as_of`。按最多100项的固定上限批量查询，缺失行由输入顺序补齐；查询不获取网页登录账号租约、不唤醒worker，也不调用目标或上游。事务内只使用`tx`查询，避免单连接重复申请造成等待。

```json
{
  "success": true,
  "as_of": "2026-11-30T08:00:00Z",
  "items": [
    {
      "request_key": "image-login-91928c61-021c-45c4-94f1-f8e350df12a6",
      "found": false,
      "receipt": null
    }
  ]
}
```

`found=false`只表示当前成功读取的快照中没有该回执，尚在执行的原POST仍可能随后提交。传输结果未知时沿原键核对／重放，禁止因一次未找到改用新键。真正已知失败的重试使用新键，并持久保留两项原操作比较字段。

**每个错误都给前端明确的作用范围。**

业务处理器的失败响应为`{success:false,code,message}`，可选增加`request_key/account_id/current`。`code`固定，`message`为简短中文，`current`只使用上面定义的安全字段。数据库异常返回固定503错误体，不输出SQL和内部错误。管理员鉴权沿用原`admin_auth_required`响应，既有同源校验可能直接返回纯文本403，页面应先按状态码处理。响应头为`Cache-Control: no-store`。

| HTTP／代码 | 前端动作 |
| --- | --- |
| 400 `invalid_request`，413 `request_too_large`，415 `unsupported_media_type` | 本行输入失败，修正后新建意图 |
| 401 `admin_auth_required` | 按现有管理员会话逻辑重新登录，停止提交 |
| 403 同源拒绝，可为纯文本 | 按状态码停止提交并提示页面请求被拒绝 |
| 405 `method_not_allowed` | 显示固定请求错误 |
| 409 `request_key_conflict` | 本键内容冲突，显示需核对，保持原回执 |
| 409 `version_changed` | 刷新当前状态，旧重试停止 |
| 409 `credentials_review_required` | 跳转显式资料维护，服务端不回显哪项资料匹配 |
| 409 `account_busy` | 返回短`Retry-After`，沿原键延后受理，不增加网页登录尝试次数 |
| 409 `action_conflict` | 显示人工暂停／移除／来源资格等固定原因，进入原管理动作 |
| 410 `account_terminal` | 显示官方终态／人工退役固定原因 |
| 503 `image_supply_paused`、`not_configured`、`image_supply_unavailable` | 停止后续提交，恢复后先查原请求 |

`retry_wait` 的网络故障与`account_busy`分别计数，浏览器超时归任务层预算。502／503等传输不确定结果先查原键，重发仍沿原键。已明确进入失败状态的任务才允许用新键提交业务重试。

**资料维护使用原入口，并显式携带本次续跑目标。**

扩展 `PATCH /api/history/{id}/credentials` 的`continuation_target`字段为`sub2/image/none`。`image`还需成组携带`expected_image_operation_id/expected_image_revision`，后者对应绑定`control_revision`。存在原有效任务或已结束操作时必须匹配该引用。尚无生图绑定但需要修改旧主档的场景使用`none`保存，随后返回批量页重新提交。

兼容旧客户端的规则为`auto_continue=false`对应`none`，缺省目标且`auto_continue`为真／省略沿用原`sub2`语义。显式目标与`auto_continue`冲突时400。新生图页面显式传目标，后台按目标检查相应服务可用性、保存修复行并通知对应消费者。仅保存资料允许资料修改本身可用时执行，副作用仍受账号和版本保护。[原HTTP入口与消费者](../../cmd/server/credential_repair.go) · [持久修复行](../../internal/store/credential_repair.go)

`account_credential_repairs.continuation_target`及`image_task_id`与资料修改同时提交。Sub2消费者只领取自己的续跑记录，生图消费者只推进`image`记录。主档同时有两个绑定时，另一个用途的有效令牌依据其原任务运行，资料编辑目标本身不能暗中授权第二个恢复流程。

**系统暂停、单号诊断和自动开关遵守清晰的执行范围。**

普通主动批量登录受系统配置暂停、共享登录熔断和存储故障限制。自动开关关闭只阻止自动任务，并允许同一合法操作由明确主动请求转为手动。已有单号诊断机制可在操作者明确选择诊断时承担恢复验证，批量入口不授予该诊断权限。

为使权限可持久比较，在 `image_tasks`拟增加`breaker_trial INTEGER NOT NULL DEFAULT 0 CHECK(breaker_trial IN (0,1))`。只有既有单号诊断动作在当前熔断版本下创建的精确任务可以设为1，批量受理与自动重登始终为0，关联旧任务也不提升此标记。诊断回执必须是当前有效操作且晚于熔断开启，才能按原有规则清登录熔断。目标鉴权／实例冲突／存储故障继续阻止新的目标写入。该字段用来保留原单号恢复能力，避免一般手动任务误获同样权限。[现有熔断与单号试验用例](../../internal/store/image_supply_test.go)

**目标私有协议维持已有格式。**

AUTH仍调用 `PUT /internal/accounts/{source}/{account_id}`，传`expected_target_instance/operation_id/managed_revision/desired_state/reason/permanent/credentials`。激活时的`credentials`只含`access_token/refresh_token/expected_email`。网页密码和TOTP属于AUTH输入资料，目标验收调用自身既有身份、套餐和额度检查。

管理PUT返回200或202只证明操作被接收。AUTH通过点查确认精确操作、版本和生效状态，再写`result_json`。新管理版本会使旧PUT变成`stale_revision`，目标已有轮换凭据时同版重放返回原回执。更高版本的只读对账应结算旧操作为已被取代，不能伪造旧操作曾经验收成功。[接收与版本处理](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_managed.py) · [对接开发文档](image-service.md)

**测试使用同一组有限的无密DTO样例验证三层。**

拟新增测试样例覆盖新受理、关联健康、在途关联、传输重放、旧键异载荷、修复后新重试、旧操作已成功后被替代、旧操作未证实即被替代、正额度、零额度、限流退避、数据库读失败、资料冲突、官方终态以及熔断中的单号诊断。样例只使用测试邮箱与占位令牌。字段枚举、空值、操作归属和HTTP状态由存储、HTTP、前端三个测试入口共同断言。
