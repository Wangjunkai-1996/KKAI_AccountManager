# Sub2 账号列表的分页完整性

由 Sub2 集成开发负责。适用基线为 KKAI_AUTH `e6227fc` 工作树。开发目标是让清退、账号关联和导入回执核对只采用完整的账号清单。代码已实施并完成定向验证，见[实施记录](../auto-inspection-hardening-implementation-20261130.md)；下文现有行为描述以规格基线为准。

## 五个调用点

现有 `listOAuthAccounts` 按 ID 升序请求 OpenAI OAuth 轻量列表，拒绝重复 ID，但每次用**当前页**的总数和页数判断结束。分页期间集合收缩时，已读前缀可能被当成完整清单。清退执行器据此检查父子关系，Sub2 对父账号的标准删除会级联影响 Spark 子账号。[列表读取](../../cmd/server/sub2_import.go#L789) · [子账号检查与删除](../../cmd/server/sub2_import.go#L1772)

| 调用方 | 完整清单的业务用途 | 读取不完整时应得到的结果 |
|---|---|---|
| 后台巡检 `readMonitorStatuses` | 为未绑定、符合资格的付费账号识别唯一远端身份，详情核对后建立绑定 | 标记 `errMonitorDiscoveryIncomplete`。已有绑定继续在自身预算内读取，保留其观测和后续处理。[后台发现](../../cmd/server/sub2_monitor_coverage.go#L60) |
| 历史页同步 `syncAccountStatuses` | 为未绑定账号发现已有远端账号，支持自定义展示名 | 受影响的未绑定账号显示 `Unknown/Stale`，不会因前缀恰无匹配就显示 `unmatched`。已有绑定按原入口读取。[历史页同步](../../cmd/server/sub2_import.go#L681) |
| `ensureDeliveryTask`，含 `ensureTask` | 可创建首次导入时，先发现或链接现存账号，再决定是否创建本地导入任务 | 透传错误，本次不创建新绑定或新导入意图。已知绑定和 `allowCreate=false` 仍走函数前部的既有分支。[首次交付](../../cmd/server/sub2_import.go#L2200) |
| `reconcile` | 按冻结的操作标记核对已提交但回执待确认的导入 | 以原操作号记录 `unknown`、保留 `create_acknowledged`，后续继续核对原操作。清单失败不能触发第二次远端创建。[回执核对](../../cmd/server/sub2_import.go#L1872) |
| `deleteDeletedAccountWithLease` | 删除前确认原父账号仍在清单，且没有以它为父的子账号 | 不派发本次 DELETE。巡检清退保留原意图、已确认的停调度进度和下次核对时间。[清退](../../cmd/server/sub2_import.go#L1767) · [延期](../../cmd/server/sub2_import.go#L1812) |

## 服务端实现

1. 从 `inspectionCursor.accept` 提取**分页元信息、条数和 ID 顺序**的纯校验。每次完整读取只需保存期望页号、首页的总数/页数/有效页大小、累计已接收条数和上页末 ID。先验证整页，成功后才推进进度。观察器继续独立验证每条记录的 `platform/type/status` 并生成异常 ID。普通列表保留原始行中的身份、操作标记和父账号字段供调用方使用。两处读取不共享游标或分页数据。[现有严格校验](../../cmd/server/sub2_inspection_observer.go#L37) · [普通列表结构](../../cmd/server/sub2_import.go#L546)
2. 两条读取路径都请求 `platform=openai`、`type=oauth`、`lite=1`、`sort_by=id`、`sort_order=asc`、`page_size=100`。普通列表保持现有返回签名。首次读取从第 1 页开始，所有页验证完毕才将结果交给调用者。中途失败直接返回 `nil, err`。保留 `apiJSON` 现有请求上下文、HTTP 状态分类和每响应 2 MiB 读取限制。日志只记录分页错误原因，列表行可能含凭据信息。独立发布验收继续使用自己的只读清单校验，以便发现应用侧的分页错误。[读取与错误处理](../../cmd/server/sub2_import.go#L1523)
3. 协议字段用指针区分缺失与零。必须有非负整数 `total` 和数组 `items`。常规响应必须有等于所请求页的 `page` 和非负 `pages`。缺省 `page_size` 使用请求值 100，提供时接受 1 至 100。非空集合的页数等于 `1+(total-1)/size`。每页条数等于 `min(size,total-已接收条数)`。空集合只接受第 1 页的空数组，页数可为 0 或 1。各页的总数、页数和有效页大小必须与首页相同。每一行的 ID 均须为可无损表示的正整数，跨整趟读取严格递增。
4. **兼容选择。** 普通列表可接纳历史单页简写。限第一次请求、明确返回 `total`、本页行数恰等于总数且不超过有效页大小。缺失的 `page` 和 `pages` 可按单页补齐。已给的字段必须各自有效。读取第二页起强制使用完整的分页元信息。仅含 `items` 的响应无法证明全量，返回协议错误。已有严格观察器继续要求显式 `page/pages`。普通清退列表继续支持只含 ID 与父 ID 的轻量行。分页层校验行 ID，业务身份校验仍在原调用方。[旧单页清退样例](../../cmd/server/sub2_import_test.go#L165)
5. 对可检测的协议异常或跨页漂移，普通列表返回可重试的 `recoveryOperationError{Code: "protocol_error"}`。观察器维持其既有 `pagination_invalid / page_incomplete / inventory_drift` 原因。HTTP 429、管理权限错误和截止时间继续沿原错误链返回。巡检清退由 `markSub2CleanupPending` 使用既有延期策略，包含适用的 `Retry-After`。仅分页读取失败不消耗 DELETE 派发预算。独立发现使用现有 3 秒预算，后续轮次从第 1 页重新建立清单。[错误分类](../../cmd/server/sub2_recovery_verify.go#L92) · [延期计算](../../cmd/server/sub2_import.go#L1817)

**远端账号 ID 的交接清单。** 无损要求贯穿 HTTP 原文、列表、详情、停调度回执和本地绑定。当前 `apiJSONStatus` 与 `sub2JSONBody` 在 `envelope.Data` 上调用 `json.Unmarshal`，直接解入 `map[string]any` 会先丢失大整数精度，之后改成 `int64` 无法还原。为账号列表、账号详情及停调度回执的 map 响应增加专用解码适配。用 `json.RawMessage` 或局部 `UseNumber` 保留 `id`、`parent_account_id` 原文，再通过同一个严格整数读取函数获得 `int64`。现有 map 返回接口与 HTTP 错误链继续适用，详情缓存与新鲜读取都保留精确 ID。这项调整只处理远端账号和父账号 ID。[查询响应解码](../../cmd/server/sub2_import.go#L1570) · [写入回执解码](../../cmd/server/sub2_recovery.go#L1803) · [详情缓存入口](../../cmd/server/sub2_import.go#L1105)

下列消费点必须与解码适配同批交付，避免分页已经校验、随后又经 `toFloat` 改变账号 ID。严格读取正 `int64`，兼容既有十进制整数字符串。行 ID 是分数、溢出或非法格式时整趟清单失败。已校验的 `int64` 直接比较并通过 `strconv.FormatInt` 构造请求路径。兼容测试或内部调用传入的 `float64` 时，只接受 `1` 至 `2^53-1` 范围内的整数。

| 实施点 | 必须保留的无损传递与原业务条件 |
|---|---|
| `listOAuthAccounts`、`linkExistingAccount` | 列表排序及唯一性、候选身份核对、详情 URL、最终 `Sub2AccountID` 都使用同一个整数值。继续核对邮箱、工作区、操作标记和候选唯一性。[列表](../../cmd/server/sub2_import.go#L803) · [候选与详情](../../cmd/server/sub2_import.go#L835) |
| `readSub2AccountStatus`、`reconcile` | 新鲜或缓存详情的 `id` 精确等于请求 ID。原导入核对从候选取 ID、请求详情、核对详情到保存原操作回执均使用整数 ID。[状态读取](../../cmd/server/sub2_import.go#L1019) · [原操作核对](../../cmd/server/sub2_import.go#L1895) |
| `deleteDeletedAccountWithLease` | 列表的目标 `id` 与各行 `parent_account_id` 分别精确匹配冻结的远端 ID。沿用详情、授权、派发预算和可信 404 的原有核对。清退停调度回执已使用 `int64` 字段，可直接复用。[清退停调度](../../cmd/server/sub2_import.go#L1754) · [父子关系](../../cmd/server/sub2_import.go#L1780) |
| `verifySub2AccountIdentity`、`inspectErrorDetail` | 共享身份核对与观察器入口均精确比较详情 `id`。身份不一致时，观察器以 `detail_identity_invalid` 结束本次核对，跳过该详情的写回确认。其他调用方沿用各自的身份冲突处理。[共享核对](../../cmd/server/sub2_recovery_verify.go#L445) · [观察器核对](../../cmd/server/sub2_inspection_observer.go#L174) |
| 恢复执行器的停调度回执 | `setSchedulableReceipt` 的响应解码和 `pause["id"]` 比较一起采用无损账号 ID；只有原账号、`schedulable=false` 且时间戳前进的回执可设置 `pauseStamp`。错误账号回执不能形成后续用途恢复所需的停调度凭据。[回执入口](../../cmd/server/sub2_recovery.go#L1310) · [回执核对](../../cmd/server/sub2_recovery.go#L735) |

**交接给清退执行器的条件。** 在完整清单中找到被冻结的远端 ID，并查遍每一行的 `parent_account_id`。缺失或 null 沿用父账号的响应形式。非空的父 ID 须按无损正整数核对，字段无法解释时中止本次删除。发现子账号或清单中找不到父账号时停止本次删除。详情身份、当前用途、原绑定、停调度读回、派发前授权和 CAS 继续作为删除步骤的输入。只有原 ID 的详情 GET 返回可信 404，才可在授权核对后登记 `remote_missing`。分页无法获得跨请求的远端事务快照，最后一次读取到 DELETE 之间仍可能有外部并发变更。验收针对可从响应识别的漂移和调用方的写入条件。[详情读回](../../cmd/server/sub2_import.go#L1689) · [派发前核对](../../cmd/server/sub2_import.go#L1772) · [既有业务约定](../auto-inspection-development-20261130.md)

## 实现后的定向验收

用本地 `httptest` 和临时 SQLite。测试分别记录列表读取次数、详情读取次数、停调度、DELETE 和远端创建次数，并查询本地绑定、任务和原操作的回执。清退测试单独计数 DELETE，避免把此前合法的停调度请求误报为删除。

| 覆盖场景 | 验收断言 |
|---|---|
| 单页、空列表、明确的多页、可证明完整的旧单页、严格观察器缺页号 | 前四类正确处理。观察器拒绝缺页号。空列表区分 `items: []` 与缺失或 null |
| 总数或页数中途变化、有效页大小变化、提前短页、重复或逆序 ID、超出 int64 范围的 ID、错页、缺少多页元信息、单页缺总数 | 读取失败，返回的候选集合为空。观察器对应的原有失败码和上一次完整清单保留 |
| 原始 JSON 使用相邻大 ID `9007199254740995` 与 `9007199254740996`，分别覆盖数字及十进制字符串、同页及跨页 | 从真实 HTTP 响应读出的两个 ID 均保留且顺序正确。关联与原导入核对分别选中前者时，实际详情 URL、各自保存的 `Sub2AccountID` 均为前者。原导入核对沿用原操作号，新增远端创建次数为零 |
| 请求前一个大 ID，详情却返回后一个，或停调度回执返回后一个 | 关联与原操作核对均拒绝确认绑定。新鲜及缓存状态读取均判为身份不一致。观察器得到 `detail_identity_invalid`，该详情不会形成写回确认或可执行的 finding。恢复流程的 `pauseStamp` 保持为空，不作停调度凭据。配套有效同 ID 的详情及停调度回执仍可通过 |
| 子行的 `parent_account_id` 精确指向大 ID 冻结目标，另测父字段分数、溢出及非法字符串 | 子账号及非法父字段场景 DELETE 均为 0。若子行实际指向相邻大 ID 且目标无子账号，完整清单仍能按现有授权派发冻结目标的精确 DELETE 路径 |
| 删除前看到分页漂移、静态子账号、完整清单中父账号缺席 | 每种情况 DELETE 均为 0，冻结绑定仍在，无完成回执。补充一次稳定无子账号且授权仍有效的重试，验证可信 404 后收尾 |
| 后台及历史页发现、首次交付在未读完时已有一个候选 | 无 `linked-*` 绑定，无新创建意图。已有绑定仍被读取。完整清单若有两个身份匹配候选，继续报 `ambiguous` |
| 原导入的创建结果未知，列表漂移后恢复正常 | 失败时保留原操作与确认位。重试按原标记和详情核对，仅一笔远端创建，已冻结交付选项仍可验证 |
| 429、读取超时、损坏响应 | 保留错误分类或协议错误。本轮无基于部分清单的绑定/删除，等待原重试时间 |

更新既有测试响应时核对实际 HTTP 路径。多页每次只返回一行的 fixture 应明确提供 `page_size=1`，断言第二页确实被请求。模拟成功列表的 `items`-only fixture 应补真实总数并保留独立的缺字段反例。共用的 `/admin/egress-routes/assignable`、分组和用量接口有各自的响应结构。[发现 fixture](../../cmd/server/sub2_import_test.go#L1071) · [部分分页用例](../../cmd/server/sub2_import_test.go#L1222) · [导入回执 fixture](../../cmd/server/sub2_egress_import_test.go#L58)

下面是开发完成后的建议命令。新增表驱动测试采用 `TestSub2OAuthListPagination`，新增大 ID 端到端测试统一采用 `TestSub2AccountIDPrecision` 并按关联、回执、状态、观察器、父子关系和停调度划分子用例，其余业务断言并入所列既有入口用例。

```sh
GOPROXY=off go test ./cmd/server -run '^Test(Sub2OAuthListPagination|SyncSub2AccountAssociation|SyncSub2IncompletePaginationCannotConfirmAssociation|OfficialSub2CleanupFence|InspectionCleanupCurrentAuthority|InspectionObserverPagesAndFailedInventory|Sub2MonitorDiscoveryFailureKeepsBindingObservation)$' -count=1 -timeout=90s
GOPROXY=off go test ./cmd/server -run '^Test(Sub2ImportLinksExistingAccountBeforeCreatingTask|AccountDeliveryImportUncertainOutcomeOnlyReconciles|AccountDeliveryLostCreateReloginRestartReconciles|Sub2SelectedEgressImportReadback|AccountDeliveryManagementErrorClassification)$' -count=1 -timeout=90s
GOPROXY=off go test ./cmd/server -run '^Test(Sub2AccountIDPrecision|InspectionObserverFullRemoteInventory|RecoveryVerifyActualDTO|Sub2RecoveryLogsInAppliesProbesAndRestoresSchedule)$' -count=1 -timeout=90s
```
