# 官方终态账号退出生图供应列表

北京时间 2026-12-02 08:29:43 最终验收通过。正式 release 为 `20261202T002430Z-image-terminal-filter`，应用源码 `ffe3318a7285881f96551b6c515777d147fea9ab` 已推送 `origin/main`，运行在 `tokk@sys1` 对应的 `ovh-sys1-prod`。

已确认官方删除或停用且生图移除完成的账号，从供应列表、搜索、排序分页和供应池来源计数排除。判定同时覆盖官方终态状态值及 official_unavailable 策略。历史累计出图保留贡献。人工移除、主档清理回执及仍在移除或需处理的记录继续按其业务状态展示。

线上逐一核对截图中的 12 个账号，全部退出列表和 ID 搜索。当前显示 64 个供应记录，汇总和分页一致，其中 ready 54 个。截图账号的 304 张历史出图仍可审计，累计历史 1934 张。上述数值为验收时快照。

发布从提交归档源码在 Mac 构建。候选隔离检查、服务身份浏览器有头/无头 smoke、7 项静态资源、回退兼容演练、即时与 60 秒延迟检查、最终有效路由、巡检独立盘点和回退材料核验均通过。最终服务 active/running，NRestarts=0，12 类服务日志错误聚合为 0。巡检仍有 6 个已有异常账号，发布前备份与发布后 error IDs 完全一致，详情见 INSPECTION_BASELINE.json；本轮未处置这些远端业务异常。

正式版本和前版 `20261201T025006Z-image-supply-refresh`、0600 数据库及密钥备份均已保留。临时候选与上传文件已清理。本轮没有执行真实账号 OAuth 或生图验收。完整测试套件未运行。回退演练使用直登只读屏障和关闭集成的隔离副本，生产库没有安装此屏障。

## 验证命令与结果

初始定向存储测试运行如下。新增测试先因常量大小写写错编译失败，修正后遇到测试样本重复自动建绑定，已将终态样本提前到服务配置前建立。第二次运行仅 TestImageSupplyOverviewAndQuotaOrder 失败，其余匹配用例通过。

```sh
GOPROXY=off go test ./internal/store -run '^(TestImageSupply|TestImageDirectOverviewAndReceiptHistory|TestRetireImageLoginAccount)' -count=1 -timeout=90s
```

修正后仅重跑失败用例，另一个直接调用包的接口测试通过，两个最终命令均返回 0。

```sh
GOPROXY=off go test ./internal/store -run '^TestImageSupplyOverviewAndQuotaOrder$' -count=1 -timeout=90s
GOPROXY=off go test ./cmd/server -run '^TestImageSupplyAccountsSortQuery$' -count=1 -timeout=90s
git diff --check
git diff --cached --check
```

本轮构建在 `/var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-terminal-filter-nhppb7yo/source` 执行，均返回 0。

```sh
GOPROXY=off CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -o ../package/openai-login-web ./cmd/server
GOPROXY=off CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -trimpath -c ./internal/login -o ../package/kkai-auth-login-smoke
python3 -B scripts/auth-free-release-check.py --print-asset-manifest
```

以下生产命令均返回 0。runner 已归档在本目录，不应重复执行一次性发布。

```sh
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < /var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-terminal-filter-nhppb7yo/stage-run.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < /var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-terminal-filter-nhppb7yo/deploy-run.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < /var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-terminal-filter-nhppb7yo/filter-check.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < /var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-terminal-filter-nhppb7yo/final-check.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 -o ServerAliveInterval=10 -o ServerAliveCountMax=3 sys1 'sudo -n python3 -B -u -' < /var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-terminal-filter-nhppb7yo/cleanup.py
ssh -T -o BatchMode=yes -o ConnectTimeout=8 sys1 'sudo -n python3 -B -u -' < /var/folders/tm/gclh_4_j3530jvnqmxrhjv7c0000gn/T/kkai-auth-terminal-filter-nhppb7yo/inspection-baseline.py
```

二进制 SHA-256 为 `43d87a11c772be822a62202307409ddb9ad65c41233ec5ae8708dd4ecbca063f`。来源、候选、即时、延迟、最终、过滤行为、历史巡检对照及清理回执均在本目录。实际最终验收器为 FINAL_VERIFIER.py，哈希已与清理回执核对。
