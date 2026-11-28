# 自动部署到 VPS

目标：**`git push` 一个 tag，等 Actions 跑完，VPS 上的服务已经是新版本**，不再手工 scp、ssh、kill、nohup。部署失败自动回滚，需要时一条命令退回旧版本。

本文面向"单台 VPS + systemd + 一个二进制"的场景，这也是本项目服务端最省事的形态。

## 0. 方案一览

```
git tag v2.1.0 && git push origin v2.1.0
        │
        ▼
release.yml ── test → 交叉编译 6 个平台 → 生成 checksums.txt → 发 GitHub Release
        │  （仅稳定版 tag 自动往下走）
        ▼
deploy.yml ── SSH 探测服务器架构 → 下载对应 linux 资产 → 本地校验 sha256
        │
        ▼
     scp 到 /tmp ──▶ sudo remotework-apply（VPS 上 root 拥有的脚本）
                          │ 1. 再校验一次 sha256，不匹配拒绝部署
                          │ 2. 备份当前二进制为 remote.prev
                          │ 3. 同目录 rename 原子替换
                          │ 4. systemctl restart
                          │ 5. 连续 3s 健康检查（+ 可选 TCP 探活）
                          └─ 6. 失败：换回 remote.prev 重启并打印 journal
```

**为什么是 CI 推送、而不是服务器定时拉取？** Runner 出网快、无需在 VPS 上常驻程序或存 GitHub token，失败时日志直接躺在 Actions 里；VPS 只需要一个受限的 sudo 白名单命令。

涉及的三个文件：

| 文件 | 作用 |
| --- | --- |
| [`deploy/remotework.service`](../deploy/remotework.service) | systemd 单元，服务生命周期的唯一事实源 |
| [`deploy/remote-apply.sh`](../deploy/remote-apply.sh) | VPS 上的原子替换脚本（校验/备份/重启/回滚） |
| [`.github/workflows/deploy.yml`](../.github/workflows/deploy.yml) | CI：下载资产、上传、触发替换；也可手动指定 tag 回滚 |

以下 2~4 步是**一次性**配置，做完之后日常发布只需要第 5 步。

## 1. 前置条件

- VPS：Linux + systemd（Debian/Ubuntu、RHEL/Rocky 等），可 SSH 登录，已安装 `sudo`。
- 你现在用 nohup / screen 跑的进程会在第 2 步收敛成 systemd 服务（只需做一次）。
- 仓库 admin 权限，用于配置 Secrets / Variables。

## 2. 一次性：把服务收敛到 systemd

在 VPS 上执行（路径按你的实际情况改，改完记得同步第 4 步的 `INSTALL_DIR` / `SERVICE_NAME`）：

```bash
# 2.1 独立的系统账号与目录：进程不以 root 运行
sudo useradd --system --home-dir /opt/remotework --shell /usr/sbin/nologin remotework
sudo install -d -o remotework -g remotework -m 755 /opt/remotework
sudo install -d -o root -g remotework -m 750 /etc/remotework

# 2.2 配置文件：root 拥有、服务账号只读（先 scp 上来，或直接在 VPS 上编辑）
sudo install -o root -g remotework -m 640 ./server.json /etc/remotework/server.json

# 2.3 systemd 单元
sudo install -m 644 deploy/remotework.service /etc/systemd/system/remotework.service
sudo systemctl daemon-reload

# 2.4 先停掉旧的 nohup / screen 进程：它占着监听端口，新服务起不来
screen -ls                       # 找到 session 名后：screen -S <session> -X quit
sudo pkill -f 'remote -mode server' || true

# 2.5 放入当前正在用的二进制并启动（./remote 指你这次要上线的版本）
sudo install -o root -g root -m 755 ./remote /opt/remotework/remote
sudo systemctl enable --now remotework
systemctl status remotework --no-pager
sudo journalctl -u remotework -n 50 --no-pager
```

验证一遍再继续：`sudo ss -ltnp | grep 2040` 能看到监听、客户端能正常连上、`sudo systemctl restart remotework` 后能自动恢复。

几个容易踩的点：

- 配置里用了 `authRef` / `authcodeRef` 时，把 `KEY=VALUE` 写进 `/etc/remotework/remotework.env`（`chmod 600`），单元已用 `EnvironmentFile=-` 引入该文件。
- 服务需要监听 1024 以下端口时，在 `[Service]` 加 `AmbientCapabilities=CAP_NET_BIND_SERVICE`。
- 单元里的 `ExecStart` 路径必须和部署脚本的 `--binary` 一致；`remotework-apply` 会检查这一点，不一致直接拒绝部署（防止换错文件）。
- 关停预算是 35s，单元里 `TimeoutStopSec=40s` 留了余量，别改小。

## 3. 一次性：部署账号 + 最小 sudo 白名单

```bash
# 3.1 部署专用账号：不设密码（只能密钥登录），也不加 docker / sudo 组
sudo useradd -m -s /bin/bash deploy
sudo install -d -m 700 -o deploy -g deploy /home/deploy/.ssh
```

在**本机**生成一对部署密钥（`-N ""` 不设口令，CI 无法交互输入）：

```bash
ssh-keygen -t ed25519 -C "github-actions-deploy@remotework" -f ./remotework-deploy -N ""
```

用你现有的管理员登录方式把公钥装给 `deploy`（把下面的 `root` 换成你有 sudo 权限的账号）——不需要给 `deploy` 设密码，也不用改 sshd 配置：

```bash
ssh root@your.server.com "cat > /tmp/deploy-key.pub" < ./remotework-deploy.pub
ssh root@your.server.com 'install -m 600 -o deploy -g deploy /tmp/deploy-key.pub /home/deploy/.ssh/authorized_keys && rm -f /tmp/deploy-key.pub'
ssh -i ./remotework-deploy deploy@your.server.com true && echo "密钥登录 OK"
```

（`.ssh` 700、`authorized_keys` 600，权限宽了 sshd 会直接忽略，上面的 `install -d/-m` 已设好。）

在 **VPS** 上安装 root 拥有的部署脚本，并只放行这一条命令（脚本从仓库 `deploy/` 目录取，`git clone` 或 `scp` 上去均可）：

```bash
sudo install -o root -g root -m 755 deploy/remote-apply.sh /usr/local/sbin/remotework-apply

echo 'deploy ALL=(root) NOPASSWD: /usr/local/sbin/remotework-apply' |
  sudo tee /etc/sudoers.d/remotework-deploy
sudo chmod 440 /etc/sudoers.d/remotework-deploy
sudo visudo -c
```

这样 CI 账号能做的只有"把上传的二进制校验后替换并重启服务"，读不到配置、也执行不了别的 root 命令。但私钥仍等同于发布权限（能推自己的二进制），按生产凭据管理：可随时从 `authorized_keys` 删除并轮换。

记录服务器指纹，供 CI 校验（防中间人）：

```bash
ssh-keyscan -t ed25519 -p 22 your.server.com 2>/dev/null | tee known_hosts.txt
```

非 22 端口时 `ssh-keyscan -p <port>` 会输出 `[host]:port` 形式，正好和 CI 里的 `Port` 匹配；也可以先手工 `ssh` 一次，再从 `~/.ssh/known_hosts` 里取那一行。

## 4. 一次性：仓库 Secrets / Variables

| 类型 | 名称 | 值 |
| --- | --- | --- |
| Secret | `DEPLOY_SSH_KEY` | 私钥全文（`cat remotework-deploy`），含 `BEGIN/END` 行 |
| Secret | `DEPLOY_SSH_KNOWN_HOSTS` | `known_hosts.txt` 的内容 |
| Variable | `DEPLOY_HOST` | 服务器域名或 IP |
| Variable | `DEPLOY_USER` | `deploy` |
| Variable | `DEPLOY_PORT` | `22`（可省略，默认 22） |
| Variable | `INSTALL_DIR` | `/opt/remotework`（可省略，默认同值） |
| Variable | `SERVICE_NAME` | `remotework`（可省略，默认同值） |
| Variable | `HEALTH_TCP` | `127.0.0.1:2040`，即 `server.listen` 的端口；留空则只做 systemd 存活检查 |

用 `gh` 一条条写入（`gh auth login` 后执行）：

```bash
gh secret set DEPLOY_SSH_KEY < ./remotework-deploy
gh secret set DEPLOY_SSH_KNOWN_HOSTS < ./known_hosts.txt
gh variable set DEPLOY_HOST --body "your.server.com"
gh variable set DEPLOY_USER --body "deploy"
gh variable set HEALTH_TCP --body "127.0.0.1:2040"
```

可选审批门禁：Settings → Environments → `production` → 勾选 Required reviewers。配了之后每次部署（含回滚）都要人工点一次批准；workflow 里已经声明了 `environment: production`，不配也能跑。

## 5. 日常：发布就是推 tag

```bash
git tag -a v2.1.0 -m "v2.1.0"
git push origin v2.1.0
```

然后看 Actions → **Release** → **Deploy**。带后缀的预发布 tag（`v2.1.0-rc.1`）不会自动部署，需要时手动 dispatch（见下一节）。

一次成功部署在 job 日志里大致是：

```
[remotework-apply] 已备份当前二进制: /opt/remotework/remote.prev（sha256=9c1f2e3a…）
[remotework-apply] 已替换二进制: /opt/remotework/remote（sha256=4a7d0b55…）
[remotework-apply] 重启 remotework ...
[remotework-apply] 服务已稳定运行 3s（health_tcp=127.0.0.1:2040）
[remotework-apply] 已安装版本: remotework v2.1.0 (abc1234) linux/amd64
```

事后确认线上跑的是哪个版本，两条路都行：

```bash
ssh deploy@your.server.com '/opt/remotework/remote -version'
# remotework v2.1.0 (abc1234) linux/amd64

# 管理员账号：进程启动的第一行日志就带版本
sudo journalctl -u remotework -n 5 --no-pager
# ... INFO [sys] remotework starting version=v2.1.0 commit=abc1234 mode=server
```

## 6. 回滚

```bash
gh workflow run deploy.yml -f tag=v2.0.0     # 或 Actions 页面 Run workflow
```

脚本是幂等的：目标版本已经在跑时直接跳过重启，不会为了"再部署一次"把所有中继会话断掉。

如果连续两次发布出问题，VPS 上还有一份 `remote.prev`，但这个备份只保留一步——回滚到更早的版本请走上面的 release 重部署。

## 7. 排错

| 现象 | 原因 | 处理 |
| --- | --- | --- |
| `Permission denied (publickey)` | 公钥没装对 / authorized_keys 或 `.ssh` 权限过宽 | 检查 `/home/deploy/.ssh` 700、`authorized_keys` 600，属主是 `deploy` |
| `Host key verification failed` | 服务器重装或换过密钥，known_hosts 过期 | 重新 `ssh-keyscan`，更新 `DEPLOY_SSH_KNOWN_HOSTS` |
| `sudo: a terminal is required` | 该发行版 sudo 默认 `requiretty` | 在 sudoers.d 里加 `Defaults:deploy !requiretty` |
| `单元 remotework.service 不存在` | 第 2 步没做完，或 unit 名不同 | `systemctl cat remotework` 确认；必要时改 `SERVICE_NAME` |
| `ExecStart 未引用 /opt/remotework/remote` | unit 路径与 `INSTALL_DIR` 不一致 | 改 unit 或改 Variable，两者对齐 |
| `sha256 不匹配` | 上传损坏，或 checksums 与资产不配对 | 重跑 job；反复出现说明 Release 资产有问题 |
| `checksums.txt 中没有 remote_…` | 该 tag 的 Release 资产不全（构建失败/被删） | 先修好 Release，再手动 dispatch |
| 健康检查失败并回滚 | 新版本起不来：端口被占、配置不兼容、依赖缺失 | 看 job 日志里回滚时打印的 `journalctl` 尾部 |
| 部署超时（15 分钟） | SSH 到 VPS 网络不通 | 检查安全组/防火墙是否允许 Runner 访问 SSH 端口 |

本地快速验证远端状态：

```bash
ssh deploy@your.server.com 'systemctl status remotework --no-pager; sudo journalctl -u remotework -n 30 --no-pager'
```

## 8. 注意事项

- **协议版本必须配套**：flex v4 与 v3 不互通，relay 和 agent 必须同版本升级。跨大版本时先升 agent 再升 relay（或接受一次短暂中断）；同属 v4 的小版本可以随时替换。
- **重启会断开当前所有中继会话**：agent 的网络层会自动重连，但正在传输的 RDP/SSH 会话会中断。尽量避开业务高峰，必要时利用 `production` 环境的审批门禁控制时机。
- **配置不被覆盖**：部署只替换二进制，`/etc/remotework/server.json` 是手工维护的事实源。
- **脚本升级**：改了 `deploy/remote-apply.sh` 后要重新 `sudo install` 到 VPS——CI 每次调用的是服务器上已安装的那份，不是仓库里的。
- **不想把 SSH 暴露给 GitHub Runner**：改用 self-hosted runner 放在内网，或经 Tailscale / Cloudflare Tunnel 连入；workflow 只需改 `DEPLOY_HOST` / `DEPLOY_PORT`。
- **应急手工部署**（Actions 不可用时，仍走同一个脚本，不会绕过校验和回滚）：

  ```bash
  scp ./remote deploy@your.server.com:/tmp/remote-manual.upload
  sha=$(shasum -a 256 ./remote | awk '{print $1}')
  ssh deploy@your.server.com "sudo /usr/local/sbin/remotework-apply --file /tmp/remote-manual.upload --sha256 $sha"
  ```
- **fork / 未配置 Secrets 时**：`release.yml` 的 deploy job 会失败并让整条 Release 变红（Release 本身已发布成功）。不需要自动部署的话，删掉 `release.yml` 末尾的 `deploy` job 即可；`deploy.yml` 仍可手动 dispatch。
