#!/usr/bin/env bash
# 产品停止脚本（Linux）：优雅停止控制器及所有受管进程；
# 超时未退出时可执行: ./stop.sh --force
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

exec "$PROCCTL" stop "$@"