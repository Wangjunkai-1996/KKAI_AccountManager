# 确定性登录失败自动清退（2026-12-10）

北京时间 2026-12-10 14:04 切换 sys1 AUTH 至 `20261210T054500Z-login-retirement`，14:08:58 完成最终验收。应用提交 `977093450b21f6c1853e3d3666a8d28d5539ae52` 已推送 `origin/main`。Sub2 账号 17673、17674 均已补清理。

## 当前规则

用户明确要求 TOTP 失败同样自动清退。明确密码／账密拒绝、邮箱或手机验证要求、TOTP／验证码拒绝统一进入本地 `discarded`：保留真实失败原因和审计记录，清除登录凭据，取消旧登录／恢复／交付工作，按既有身份、原绑定和版本证据停调并清理 Sub2；生图绑定提交永久移除。此类失败不标为“官方已删除”。

入口覆盖普通登录、复活、手动及自动套餐复核、生图网页登录。自动套餐复核不再豁免确定性拒绝。旧普通登录／套餐复核失败继续通过现有启动收敛逻辑处理：只处理当前最后一次失败，并排除较新成功、资料编辑、错误阶段和不匹配的绑定。

只凭网络异常、超时、限流、5xx、浏览器故障、工作区或身份未确认、额度耗尽、普通 401，不能证明账号应被永久清退。暂时错误保留既有恢复逻辑。验证码类必须与 MFA／邮箱／手机阶段相符；代理、token 接口及阶段不明的错误不能授权清退。

生图网页登录在开始时冻结已有 Sub2 绑定；失败后仍校验任务领取代次、输入资料修订、AUTH 成功凭据版本以及绑定操作。原绑定被替换时只完成本地退役，不删除新的绑定。成功或非终态失败释放本次绑定快照。

## 两个存量账号

| Sub2 | 原 AUTH | 邮箱 | 失败恢复任务 |
| --- | --- | --- | --- |
| 17673 | 2551 | urlertrietteton@gmail.com | 2235 |
| 17674 | 2553 | felnirinaosroline@gmail.com | 2236 |

两者在 12 月 1 日晚的恢复任务都因 `totp_rejected` 转人工。当前 AUTH 账号和绑定已不存在，单靠新版启动收敛不会补出这些已删除的记录。只读复核确认远端仍为 `error`、已停调、`token_revoked`，导入来源和最后恢复标记仍对应原 AUTH 身份，完整分页未发现子账号。补清理必须再次匹配保留的恢复快照、远端标记及当前版本，再逐个删除并核验可信 404；不得按全部 `remote_unmapped` 批量删除。

打包后再次只读核对：两个远端导入操作均与失败任务快照 `remote_operation` 精确匹配；最后恢复标记分别为任务 2207／凭据 3244、任务 2208／凭据 3245，没有更新的恢复任务。登录尝试 3275／3276 均保留 `mfa`、`totp_rejected`、HTTP 403、`retryable=0`。远端修订仍为 `2026-12-09T09:36:54.862683+08:00` 和 `2026-12-09T09:36:58.018868+08:00`。历史恢复快照未保存 `expected_workspace`，不能声称已验证历史工作区相等；执行补清理时仍须重新核对目标身份、远端修订和无子账号条件。

## 验证

以下命令工作目录为 `/Users/tokk/Desktop/KKAI_AUTH`。首轮 store 回归中新增生图 fixture 失败，其余用例通过；server 首轮因未使用 import 编译失败。修正测试后仅重跑失败范围，结果全部通过。未修改验证保护去迁就测试。

```sh
# 首轮失败：新增生图 fixture 不符合登录长度／套餐准入条件，其余用例通过。
go test ./internal/store -run 'Test(Discarded|AutomaticPlanRejection|ImageLoginRejection|RetireImageLogin|ImageDirectTerminal|InspectionTerminal)' -count=1 -timeout=90s
# 首轮中除新增生图 fixture 外的用例通过；修正 fixture 后重跑：
go test ./internal/store -run '^TestImageLoginRejectionRetiresCurrentAccount$' -count=1 -timeout=90s
go test ./cmd/server -run 'Test(LoginAutomation|CredentialRepairDeterministic|OfficialSub2CleanupFence|InspectionCleanup|ImageSupplyLogin)' -count=1 -timeout=90s
go test ./internal/store -run 'Test(AutomaticPlan|PlanConfirmation|InspectionPlan|InspectionConfirmation|ImageAccountReview|ImageSupply|ImageDirect|ImageBatch|Lifecycle|Quarantined|Discarded)' -count=1 -timeout=90s
go test ./cmd/server -run 'Test(PlanConfirmation|History|ImageSupply|ImageLogin|ImageBatch|ManualAttempt|InspectionWork)' -count=1 -timeout=90s
go test ./internal/store -run '^TestAutomaticPlanLegacyTOTPRejectionIsRetired$' -count=1 -timeout=90s
go test -race ./internal/store ./cmd/server -run 'Test(Discarded|AutomaticPlan.*Retir|ImageLoginRejection|OfficialSub2CleanupFence|InspectionCleanup)' -count=1 -timeout=90s
python3 -B scripts/auth-free-release-check.py --print-asset-manifest
git diff --check
```

竞态范围结果：store 44.661 秒、server 25.829 秒。常规受影响范围分别为 store 6.656 秒、server 2.035 秒。新增历史自动复核收敛 0.052 秒，生图失败／版本与绑定保护 0.282 秒；Sub2 停调、删除及确认和登录自动化范围 1.611 秒。

精确工作区快照位于 `/var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-retirement-hcm94_ov/source`，基线提交 `64b3b7ab15e7a89fd1d315b5af856938eb163a5f` 加本次工作区补丁。在该目录执行以下命令，均 exit 0；smoke 只编译，不执行真实浏览器／OAuth：

```sh
GOPROXY=off CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -o ../package/openai-login-web ./cmd/server
GOPROXY=off CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -trimpath -c ./internal/login -o ../package/kkai-auth-login-smoke
```

完整测试套件未运行。旧生图专用失败需要普通登录记录和可验证版本才能追溯清理，本次覆盖其新失败处理路径。

## 发布材料

提交后逐文件核对 312 个非文档构建输入与 `9770934` 一致，复用已验证的 Linux 二进制。发布包使用此提交的 `git archive` 源码，包含两个 Linux 二进制、运行环境检查脚本、7 项页面资源清单和发布操作脚本。

- 目录：`/var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-retirement-hcm94_ov`
- 包：`kkai-auth-20261210T054500Z-login-retirement.tar.gz`
- 包 SHA-256：`22a5b619bee18ec9d91b79e6a38355a61a3107d55657a1fcb99ee6baf22b1e98`
- 发布来源指纹：`d7c22aaf29edfef9fa481206a7f594b26701e0c8b3fb836204e0cbee7ab52a8d`
- 主二进制 SHA-256：`143aab77fccd6372c821ae9ffeea42581a9fbade65b16aa3e2a8fecf08df97ea`
- 状态及完整清单：该目录 `state.json`、`package/SOURCE.json`；另有 `/tmp/kkai-auth-retirement-state.json`。

## 生产验收

- 隔离候选、服务身份浏览器 smoke、回滚兼容和 7 项静态资源均通过。切换前和停服后在途任务均为 0。SQLite 一致性备份 `/var/lib/openai-login/backups/accounts-before-20261210T054500Z-login-retirement.db` 完整性为 `ok`，备份权限为 0600，key 备份哈希匹配。回滚版本 `20261208T143310Z-image-quota-report` 已保留。
- 即时、60 秒延迟和最终验收均通过。服务 `active/running`、`NRestarts=0`，health、ready、Unix socket、有效路由及公网未认证 401 正常。发布窗口 12 类错误计数全部为 0。
- 北京时间 14:08:23 完成两条残留清理。逐条核对了本地记录无新账号或绑定、失败快照、最后成功凭据的工作区、远端标记和修订、完整分页无子账号。两次 DELETE 均获确认，详情均返回可信 JSON 404，完整列表无这两个 ID。巡检随后到达完整扫描 14270，扫描与独立列表一致，9 条 OpenAI OAuth 账号仅余 `17035` 报错，其确定性登录失败证据尚未成立。
- 线上验收含真实浏览器运行环境检查和这两次已验证的补清理。新规则覆盖由定向测试验证，发布窗口未主动触发真实 OAuth 或制造 TOTP 失败。临时上传和隔离候选已清理，正式版、回滚版、DB/key 备份和验收记录已保留。

验收文件位于 sys1 `/opt/openai-login/releases/20261210T054500Z-login-retirement`，包括 `SOURCE.json`、`CANDIDATE_ACCEPTANCE.json`、`CANDIDATE_FREE_ACCEPTANCE.json`、`ACCEPTANCE.json`、`DELAYED_ACCEPTANCE.json`、`ORPHAN_RETIREMENT.json`、`FINAL_ACCEPTANCE.json`、`JOURNAL_ERROR_WINDOW.json`、`CLEANUP.json`。

执行的发布检查如下，均 exit 0。`release_work` 为上文发布材料目录。补清理预检首轮因 systemd 主进程是浏览器启动包装器而停止，改用发布工具定位实际 AUTH 进程后通过，随后才执行删除。

```sh
release_work=/var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-retirement-hcm94_ov
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < "$release_work/stage-run.py"
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < "$release_work/deploy-run.py"
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < "$release_work/cleanup-orphans.py"
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u - --apply' < "$release_work/cleanup-orphans.py"
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n env AUTH_RELEASE_ID=20261210T054500Z-login-retirement AUTH_BASELINE_RELEASE=20261208T143310Z-image-quota-report python3 -B -u /opt/openai-login/releases/20261210T054500Z-login-retirement/operations/final-check.py'
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < "$release_work/cleanup-upload.py"
```
