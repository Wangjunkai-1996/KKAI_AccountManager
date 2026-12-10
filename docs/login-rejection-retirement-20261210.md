# 确定性登录失败自动清退（2026-12-10）

状态：本地实现、定向功能及竞态验证、Linux amd64 构建与发布打包完成。尚未上传或切换生产，未删除线上账号。发布前等待确认浏览器端批量登录已全部结束；不能用服务端瞬时在途为零代替确认，依据 [NEW_CHAT_CONTEXT.md](../NEW_CHAT_CONTEXT.md) 第 62、68 行。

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

完整测试套件未运行。没有改 schema、依赖、Sub2 源码或线上配置；没有提交／推送代码。待完成生产候选与切换门禁、即时／延迟验收和两账号补清理的读回证据。旧生图专用失败如果没有普通登录记录和可验证版本，不凭错误文案追溯删除；本次覆盖其新失败处理路径。

## 待发布材料

打包前逐文件确认 312 个构建输入与当前工作区一致；`DOCS_INDEX.md` 保留构建时副本，构建后只新增了本文和索引说明。没有重复构建或扩大测试范围。发布包包含源码归档、两个 Linux 二进制、运行环境检查脚本、当前 7 项页面资源清单和既有发布操作脚本；对应 stage/deploy 包装脚本已通过 Python `compile()` 语法检查，未执行。

- 目录：`/var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-retirement-hcm94_ov`
- 包：`kkai-auth-20261210T054500Z-login-retirement.tar.gz`
- 包 SHA-256：`9469d585e5ab3fb6cce7d3e3f061fdd925f162bcf3e5f0da52b32ef0604c06c9`
- 主二进制 SHA-256：`143aab77fccd6372c821ae9ffeea42581a9fbade65b16aa3e2a8fecf08df97ea`
- 状态及完整清单：该目录 `state.json`、`package/SOURCE.json`；另有 `/tmp/kkai-auth-retirement-state.json`。

本轮只读确认生产基线为 `20261208T143310Z-image-quota-report`，来源指纹 `b15c6d6febc9e623f07add11431d68b5d29b5d9893d56f9b7c8d75d2cfbea7a1`，源码提交与本次构建基线一致。正式执行前必须重新核验；准备好的脚本会在基线不符时停止。两个历史残留的补清理仍需执行前重新核对，不以本地打包完成代替线上处理成功。
