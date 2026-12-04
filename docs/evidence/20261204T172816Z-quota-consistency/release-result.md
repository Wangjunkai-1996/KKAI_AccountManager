# 生图额度与回执一致性发布

AUTH 应用源码 `72609c8d79e6633b48cb889a31a5f625b1347889` 已提交并推送 `origin/main`。在 Mac 从该提交归档构建，正式 release 为 `20261204T172816Z-quota-consistency`，2026-12-05 01:38:05（北京时间）通过 AUTH 最终复核。目标为 `sys1`，实际主机 `ovh-sys1-prod`，服务用户 `openai-login`。

额度未知或过期时保留未知，避免被旧用量快照回填；不同凭据／管理版本不沿用旧额度；已验收直登的额度待核验回执保留正确身份与恢复状态。页面按真实阻塞原因展示额度信息，刷新提供进行中、成功和失败反馈并有请求超时。

候选隔离、候选／回退服务用户浏览器有头与无头 smoke、7 项静态资源、管理员边界、数据库完整性及受保护旧版回退／再次升级演练均通过。正式即时检查、60 秒后独立巡检及最终只读复核通过。最终 active/running、NRestarts=0；回环与 socket health/ready、有效 Nginx 路由、公网认证边界、实际二进制、DB/key 0600 备份全部验证。

## 发布期间业务失败的处理

原始部署脚本在延迟门禁遇到 `login_failed=1` 后返回失败，未自动回滚、未重复部署。原始日志保存在 `initial-deploy.txt`。继续读取后台日志后，固定窗口 `2026-12-04T17:31:19Z` 至 `17:36:45Z` 共 9 条失败，均为 `stage=mfa`、`code=account_deactivated`、持久事件 HTTP403。

只读复核逐条证明：账号在发布前已存在；旧图服回执出现 `token_revoked`；只创建一次自动重新授权；官方停用结果写入终态；AUTH 与图服均已移除；没有残留不明写入。发布前 30 分钟已有 8 条相同官方停用事件。复核保留全部失败计数，只对这些一一对应且已收敛的业务终态作分类接受。其余系统错误、浏览器权限、数据库、存储和配置错误均为 0。`BUSINESS_ERROR_REVIEW.json`、`resume-delayed.py` 和 `FINAL_VERIFIER.py` 可复现这一判定，不应把本轮描述成“所有错误均为 0”。

原有 Sub2 巡检异常仍是同一批 6 个，发布前备份与发布后 ID 集合完全一致，见 `INSPECTION_BASELINE.json`。本轮没有处置这些既有异常。

## 同步与回退边界

AUTH 首次最终验收时完整生图同步已推进到 `2026-12-04T17:37:50.265416Z`，自动供应启用、暂停原因为空，在途及未决写入均为 0。图服升级后以 `2026-12-04T17:40:03Z` 为边界完成第二次检查：完整同步 `2026-12-04T17:41:05.328738+00:00` 已推进；全部 75 条可见供应记录和 159 条持久回执核对通过；未知／过期回填旧余额数为 0。新字段出现情况与阻塞原因分类见 `POST_IMAGE_ACCEPTANCE.json`。图服切换期间曾因发布 runner 将正常 SIGTERM 的退出码 143 误判为失败而产生约 63 秒停机，核实正常退出后由主任务恢复同备份发布；本项为图服发布操作问题。

前版 `20261202T002430Z-image-terminal-filter` 及一致性 DB/key 备份保留。旧 AUTH 的兼容演练仅保证停用生图集成、直登写入只读保护下的降级回退；新图服开始发送新额度回执后，不应直接让旧 AUTH 按原配置继续对账。若只回退图服，应保留本次 AUTH。按用户要求禁止自动回滚。

本次未触发新的真实 OAuth 或新增账号直登验收；浏览器 smoke 与受控测试不等同于真实登录成功。跨仓真实生图由本次主任务完成，并在图服发布证据中记录。全量测试套件跳过。

## 验证命令与结果

本会话对应用完成以下定向验证，结果均通过；末次刷新超时修改后仅重跑直接相关的 JavaScript 文件。未再次运行已通过且输入不变的测试。

```sh
go test ./internal/store ./cmd/server -run '^Test(ImageSupply|ImageOperationHistory|ImageBatchLogin|ImageDirect)' -count=1
node --test cmd/server/free-image-supply.test.cjs cmd/server/image-supply-quota.test.cjs cmd/server/image-batch-login.test.cjs
node --test cmd/server/free-image-supply.test.cjs
python3 -B scripts/auth-free-release-check_test.py
git diff --check
git diff --cached --check
```

从精确提交归档源码构建，以下命令退出 0：

```sh
GOPROXY=off CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -o ../package/openai-login-web ./cmd/server
GOPROXY=off CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -trimpath -c ./internal/login -o ../package/kkai-auth-login-smoke
python3 -B scripts/auth-free-release-check.py --print-asset-manifest
```

发布 runner 位于本目录，按下列形式执行。`stage-run.py`、`resume-delayed.py`、`final-reviewed-check.py`、`inspection-baseline.py`、`post-image-check.py`、`cleanup.py` 退出 0；首次 `deploy-run.py` 因上述官方停用事件返回 1，原记录保留。它已完成正式切换，不能再次执行。

```sh
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < stage-run.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < deploy-run.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < resume-delayed.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < final-reviewed-check.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 sys1 'sudo -n python3 -B -u -' < inspection-baseline.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 sys1 'sudo -n python3 -B -u -' < cleanup.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 sys1 'sudo -n python3 -B -u - 2026-12-04T17:40:03Z' < post-image-check.py
```

二进制 SHA-256：`7b8861145dbeddd82897f323c8afaba72c10983183374e7ba149bfaaf5db2a83`。临时候选和上传材料已清理；正式、回退、备份与证据保留。`SOURCE.json` 绑定源码、二进制、浏览器 smoke、静态资源和操作脚本哈希。

图服升级后再次执行 `final-reviewed-check.py` 通过，最终检查时间 `2026-12-04T17:41:48.059611+00:00`；系统错误仍为 0、无在途或未决写入、NRestarts=0，回退证据仍完整。

## 真实生图后的对账验收

主任务的单张真实请求在 63.303 秒内返回 HTTP200 和可完整解码的 1024 PNG，按唯一请求关联到一次初始尝试、无租约冲突、无重试、一个 worker 成功并释放。同期存在另一真实用户请求，因此全池增加量不用于独占归因；请求级证据由图服发布记录保留。

AUTH 在 `2026-12-04T17:44:47.452245Z` 完成受控图后的只读复核：完整同步 `17:44:20.248462Z` 晚于真实图完成边界 `17:42:36Z`，累计出图为 `4961`，与图服已对账总数一致。75 条页面记录、159 条持久回执、新字段和7项静态资源通过；此前1条额度过期已后台复核消除，未知／过期复用旧余额为0。独立证据见 `POST_IMAGE_SMOKE_ACCEPTANCE.json`。

```sh
ssh -T -o BatchMode=yes -o ConnectTimeout=8 sys1 'sudo -n python3 -B -u - 2026-12-04T17:42:36Z' < post-smoke-check.py
```

上述命令退出0，未额外发起生图或登录，未追加全量测试。
