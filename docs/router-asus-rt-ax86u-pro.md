# ASUS RT-AX86U Pro 运行指南

本文说明如何在华硕 RT-AX86U Pro 上构建并常驻运行 remotework（通常作为 agent，把路由器/内网端口接入 relay 虚拟网络）。

## 0. 为什么是 `linux/arm64`

| 项 | 值 |
| --- | --- |
| 主控 | 博通 BCM4912（HND 平台，4 核 ARMv8-A） |
| 用户态 | **64 位 aarch64**（Entware 对应源 `aarch64-k3.10`，Asuswrt / Merlin 均为 64 位用户态） |
| 内核 | 4.19（HND 固件） |
| 二进制形态 | 静态链接（`CGO_ENABLED=0`），不依赖路由器上的 libc/Entware 库 |

Go 1.25 运行时要求 Linux 内核 ≥ 3.2，4.19 远高于此，**无需**额外的兼容编译参数（不需要 `GOARM`，也不需要 32 位 armv7 版本——那是 RT-AX58U / RT-AC68U 等老型号）。

## 1. 构建

```bash
make build-router        # 只出路由器产物
# 或
bash build.sh            # 全平台 + 路由器产物，输出到 dist/<日期><后缀>/
```

产物（已用 `-s -w` 去符号，约 8 MB）：

```
dist/remote_linux_arm64_asus-rt-ax86u-pro
```

本地确认：

```bash
file dist/remote_linux_arm64_asus-rt-ax86u-pro
# ELF 64-bit LSB executable, ARM aarch64, statically linked, stripped
```

发布流水线（推送 `vX.Y.Z` tag）会在 Release 里同时附带：

- `remote_vX.Y.Z_linux_arm64`（通用 arm64）
- `remote_vX.Y.Z_linux_arm64_asus-rt-ax86u-pro`（按型号命名，**与上一份逐字节相同**）

## 2. 拷贝到路由器

推荐放在 USB 上的 Entware 目录（`/opt`）：重启保留、空间充足，且不像 `/jffs` 那样占用闪存。`/opt` 不可用时才用 `/jffs`，**不要**放 `/tmp`（重启即丢）。

```bash
scp dist/remote_linux_arm64_asus-rt-ax86u-pro admin@192.168.50.1:/tmp/
ssh admin@192.168.50.1

mkdir -p /opt/bin /opt/etc/remotework /opt/var/run /opt/var/log
mv /tmp/remote_linux_arm64_asus-rt-ax86u-pro /opt/bin/remotework
chmod 755 /opt/bin/remotework
/opt/bin/remotework -version
# remotework v2.1.0 (bf355da) linux/arm64
```

## 3. 配置

`/opt/etc/remotework/agent.json`（把路由器 SSH 与 Web UI 接进 relay 的虚拟网络）：

```jsonc
{
  "links": {
    // as 是路由器在虚拟网络中的名字；authRef 指向环境变量，见启动脚本
    "relay": "tcp://<relay_host>:2040?as=home-router&authRef=RELAY_AUTH"
  },
  "tunnels": [
    {
      "id": "b2c3d4e5-f6a7-4b8c-9d0e-1f2a3b4c5d6e",
      "name": "router-ssh",
      "comment": "虚拟网络里访问 home-router.relay:2222 等价于路由器 22 端口",
      "listen": "vtcp://home-router.relay:2222?authcode=<shared_key>",
      "target": "tcp://127.0.0.1:22"
    },
    {
      "id": "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d",
      "name": "router-webui",
      "listen": "vtcp://home-router.relay:8080?authcode=<shared_key>",
      "target": "tcp://127.0.0.1:80"
    }
  ]
}
```

- `authcode` 只允许出现在 `vtcp://` 端点；两端必须一致。
- 先用 `-mode validate` 校验，再交给 init 脚本：

```bash
/opt/bin/remotework -mode validate -c /opt/etc/remotework/agent.json   # 输出 OK
```

## 4. 常驻运行（Entware init.d）

Asuswrt 没有 systemd（也没有 `systemctl` / journald），服务生命周期靠 Entware 的 init 脚本：开机时 `/jffs/scripts/post-mount` 调用 `/opt/etc/init.d/rc.unslung`，后者按序执行 `S??*` 的 `start`。先确认这条链路在（标准 Entware 安装器会写），再新建 `S99remotework`：

```bash
ls -l /jffs/scripts/post-mount && grep rc.unslung /jffs/scripts/post-mount
```

```sh
#!/bin/sh
# /opt/etc/init.d/S99remotework
BIN=/opt/bin/remotework
CONF=/opt/etc/remotework/agent.json
PIDFILE=/opt/var/run/remotework.pid
LOGFILE=/opt/var/log/remotework.log

# authRef 指向的环境变量在这里导出（也可改用配置里的明文 auth）
export RELAY_AUTH='<relay_password>'

run() {
  command -v "$BIN" >/dev/null 2>&1 || return 0
  [ -f "$CONF" ] || { echo "missing $CONF"; return 0; }
  if [ -s "$PIDFILE" ] && kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then
    return 0
  fi
  nohup "$BIN" -mode agent -c "$CONF" >>"$LOGFILE" 2>&1 &
  echo $! >"$PIDFILE"
}

stop() {
  [ -s "$PIDFILE" ] || return 0
  pid="$(cat "$PIDFILE")"
  kill "$pid" 2>/dev/null
  # 进程收到 SIGTERM 后会优雅关停（预算 35s），等它真正退出再报停，
  # 避免 restart 时新进程抢不到监听端口。
  i=0
  while [ "$i" -lt 35 ] && kill -0 "$pid" 2>/dev/null; do
    sleep 1
    i=$((i + 1))
  done
  rm -f "$PIDFILE"
}

case "$1" in
  start)   run ;;
  stop)    stop ;;
  restart) stop; sleep 1; run ;;
  *)       echo "usage: $0 {start|stop|restart}" ;;
esac
```

```bash
chmod 755 /opt/etc/init.d/S99remotework
chmod 600 /opt/etc/remotework/agent.json /opt/etc/init.d/S99remotework   # 脚本里有 RELAY_AUTH
/opt/etc/init.d/S99remotework start
tail -f /opt/var/log/remotework.log
```

### 4.1 崩溃自愈（可选，推荐）

S99 只在开机（和手动执行）时拉起一次，进程被 OOM 或异常退出后不会自动重启。Asuswrt 自带 `cru`（cron），用每 5 分钟一次的幂等 `start` 兜底：

```sh
# /jffs/scripts/services-start（没有就新建并 chmod 755）
cru d remotework 2>/dev/null
cru a remotework "*/5 * * * * /opt/etc/init.d/S99remotework start >/dev/null 2>&1"
```

- `start` 内部有 pidfile 判重，进程活着时是 no-op，不会重复拉起。
- `cru` 的条目**不跨重启保留**，所以写在 `services-start` 里（每次开机/重启服务都会执行）。
- 确认：`cru l | grep remotework`。

日志首行应能看到版本与模式：

```
... INFO [sys] remotework starting version=v2.1.0 ... mode=agent
```

> 没有装 Entware 的机器：把上面脚本的 `run`/`stop` 逻辑放进 `/jffs/scripts/services-start`（pidfile 防重复启动），配置文件放 `/jffs/remotework/`。

## 5. 升级与回滚

路由器上没有 systemd，部署流水线（`deploy/`，面向 VPS）不适用，按下面的方式手动升级：

```bash
# 本机
scp dist/remote_linux_arm64_asus-rt-ax86u-pro admin@192.168.50.1:/tmp/remotework.new
ssh admin@192.168.50.1
# 路由器
cp -f /opt/bin/remotework /opt/bin/remotework.prev          # 留一份回滚
mv -f /tmp/remotework.new /opt/bin/remotework && chmod 755 /opt/bin/remotework
/opt/bin/remotework -version                                # 确认版本
/opt/etc/init.d/S99remotework restart
```

回滚就是 `cp /opt/bin/remotework.prev /opt/bin/remotework` 后重启服务。

## 6. 注意事项

- **重启会断现有隧道**，对端 agent 会自动重连。
- 路由器固件升级后 `/opt` 不受影响（在 USB 上）；但升级前建议先 `S99remotework stop`，避免 USB 卸载时进程占用文件。大版本升级后确认 `/jffs/scripts/post-mount` 与 `services-start` 还在（华硕一般会保留 `/jffs`），必要时重装 Entware。
- 日志追加写入 `/opt/var/log/remotework.log`，长期运行注意清理或按需截断（`tail -n 500 ... > tmp && mv tmp ...`）。
- 若 relay 用 `wss://`，需要 CA 证书：`opkg install ca-certificates`，并确认系统时间已通过 NTP 同步；内网 `ws://` 不需要。
- `/jffs` 只有几十 MB，8 MB 的二进制建议放 `/opt`；`/tmp` 是内存盘，重启即丢。
- 该二进制同时包含 `agent` / `server` / `validate` 三种模式，路由器上通常只跑 `agent`。
- 端口监听在路由器上以 root 身份运行，注意 `api.enable` 保持关闭或仅回环，避免把控制面暴露到 LAN。
