#!/usr/bin/env bash
# 一键本地交叉编译: openlist.exe / openlist_linux_amd64 / openlist_linux_arm64
# 复用 public/dist 已内嵌的前端, 纯 Go sqlite(glebarez), CGO_ENABLED=0
set -e
cd "$(dirname "$0")"

builtAt="$(date +'%F %T %z')"
gitAuthor="The OpenList Projects Contributors <noreply@openlist.team>"
gitCommit=$(git log --pretty=format:"%h" -1)
version=$(git describe --abbrev=0 --tags 2>/dev/null || echo "v0.0.0")
webVersion="rolling"

echo "backend version: $version  commit: $gitCommit  builtAt: $builtAt"

ldflags="-w -s \
-X 'github.com/OpenListTeam/OpenList/v4/internal/conf.BuiltAt=$builtAt' \
-X 'github.com/OpenListTeam/OpenList/v4/internal/conf.GitAuthor=$gitAuthor' \
-X 'github.com/OpenListTeam/OpenList/v4/internal/conf.GitCommit=$gitCommit' \
-X 'github.com/OpenListTeam/OpenList/v4/internal/conf.Version=$version' \
-X 'github.com/OpenListTeam/OpenList/v4/internal/conf.WebVersion=$webVersion'"

export CGO_ENABLED=0

build() {
  local goos="$1" goarch="$2" out="$3"
  echo ">>> building $out ($goos/$goarch) ..."
  GOOS="$goos" GOARCH="$goarch" go build -o "$out" -ldflags="$ldflags" -tags=jsoniter .
  echo "    done: $out"
}

build windows amd64 openlist.exe
build linux   amd64 openlist_linux_amd64
build linux   arm64 openlist_linux_arm64

echo "=== artifacts ==="
ls -la openlist.exe openlist_linux_amd64 openlist_linux_arm64
echo "ALL_BUILD_OK"
