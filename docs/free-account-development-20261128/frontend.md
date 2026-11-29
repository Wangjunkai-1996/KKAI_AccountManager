# Free 账号管理前端开发说明

开发目标是让管理员在现有账号表内找到已确认的 Free 账号，区分当前可用、需要补资料和有待复核的记录，并能在离开页面后找回已提交的复核批次。下文的 Free 视图、后台复核入口和字段均为拟开发功能。路径和行号对应本次评审的工作区。接口字段、枚举和计数以 [队列与接口契约](/Users/tokk/Desktop/KKAI_AUTH/docs/free-account-development-20261128/queue-and-api.md) 为准。

## 页面入口与代码位置

| 位置 | 现状 | 拟改动 |
| --- | --- | --- |
| [index.html](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/index.html:2028) 账号表 | 账号类型、状态筛选和批量操作共享一张历史表 | 在标题工具栏增加“Free 账号”入口，在同一个账号表面板内切换到独立列表。提供“返回账号表”，保留原表搜索、排序和页码。复用表单、分页、操作按钮和状态区样式 |
| [client.js](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/client.js:24) 导航与初始化 | 顶层导航统一处理键盘、焦点和标签切换，历史批量操作条单独控制 | 仅接入子视图切换、历史操作条显隐和焦点恢复。进入 Free 子视图时隐藏历史操作条，返回时按原表选中数恢复。Free 选择集合、请求和批次在独立脚本管理 |
| [client.js](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/client.js:2275) 历史套餐筛选 | 按显示用的 `planType` 匹配，`free_local` 标志另外展示 | 保留原筛选的“最近套餐”含义。Free 入口和计数使用新接口的资格字段。原始套餐、邮箱、Sub2 绑定、OAuth 到期时间都不能由前端组合成资格 |
| [account-checks.js](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/account-checks.js:208) 页面脚本 | 已有独立 IIFE、请求超时、待确认请求和轮询的写法 | 拟新增 `cmd/server/free-accounts.js`，沿用同样的原生 JS 结构，在当前子视图按需加载。通过现有 `adminFetch` 发请求。仅在入口与原表联动，不接入账号检测的模型请求或任务状态 |
| [main.go](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/main.go:31) 和 [index.html](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/index.html:2255) | Go 嵌入并分发当前页面及独立脚本 | 将新脚本加入 embed，在同一管理员路由下提供静态资源，在 `client.js` 后加载。复用现有样式和确认弹窗，无需前端构建步骤 |

打开 Free 子视图时，页面请求只读本地清单与批次。初始化先确认所有可能读取远端状态的入口。

- 给子视图提供可恢复的位置（拟采用 `#free-accounts`），先解析子视图再启动读取。直接打开或刷新该位置时选中账号表的 Free 子视图，推迟原有 `loadHistory`、交付设置读取和历史轮询。从原表进入后，抑制其后续自动刷新与过时回包触发的追加请求，返回时再更新原表。历史读取会同步 Sub2，因此普通历史快照不能充当 Free 清单。[导航](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/client.js:68) · [历史初始化](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/client.js:635) · [后台轮询](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/client.js:841) · [历史读取](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/history.go:112)
- 隐藏的账号检测模块也会在启动、可见性改变和刷新时请求 `/api/history`。在 Free 子视图拦住这些入口和在途回调的重新排程。启用模拟网络验证从直接打开、刷新、隐藏再显示到批次完成，只有本地接口收到该视图的业务请求。[检测模块读取](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/account-checks.js:369) · [初始化和可见性处理](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/account-checks.js:618)
- 行的只读展开直接呈现 Free 清单 DTO 中的证据、时间和原因。原历史详情会另外拉取 Sub2 费用，查看 Free 行时使用本地展开，不调用该详情函数。资料编辑仅在管理员明确点击后打开。[现有详情和费用读取](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/client.js:2757)

## 列表、计数和时间

页面提供“Free 库”和“待确认候选”两个切换项。同一视图使用一组搜索、状态、排序和分页控件。首次进入默认展示 Free 库的“可用”，默认排序为最近确认优先。切到候选时默认展示全部候选，可进一步按“历史付费”“工作区异常”筛选。一个账号有多种候选原因时显示多个原因，按 AUTH 账号 ID 展示一行。无 Sub2 绑定的账号同样可以展示。[现有账号表控件](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/index.html:2051)

列表请求 `GET /api/free-accounts`，按契约传 `view`、`status`、`candidate`、`q`、`sort`、`page`、`page_size`，仅在候选视图传 `candidate`。默认每页 25 项。搜索防抖，切换筛选、排序或每页数量时回到第一页。丢弃已被后续查询替代的响应。收到结果后如当前页已越界，跳到有效末页重新获取。首次加载失败提供“重试读取”。后续失败保留上次可见数据、显示其时间并暂停基于旧勾选提交，成功重读后再刷新操作状态。

- 入口若显示数值，应标明“可用 N”并读取未加搜索、未筛候选的 Free 库 `counts.available`，首次未知可只显示“Free 账号”。进入库内后，状态项计数取当前搜索和候选筛选范围的 `counts`，页脚总数取 `matched_total`。成功读取后才可展示零。翻页不改变资格计数。
- 一行显示邮箱、AUTH ID、资格、确认来源、套餐和时间。显示 `plan_observed_at` 为“套餐观察时间”、`last_free_at` 为“最近确认 Free”，标明列表更新时间 `as_of`。采用现有本地化时间格式，空值显示“暂无记录”。`source` 值 `paid_to_free` 显示“历史付费降级”，`first_free` 显示“首见即 Free”，`unknown` 显示“来源待核实”。如持有的来源无法细分 Team 或 Plus，显示通用付费文案。[时间与套餐展示](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/client.js:2264)
- 资格完全采用 `eligibility`。依次映射 `available` 为“可用”、`needs_reconfirmation` 为“待复核”、`plan_unconfirmed` 为“套餐未确认”、`needs_credentials` 为“需补资料”。“可用”限本项目已有的账号及授权证据。有当前可用 OAuth 但缺下次登录资料时，仍可显示“可用”，由 `can_confirm=false` 禁用复核并展示缺项。复核中的 `active_item_id` 另加“复核中”，不改变该行所属状态或计数。
- 当前套餐未知时按“未确认”展示，历史 Free 时间仍显示。有访问令牌到期时间的行可展示“访问令牌到期／已过期”，只用它解释授权时效。已存登录资料、已存 OAuth 凭据分别取 `has_login_credentials`、`has_oauth`。布尔值仅表示存在，缺少到期时间展示“到期时间未知”。列表的服务端时钟为快照的 `as_of`。以 `expires_at - as_of` 和页面收到响应后的单调计时安排下一次重读。浏览器系统时间偏差只影响本地日期格式，不参与资格判断。恢复可见或到达当前页最近的未来到期点时重读清单。条数仅是服务端快照，当前页可能看不到范围内最早到期的账号。当前视图可见时定期更新这一份分页快照，以更新所有页的汇总。页面隐藏后停止该计时器。[现有到期含义](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/client.js:2343)
- 工作区异常显示为“待核实个人套餐”。出现 401、网络失败、历史付费、旧绑定消失都不能直接在页面改成 Free。账号级官方终态不提供复核或资料编辑。用户在其他页面处理账号导致列表变化时，以下一次清单和服务端提交结果为准。

“需补资料”行显示缺项概况和“更新资料”。候选仅含原本非终态或按证据完成纠正的记录，参见[生命周期与迁移](/Users/tokk/Desktop/KKAI_AUTH/docs/free-account-development-20261128/lifecycle-and-migration.md)。无法纠正的历史终态不出现在此清单。打开单账号受保护的资料入口时重新读取身份和可编辑状态。若并发转为终态，关闭编辑流程并刷新清单。沿用现有资料编辑器，打开时密码与 TOTP 输入为空。管理员点“保存资料”时向 `PATCH /api/history/{id}/credentials` 显式传 `auto_continue=false` 和本次修改字段。PATCH 成功仅显示“资料已保存”，关闭弹窗并重读 Free 清单的 `can_confirm`。管理员再点“确认套餐”才向 `POST /api/plan-confirmations` 发送该账号 ID 和新请求键，按受理回执显示复核进度。POST 未获确认时保留存好的资料，用原幂等键核对。现有资料修复在 `free_local` 或 `auto_continue=false` 时记录的 `canceled` 仅属于旧修复流程。PATCH 沿用原回执格式。编辑器目前依赖 `historyAccounts`，保存后还会调用 `loadHistory`，从 Free 入口打开与关闭时调整为按 ID 读写，保存后只重读 Free 列表。账号级官方终态继续执行原后端校验。[资料编辑](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/client.js:1191) · [保存分支](/Users/tokk/Desktop/KKAI_AUTH/internal/store/credential_repair.go:106)

## 选中与提交复核

单行“确认套餐”和多选“批量确认套餐”使用同一个后台批次接口，单行传一个 ID。允许勾选服务端 `can_confirm=true` 且无在途项的行。每次最多 100 个不同的 AUTH 账号 ID，当前页全选只作用于当前可选行。跨页保留显式选择，显示“已选 N（本页 M）”。超过 100 时给出剩余可选数，拒绝超限操作，保留原选择。切换视图、改变搜索或筛选时清空选择并提示。列表重读时，已知失去资格的选中项即时移除。跨页项以服务端接收时的逐项结论为准。

提交前使用既有确认弹窗展示账号数和动作。文案需说明由后台复核，关闭页面后已受理的任务仍会继续。确认降级后按既有策略结束相关 Sub2 交付，有可信的原绑定时会进入退池清理。只读查看清单与“确认套餐”是两个不同操作。现有“批量复活”仅接收部分失败或中断记录，在浏览器逐号调用登录接口，页面断开会取消当前请求。新入口向服务端提交一次批次，不调用 `batchReloginHistory` 或 `performHistoryRelogin`。[确认弹窗](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/client.js:176) · [复活条件](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/client.js:2404) · [旧批次循环](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/client.js:3130) · [断开处理](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/main.go:492) · [现有退池处理](/Users/tokk/Desktop/KKAI_AUTH/internal/store/lifecycle_policy.go:191)

1. 管理员确认后冻结排序去重的 ID 集合，生成一个 `request_key`，锁住重复点击，向 `POST /api/plan-confirmations` 仅发送 `{request_key, account_ids}`。客户端不提供交付、绑定、代理或凭据参数。
2. 在请求发出前，沿用现有 `sessionStorage` 模式短暂保存该键及 ID 集合，支持本标签页刷新后核对。已取得批次 ID 时以该 ID 查询结果。存储失效时照常向服务端提交，当前页保留未确认请求，重新进入页面时从服务端查找在途批次。选择集合、账号详情和凭据不进入长期浏览器存储。[现有待确认请求](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/account-checks.js:208)
3. 新建和原键重放分别接受契约定义的 201、200，取得合法 `batch.id` 后显示服务端计数与明细。超时、断网、网关错误或无效成功响应按“提交结果待核对”处理。知道批次 ID 时重读批次。仅有请求键时，提供“重试原提交”，用同一键和原冻结集合重放。管理员改选其他账号是另一次显式操作。键与集合冲突时提示核对原批次，禁止静默换键。
4. 响应按 `accepted`、`already_running`、`skipped` 区分。正在其他批次执行的账号标明所属批次，跳过项显示原因。已结束的自有项才进入进度分子，用 `finished/accepted` 表示。详情摘要分别展示 Free、仍付费、套餐未确认、失败及需补资料。需补资料从 `items[].reason_code=credentials_missing` 计数，属于跳过或待人工的子集，不能再次加进 `finished`。同时保留所请求、其他批次中和跳过的数量。全部都未接收时给出逐项原因，避免出现等待中的空批次。
5. 当前管理员会话过期时使用现有登录过期页，停止请求与轮询。重新登录后查询在途批次或已知的批次 ID。待核对的写入只由管理员显式重试。业务项里的账号授权失败在批次结果区展示，不触发后台管理员登出。[管理员请求](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/client.js:4)

## 后台进度、重连和停止

| 场景 | 页面行为 |
| --- | --- |
| 进入、刷新、换设备或浏览器标签页恢复可见 | 用 `GET /api/plan-confirmations?state=active` 发现所有执行中及停止中的批次，按 ID 获取所选批次详情。已知批次 ID 可直接查看终态结果。保留已确认的最近批次 ID 有助于同一标签页在批次刚结束时恢复详情。新设备的在途列表不承诺恢复已结束批次历史 |
| 运行与等待 | 使用 `GET /api/plan-confirmations/{id}` 轮询，当前可见批次一次只发一条详情查询。隐藏或离开子视图时暂停页面轮询，后台工作由服务端持有。恢复可见时立即查询。短暂错误显示最近成功更新时间并退避，保留已有状态 |
| 自动批次暂停 | 详情及在途摘要均按服务端 `pause_reason=auto_recovery_disabled` 显示“自动恢复已关闭，等待恢复领取”，批次仍为 `active`。保留待执行与等待重试项，下次时间可展示。已运行的项仍可提交结果。开关开启后沿原批次续跑，普通手动批次的进度照常显示。任何页面都无需重新提交这些项 |
| 后台重试和新的人工复核 | 手动和自动批次的暂时失败都可进入 `retry_wait`，展示服务端下一次尝试时间。终态失败或待人工的项须先解决原因并重读清单，管理员再次选中且仍可复核时才以新请求键提交。此前 POST 结果待核对时仍遵循原键重放 |
| 批次项明细 | 显示排队、复核中、等待重试（若有 `next_retry_at` 展示时间）、待人工、失败、已取消或已被更新取代。只有 `outcome=free`、`paid`、`plan_unconfirmed` 各自计入对应结果。根据已约定的安全原因码翻译错误。遇到未知原因显示“请刷新核对”并保留账号 ID |
| 请求停止 | 对当前批次确认一次，发 `POST /api/plan-confirmations/{id}/stop`，请求体为 `{}`。目标冻结为打开确认框时的批次 ID。`stopping` 时显示“正在停止”并禁用按钮，直到服务端返回 `stopped` 或 `completed`。显示实际取消数量和已保存结果。其他批次拥有的项归原批次处理 |
| 停止响应丢失或不同标签页重复停止 | 继续读取同一批次，重新启用操作前核对最新状态。重复停止沿用原批次 ID。不要在本地批量标记所有项取消。服务端 `completed` 与 `stopped` 都可关闭进度展示 |
| 结果落库 | 批次进度来自服务端。收到终态后重读当前清单、计数和时间，仍付费的账号退出可用 Free 清单。当前页变动时保持可访问焦点，按需回退至上一页 |

列表、进度与请求错误只呈现约定的管理元数据，行级文本采用 `textContent` 或现有转义函数。进度公告使用 `role="status"` 或 `aria-live="polite"`，仅在状态或统计变化时更新。弹窗取消、完成与视图返回时恢复焦点。窄屏折叠次要来源字段并保留“复核”“更新资料”等操作。列表、批次、错误和日志不回显密码、TOTP、AT、RT、Cookie、代理凭据或原始上游内容。现有登录结果导出包含令牌，Free 视图不挂接这个按钮。[现有结果导出](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/client.js:3909)

## 交互验收

使用本地模拟响应组织拟新增的 `cmd/server/free-accounts.test.cjs`，参照账号检测测试的原生 Node、DOM 替身和可控时钟。实现后以 `node cmd/server/free-accounts.test.cjs` 验证新视图，若修改原表切换或资料弹窗，再用 `node cmd/server/client.test.cjs` 验证对应回归。当前文档阶段尚未执行这些未来用例。[测试写法](/Users/tokk/Desktop/KKAI_AUTH/cmd/server/account-checks.test.cjs)

| 用例 | 可观察的通过条件 |
| --- | --- |
| 从账号表进入、返回，键盘操作和窄屏展示 | Free 视图焦点可达，两个视图的选中集合、操作条互不串用，返回焦点落回入口。直接打开、刷新、后台恢复、查询详情和分页都只请求本地清单或批次，记录中无 `/api/history`、历史用量、Sub2 或逻辑写入请求 |
| 候选、多种证据、重复归档、无绑定、账号终态 | 同一个 AUTH ID 只有一行。历史付费与工作区异常可共存，首见 Free 来源可见。无绑定且资格可用的行可展示。官方终态无操作。再次提交前账号已变终态，服务端跳过并显示原因 |
| 搜索、排序、空页和时间 | 使用服务端排序与翻页，状态计数与页脚含义分别正确。乱序返回的旧搜索无法覆盖新结果。数据不可读时出现错误状态。过期、未知套餐、未知时间及最近一次 Free 各按字段准确展示 |
| 单号、100 个和第 101 个、部分跳过 | 单号也是后台批次。100 个可送出，第 101 个拒绝并给出提示。双击只产生一次逻辑提交。已在其他批次复核的行显示归属，当前批次的已完成计数正确 |
| 超时后重试、刷新、会话过期和重连 | 相同 ID 集合复用原键。原请求已落库时仍定位同一批次。关页后已受理工作继续，重新打开能查询在途进度。当前项更新中途收到旧响应时保持最新状态。重新登录不自动发起写操作 |
| 自动暂停、恢复和临时失败 | 开关关闭后活动列表和详情均显示自动项暂停。开关重开仍是原批次、原请求键，无重复登录。手动批次照常运行。手动和自动的网络暂错都显示等待服务端重试，已结束项的再次复核另行确认 |
| 停止和结果竞争 | 双击、响应超时或其他标签页先停止均能按相同 ID 查询最终状态。已落库的结果继续显示，重叠项所属的其他批次继续工作 |
| 需补资料和敏感内容 | 当前行给出明确缺项和可行操作，保存结果与复核结果独立。Free 列表、进度请求体、前端持久化及错误输出均通过字段白名单检查。既有管理员资料编辑路径仍校验终态与身份 |
