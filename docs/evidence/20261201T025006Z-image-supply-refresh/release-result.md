# 生图供应统计说明与刷新反馈发布记录

北京时间 2026-12-01 10:54:20 最终验收通过。正式 release 为 `20261201T025006Z-image-supply-refresh`，应用源码 `8b3dcfeeb7bb241b4d3dc51192630c212c5466bb` 已推送 `origin/main`，运行在 `tokk@sys1` 对应的 `ovh-sys1-prod`。

页面将生图池来源统计与普通 Free 候选接入统计分行显示。刷新期间立即显示进度并暂时禁用按钮，完成后显示精确到秒的更新时间，设置或清单读取失败时显示具体失败项。

发布从提交归档源码在 Mac 构建，代码差异为三个 UI 文件。候选隔离检查、服务身份浏览器有头/无头 smoke、7 项静态资源、回退兼容演练、即时与 60 秒延迟检查、最终有效路由、巡检独立盘点和回退材料核验均通过。最终服务 active/running，NRestarts=0，12 类日志错误聚合为 0。正式版本和前版 `20261130T143549Z-image-batch-login`、0600 数据库及密钥备份均已保留，临时候选与上传文件已清理。

本轮没有执行真实账号 OAuth 或生图验收。完整测试套件未运行。回退演练使用直登只读屏障和关闭集成的隔离副本，记录的是该演练覆盖范围。生产库没有安装此屏障。

工作区原有四份文档改动及未跟踪历史证据已保存在 Git stash `a55e67c9bf496fbd0c9abb62fa13c3d7ab13e801`，说明为 `preserve pre-existing docs and evidence before image supply refresh release`。本轮源码和发布证据另行提交。

## 验证命令与结果

以下定向检查在修复时通过，输入未变，因此发布时沿用结果。

```sh
node cmd/server/free-image-supply.test.cjs
git diff --check -- cmd/server/index.html cmd/server/free-image-supply.js cmd/server/free-image-supply.test.cjs
```

提交前 `git diff --cached --check` 通过。本轮构建在 `/var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-refresh-x6vwz2cu/source` 执行，均返回 0。

```sh
GOPROXY=off CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -o ../package/openai-login-web ./cmd/server
GOPROXY=off CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -trimpath -c ./internal/login -o ../package/kkai-auth-login-smoke
python3 -B scripts/auth-free-release-check.py --print-asset-manifest
```

以下四项生产命令均返回 0。runner 已归档在本目录，可审查，不应重复执行一次性发布。

```sh
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < /var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-refresh-x6vwz2cu/stage-run.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < /var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-refresh-x6vwz2cu/deploy-run.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < /var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-refresh-x6vwz2cu/final-check.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < /var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-refresh-x6vwz2cu/cleanup.py
```

二进制 SHA-256 为 `7195085482d36de8eae23c6d79f0ba19c3ab56d68c41e93a6e4cb5888075cad8`。来源、候选、即时、延迟、最终及清理回执均在本目录，实际最终验收器为 `FINAL_VERIFIER.py`，哈希已与清理回执核对。
