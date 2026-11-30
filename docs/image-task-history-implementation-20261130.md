# 生图现有任务回执与发布隔离实施记录

本轮完成的是现有生图供应的历史回执、只读对账及发布隔离。**生图批量登录入口没有实现**：页面目标选择、批量资料受理、`direct_image`来源、登录资料修订和按目标续跑的资料修复均未接通。本次提交仅包含已经落地的独立改进，不应标记为批量登录整体完成。

| 角色 | 本轮实际改动 | 代码入口 |
| --- | --- | --- |
| 存储 | 为既有任务增加`last_reason`和`result_json`，幂等迁移保留历史未知；按原操作读取诊断及结果，管理动作回执在同一事务返回；被替代的未知写入清理载荷后仅待核对 | [任务历史](../internal/store/image_task_history.go)、[供应状态事务](../internal/store/image_supply.go) |
| AUTH服务 | 控制循环每轮有界读取一项旧操作，再允许当前任务推进；旧操作只发GET，读失败保留未知，独立管理故障仍暂停集成 | [控制worker](../cmd/server/image_supply.go) |
| 管理页面 | 现有管理动作重放时展示原操作已验证的结果及替代关系；不将当前绑定状态冒充原操作结果；正确处理同源校验的纯文本403 | [供应页](../cmd/server/free-image-supply.js) |
| 发布 | 候选与回退兼容进程净化继承环境；副本任务与暂存载荷隔离；明确拒绝SQL隔离失败；运行中及未确认已发写入阻断切换，持久等待记录单独报告；同步现有JS资产及脱敏响应白名单 | [候选隔离](../scripts/auth-stage-release.py)、[发布门禁](../scripts/auth-deploy-release.py)、[只读验收](../scripts/auth-free-release-check.py) |

存储迁移为增量加列，旧记录不推断出原本未保存的结果。`superseded_pending`不占活动任务唯一索引，不可派发冻结凭据。原操作的结果与当前绑定额度各自归属。网络读写发生在SQLite事务之外，回写重新检查绑定、来源、操作及管理版本。

新增验证使用临时SQLite和本地HTTP替身，不连接外部账号服务。回归期间发现自动复核误取消原失败记录，已恢复原有失败证据保留语义。交叉审查补齐管理回执的观察时间、安装证据、较高意图下仍在生效的旧版本，以及一致性暂停的保留。当前结算和历史归档共同拒绝明确矛盾的身份、工作区、套餐及额度；历史可选字段缺省继续兼容，不能用此次本地测试推定远端真实身份已验证。

| 已执行验证命令 | 最后结果 |
| --- | --- |
| `go test ./internal/store -run '^Test(ImageOperationHistory\|ImageSupply\|ImageAuthInvalidEvidenceScope\|RetireImageLoginAccount)' -count=1 -timeout=60s` | 通过，0.955秒。包含新历史、迁移、重启、矛盾回执、版本替代及现有供应回归；原失败证据回归已修复 |
| `go test ./cmd/server -run '^TestImageSupply(ArchivesSupersededOperationThroughReadOnlyPoint\|RecoversLostReceiptAfterRestart)$' -count=1 -timeout=30s` | 通过，0.086秒。覆盖真实HTTP管理入口、超时、管理401、只读点查及重放 |
| `node --check cmd/server/free-image-supply.js && node --test cmd/server/free-image-supply.test.cjs` | 通过，约0.16秒；包括旧操作结果归属、未知原因不外露和纯文本403 |
| `python3 -B -c 'import subprocess, sys; sys.exit(subprocess.run([sys.executable, "-B", sys.argv[1]], timeout=180).returncode)' scripts/auth-stage-release_test.py` | 通过，约0.35秒，候选及回退兼容环境与副本隔离 |
| `python3 -B -c 'import subprocess, sys; sys.exit(subprocess.run([sys.executable, "-B", sys.argv[1]], timeout=180).returncode)' scripts/auth-deploy-release_test.py` | 通过，约0.34秒，停服前后门禁及未知写入判断 |
| `python3 -B -c 'import subprocess, sys; sys.exit(subprocess.run([sys.executable, "-B", sys.argv[1]], timeout=180).returncode)' scripts/auth-free-release-check_test.py` | 通过，约0.13秒，现有资源及安全DTO |
| `git diff --check -- cmd/server internal/store scripts docs/image-batch-login-development-20261130/README.md` | 通过 |
| `gofmt -l cmd/server/image_supply.go cmd/server/image_supply_test.go internal/store/image_supply.go internal/store/image_task_history.go internal/store/image_task_history_test.go` | 无输出，格式通过 |

全量测试、race测试、真实网页登录、生图验收、生产候选及发布均未执行。页面变更通过现有假DOM交互测试，未做真实浏览器视觉验收。既有批量直登设计的T01–T18尚未整体验收；本记录中的局部测试不能代替该验收矩阵。

本地已有的巡检脚本和文档改动继续保留。本次代码同步沿用当前分支，仅提交上述独立改进；发布脚本仅运行离线测试，没有执行部署。
