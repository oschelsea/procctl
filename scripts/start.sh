#!/usr/bin/env bash
# ==========================================================
#  产品启动脚本（Linux）
#  用法：将本脚本放在产品根目录（与 processes.yml 同级）：
#       chmod +x start.sh stop.sh status.sh restart.sh
#       ./start.sh
# ==========================================================
set -e
cd "$(dirname "$0")"

PROCCTL="$(pwd)/procctl"
if [ ! -x "$PROCCTL" ]; then
    if command -v procctl >/dev/null 2>&1; then
        PROCCTL="procctl"
    else
        echo "错误：未找到 procctl，请放到产品根目录或加入 PATH" >&2
        exit 1
    fi
fi

exec "$PROCCTL" start "$@"