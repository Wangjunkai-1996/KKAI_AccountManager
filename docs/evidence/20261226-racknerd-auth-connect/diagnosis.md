# AUTH 批量重登选择 RackNerd 出口的 CONNECT 403

2026-12-26 10:11–10:13 UTC（北京时间 18:11–18:13）只读排查。用户确认本批选择 racknerd-104-ipv4。

## 已确认结果

- AUTH 当前 release 为 20261226T090708Z-bound-direct，active、NRestarts=0。
- 截图中七个已绑定 AUTH ID：4184、3653、3945、4214、3668、3670、3675。原 Sub2 ID 分别为 18361、17826、18120、18386、17841、17843、17848；读取时仍绑定 route 243、egress_revision=8，未改为所选 route 198。
- AUTH 4549 没有 sub2_imports 绑定记录，无法按原账号恢复；没有自动创建替代账号。
- 七个账号最近持久化的登录尝试为 09:25:17–09:26:46 UTC，结果为 email_verification_required。截图这次的出口校验位于 BeginAttempt 前，失败时不生成登录 attempt；不能将历史邮箱验证记录作为本次停止原因。
- route 198 对应 proxy 88，网关 172.30.1.1:32103；TCP 连接成功，HTTPS CONNECT 返回 403，目标 HTTP 状态为 000。
- 相同网关、相同认证站，从 AUTH 宿主机请求：curl exit=56、CONNECT=403。分别从当前运行的 kkai-sub2api-green、kkai-sub2api-blue 网络命名空间请求：curl exit=0、CONNECT=200、目标 HTTP=200。
- 只捕获本次无账号探测的 TCP SYN 头：宿主机到网关实际源 IP 是 51.81.109.154；容器探测源 IP 为 172.30.1.7。宿主机 socket 原始源 IP 为 172.30.1.1，传输途中被源地址转换。
- 两个网关实际加载的配置与磁盘哈希一致。ACL 只允许 172.30.1.0/24 到公网 443 的 HTTP_CONNECT，随后 deny；实际 AUTH 源地址不匹配，因此被拒绝。是否携带保存的代理认证信息均返回 403。
- AUTH /api/proxy-check 实测：default（route 243 / 45.38.132.166）与 default2（route 244 / 45.38.132.205）均 reachable=true、HTTP200；racknerd-104 与 racknerd-67 均 reachable=false。

## 复现命令

以下命令在 sys1 运行；容器 PID 每次重新发现，不复用历史值。

```sh
curl --proxy http://172.30.1.1:32103 --noproxy '' --silent --max-time 10 --output /dev/null --write-out '%{http_code} %{http_connect} %{time_total}' https://auth.openai.com/log-in
sudo nsenter -t <当前_Sub2_容器_PID> -n -- curl --proxy http://172.30.1.1:32103 --noproxy '' --silent --max-time 10 --output /dev/null --write-out '%{http_code} %{http_connect} %{time_total}' https://auth.openai.com/log-in
sudo timeout 8 tcpdump -ni any -c 2 'tcp dst port 32103 and tcp[tcpflags] & tcp-syn != 0'
```

代理详情和管理配置仅在服务器进程内读取，未输出或保存密码、Cookie、令牌。CONNECT 200 / 目标 HTTP200 只证明连通，不证明真实 OAuth 成功。

## 变更边界

本次未修改代码、网关白名单、SNAT、防火墙或任何账号绑定；未重启服务、执行真实 OAuth 或写回 Sub2。问题位于宿主机来源转换与网关准入范围不一致，修复需要同时保留私网目标阻断和 443 限制，并核验 RackNerd 出口 IP。全量测试未运行；本次为只读生产诊断。
