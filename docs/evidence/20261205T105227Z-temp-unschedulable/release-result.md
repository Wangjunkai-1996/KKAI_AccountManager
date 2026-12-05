# AUTH 临时不可调度自动清理：生产发布记录

北京时间 2026-12-05 18:57:24 完成最终发布验收。应用提交 `e9f2d271dba3b616b7fdbd050d3f0b73b2b8216f` 已推送 `origin/main`，sys1（ovh-sys1-prod）的 AUTH 已切换为 `20261205T105227Z-temp-unschedulable`。仅更新 AUTH，无 Sub2 代码变更、依赖变更或数据库迁移。

## 修复与来源

探测成功后调用 Sub2 现有临时不可调度 DELETE 并新鲜读回，覆盖复活收尾、30 秒/30 分钟复检及常规巡检；允许连带清除模型级限流。人工暂停、身份/绑定/凭据版本、模型映射及 scope 保护保留，失败不重复登录或 apply。实施、独立审查发现及完整定向测试命令见[实施记录](../../auth-temp-unschedulable-recovery-implementation-20261205.md)。

精确应用提交通过 `git archive` 导出后构建，构建时工作区无其他代码改动。二进制 SHA-256：`67b10ca5e883380062a74556cd96b0f6da2bbec58243bad8151ad32186307af3`；完整来源指纹：`aa8f3322a4922c59e618bf2ff25cbf5d80bbbffa0feb05c3cd044f53bf0be202`。全部资源、源码归档与发布操作脚本哈希见 [SOURCE.json](SOURCE.json)。后续证据文档提交不改变线上二进制来源。

## 发布验收

- 隔离候选使用数据库/key 副本，关闭自动恢复且不配置 Sub2；新旧版服务身份浏览器 runtime、兼容演练、管理员边界与 7 项页面资源哈希全部通过。旧 workspace receipt 确认为 `already_applied`，未执行新迁移。
- 切换前及停服后持久任务在途均为 0，未知导入/未决交付写均为 0；SQLite 一致性备份及 key 备份权限 0600、完整性/哈希通过。
- 即时和 60 秒延迟验收通过。服务 `active/running`，`NRestarts=0`；loopback、Unix socket、ready 和公网会话认证边界通过；有效 Nginx 路由为 `http://unix:/run/tls/auth/login.sock:`。
- 延迟及最终盘点独立核对 21 个 OpenAI OAuth 账号的 ID/error-ID 摘要，巡检有效扫描继续推进。当前 2 个业务异常与发布前备份是同一批，摘要 `917eb230e0a30cfb339cc24095cd9427a9f4ba16051ad5ede1762d7e79675080`；不是本次发布新增系统错误。
- 从本次切换开始到最终检查，12 类服务/登录/OAuth/生图配置与存储错误计数均为 0，未套用任何旧发布业务错误豁免。见 [日志窗口](JOURNAL_ERROR_WINDOW.json)。
- 正式版、前版和 DB/key 备份保留；已清理本次上传包及候选副本。回退不自动执行，受保护降级要求与新内存队列边界见[回退说明](rollback.md)。

证据：[候选](CANDIDATE_ACCEPTANCE.json)、[资源与只读功能](CANDIDATE_FREE_ACCEPTANCE.json)、[即时](ACCEPTANCE.json)、[延迟](DELAYED_ACCEPTANCE.json)、[最终](FINAL_ACCEPTANCE.json)、[自然样本和历史异常](NATURAL_TEMP_CLEANUP.json)、[清理](CLEANUP.json)。

## 精确命令与结果

前一实施阶段的定向 Go/race 测试已通过；代码未再修改，因此本发布阶段没有重复执行已通过的测试。完整套件未运行。

在精确提交归档目录 `/var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-temp-vqltk92s/source` 执行以下构建与资源检查，全部 exit 0。第二条只编译匹配源码的浏览器 smoke，真实浏览器 smoke 由 stage/deploy 以服务身份执行：

```sh
GOPROXY=off CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -o ../package/openai-login-web ./cmd/server
GOPROXY=off CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -trimpath -c ./internal/login -o ../package/kkai-auth-login-smoke
python3 -B scripts/auth-free-release-check.py --print-asset-manifest
```

以下发布脚本先完成语法 `compile()` 检查，再顺序执行，全部 exit 0。脚本具体内容归档在本目录；stage/deploy/cleanup 含本次唯一 release 和哈希，属于审计记录，不是可重复运行的通用命令。

```sh
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < /var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-temp-vqltk92s/stage-run.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < /var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-temp-vqltk92s/deploy-run.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n env AUTH_RELEASE_ID=20261205T105227Z-temp-unschedulable AUTH_BASELINE_RELEASE=20261204T172816Z-quota-consistency python3 -B -u /opt/openai-login/releases/20261205T105227Z-temp-unschedulable/operations/final-check.py'
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < /var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-temp-vqltk92s/cleanup.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u - --write-evidence' < /tmp/auth-temp-natural-check.py
```

源码同步命令 `git push origin main` 成功，应用提交为 `e9f2d27`；无 force push。提交前 `git diff --cached --check` 通过。本文与脱敏证据后续单独提交、推送。

## 验证边界

自然样本观测窗口 `2026-12-05T10:56:00Z` 至 `2026-12-05T10:58:40Z` 未出现 `sub2_temp_cleanup` 终态事件；不能把发布门禁通过说成已观察到真实账号自动清理成功。本轮未主动制造 401、重登账号、触发收费探测或 DELETE 来验收；自动后台继续按当前已开启设置运行。新功能业务语义由受控 HTTP/SQLite 测试与竞态回归覆盖，后续自然事件仍是生产业务实证缺口。

未重新做真实 OAuth 或真实出图。既有巡检业务异常 2 个仍按现有策略处理。Sub2 DELETE 无 CAS 的并发窗口、模型清理部分失败及内存退避不跨重启的限制，见实施记录。现有在途 SQL 不包含新增内存清理队列；不得据此宣称新版回退时所有清理请求已空闲。
