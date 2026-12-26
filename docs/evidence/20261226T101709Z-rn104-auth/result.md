# RN104 网关接纳 AUTH · 修复与验收

2026-12-26 10:23:46 UTC（北京时间 18:23:46）验收通过。SSH 使用 sys1 / ovh-sys1-prod / tokk。目标仍为 racknerd-104-ipv4，route 198 / proxy 88，公网 IP 104.223.77.152。

## 修复与发布范围

宿主机到内网网关的 hairpin SNAT 将 AUTH 来源变为 51.81.109.154，原 3proxy ACL 仅允许容器网段，故 CONNECT 被返回 403。只在 RN104 的私有监听上增加这个固定 /32 来源到公网 443 的允许规则；私网目标拒绝规则仍排在允许规则前，末尾 deny 保持。没有更换出口，没有调整全局 SNAT 或防火墙。

基础设施源码提交 `59a3582`，位于 `/Users/tokk/Documents/Codex/2026-08-09/li/work/kkai-infra-warmup` 的现有分支。修改仅两文件、9 行，源码已本地提交；本次未请求基础设施仓库的远端同步，未执行其代码托管网络操作。

隔离候选使用生产同一固定镜像摘要，变更端口后验证。生产单文件 Ansible 预演只显示新增注释和一条 allow。正式配置在同一网关锁内备份并原子替换，使用现有网关 controller reconcile；待连接无在途数据且空闲至少 5 秒后切换，4 条持久空闲连接由客户端重连。只有 RN104 网关容器更新，AUTH 未重启，RN67、sys1 及 VLESS 网关 ID 均未变化。

配置 SHA-256：`0b5827a35f99eb0343088b7edf27ef06ecf1636aef505e2c22cb2c9c0c4e3669`。正式配置和容器标签匹配，超过一分钟后的复核仍保持，周期协调没有覆盖修复。旧配置和完整证据归档于 sys1 `/var/backups/kkai-account-egress/20261226T101709Z-rn104-auth`，回退须显式操作，不自动回滚。

## 实际网络与登录结果

- AUTH 实际 `/api/proxy-check`：reachable=true、认证站 HTTP200。
- 以 `openai-login` 服务用户运行实际 Chrome，经相同代理访问 IP 观察服务，公网 IP 为 **104.223.77.152**。
- Sub2 两个运行网络命名空间使用该代理，实测公网 IP 同为 **104.223.77.152**，与 Sub2 出口目录一致。
- 观察到真实重登期间 Chrome 的代理参数指向 **172.30.1.1:32103**。
- 使用页面同一 `/api/history/login` HTTP/SSE 入口按顺序试跑截图中两个原绑定账号，手选 route 198、开启本批邮箱验证跳过，不改分组。

| AUTH | 原 Sub2 | 新尝试 | 结果 | 回读出口 | 原 ID / 分组 |
| --- | --- | --- | --- | --- | --- |
| 4184 | 18361 | 6360 | 实际重登后遇到邮箱验证，跳过 | 198 / 104.223.77.152，revision 9 | 保留 |
| 3653 | 17826 | 6361 | 实际重登后遇到邮箱验证，跳过 | 198 / 104.223.77.152，revision 9 | 保留 |

两次均为 single_attempt=1，跳过第一个后继续第二个。没有创建替代 Sub2 账号。登录与原账号绑定使用同一 RN104 出口；两个账号没有完成邮箱验证，因此未产生新授权凭据、仍不可调度，不能将本次网络和批次验收称为账号恢复成功。

服务 active/running、NRestarts=0；验收窗口 panic、存储锁、浏览器权限、egress_unavailable 与 egress_change_unconfirmed 计数为零。候选还验证 127.0.0.1、10.0.0.1、172.30.1.1 及目标端口 80 均保持 CONNECT403。

## 验证命令与边界

在基础设施工作区执行：

```sh
bash roles/account_egress_gateways/tests/test-render.sh
make check
ansible-playbook site.yml --check --diff -e apps_release_scope=both -e apps_release_scope_reason=repository-check-only -e apps_reconcile_full=true -e ansible_host=sys1
ansible ovh-sys1-prod -b -m ansible.builtin.template -a 'src=roles/account_egress_gateways/templates/3proxy.cfg.j2 dest=/etc/kkai-account-egress-gateways/rn104.cfg owner=root group=root mode=0444' -e @/tmp/20261226T101709Z-rn104-auth/rn104-vars.json --check --diff
git diff --cached --check
```

定向渲染、生产单文件预演、差异检查通过。`make check` 内语法和全部 policy 检查通过；随后全站预演使用旧 WireGuard 地址，停止该连接并在 sys1 重做最近范围。全站预演被既有 `storage_vg_free.stdout | trim | float > 98` 断言拦住，故**全站 check 未通过**。未调整 LVM，也没有应用全站或完整网关 playbook；仅发布已通过候选验收及单文件预演的 RN104 配置。AUTH 代码未变化，未重复运行 AUTH 全量测试。

sys1 执行以下有界操作脚本（均通过；脚本与脱敏回执随证据归档）：

```sh
sudo -n python3 -B /tmp/20261226T101709Z-rn104-auth/check-candidate.py
sudo -n python3 -B /tmp/20261226T101709Z-rn104-auth/apply-gateway.py
sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T101709Z-rn104-auth/verify-network.py
sudo -n env OPENAI_LOGIN_ADMIN_CONFIG=/var/lib/openai-login/data/admin.json python3 -B /tmp/20261226T101709Z-rn104-auth/check-batch.py
sudo -n /usr/local/sbin/kkai-account-egress-gateways status
```

管理密钥、代理密码、账号令牌仅在服务器进程内读取或传递，不进入命令参数、输出或回执。浏览器结果只保留 IP；登录 SSE 只保存固定状态与错误码，不保存凭据正文。

[最终回执](FINAL.json) · [网络一致性](NETWORK.json) · [真实批次结果](BATCH.json) · [候选保护验证](CANDIDATE.json) · [网关变更](APPLY.json)
