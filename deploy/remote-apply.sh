#!/usr/bin/env bash
# remotework-apply —— 在 VPS 上原子替换 remotework 二进制：校验 → 备份 → 替换 → 重启 → 健康检查 → 失败回滚。
#
# 职责边界：只替换 systemd 单元实际运行的二进制，不碰配置文件、不改 unit、不删日志。
# 配置文件与 systemd 单元各自独立维护（见 docs/deploy.md）。
#
# 用法（安装为 /usr/local/sbin/remotework-apply，由部署账号经 sudo 白名单调用）：
#   sudo /usr/local/sbin/remotework-apply \
#     --file /tmp/remote-v2.0.0-linux-amd64.upload \
#     --sha256 <Release 的 checksums.txt 里对应的 64 位 sha256>
#
# 退出码：0 成功（含"已是目标版本"的幂等跳过）；1 部署/健康检查失败（已尝试回滚）；2 参数或环境错误。
set -euo pipefail

readonly PROG="remotework-apply"
readonly PROG_VERSION="1"

SERVICE="remotework"
BINARY="/opt/remotework/remote"
HEALTH_TCP=""
FILE=""
EXPECTED_SHA=""
WAIT_SECONDS=20
FORCE=0
# 部署后二进制属主：root 拥有、全员可执行，部署账号无权直接改写正在运行的二进制。
OWNER="root:root"

log() { printf '[%s] %s\n' "${PROG}" "$*"; }
usage_error() { printf '::error::[%s] %s\n' "${PROG}" "$*" >&2; exit 2; }
deploy_error() { printf '::error::[%s] %s\n' "${PROG}" "$*" >&2; exit 1; }

usage() {
  cat <<'EOF'
用法: remotework-apply --file <二进制路径> --sha256 <64 位 sha256> [选项]

必填:
  --file <path>        待安装的二进制（通常是 CI 上传到 /tmp 的文件）
  --sha256 <hex>       期望的 SHA-256；与文件不符时拒绝部署

选项:
  --service <name>     systemd 单元名，默认 remotework
  --binary <path>      单元实际运行的二进制绝对路径，默认 /opt/remotework/remote
  --health-tcp <h:p>   健康检查额外探测 host:port（例如 127.0.0.1:2040）
  --wait <seconds>     健康检查轮询时长，默认 20
  --force              当前已是同一版本时也强制重启
  -h, --help           显示本帮助
  --version            显示脚本版本
EOF
}

need_value() { (($# >= 2)) || usage_error "参数 ${1} 缺少取值"; }

while (($# > 0)); do
  case "$1" in
    --file)       need_value "$@"; FILE="$2"; shift 2 ;;
    --sha256)     need_value "$@"; EXPECTED_SHA="$2"; shift 2 ;;
    --service)    need_value "$@"; SERVICE="$2"; shift 2 ;;
    --binary)     need_value "$@"; BINARY="$2"; shift 2 ;;
    --health-tcp) need_value "$@"; HEALTH_TCP="$2"; shift 2 ;;
    --wait)       need_value "$@"; WAIT_SECONDS="$2"; shift 2 ;;
    --force)      FORCE=1; shift ;;
    --version)    printf '%s %s\n' "${PROG}" "${PROG_VERSION}"; exit 0 ;;
    -h|--help)    usage; exit 0 ;;
    *)            usage_error "未知参数: ${1}（--help 查看用法）" ;;
  esac
done

# ---------- 参数与环境校验（任何一项不满足都在动手之前退出） ----------
((EUID == 0)) || usage_error "必须用 root 执行（sudo）"
[[ -n "${FILE}" ]] || usage_error "缺少 --file"
[[ -n "${EXPECTED_SHA}" ]] || usage_error "缺少 --sha256"
[[ -f "${FILE}" ]] || usage_error "文件不存在: ${FILE}"
if [[ -L "${FILE}" ]]; then
  usage_error "--file 不能是符号链接（请直接上传文件）"
fi
[[ "${EXPECTED_SHA}" =~ ^[0-9a-f]{64}$ ]] || usage_error "--sha256 必须是 64 位小写十六进制"
[[ "${BINARY}" == /* ]] || usage_error "--binary 必须是绝对路径"
[[ "${SERVICE}" =~ ^[A-Za-z0-9_.@-]+$ ]] || usage_error "--service 含非法字符: ${SERVICE}"
[[ "${WAIT_SECONDS}" =~ ^[0-9]+$ ]] || usage_error "--wait 必须是整数"
if [[ -n "${HEALTH_TCP}" ]]; then
  [[ "${HEALTH_TCP}" =~ ^[A-Za-z0-9_.-]+:[0-9]+$ ]] ||
    usage_error "--health-tcp 格式应为 host:port（例如 127.0.0.1:2040）"
fi

for cmd in sha256sum systemctl install mv cp awk; do
  command -v "${cmd}" >/dev/null 2>&1 || usage_error "缺少命令: ${cmd}（请先 apt-get install -y coreutils systemd）"
done

# 单元必须存在，且其 ExecStart 必须真的引用 --binary，
# 避免"换了 A 路径的文件、systemd 却还在跑 B 路径"这种静默错配。
if ! UNIT_DUMP="$(systemctl cat "${SERVICE}" 2>/dev/null)"; then
  usage_error "systemd 单元 ${SERVICE}.service 不存在（先按 docs/deploy.md 完成初始化）"
fi
if ! grep -qF "${BINARY}" <<<"${UNIT_DUMP}"; then
  usage_error "单元 ${SERVICE}.service 的 ExecStart 未引用 ${BINARY}；请用 --binary 指定真实路径，或修正 unit"
fi
if [[ -L "${BINARY}" ]]; then
  deploy_error "${BINARY} 是符号链接；本脚本按普通文件原地替换，请先把 unit 指向真实文件"
fi

# ---------- 校验上传文件的完整性 ----------
ACTUAL_SHA="$(sha256sum "${FILE}" | awk '{print $1}')"
[[ "${ACTUAL_SHA}" == "${EXPECTED_SHA}" ]] ||
  deploy_error "sha256 不匹配（期望 ${EXPECTED_SHA:0:12}…，实际 ${ACTUAL_SHA:0:12}…），拒绝部署"

BIN_DIR="$(dirname "${BINARY}")"
BACKUP="${BINARY}.prev"
CURRENT_SHA=""
if [[ -f "${BINARY}" ]]; then
  CURRENT_SHA="$(sha256sum "${BINARY}" | awk '{print $1}')"
fi

# 幂等：目标版本已在跑且服务健康，就没必要为了"再部署一次"把中继会话全部断掉。
if ((FORCE == 0)) && [[ "${CURRENT_SHA}" == "${EXPECTED_SHA}" ]] && systemctl is-active --quiet "${SERVICE}"; then
  log "已是最新版本且服务健康（sha256=${EXPECTED_SHA:0:12}），跳过重启"
  rm -f "${FILE}"
  printf '::notice::[%s] 无需变更：%s 已运行 %s\n' "${PROG}" "${SERVICE}" "${EXPECTED_SHA:0:12}"
  exit 0
fi

tcp_reachable() {
  local hp="$1" host port
  host="${hp%:*}"
  port="${hp##*:}"
  if command -v timeout >/dev/null 2>&1; then
    timeout 3 bash -c "exec 3<>/dev/tcp/${host}/${port}" >/dev/null 2>&1
  else
    bash -c "exec 3<>/dev/tcp/${host}/${port}" >/dev/null 2>&1
  fi
}

healthy_port() {
  [[ -z "${HEALTH_TCP}" ]] && return 0
  tcp_reachable "${HEALTH_TCP}"
}

# 要求连续 3 次采样都健康，避免"起来就崩"的版本被误判为部署成功。
wait_healthy() {
  local stable=0 i
  for ((i = 1; i <= WAIT_SECONDS; i++)); do
    sleep 1
    if systemctl is-active --quiet "${SERVICE}" && healthy_port; then
      stable=$((stable + 1))
      if ((stable >= 3)); then
        log "服务已稳定运行 ${stable}s（health_tcp=${HEALTH_TCP:-未启用}）"
        return 0
      fi
    else
      stable=0
    fi
  done
  log "健康检查未通过（等待 ${WAIT_SECONDS}s，连续健康采样 ${stable} 次）"
  return 1
}

journal_tail() {
  command -v journalctl >/dev/null 2>&1 || return 0
  log "最近日志（journalctl -u ${SERVICE} -n 60）:"
  journalctl -u "${SERVICE}" -n 60 --no-pager 2>/dev/null || true
}

rollback() {
  printf '::error::[%s] 新版本未通过健康检查，开始回滚\n' "${PROG}" >&2
  if [[ ! -f "${BACKUP}" ]]; then
    printf '::error::[%s] 没有可用备份（首次部署失败），服务可能仍未恢复，请人工检查\n' "${PROG}" >&2
    journal_tail
    exit 1
  fi
  install -m 0755 -o "${OWNER%%:*}" -g "${OWNER##*:}" "${BACKUP}" "${BINARY}.new"
  mv -f "${BINARY}.new" "${BINARY}"
  log "已恢复备份二进制（sha256=${CURRENT_SHA:0:12}），重启 ${SERVICE} ..."
  if systemctl restart "${SERVICE}" && wait_healthy; then
    printf '::error::[%s] 回滚完成：服务已恢复到上一个可用版本\n' "${PROG}" >&2
  else
    printf '::error::[%s] 回滚后服务仍不健康，请立即人工介入\n' "${PROG}" >&2
  fi
  journal_tail
  exit 1
}

# ---------- 备份 → 原子替换 → 重启 ----------
mkdir -p "${BIN_DIR}"
if [[ -n "${CURRENT_SHA}" ]]; then
  cp -f "${BINARY}" "${BACKUP}.tmp"
  mv -f "${BACKUP}.tmp" "${BACKUP}"
  log "已备份当前二进制: ${BACKUP}（sha256=${CURRENT_SHA:0:12}）"
fi

install -m 0755 -o "${OWNER%%:*}" -g "${OWNER##*:}" "${FILE}" "${BINARY}.new"
# 同一目录内 rename，替换对正在运行的进程无影响，随后由 systemd 统一切换。
mv -f "${BINARY}.new" "${BINARY}"
log "已替换二进制: ${BINARY}（sha256=${EXPECTED_SHA:0:12}）"

log "重启 ${SERVICE} ..."
if systemctl restart "${SERVICE}" && wait_healthy; then
  rm -f "${FILE}"
  # 让新二进制自报版本（老版本没有 -version 时静默跳过）
  if version_line="$("${BINARY}" -version 2>/dev/null)"; then
    log "已安装版本: ${version_line}"
  fi
  # 清理历史上传残留（CI 中断时可能留在 /tmp）
  find /tmp -maxdepth 1 -type f -name 'remote-*.upload' -mmin +120 -delete 2>/dev/null || true
  printf '::notice::[%s] 部署成功：%s 现在运行 %s\n' "${PROG}" "${SERVICE}" "${EXPECTED_SHA:0:12}"
  systemctl show "${SERVICE}" -p ActiveEnterTimestamp --value 2>/dev/null || true
  exit 0
fi

rollback
