# 自动巡检与恢复调度发布记录

北京时间 2026-11-30 02:12:29，sys1 AUTH 切换到 `20261129T180546Z-inspection`；02:14:35 完成最终验收，02:14:56 完成临时材料清理。本次巡检代码提交 `6000c71b1b2a8a419af71a46d6b4746d634cfc12` 已推送 `origin/main`。

## 上线结果

- 自动巡检固定绑定清单并轮转处理，避免慢请求使尾部长期漏检；恢复、修复、复检三类队列公平领取，维护任务独立有界执行。旧历史绑定缺字段按当前有效绑定兼容接纳，旧 `binding_evidence_missing` 任务自动重新分类，不要求人工结清。
- 候选使用隔离数据库，自动恢复关闭、Sub2 未配置。候选及回滚版本均以服务用户通过 Node、driver、原生 Chrome、Playwright 有头/无头验收；旧二进制可读取升级后的候选副本。已有工作区迁移收据为 `already_applied`，未重复迁移。[候选验收](CANDIDATE_ACCEPTANCE.json)
- 验收账号 2305 在隔离候选及正式 OAuth 均成功，分别耗时 5.748 秒、5.839 秒，显式直连、`auto_deliver:false`，Sub2 导入数量不变。[候选 OAuth](CANDIDATE_LOGIN_ACCEPTANCE.json) · [正式 OAuth](PRODUCTION_LOGIN_ACCEPTANCE.json)
- 同一新进程的有效巡检轮号依次为 1 → 2 → 3。即时、60 秒延迟、登录后新轮验收均通过；当前 9 个目标全部新鲜，未知、未尝试及变化数均为 0，最老到期复检等待 0 秒。[即时](ACCEPTANCE.json) · [延迟](DELAYED_ACCEPTANCE.json) · [登录后巡检](POST_LOGIN_ACCEPTANCE.json)
- 正式 `active/running`，`NRestarts=0`，health/ready、Unix socket、有效 Nginx 路由和公网管理员保护正常。12 类发布窗口错误均为 0；数据库完整，重复活跃生图任务为 0。[最终验收](FINAL_ACCEPTANCE.json)
- 首页、client、Free 生图及额度展示四项资源哈希一致。供应对账时间推进，74 个绑定、72 个 ready、可用已知余量 1014；另有 1 个额度等待、1 个账号不可用，未把未知总额伪装成已知。Free、自动供应、额度及历史显示沿用此前线上功能。[供应验收](DELAYED_SUPPLY.json)
- 旧 release `20261129T155617Z-quota-history` 和 0600 数据库/key 备份完整，具备回退材料；没有执行回滚。临时候选、上传包及原生管理员临时会话已清理。[清理](CLEANUP.json)

## 构建来源

实际来源是 `6000c71b1b2a8a419af71a46d6b4746d634cfc12+production-working-tree`：已提交的巡检改动，加上此前已上线、仍保留在工作树中的 Free/image/quota 基线。此次只提交本任务的代码；未将其它未提交改动混入源码提交，也未从纯 Git 提交重建而丢失现有功能。

188 项源码清单中，相对运行基线 155 项不变、22 项巡检修改、11 项新增；构建前后哈希一致。完整文件指纹及操作脚本哈希见 [SOURCE.json](SOURCE.json)。Linux amd64 二进制 SHA-256：`867627cac84ec44d2be23872dc372159d2388bb43b1f218fe6b92023bd5c5faa`。旧版清单哈希来自 sys1 实际运行 release。

## 验证命令与结果

本轮精确暂存快照的定向检查通过：server 2.283 秒、store 0.134 秒。此前功能、race、UI、脚本和存储兼容性验证见[开发记录](../../auto-inspection-development-20261130.md)。未重复已通过且输入未变化的测试，完整测试套件未运行。

```sh
GOPROXY=off go test ./cmd/server ./internal/store -run '^Test(Sub2Monitor|Sub2Scheduler|RecoveryBinding|RecoveryDue|RecoveryMaintenance|RecheckOverdue)' -count=1 -timeout=90s
GOPROXY=off CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o /tmp/kkai-auth-20261129T180546Z-inspection/openai-login-web ./cmd/server
GOPROXY=off CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c ./internal/login -o /tmp/kkai-auth-20261129T180546Z-inspection/kkai-auth-login-smoke
```

以下服务端命令均以 root 执行并通过。管理员 session 经原生登录签发，仅由 loopback 受限 helper 使用。脚本、脱敏基线和运行环境输出归档于本目录。

```sh
rid=20261129T180546Z-inspection
release=/opt/openai-login/releases/$rid
upload=/tmp/kkai-auth-$rid
export OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json
python3 -B "$upload/operations/auth-stage-release.py" --release-id "$rid" --binary "$upload/openai-login-web" --smoke "$upload/kkai-auth-login-smoke" --verify "$upload/verify-runtime.sh"
python3 -B "$release/operations/verify-supply.py" candidate
python3 -B "$release/operations/release-smoke.py" --release-id "$rid" --phase candidate --account-id 2305 --proxy direct
python3 -B "$release/operations/deploy-free-auto.py" --release-id "$rid" --source-commit 6000c71b1b2a8a419af71a46d6b4746d634cfc12+production-working-tree --binary-sha256 867627cac84ec44d2be23872dc372159d2388bb43b1f218fe6b92023bd5c5faa --auth-mode session --delay-seconds 60
python3 -B "$release/operations/verify-supply.py" production
python3 -B "$release/operations/release-smoke.py" --release-id "$rid" --phase production --account-id 2305 --proxy direct
python3 -B "$release/operations/post-login-check.py"
python3 -B "$release/operations/verify-supply.py" delayed
python3 -B "$release/operations/final-check.py"
```

## 验证边界

当前线上巡检没有待恢复异常目标，因此本轮没有真实自动恢复写回事件；尾部覆盖、历史兼容恢复、队列公平性、版本变化和未知写回保护由定向回归验证。没有注入 SQLite 驱动实际 COMMIT 故障；Sub2 无原子条件写时仍存在末次校验至写入间的窗口，写后核对与禁止重放继续生效。游标存于进程内，重启重新开始周期；单项任务不可抢占。旧版兼容验收仅证明隔离升级副本的启动和读取，没有执行旧业务 worker。
