# 生图批量登录发布记录

2026-11-30 已提交、推送并上线 sys1（`ovh-sys1-prod`，SSH 用户 `tokk`，服务身份 `openai-login`）。正式 release：`20261130T143549Z-image-batch-login`，应用提交 `f368b5d`，发布工具提交 `d5ed1a9`，均已推送 `origin/main`。

北京时间 22:42:15 开始正式切换，22:44:01 最终验收通过；22:45:13 完成临时上传和候选清理。服务 active/running，NRestarts=0。health/ready/socket、有效 AUTH 路由、管理员认证、7 项静态资源、只读回执查询和 Free/生图统计均通过。

60 秒延迟检查确认有效巡检推进，39 个远端 ID 的独立盘点与完整代次 708 一致，异常 0；12 类日志错误聚合均 0。切换前、停服前后及最终在途/未决导入、交付、生图写入均为 0。原有供应配置保持 enabled=true/revision=13；最终生图绑定 90，其中 ready 50、quota_wait 31、removed 9，普通 Free 覆盖 81/81。这些是本次快照，不能解释为全部账号当前都有额度。

候选、实际旧版及正式服务用户的 Node/driver/Chrome、有头/无头 smoke 全部通过。候选库与正式库均 integrity_check=ok；发布前 DB/key 的 0600 备份保留。旧版 `20261130T142244Z-inspection-hardening` 保留，但只能按[受保护的降级回滚流程](rollback.md)停用生图 worker、冻结直登写入后使用；实际旧程序已完成行为演练和显式解除屏障后的再升级验证。正式库本轮没有安装回滚屏障。禁止自动回滚或覆盖业务数据库。

用户明确选择“上线后我自行验收真实账号”。本轮没有提交真实账号、执行 OAuth、接入测试账号或调用出图；新号及真实小批闭环仍由用户验收。服务健康和模拟端到端测试不作为真实业务验收替代。

## 来源与证据

- 部署来源：`d5ed1a966baf8a3a2391e304ab77fa4baff90c14`；Linux amd64 SHA-256：`e7e794545fc0001be9e14fad90cc9f3c58c0b00273e733e316bbac3f103b0bf4`。
- 本地先从 `f368b5d` 导出应用并构建，再提交仅发布脚本变化的 `d5ed1a9`；`cmd`、`internal`、`go.mod`、`go.sum` 在两提交间完全一致。归档源码与发布脚本对应最终 `d5ed1a9`，没有把共享工作区的其他未提交修改打包。
- [候选](CANDIDATE_ACCEPTANCE.json)、[候选接口和资源](CANDIDATE_FREE_ACCEPTANCE.json)、[即时](ACCEPTANCE.json)、[延迟](DELAYED_ACCEPTANCE.json)、[最终](FINAL_ACCEPTANCE.json)、[清理](CLEANUP.json)、[来源](SOURCE.json)均已归档。
- `operations/` 为实际上传的工具，`final-check.py` 为最终执行的加强验收器；其 SHA-256 与 CLEANUP 回执一致，远端保存为 `FINAL_VERIFIER.py`。二者的静态归档版本不同已明确区分，不改写 SOURCE 清单。

## 精确验证命令与结果

本地功能验证见[实施记录](../../image-batch-login-development-20261130/implementation.md)，Go、race、Node 18 项、目标协议 pytest 5 项均通过。通过且输入未变的范围未重复；完整测试套件未运行。

本轮追加发布检查全部通过：

```sh
python3 -B scripts/auth_image_rollback_test.py
python3 -B scripts/auth-stage-release_test.py
python3 -B scripts/auth-deploy-release_test.py
python3 scripts/auth-free-release-check_test.py
git diff --cached --check
git diff --exit-code f368b5d d5ed1a9 -- cmd internal go.mod go.sum
```

回滚保护 4 项、Free 检查 2 项及候选/发布脚本断言全部通过。构建在 Mac 的导出源码目录执行（只编译服务和 smoke）：

```sh
GOPROXY=off CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -o ../package/openai-login-web ./cmd/server
GOPROXY=off CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -trimpath -c ./internal/login -o ../package/kkai-auth-login-smoke
```

上传后以下实际调用均返回 0；runner 已归档在本目录，可审查，不应重复执行一次性发布：

```sh
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < /var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-image-batch-_qj0o9si/stage-run.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < /var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-image-batch-_qj0o9si/deploy-run.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < /var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-image-batch-_qj0o9si/final-check.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < /var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-image-batch-_qj0o9si/cleanup.py
```

打包时一次资源清单调用路径错误，返回 FileNotFoundError；改为从导出源码的 `scripts/` 执行后通过，该失败发生在本地打包、上传之前，没有修改生产。

归档时普通 scp 无法读取 root:0600 的最终回执，随后通过 `ssh sys1 sudo tar` 只读提取上述明确列出的脱敏证据，全部 JSON 和最终验收器 SHA 已核对；未放宽线上文件权限。
