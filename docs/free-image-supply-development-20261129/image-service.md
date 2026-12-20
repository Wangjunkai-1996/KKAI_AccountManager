# 生图服务开发说明

生图服务接收 AUTH 新取得的网页 OAuth 凭据，按账号验证、刷新和调度。浏览器登录、套餐主档及重新授权由 AUTH 负责。接口路径、请求和回执字段、状态值及 HTTP 状态以共享协议为准。 [上层方案](../free-image-supply-plan-20261129.md) · [共享协议](contract.md)

## 本地存储与迁移

继续使用 `auth.json` v2。保留 `version`、`accounts` 和普通账号条目的既有结构。托管条目在同一 `accounts` 数组中增加明确的托管标记和来源键。生产 HTTP 服务使用一个专用持久目录，服务启动时将路径显式传给 worker，也可沿用现有挂载路径并为 CLI/MCP 配置独立的 `APPDATA`。生产运维统一走管理接口。迁移现有普通账号时先停相关服务和命令，保存受限权限备份，再确认条目、凭据和调度 ID 保持一致。已有普通账号与待接入来源身份冲突时暂停待接入条目，由操作者核对。 [现有账号格式与原子替换](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/auth/store.py:22) · [当前部署账号文件](/Users/tokk/Documents/Codex/chatgpt-web-image/deploy/README.md:62)

| 存储内容 | 用途 |
| --- | --- |
| 来源实例、来源账号 ID、目标本地调度 ID | 前两者共同定位托管绑定。首次建号时分配本地调度 ID，重授权保留原 ID。 |
| `accepted_revision`、`active_revision`、`credential_revision` | 分别代表已接收命令、已生效版本及绑定内单调递增的凭据版本。每次新凭据安装或实际刷新时推进凭据版本，暂停和移除保留最后值。等待排空期间前两项允许不同。 |
| 最高操作回执及原请求指纹 | 识别相同版本的准确重放。按共享协议使用独立、持久的目标侧 HMAC 密钥，密钥轮转遵循回执验证的兼容要求。 |
| 生效凭据、待验收凭据、网页身份 | 分开存放。首次严格验收后固定网页用户及工作区身份。待验收凭据由对应版本的验收任务读取。 |
| 期望操作、调度状态、最近审查证据、配额提示和重试时间 | 按白名单更新。额度数值可未知，展示其观察时间。 |
| 租约、提交边界、`terminal_blocked` | 每号最多一个租约。移除时清秘密并保留无秘密的最高版本、来源、指纹和回执。`terminal_blocked` 是本地永久屏障，独立于最近管理命令的 `permanent`。 |

生效凭据和暂存凭据沿用现有目标侧文件的明文存储模型，目录权限 `0700`，文件及临时文件 `0600`，容器运行用户 `10030:10030`。AUTH 待交付载荷使用其加密存储，核实回执后尽快清理。目标备份、磁盘快照和恢复点包含当时的秘密，按同等权限管理。生产首次读取旧的扁平文件时，可在文件锁内执行原有 v2 迁移。遇 JSON 损坏、未知版本、重复来源键或不可读的管理记录则暂停托管写入和调度，保留原文件待修复。禁止任何通用保存路径把损坏读成空池后覆盖。 [原有读取与迁移](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/auth/store.py:48) · [当前容器 UID 和挂载](/Users/tokk/Documents/Codex/chatgpt-web-image/deploy/compose.yml:7)

统一使用生产账号文件旁现有的固定 `flock` 文件。锁内读取、比较和更新完整快照，用 `0600` 排他创建同目录临时文件，完成 `fsync`、原子替换和父目录同步后再返回持久接收回执。服务进程、worker、验收和维护都经同一层写入。读取失败、无法加锁或持久化失败时拒绝该操作。已存在回执时，HMAC 密钥不可读也应停用新的管理写入和重放验证，等运维恢复原密钥。锁内只处理本地状态，网络请求及等待子进程在锁外执行。只读状态接口从同一锁下取得快照，保持读取无副作用。 [现有文件锁与读取](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_accounts.py:20) · [现有通用文件写入](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/auth/store.py:91)

## 收命令、排空和版本检查

1. **接收命令。** 校验管理密钥、目标实例、来源权限、请求格式和大小。在锁内比较管理版本和原请求指纹。相同操作重放返回该操作的现有回执。高版本接收后保存 `accepted_revision`。管理操作重放不得重复触发验收，也不得写回旧 RT。更新成功响应丢失时，AUTH 按共享协议点查当前回执。 [共享协议](contract.md)
2. **新授权。** 收到携带凭据的启用命令后冻结新租约，保存对应版本的待验收凭据。有旧租约时显示 `draining`，排空后进入 `pending_validation`。旧 worker 在原 `active_revision` 下只能提交本次租约上的运行观察、合规的凭据刷新和额度结果。可信个人终态可优先截断正在进行的交付。验收网络请求在锁外运行，提交结果时在锁内核对 `accepted_revision`、`operation_id`、预期 `active_revision`、当前状态和验收租约。通过后原子设置新 `active_revision`，递增绑定当前 `credential_revision`，发布身份、额度和调度状态。明确未通过则清候选凭据，保留 `review_required` 和当前命令回执。临时错误保留候选凭据和 `pending_validation`，按到期时间重试。更高版本负责淘汰旧待验收操作。AUTH 按共享协议以相同 `accepted_revision`、`operation_id`、`active_revision` 和期望状态结算已应用任务。
3. **暂停。** 在锁内冻结新租约，清除待验收凭据，保留现有活动凭据，推进生效屏障并写入暂停回执。废止旧租约后停止该号 worker。已经发出的上游操作可能继续执行，旧 worker 失去刷新、另行提交和更新托管状态的权限。恢复时接收带新 OAuth 凭据的更高管理版本，并再次验收。
4. **领取租约。** 调度器先按可用账号选取候选，再在文件锁内复查该号仍可调度、来源和 `active_revision` 一致、没有有效互斥租约。为 worker 固定账号 ID、`active_revision`、`credential_revision`、`lease_id`，启动前再次确认租约有效。验收、生成、维护和同账号刷新使用同一个互斥机制，领取资格按动作区分。普通生成只能领取可调度版本，验收仅能在排空后领取仍为最高版本的暂存操作，零额度到期由维护领取。 [选择和提交窗口](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_dispatch.py:69) · [现有持久租约](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_leases.py:40)
5. **刷新与结算。** 生图端是网页 RT 的日常刷新者。持租约读取快照后在锁外执行正常到期前刷新，并在下一次使用新 AT 前将轮换结果写回。写入比较该 worker 的 `active_revision`、`credential_revision`、`lease_id`，只合并允许字段。成功后递增 `credential_revision` 并更新当前 worker 的版本快照。对同一个 RT 的刷新若超时且服务器结果未知，避免立即重试与其他刷新竞争，按临时故障退避。能确认 `invalid_grant` 或真实认证失效时交 AUTH 重新授权。额度结果按当前凭据版本合并。释放租约只需要匹配 `active_revision` 和租约 ID，使已完成一次正常刷新的 worker 仍能释放。 [现有刷新逻辑](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/auth/tokens.py:96) · [现有 worker 整行更新处](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_accounts.py:124)
6. **移除。** 应用 AUTH 移除命令时，在同一原子更新中推进生效屏障，废止租约，清空现有及暂存凭据，写墓碑和回执。父进程按有效租约跟踪 `Popen`，先提交存储屏障，再限时终止对应 worker。父进程接收 worker 结果时在释放租约前核对是否可送回，依照租约和生效版本结算。目标先发现可信个人官方终态时，在锁内确认该观察仍对应现有生效凭据和身份，设置 `terminal_blocked=true` 与 `state=removed`，清除现有和暂存凭据，废止租约并保留证据。`accepted_revision`、`operation_id`、`active_revision`、`credential_revision` 和原命令 `permanent` 保持可供 AUTH 核验，即使已有更高版本等待验收。屏障生效即拒绝启用。AUTH 后续发出更高版本永久移除命令，目标应用后才结算正式移除任务。普通移除的重接入条件按共享协议执行。 [现有子进程及超时](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_dispatch.py:21) · [现有租约释放](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_leases.py:59)

进程重启后按同一操作继续处理持久化的待验收记录。等旧租约释放或安全到期后推进，等待期间释放文件锁，管理请求可继续处理。租约持续时间保留现有单图超时加不确定窗口的设计。旧 worker 若在租约失效后复苏，版本校验拒绝后续写入和新的提交。无法确认先前上游请求是否完成时，保留本地不确定状态并结束该请求。排空期间同号收到旧活动凭据的普通 401 时，记录旧观察供排查，跳过并行恢复。该凭据仍为生效版本且有可信个人终态证据时，终态优先清除活动和暂存凭据。

持久记录“可能已提交”的写入点是 worker 获得本次发送许可的时刻。暂停或终态屏障阻止之后的发送许可。已经获得许可但网络发送尚未完成的请求仍按结果未知处理，由父进程停止对应 worker。

## 可信身份、套餐与配额

验收从生图运行出口发起。候选网页 AT 的 `/backend-api/me` 必须明确返回可核对的用户身份。将可信返回的邮箱与命令中的 `expected_email` 去外层空白后按项目规则作大小写无关比较，邮箱缺失或不匹配进入 `review_required`，不安装凭据。邮箱的比较规范化只用于核验，回执指纹仍按共享协议对收到的原值计算。首次保存网页用户 ID，后续同源绑定核验既有网页用户和工作区。工作区变化进入复核。不同 OAuth 客户端的 `sub` 可能不同，网页用户 ID、工作区 ID 和 AUTH 账号 ID 各自保留。冲突来源不能因为邮箱相同而合并。网页工作区 ID 必须可核验且工作区未停用。套餐按实际观察保存，缺失保留为空；直接接入以网页身份和生图能力为准。个人工作区标志仍用于约束账号级终态证据。原 `get_user_info()` 对缺字段会默认 Free，且只在日志记录 `is_deactivated`。托管验收使用受信原始返回的结构化字段。精确个人工作区字段和返回形状在阶段 0 用脱敏结果固化。 [目标身份及配额请求](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/_vendor/services/openai_backend_api.py:289) · [共享协议](contract.md)

`conversation/init` 提供可识别的 `image_gen` 能力及额度记录。明确正额度为可生图，明确零额度进入 `quota_wait`，未报告有效数值时按未知额度处理。个人 Free 账号沿用既有未知额度规则，其他账号至少需要明确的 `image_gen` 能力记录，缺失时等待重查。服务避免把 `last_quota` 本地递减提示当成实时额度。成功生成后可递减该版本的本地提示。通过上游重置时间等待额度再次可用，解析不到时间时显示未知并按保守策略安排下次检查。AUTH 页面读回最近额度观察、重置时间及状态；对未知值使用明确的未知展示，不推算为零。 [现有额度提取及默认值](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/_vendor/services/openai_backend_api.py:277) · [现有额度时间解析](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/auth/reset_at.py:51)

## 生图单次提交与错误取证

保持目标仓库 `VERBATIM` 文件原样。托管单号 worker 使用项目自有适配代码建立一个带租约的 `OpenAIBackendAPI` 实例，直接调用 vendor 较低层的 `stream_image_outputs(backend, request)`，复用网页准备、既有对话轮询、下载及 PNG 校验。在 `finally` 关闭 client，并保留现有封装按配置执行的会话清理语义。应用按成功结果扣减额度。未托管普通账号继续走现有入口。 [目标 vendor 约束](/Users/tokk/Documents/Codex/chatgpt-web-image/AGENTS.md:73) · [现有 HTTP 适配器](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_generate.py:20) · [单次流](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/_vendor/services/protocol/conversation.py:838) · [现有封装的清理点](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/_vendor/services/protocol/conversation.py:1342)

该入口经过 `conversation_events`、`stream_conversation`、`_stream_picture_conversation` 到 `_start_image_generation()`，最终向 `/backend-api/f/conversation` 提交。准备请求、读取同一 conversation 和结果下载可按现有上游时间边界进行，生成 POST 只允许一次。在当前租约下发送生成 POST 前先持久标记“可能已提交”，记录版本和租约，校验暂停、移除及终态屏障。只要标记已存在，同一逻辑图片任务再次试图提交就本地拒绝，HTTP client 也保持该 POST 无自动重试。当前外层 `_generate_single_image()` 有轮询超时、网络超时、文字回复和 Token 错误导致的继续循环，托管路径不能进入该循环。下层对同一已提交会话继续轮询不会重复提交。`n>1` 的不同图片任务各有自己的提交边界；失败的图片保留失败结果，已成功图片按原接口返回。网关之外的客户端或调用方重发属于新的 HTTP 请求，现有接口缺少跨请求幂等键，发布需核对上游调用方的自动重试行为。 [当前重试循环](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/_vendor/services/protocol/conversation.py:1391) · [图片提交入口](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/_vendor/services/openai_backend_api.py:1037) · [单次流的后续轮询](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/_vendor/services/protocol/conversation.py:1042)

单靠 worker 捕获顶层异常会漏证据。vendor 探测请求将 401 转成 `InvalidAccessTokenError`，下载地址、可选任务查询和部分轮询会捕获异常继续。可先在受控 backend 实例的 session 请求边界安装窄包装，确保同步 `get/post` 都经过该实例的 `request`。按固定 HTTPS 官方 origin、带账号 AT 的受信端点和当次租约归属，将真实 HTTP 状态、受限 `Retry-After` 及白名单错误码转换成类型化观察。生成 POST 的提交保护也可放在这个边界。对 HTTP 200 的 SSE 错误另在实例的图片流生成器外包一层，在 `iter_conversation_payloads()` 解析前只检查受信结构化错误事件。账号 401 观察应先持久化，再让 worker 收尾，即便 vendor 捕获异常也不会漏掉。保留最先确证或等级更高的账户证据，后一条通用 502 不能覆盖。这个挂钩要求用假 session 验证真实调用链和 HTTP 200 的错误帧，避免升级后 hook 绕过去。 [各探测请求的错误处理](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/_vendor/services/openai_backend_api.py:284) · [下载地址捕获异常](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/_vendor/services/openai_backend_api.py:2410) · [SSE 进入解析的位置](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/_vendor/services/protocol/conversation.py:683) · [已有实例方法挂钩范例](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/engine/image_thinking.py:51)

刷新请求使用独立 OAuth HTTP 调用，在刷新函数处做同样的类型化转换。按共享协议在观察中携带版本、时间、阶段、受信端点标识、实际核验的网页用户标识和白名单码。个人工作区标识随状态行返回。端点从固定枚举取值，URL 路径参数留在请求处理层。观察须归属请求实际使用的凭据。首次接入尚无可信网页身份时，疑似官方个人终态进入 `review_required`，等待 AUTH 核实。 [现有 OAuth 刷新](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/auth/tokens.py:53) · [共享协议](contract.md)

| 观察 | 目标动作 |
| --- | --- |
| 当前账号真实的第一方认证 401、可信 Token 撤销码、明确的 refresh `invalid_grant` | 原子停调并持久保存 `reauth_required`。交 AUTH 对账和重登，托管路径跳过旧 probe 强制刷新和 vendor 换号重提。 |
| 网关/管理 API Key 401、refresh `invalid_client`、代理认证失败 | 归至配置或连通性问题。按范围暂停并退避，保留账号凭据。 |
| 429、额度为零 | 尊重 Retry-After 或明确额度重置时间。等待期仍可展示近期观测值。 |
| 通用 403、网络错误、5xx、SSE 断流、轮询失败 | 按阶段退避或停调复核。发送生成 POST 后结果未知时按本次失败结束。对话内容策略拒绝独立归类。 |
| 工作区停用、套餐付费/未知、身份变化 | 暂停后交 AUTH 复核。 |
| 可信的个人账号官方删除或停用 | 已核验当前网页身份和受信来源时建立永久屏障。缺乏任一条件时进入复核。签名 CDN 下载 401、非第一方 401、工作区状态或普通对话中的文本均不作为删除证据。 |

禁止将 Token、提示、完整请求 URL、Cookie、浏览器回调、响应原文、登录密码或 TOTP 写入日志、状态、回执和命令行。管理路由使用专门的 DTO 白名单，错误参数包括未知字段名时只回固定、脱敏的错误代码。保留现有 HTTP worker 对 vendor 日志的抑制。成功图片仍按既有 `b64_json` 返回，账号观察不进入公共生图响应。 [现有 worker 错误出口](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_worker.py:18) · [公共 HTTP 异常出口](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_api.py:84)

## 小流量维护和发布协作

在同一个服务进程的 lifespan 安装一个维护循环。空闲托管账号默认约 6 小时带抖动进行轻量核验，维护并发为 1，每分钟最多开始一个到期检查。进入网络操作前再申请与生成互斥的租约，无空位退让。记录最后一次检查、最近成功请求、下次检查和逾期情况，近期成功可复用。轻量端点由阶段 0 验证能有效提供身份和 auth 健康证据；配额重置、首次接收或身份/套餐冲突时才使用完整检查。零额度等待重置，暂停/终态/待重登跳过日常巡检，待验收有自己的工作阶段。网络和限流故障按结果逐步退避。AUTH 每分钟读取本地快照只为同步状态。 [现有 lifespan](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_api.py:61) · [共享协议](contract.md)

管理路由随明确配置启用，独立于公共图片鉴权。可在 `http_api` 的 app factory 挂一个私有路由模块，按契约在读取请求体前验证独立管理 Key，逐块读取并在超过限制时中断。显式校验 JSON 媒体类型、重复键、严格整数和状态组合。使用稳定分页和传输错误格式。同步文件操作保留容量，验证 128 路图像生成时仍能访问健康和管理读接口。AUTH 以 sys1 上的 `openai-login.service` 实际运行身份访问目标。Compose 落地按上层方案发布宿主回环端口，并使用容器只读 secret 和 AUTH 侧 systemd 管理密钥配置。现有 `kkai_frontend` 上图片调用仍使用服务内网地址。发布前确认回环端口空闲、目标实例和持久目录准确。宿主端口映射仅限制宿主入口。同 Docker 网络请求仍由独立管理鉴权约束。发布验收从公网确证 `/internal/` 无路由，从同网络确证普通图片 Key 无管理权限。 [目标 Compose](/Users/tokk/Documents/Codex/chatgpt-web-image/deploy/compose.yml:19) · [AUTH systemd 发布约定](/Users/tokk/Desktop/KKAI_AUTH/SYS1_DEPLOYMENT.md:677) · [共享协议](contract.md)

先发布目标并检查管理接口、持久卷和退回路径，再发布 AUTH。自动供应保持关闭，选择单个账号按两仓发布门禁运行真实闭环，之后按上层批准顺序放量。运维读取只输出 Compose 健康、版本、无密回执、维护延迟和聚合分类。健康与就绪接口继续只报告服务及本地账号状态，真实可用性由严格验收和一张实际图片证明。旧版回退前隔离托管数据，避免旧调度器读取 `paused` 条目或覆盖墓碑。备份恢复以双方版本对账及必要的人工复核为准。 [现有健康和就绪接口](/Users/tokk/Documents/Codex/chatgpt-web-image/src/cgimg/http_api.py:101) · [发布与回退顺序](../free-image-supply-plan-20261129.md)

## 实施顺序与定向验收

1. **阶段 0 的真实小样本。** 在授权实施后，使用 AUTH 实际运行等价的浏览器入口和目标 HTTP worker 上游出口完成网页 OAuth、`/me`、个人 Free、图片额度、一张真实图片。一次日常刷新后用轮换的新 AT 再检查同一网页账号。记录个人工作区字段、轻量检查是否可用及需要人工处理的登录交互。若无法自动授权、核对个人 Free、出图或刷新，收敛到已经找到的阻断，不放量。
2. **存储与迁移。** 测试旧版扁平和 v2 普通账号可读，生产 CLI 与服务存储隔离，700/600 权限正确，损坏不能被覆盖，普通账号仍工作。测试目标重启、HMAC 回执密钥持久性、同版重放、同版异载荷、失联后点查、轮换后重放旧 RT、冲突来源和暂停/移除的墓碑。
3. **租约与提交。** 用阻塞的假上游同步竞态，验证 reserve 后暂停、drain 时旧结果正常结算、旧 lease 失效后写入被拒、旧 AT 的 401 不能覆盖新状态、同账号维护与请求互斥、终态抢占待验收操作且取消对应 worker。模拟在真实的下层调用链里生成 POST 后流断开、图片轮询超时、HTTP 请求超时。每个逻辑图片最多一次提交，`n>1` 已完成部分仍可返回。
4. **状态和脱敏。** 测试 gateway 401、管理 401、上游 HTTP 401、上游 SSE 错误、下载域 401、普通 403、云防护、内容拒绝、429、明确零额度、字段缺失、`invalid_grant`、`invalid_client`、账号和工作区停用是不同类型。测试观察落盘早于 lease 收尾，GET 不访问上游，假时钟下维护周期、单并发、每分钟预算、退避和逾期可观测。
5. **现有回归与部署检查。** 在实现后先按改动范围运行相关的 `tests/test_http_accounts.py`、`tests/test_http_leases.py`、`tests/test_http_dispatch.py`、`tests/test_http_dispatch_failures.py`、`tests/test_http_generate.py`、`tests/test_http_api.py`、`tests/test_pool.py`、`tests/test_tokens.py` 和 `tests/test_vendor_contract.py`，另加针对新入口的用例。检查 Compose 配置、宿主回环映射和公共路由。发布验证包含正确管理 Key、本地只读回执、拒绝图片 Key、现有公共生图、单号真实失效重登及原绑定恢复。 [验证及发布说明](verification-release.md)
