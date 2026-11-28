#!/usr/bin/env bash
# quick-deploy.sh —— Docker 一键部署（借鉴 niyouqianma 的同名脚本，按本仓口径改写）。
#
# 用法：
#   curl -fsSL https://raw.githubusercontent.com/justin0406/workbuddy2api-hub/main/scripts/quick-deploy.sh | bash
#   公网部署加前缀：WB_DEPLOY_MODE=public bash
#
# 行为：当前目录落 docker-compose.yml（image 已指向 ghcr.io/justin0406/workbuddy2api-hub）
# + 起容器 + 打印面板地址与首次 api_key 获取方式。配置持久化在 ./data。
set -euo pipefail

PORT="${WB_PORT:-7863}"
MODE="${WB_DEPLOY_MODE:-local}"

if ! command -v docker >/dev/null 2>&1; then
  echo "未检测到 docker —— 先装 Docker 再跑本脚本。" >&2
  exit 1
fi

if [ -f docker-compose.yml ]; then
  echo "已存在 docker-compose.yml，不覆盖（升级请用 docker compose pull && docker compose up -d）。"
else
  cat > docker-compose.yml <<EOF
services:
  wb2api:
    image: ghcr.io/justin0406/workbuddy2api-hub:latest
    container_name: wb2api-hub
    restart: unless-stopped
    user: "\${PUID:-10001}:\${PGID:-10001}"
    ports:
      - "${PORT}:7863"
    environment:
      - TZ=Asia/Shanghai
      - WB2A_LISTEN=0.0.0.0:7863
    volumes:
      - ./auths:/app/auths
      - ./data:/app/data
      - ./config.json:/app/config.json
EOF
  echo "已生成 docker-compose.yml（宿主端口 ${PORT}）。"
  # config.json 必须以**文件**存在（目录挂载会挡住程序的自动生成路径，见 compose 注释）。
  if [ ! -f config.json ]; then
    curl -fsSL "https://raw.githubusercontent.com/justin0406/workbuddy2api-hub/main/config.example.json" \
      -o config.json 2>/dev/null || cp "$(dirname "$0")/../config.example.json" config.json 2>/dev/null || echo '{}' > config.json
    echo "已生成 config.json（api_key 留空 = 首启自动生成随机 key）。"
  fi
fi

mkdir -p auths data
docker compose up -d
echo
echo "面板:  http://127.0.0.1:${PORT}/panel/"
echo "API:   http://127.0.0.1:${PORT}/v1"
if [ "$MODE" = "public" ]; then
  cat <<'EOF'

⚠ 公网模式提醒（WB_DEPLOY_MODE=public）：
  1. 首次启动自动生成的 api_key 在 ./data/state/config.json 里，务必取用；
  2. 强烈建议先 `-set-panel-password` 设面板口令（面板口令与 api_key 分离）；
  3. 前置 Nginx/Caddy/Cloudflare Tunnel 做 TLS，不要裸 80/7863 暴露。
EOF
else
  cat <<'EOF'

首次 api_key：./config.json 的 api_key 字段（首启自动生成，容器日志也会打印一次）。
仅本机/私网使用时可不改监听；对公网暴露前请设面板口令并配 TLS。
EOF
fi
