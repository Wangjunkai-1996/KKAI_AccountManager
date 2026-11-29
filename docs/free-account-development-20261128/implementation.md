# Free 账号功能实施与验证记录

2026-11-28。本地实现已完成，随后已发布至 sys1 AUTH；上线结果见 [发布记录](../evidence/20261128T113425Z-free-accounts/release-result.md)。本节其余内容记录开发阶段验证。基线为 `652c3c9e1145d426b96e512a4e082b76cd2068bf` 及本轮开始时已有的工作区改动；本次没有创建分支、提交、推送或操作生产账号。

## 已实现的行为

- Free 库从原 SQLite 账号及成功授权记录派生，不复制账号或凭据。按当前成功版本、可信套餐、完整 AT/RT、当前 AT 独立到期证据及同版阻断判断可用。Free 后出现未知套餐保留档案；随后明确付费则退出 Free 库。列表支持候选、搜索、状态、来源、排序、分页和一致快照计数。
- 原 401 自动恢复保持原流程。成功 Free 自动落库和归档，不产生第二个确认任务；成功付费按原授权继续。普通套餐复核不会创建远端交付权限。
- 新的本地套餐确认队列持久保存请求键、批次、逐号回执、每轮 attempt、重试与结果。重复提交重用批次，不同批次重叠只由原批次拥有任务。支持停止、页面关闭后继续、重新打开恢复进度、占锁退避、版本变更、启动恢复和事务失败保护。
- 每轮复核复用账号锁、全局登录槽、现有 OAuth、邮箱及稳定主体验证。临时错误按现有退避处理，认证页面超时三轮后待人工。持久化故障暂停消费者，重复请求仍可读回原回执，新请求返回 503。
- `payment_required / subscription_expired / deactivated_workspace` 保留个人账号和凭据，记录工作区证据并阻断原版本付费操作。同账号、版本、工作区去重；自动开关控制自动项领取，手动批次独立。当前 Free 的失败不会因旧缓存直接变成付费或官方终态。
- 工作区冻结绑定可执行一次只停调核对，意图和结果写安全审计。原恢复任务只有证明原授权、暂停回执、绑定与版本后才可用本次 paid 结果续接；再次遇同一工作区失败附在原事件上，不循环建任务。
- 前端提供 Free 库、待确认候选、最多 100 个账号选择、单号/批量确认、批次明细、停止、原请求重试、会话内断线恢复和资料补齐。补资料显式 `auto_continue=false`，与提交确认分开。只读 Free 页面不走历史页远端同步或令牌回包。
- 旧工作区误判提供离线预演、备份、摘要复核、原子纠正及可重导回执。真实个人终态或独立本地废弃保持锁定，已清除的凭据不会凭空恢复。未知或失效的旧删除授权隔离，并在纠正事务终结对应旧任务。
- 隔离绑定在历史页有“核对原绑定”入口，冻结原绑定和账号版本后只读核对原远端。可信 404 转缺失；新的可信 Free 加完整 R1 证据才进入原清理；新的付费可恢复原关联但不启调、不创建交付。新的独立个人终态清密，远端清理仍要求新的授权。

## 主要代码

| 模块 | 文件 |
|---|---|
| Free 查询、资格与来源 | `internal/store/free_accounts.go` |
| 持久批次、状态、幂等与重启 | `internal/store/plan_confirmations.go` |
| API 与本地消费者 | `cmd/server/plan_confirmations.go` |
| 工作区证据与原恢复交接 | `internal/store/lifecycle_workspace.go`、`cmd/server/sub2_recovery.go`、`cmd/server/sub2_monitor.go` |
| 只停调及隔离绑定核对 | `internal/store/workspace_pauses.go`、`cmd/server/workspace_pauses.go`、`internal/store/quarantined_bindings.go`、`cmd/server/quarantined_bindings.go` |
| 页面 | `cmd/server/free-accounts.js`，现有 `index.html / client.js / account-checks.js` 的入口与隔离 |
| 离线纠正 | `scripts/auth-reclassify-workspace-events.py` |

无新增依赖、消息中间件或前端构建步骤。服务启动自动安装向后兼容的 schema；存量账号的误判纠正必须另行执行离线脚本。

## 接口和实现细化

新接口沿用现有管理员认证及来源校验，返回元数据与 `Cache-Control: no-store`。

```text
GET  /api/free-accounts
POST /api/plan-confirmations
GET  /api/plan-confirmations?state=active
GET  /api/plan-confirmations/{batch_id}
POST /api/plan-confirmations/{batch_id}/stop
```

批次创建严格校验 32 KiB JSON 对象、未知/重复字段、尾随内容、正整数 ID、1–100 个输入 ID 和请求键。同键重放返回 200/reused=true，新建 201/reused=false，同键异参 409。GET 参数同样拒绝未知或重复参数。SQLite 锁等待或存储异常不会留下半批结果，调用方可用原键重试。

隔离核对复用 `POST /api/sub2/import/{binding_id}/reconcile`。隔离状态需要 JSON 字段 `expected_operation_id / expected_remote_id / expected_binding_version / expected_credential_version`，先检查页面看到的精确对象，再在账号锁内核验当前版本。普通导入、关联和迟到回调不能解除隔离。

来源标签对 Free 段之前的未知或旧版快照采取保守的 unknown。已经明确连续 Free 后的临时空套餐不截断来源。旧成功记录没有本版 AT 到期证据时保留待复核，未用账号旧到期值或 ID token 到期值补成可用。

## 验证记录

以下为实际执行过的定向命令。首次校验暴露的响应缺失 `reused`、重复 Begin、过时工作区入队、旧测试缺少付费凭据前提及模拟 404 格式问题均已修复；失败范围复测通过。后续改动只重跑受影响范围。

```sh
GOPROXY=off go test ./internal/store -run '^(TestFreeAccount|TestPlanConfirmation|TestWorkspace|TestQuarantined|TestLifecycle|TestOfficialLifecycle|TestAccountRecovery|TestRecovery|TestOAuth|TestUpdateOAuthResult|TestDeleteAccountByID|TestFirstLogin)' -count=1 -timeout=120s
GOPROXY=off go test ./cmd/server -run '^(TestFreeAccountAPI|TestPlanConfirmation|TestWorkspace|TestSub2Recovery|TestSub2Recheck|TestRecoveryVerify|TestRecoveryLogin|TestFirstFreeLogin|TestFreeCleanup|TestOfficialSub2Cleanup|TestAccountDeactivation)' -count=1 -timeout=120s
GOPROXY=off go test ./internal/login ./internal/probe ./internal/accountstate -run '^(TestDescribeError|TestAccountStatus|TestAuthHTTPStatus|TestParseOAuthIdentity|TestProbe|TestOfficial)' -count=1 -timeout=120s
GOPROXY=off go test ./cmd/server -run '^(TestWorkspace|TestSub2Recovery|TestSub2Recheck|TestRecoveryVerify)' -count=1 -timeout=120s
GOPROXY=off go test ./internal/store -run '^TestFreeAccount' -count=1 -timeout=120s
GOPROXY=off go test ./cmd/server -run '^(TestWorkspaceQuarantinedReconcileReadsOriginalOnly|TestSub2ImportAction|TestSub2Reconcile)' -count=1 -timeout=120s
node --check cmd/server/free-accounts.js
node --check cmd/server/client.js
node --check cmd/server/account-checks.js
node cmd/server/free-accounts.test.cjs
node cmd/server/client.test.cjs
node cmd/server/account-checks.test.cjs
python3 -B scripts/auth-reclassify-workspace-events_test.py
git diff --check
```

上述检查最终通过。Go 使用临时 SQLite、假 OAuth 和本机 httptest；Python 7 项用例通过。实际迁移集成用例会调用 Python 处理真实结构的临时数据库，之后两次 `Store.Open` 验证密文、任务、隔离状态与回执。

Chrome 1280×844 和 390×844 的合成路由检查通过：直接访问 Free 子视图、候选补资料、键盘选择/确认/取消、Escape 焦点恢复、一次提交和零横向溢出。没有使用真实账号或外部登录。

## 需求矩阵的验证映射

下列对应测试文件里的多个分支及交互断言，不表示原设计的 65 个编号是 65 个独立测试函数。

| 设计范围 | 已执行的主要验证 |
|---|---|
| F01–F07、F09–F15 | `TestFreeAccountObservationsAndCounts / CurrentVersionAndTerminalEvidence / SourceAndRefreshEvidence`；`TestFreeAccountAPIReadOnly` |
| F08、L01–L02、L09–L12 | `TestParseOAuthIdentity*`、`TestFirstFreeLoginRejectsSubjectChange`、`TestWorkspaceAvailabilityExisting401RecoveryArchivesFree`、既有 `TestSub2Recovery* / TestFreeCleanup*`、`TestWorkspaceRecoveryAuthorizationAndRepeat` |
| L03–L08 | `TestProbeClassification / SSE`、`TestDescribeError*`、`TestWorkspaceAvailability*`、`TestPlanConfirmationWorkspaceDedupPauseAndOwnership / WorkspaceVersionFenceAndLookup` |
| Q01–Q06、Q11 | `TestPlanConfirmationAPI*`、`TestPlanConfirmationReceiptOwnershipAndStop`、前端离线提交/重试/停止用例 |
| Q07–Q16 | `TestPlanConfirmationFinishAtomicityAndStop / TerminalAndRestartFailures / RestartSupersedesOldSource`、`TestPlanConfirmationWorker*`、既有账号锁、删除、版本与恢复事务测试 |
| M01–M10 | Python 迁移 7 项、`TestWorkspaceMigrationRestartAndReceipt`、`TestWorkspaceLegacyCleanupAuthorization`、`TestQuarantinedBinding*`、`TestWorkspaceQuarantinedReconcileReadsOriginalOnly` |
| U01–U12 | 三个 Node 交互测试、管理鉴权与严格 API 测试、上述 Chrome 合成路由验收 |

全仓测试、全仓构建和生产发布未执行。没有做真实授权页面联调、生产存量账号盘点、实际 Sub2 版本返回格式验收或生产迁移。若实际停调响应缺少可验证 ID/更新时间，原恢复续接保持待人工；本地复核结果仍保存。中断时上游已发出但本地尚未提交的新凭据无法还原，重启依据原版本、真实 attempt 与已保存状态决定下一轮。只停调结果不明不会盲目重发远端写入。
