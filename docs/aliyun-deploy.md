# Fresh Push 阿里云部署与验收手册

请将本文件完整交给阿里云服务器上的部署 AI。目标是在现有 Linux 主机上运行一份 Fresh Push，域名为 `push.tcued.com`，仅让家庭 NAS 通过 HTTPS 调用推送接口。此次交付到**云端关闭接入、验证可用**为止。开通邀请和家庭切换分开进行。

| 入口 | 路由 | 访问范围 |
| --- | --- | --- |
| `https://push.tcued.com/api/v1/` | 宿主 Nginx → `127.0.0.1:8092` → 容器 `8080` | 仅推送 API |
| `http://127.0.0.1:8092/healthz` | 容器 `8080` | 宿主本机健康检查 |
| `http://127.0.0.1:8093/` | 容器 `8081` | 维护者经 SSH 本地转发访问 |
| `/opt/fresh-push/data/freshpush.db` | 容器 `/data/freshpush.db` | 单实例本地 SQLite |

## 1. 先检查，再变更

- 不登录、修改或升级任何家庭 NAS。保留现有华为直连、微信、`www.tcued.com` 和 `fresh.tcued.com` 的配置。无需家庭新增入站端口。
- 不在聊天、命令参数、日志、截图或代码库中显示密钥、令牌、邀请码、通知正文。不要使用 `set -x`，不要输出完整 Nginx 配置或 Docker 环境。遇到缺少授权、文件、证书或权限时，仅报告缺项，继续可独立完成的本机检查。
- 禁止覆盖现有目录、端口、站点、证书、DNS 或数据库。以下命令面向首次安装，已存在的部署按第 8 节处理。使用有权限的 Bash 会话，逐段检查，任何关键校验失败都不要进入下一阶段。

```bash
set -euo pipefail
umask 077
FP=/opt/fresh-push
uname -m
df -h /opt
free -h
date -u
docker version --format '{{.Server.Version}}'
docker compose version
docker compose up --help | grep -- --wait
nginx -v
nginx -t
ss -ltn | grep -E ':(443|8092|8093)[[:space:]]' || true
getent ahostsv4 push.tcued.com || true
```

1. 确认是**中国内地**主机，时间同步，磁盘和内存足以容纳构建、SQLite 及备份。核对域名备案和接入情况。若地区与当前用户授权说明不符，先处理说明及授权，保留关闭状态。
2. 确认 Nginx 在宿主网络运行且现有配置测试通过，`8092`、`8093` 未被占用。若 Nginx 在其他容器内，容器的 `127.0.0.1` 指向自身，需另行规划私有网络，不得通过将后台暴露到公网解决。公网仅需现有 HTTPS 443。阿里云安全组和防火墙均不要放行 8080、8081、8092、8093。SSH 沿用已有受限通道。
3. 使用受支持的 Docker Engine 和 Compose 插件，优先 Engine 28 及以上。旧版回环端口可能被同二层网络访问。未安装时按 [Docker 官方 Linux 安装指南](https://docs.docker.com/engine/install/) 选择本机发行版，安装前核对原有服务影响。不要强制升级、重启共用 Docker 或清理现有镜像。
4. 确认宿主可以通过 DNS 和出站 HTTPS 访问 `push-api.cloud.huawei.com`。构建还需镜像仓库、Go 模块源及校验服务。云端无需回连家庭 NAS。参考 [Docker 端口发布说明](https://docs.docker.com/engine/network/port-publishing/) 和 [阿里云 Nginx 证书指引](https://help.aliyun.com/zh/ssl-certificate/install-ssl-certificates-on-nginx-servers-or-tengine-servers)。

## 2. 取得经维护者确认的源码

项目为 `https://github.com/freshshelf/freshpush.git`，无需拉取家庭端仓库。源码与运行数据分开。以下的 `FP` 和 `fresh_compose` 在新会话中也需重新定义。

```bash
FP=/opt/fresh-push
fresh_compose() {
  env -u FRESH_HOME -u FRESH_TAG -u FRESH_APPROVED \
      -u FRESH_VERIFY_CATEGORY -u FRESH_REMINDER_CATEGORY \
      docker compose -p freshpush --env-file "$FP/.env" -f "$FP/src/compose.yaml" "$@"
}
```

首次安装先确认该路径尚未使用。

```bash
test ! -e "$FP"
install -d -m 0700 "$FP" "$FP/backup"
```

以下 A、B 选择一项。不要用未经核对的最新提交替代指定版本。

**A. GitHub 存在交付提交且可访问**

私有库用已配置的只读部署凭据，远程地址中不放令牌。将占位符替换为维护者交付的完整提交。

```bash
REV='替换为已核对的40位Git提交'
[[ "$REV" =~ ^[0-9a-f]{40}$ ]]
git clone --no-checkout https://github.com/freshshelf/freshpush.git "$FP/src"
git -C "$FP/src" checkout --detach "$REV"
test "$(git -C "$FP/src" rev-parse HEAD)" = "$REV"
TAG="$REV"
```

**B. 远端为空、提交尚未推送、仓库私有且无读取权限，或服务器无法连接 GitHub**

使用维护者通过受控通道交付的 `.tar.gz` 源码包及独立提供的 SHA-256。可在有源码的机器上用 `git archive --format=tar.gz -o freshpush-src.tar.gz HEAD` 导出已提交版本。若 A 已留下未完成的本次克隆，先核实并移走该目录，再进行 B。不要将密钥或任何现存的运行目录打包。

```bash
ARCHIVE=/root/freshpush-src.tar.gz
SHA='替换为该交付包的64位小写SHA256'
[[ "$SHA" =~ ^[0-9a-f]{64}$ ]]
printf '%s  %s\n' "$SHA" "$ARCHIVE" | sha256sum -c -
test ! -e "$FP/src"
mkdir -m 0700 "$FP/src"
STRIP=0
# 若 tar -tzf 清单中所有文件均在同一顶层子目录内，改为 STRIP=1。
tar -tzf "$ARCHIVE" | sed -n '1,20p'
```

确认压缩包内无异常路径、链接、运行数据或秘密，按清单调整 `STRIP` 再执行。

```bash
tar --no-same-owner --no-same-permissions -xzf "$ARCHIVE" \
    --strip-components="$STRIP" -C "$FP/src"
TAG="$SHA"
```

核对交付目录，其中 `.dockerignore` 是构建白名单。

```bash
cd "$FP/src"
for f in go.mod go.sum main.go Dockerfile .dockerignore compose.yaml deploy/nginx.conf; do
  test -s "$f"
done
```

## 3. 构建并准备持久化目录

服务使用 Go、SQLite 和内嵌管理页。Dockerfile 会下载并验证模块、执行单测、构建静态二进制并复制 CA 根证书。容器按 `10001:10001` 运行，镜像根目录只读。以下权限以常规 rootful Docker、无 UID 映射为前提。若使用 rootless、userns-remap 或 SELinux，请核实实际映射和专用挂载标签，勿关闭访问控制或放宽到全员可读写。

```bash
install -d -o 10001 -g 10001 -m 0700 "$FP/data"
install -d -o root  -g 10001 -m 0750 "$FP/secrets"
test ! -e "$FP/.env"
cat > "$FP/.env" <<EOF
FRESH_HOME=$FP
FRESH_TAG=$TAG
FRESH_APPROVED=false
FRESH_VERIFY_CATEGORY=MARKETING
FRESH_REMINDER_CATEGORY=MARKETING
EOF
chmod 0600 "$FP/.env"
fresh_compose config --quiet
fresh_compose build freshpush
docker image inspect "freshpush:$TAG" --format '{{.Id}} {{.Architecture}} {{.Config.User}}'
```

镜像构建网络受限时，在同架构可信构建机用完全相同的源码执行 `docker build -t "freshpush:$TAG" .` 和 `docker save -o freshpush-image.tar "freshpush:$TAG"`。通过受控通道传输、核对 SHA-256，云端用 `docker load -i freshpush-image.tar` 替代构建，再检查镜像标识、架构和运行用户。保留源码中的 Compose 和 Nginx 模板，不使用来历不明的镜像。

## 4. 安装三份密钥

只有首次安装才创建随机值。已有数据或备份时，必须恢复与数据库配套的 `encryption.key`。它用于设备令牌加密和凭证摘要，丢失后无法解密或验证旧数据。单独加密备份，和数据库分开保管。不要在每次发布时重新生成。

```bash
test ! -e "$FP/data/freshpush.db"
for file in encryption.key admin.token; do
  dest="$FP/secrets/$file"
  test ! -e "$dest"
  ( set -o noclobber; openssl rand -hex 32 > "$dest" )
  chown root:10001 "$dest"
  chmod 0440 "$dest"
done
```

将 **签发鸿蒙应用 Push Token 的同一华为项目** 的服务账号 JSON 经安全通道放入受限暂存位置。文件应包含 `project_id`、`key_id`、`sub_account` 和 `private_key`，私钥为 PKCS#8 RSA，至少 2048 位。使用普通文件，勿用符号链接。缺少真实服务账号时停在镜像构建阶段，不得用模拟密钥冒充可用服务。参考[华为服务账号鉴权](https://developer.huawei.com/consumer/cn/doc/harmonyos-Guides/push-jwt-token/)。

```bash
HUAWEI_FILE=/root/huawei_push.json
test -f "$HUAWEI_FILE"
test ! -L "$HUAWEI_FILE"
test ! -e "$FP/secrets/huawei_push.json"
install -o root -g 10001 -m 0440 "$HUAWEI_FILE" "$FP/secrets/huawei_push.json"
stat -c '%a %u:%g %n' "$FP/data" "$FP/secrets" "$FP/secrets/"*
```

`secrets` 整个目录会只读挂入容器，目录内仅放上述三份文件。按维护者的密钥保管流程处理暂存副本。管理口令由维护者自己在受控终端取得并安全保管，部署 AI 不打印口令。

## 5. 先验证本机服务

```bash
fresh_compose up -d --no-build --wait --wait-timeout 120
fresh_compose ps
fresh_compose exec -T freshpush /freshpush healthcheck
curl --noproxy '*' -fsS --max-time 5 http://127.0.0.1:8092/healthz
fresh_compose port freshpush 8080
fresh_compose port freshpush 8081
```

预期健康状态 `ok=true`、`approved=false`，两个映射分别是 `127.0.0.1:8092` 和 `127.0.0.1:8093`。任何端口发布到所有网卡均应立即停止此项目并检查。健康检查不发送通知，也未验证华为鉴权、推送权益或真机送达。

```bash
fresh_expect() {
  local code want=$1
  shift
  code=$(curl --noproxy '*' -sS --max-time 8 -o /dev/null -w '%{http_code}' "$@")
  printf '预期 %s，实际 %s\n' "$want" "$code"
  test "$code" = "$want"
}
fresh_expect 401 http://127.0.0.1:8092/api/v1/status
fresh_expect 200 http://127.0.0.1:8093/
fresh_expect 401 http://127.0.0.1:8093/admin/overview
```

如启动失败，检查文件权限、类别、密钥是否匹配、磁盘空间和 `fresh_compose logs --tail 40 freshpush`。仅汇报脱敏后的错误类别，不上传日志全文。

## 6. 安装独立的 HTTPS 站点

1. 核实 Nginx 的 `http {}` 包含 `/etc/nginx/conf.d/*.conf`，现有监听器、证书管理方式和站点没有冲突。模板含 `limit_req_zone` 和 `server`，不能放进已有 `server {}`。确认 `/var/log/nginx` 存在。若路径不同，仅修改新站点副本中对应路径。
2. 按实际 DNS 管理权限为 `push.tcued.com` 申请有效证书。优先 DNS 验证或复用已覆盖该域名的证书，完整证书链和匹配私钥的默认路径见下方。私钥仅由 Nginx 管理，禁止复制到容器。配置续签后的 `nginx -t` 及平滑加载。证书仅覆盖 `fresh.tcued.com` 时，不适用于本服务。
3. 默认拓扑为客户端直达 Nginx，按真实来源限流。模板覆盖 `X-Real-IP`，仅转发必要请求头。若有上游负载均衡或 CDN，须验证可信代理来源及真实地址处理。不要让客户端任意指定真实 IP。禁用记录请求体、认证头和 Cookie 的调试、镜像和跟踪功能。服务凭证只通过请求头或 HTTPS 请求体传递。

```bash
SITE=/etc/nginx/conf.d/freshpush.conf
CERT=/etc/nginx/cert/push.tcued.com.pem
KEY=/etc/nginx/cert/push.tcued.com.key
test ! -e "$SITE"
test ! -L "$SITE"
test -s "$KEY"
openssl x509 -in "$CERT" -noout -checkend 86400
openssl x509 -in "$CERT" -noout -checkhost push.tcued.com
install -m 0644 "$FP/src/deploy/nginx.conf" "$SITE"
if nginx -t; then
  nginx -s reload
else
  mv "$SITE" "$FP/backup/nginx-rejected-$(date -u +%Y%m%dT%H%M%SZ).conf"
  exit 1
fi
```

先对本机 443 验证证书链、主机名和路由。如果实际只监听某个本机 IP，替换 `127.0.0.1` 为该地址。禁止添加 `-k` 关闭证书校验。

```bash
fresh_routes() {
  local base=https://push.tcued.com
  fresh_expect 401 "$@" "$base/api/v1/status"
  fresh_expect 404 "$@" "$base/"
  fresh_expect 404 "$@" "$base/healthz"
  fresh_expect 404 "$@" "$base/admin/overview"
}
fresh_routes --resolve push.tcued.com:443:127.0.0.1
```

本机通过后，在已授权的 [阿里云 DNS](https://help.aliyun.com/zh/dns/pubz-add-parsing-record/) 为 `tcued.com` 新增 `push` 的 A 记录，值为本机实际公网 IPv4 地址。若已有该记录，核对归属和目标，冲突时不要覆盖。没有可用 IPv6 入口时不新增 AAAA。等待 DNS 生效，再执行 `fresh_routes`。从外部网络复测相同 URL，验证未影响原站点，外部测试无法执行时如实列为待验证。公网首页返回 404 是预期行为。若出现 502，请检查容器、本机端口及 Nginx 的上游访问权限。

## 7. 交付维护者，等待人工开通

**默认到此停止。** 报告源码提交或包摘要、镜像 ID、架构、容器健康状态、`approved` 值、证书到期日、端口绑定、各 URL 实测状态码、原站点检查结果、未完成项及回退位置。禁止自动邀请、绑定任何真实手机或触发推送。不得询问或输出华为私钥、管理口令或设备 Token。

维护者在本人电脑使用已授权的 SSH 账号建立隧道，在浏览器打开 `http://127.0.0.1:18093/`，手动输入 `admin.token` 中的管理口令。使用结束后关闭隧道和后台页面。管理 API 使用 Bearer 鉴权，不能添加公网管理路由。

```bash
ssh -o ExitOnForwardFailure=yes -N -L 127.0.0.1:18093:127.0.0.1:8093 用户名@服务器地址
```

### 维护者明确授权试点后

- 核实应用、服务账号和手机 Token 属于同一项目。对照[华为推送权益](https://developer.huawei.com/consumer/cn/doc/harmonyOS-guides/push-apply-right/)分别确认「设备确认码」和「到期提醒」两类通知的发送资格、分类及可用额度。确认码使用正式通知。测试通知单独标记为测试，不能证明正式消息可用。
- 确认隐私告知覆盖实际运营者、部署地区、华为和中继的处理目的、数量摘要、令牌、留存和撤销流程。条件未满足继续保留 `FRESH_APPROVED=false`。该开关代表运营者完成审核，程序不会替代平台做权益检查。
- 运维人员只在服务器的 `$FP/.env` 中按实际获准结果分别设置 `FRESH_VERIFY_CATEGORY`、`FRESH_REMINDER_CATEGORY`。当前代码允许 `MARKETING`、`ACCOUNT`、`WORK`、`SUBSCRIPTION`、`DEVICE_REMINDER`。默认值 `MARKETING` 仅是技术默认配置。确定满足上述条件后才改为 `FRESH_APPROVED=true`，重新创建容器使配置生效。

```bash
fresh_compose config --quiet
fresh_compose up -d --no-build --wait --wait-timeout 150
curl --noproxy '*' -fsS http://127.0.0.1:8092/healthz
```

确认 `approved=true` 后由维护者登录后台，为试点家庭单独签发一次性邀请码，经私密渠道交付。先验证一台真机。禁止向所有家庭批量启用。NAS 的切换操作由家庭管理员另行执行。

## 8. 备份、更新和回退

**日常保护。** 保留单个服务实例和一份活动数据库，数据目录放在本机持久磁盘，勿让两台实例共享数据库。跟踪磁盘空间、容器健康、证书续期、异常受理结果和管理员操作。限制备份读取权限，加密离机保存，验证恢复后按隐私期限清理。备份内不要混放数据库和密钥。管理口令或华为密钥轮换后保持原权限，使用 `fresh_compose up -d --no-build --force-recreate --wait` 重新加载。不要直接替换 `encryption.key`。

**更新前。** 再次定义第 2 节的变量和函数。将新源码按第 2 节校验，暂存到 `$FP/next`。保持当前运行实例，提前用不同标签构建新镜像。需要运行时配置变化时先核对差异，保留原有审批状态。Nginx 配置变更单独校验和备份。

```bash
NEXT_TAG='替换为新版本的40位提交或64位源码包SHA256'
[[ "$NEXT_TAG" =~ ^([0-9a-f]{40}|[0-9a-f]{64})$ ]]
docker build -t "freshpush:$NEXT_TAG" "$FP/next"
cd "$FP"
SNAP="$FP/backup/$(date -u +%Y%m%dT%H%M%SZ)"
mkdir -m 0700 "$SNAP"
cp -p "$FP/.env" "$SNAP/.env"
cp -p /etc/nginx/conf.d/freshpush.conf "$SNAP/nginx.conf"
fresh_compose stop freshpush
cp -a "$FP/data" "$SNAP/data"
test -s "$SNAP/data/freshpush.db"
```

这也是计划停机备份步骤。若本次只备份，或快照失败尚未切换版本，使用 `fresh_compose start freshpush` 启动原容器，再复核健康状态。如果不能停机，改用 SQLite 一致性在线备份，勿直接复制正在写入的 `.db`。确认快照和配套密钥均可恢复后再继续更新。

```bash
mv "$FP/src" "$SNAP/src"
mv "$FP/next" "$FP/src"
sed -i "s/^FRESH_TAG=.*/FRESH_TAG=$NEXT_TAG/" "$FP/.env"
fresh_compose config --quiet
fresh_compose up -d --no-build --wait --wait-timeout 150
```

重复第 5、6 节的路由和健康检查，保留旧镜像和快照。不要在服务异常时改请求编号补发。华为已受理或结果未知的消息可能已经到达。

**回退策略**

- 首次安装未通过时，仅移出本次新增的 Nginx 站点，`nginx -t` 通过后平滑加载，停止本项目容器。保留数据和密钥。只处理本次新增且确认可撤销的 DNS 记录。
- 需紧急暂停新注册、发码或发消息时，将 `FRESH_APPROVED=false` 后重新创建容器。已交给华为或正在发送的消息仍可能到达。单户异常可用后台暂停对应家庭。不要自行把家庭切至直连。
- 更新失败时先停止本项目，保留失败版本和最新数据。若原版本兼容当前数据库，优先保留最新数据，恢复 `$SNAP/src` 与 `$SNAP/.env`、使用原镜像启动。若不兼容，先阻止外部写入，经维护者确认恢复点后才恢复同批快照和匹配的加密密钥。回滚旧数据库可能恢复已撤销授权、丢失发送去重记录或令牌变更，必须先保持关闭，核对这些差异后才可重开。
- 任何回退都要复测本机健康、鉴权、外部路由及已有网站。不要执行 `docker system prune`、`docker compose down -v` 或删除密钥和数据库。

## 9. 云端验收后的家庭试点（家庭管理员执行）

部署 AI 只需反馈第 7 节结果。本节供家庭管理员在服务获准开放后操作。即使已更新 NAS，原直连和微信仍按原配置工作。不要将现有的华为服务账号 JSON 分发给其他家庭。

1. 确认试点 NAS 已更新至支持统一推送的版本。备份家庭配置并检查原提醒仍可用。通过该家庭自己的 HTTPS 网址打开「消息通知 → 华为应用推送 → 开通统一推送」，输入邀请码，核对家庭编号。邀请码一次有效，24 小时过期。若兑换响应丢失，请维护者暂停失联家庭、轮换其凭证后重发邀请。
2. 新手机先在鸿蒙应用中填写本家庭 NAS 地址并用 8 位配对码绑定。原手机沿用本地配对。管理员为每台手机单独生成授权链接，只交给对应持有人。持有人打开链接查看告知，同意后核对通知中的家庭编号，输入 6 位确认码并确认授权。旧令牌不会批量上传。设备确认码 5 分钟内有效，连续输错 5 次失效。一个令牌只能属于一个已验证家庭。
3. 管理员刷新设备，对一台已验证手机点击「测试统一推送」。记录请求编号和受理结果，检查真机是否实际收件、点开是否进入本家庭清单。未收到时保留原模式，按请求编号排查。确认其余需要接收的手机也已授权后，再选「统一推送」并**保存设置**。无授权的手机会停收华为提醒。当天直连已发送过时，等待下个业务日，不手动补发。
4. 核对一次有匹配项的每日汇总，检查批次数、跨家庭隔离和微信通道。首版只发送数量摘要，不提交具体物品名或照片。设备令牌变化后须重新授权。家庭凭证需要轮换时，维护者私下交付新凭证，管理员在家庭 HTTPS 页面用「更新接入凭证」校验保存。
5. 若需切回，先暂停华为提醒并保存，只有华为渠道时可以先关闭每日提醒。逐台撤销统一推送授权，使用「核对云端状态」确认待撤销为零。完成后仅持有同一应用项目凭证的家庭可恢复 NAS 直连。其他家庭可保留微信。中继离线时先停发，恢复后再补撤销，避免直接降级或重复投递。
