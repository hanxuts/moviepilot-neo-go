#!/usr/bin/env bash
# 路径感知 PR 本地门禁脚本（替代独立 neo-go-gatekeeper Bot，零重复冷读上下文）
# 用法：bash scripts/pr_gate.sh [base_ref]   （默认 base_ref=origin/main）
set -euo pipefail

BASE_REF="${1:-origin/main}"
REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "$REPO_ROOT"

if ! git rev-parse --verify "$BASE_REF" >/dev/null 2>&1; then
  BASE_REF="HEAD~1"
fi

# 收集相对基准分支及当前工作区的全部改动文件（去重）
CHANGED_FILES="$(
  {
    git diff --name-only "${BASE_REF}...HEAD" 2>/dev/null || true
    git diff --name-only 2>/dev/null || true
    git diff --cached --name-only 2>/dev/null || true
    git ls-files --others --exclude-standard 2>/dev/null || true
  } | awk 'NF && !seen[$0]++'
)"

if [ -z "$CHANGED_FILES" ]; then
  echo "GATE PASS | scope=none (no changes vs ${BASE_REF})"
  exit 0
fi

echo "==> [pr_gate] base=${BASE_REF}, changed=$(printf '%s\n' "$CHANGED_FILES" | wc -l | tr -d ' ') files"

# 1. 敏感信息与工作区卫生扫描（仅扫新增行，零误报）
BAD_FILES="$(printf '%s\n' "$CHANGED_FILES" | grep -E '(^|/)(app\.env|\.env|user\.db|.*\.sqlite3?)$' || true)"
if [ -n "$BAD_FILES" ]; then
  echo "GATE FAIL | sensitive/runtime file tracked: ${BAD_FILES}" >&2
  exit 1
fi

ADDED_DIFF="$(
  {
    git diff -U0 "${BASE_REF}...HEAD" -- . ':!scripts/pr_gate.sh' ':!*_test.go' ':!*.test.ts' ':!*.test.tsx' 2>/dev/null || true
    git diff -U0 -- . ':!scripts/pr_gate.sh' ':!*_test.go' ':!*.test.ts' ':!*.test.tsx' 2>/dev/null || true
  } | grep -E '^\+[^+]' || true
)"
if printf '%s\n' "$ADDED_DIFF" | grep -qE '(/Users/[A-Za-z0-9._-]+/|AKIA[0-9A-Z]{16}|ghp_[A-Za-z0-9]{20,}|BEGIN (RSA|OPENSSH|EC) PRIVATE KEY)'; then
  echo "GATE FAIL | potential local path or secret found in added diff lines" >&2
  printf '%s\n' "$ADDED_DIFF" | grep -nE '(/Users/[A-Za-z0-9._-]+/|AKIA[0-9A-Z]{16}|ghp_[A-Za-z0-9]{20,}|BEGIN (RSA|OPENSSH|EC) PRIVATE KEY)' | head -n 5 >&2
  exit 1
fi

# 2. 按路径分类改动范围
GO_FILES="$(printf '%s\n' "$CHANGED_FILES" | grep -E '\.go$|^go\.(mod|sum)$' || true)"
SDK_FILES="$(printf '%s\n' "$CHANGED_FILES" | grep -E '^pkg/pluginsdk/|^internal/pluginhost/|plugin_bridge\.js$' || true)"
CORPUS_FILES="$(printf '%s\n' "$CHANGED_FILES" | grep -E '^internal/metainfo/|^cmd/mp-corpus/' || true)"
WEB_FILES="$(printf '%s\n' "$CHANGED_FILES" | grep -E '^web/' || true)"

RAN_SCOPES=()

# 确保 Go embed 所需的 web/dist 占位存在（干净 worktree 不阻塞 Go 校验）
ensure_web_dist_placeholder() {
  if [ ! -f web/dist/index.html ]; then
    mkdir -p web/dist/assets
    printf '<!doctype html><title>mp-neo-gate</title><script type="module" src="/assets/gate-placeholder.js"></script>\n' > web/dist/index.html
    printf '// gate placeholder\n' > web/dist/assets/gate-placeholder.js
  fi
}

# 3. Go 增量门禁（五层 DAG + go vet + 仅受影响包 -race）
if [ -n "$GO_FILES" ]; then
  ensure_web_dist_placeholder
  echo "==> [pr_gate] Go arch + vet..."
  CGO_ENABLED=0 go test -count=1 ./internal -run TestArchitecture
  CGO_ENABLED=0 go vet ./...

  # 提取改动到的主模块 Go 包（排除独立子模块 pkg/pluginsdk，兼容 macOS/Linux）
  GO_PKGS="$(
    printf '%s\n' "$GO_FILES" \
      | grep -E '\.go$' \
      | grep -v '^pkg/pluginsdk/' \
      | while IFS= read -r f; do [ -n "$f" ] && dirname "$f"; done \
      | sort -u \
      | while IFS= read -r dir; do
          if [ -d "$dir" ] && ls "$dir"/*.go >/dev/null 2>&1; then
            echo "./$dir"
          fi
        done
  )"
  if [ -n "$GO_PKGS" ]; then
    echo "==> [pr_gate] Go -race on impacted packages: $(echo "$GO_PKGS" | tr '\n' ' ')"
    # shellcheck disable=SC2086
    CGO_ENABLED=1 go test -race -p 4 -count=1 $GO_PKGS
  fi
  RAN_SCOPES+=("go-impacted")
fi

# 4. Plugin SDK 独立子模块门禁
if [ -n "$SDK_FILES" ]; then
  echo "==> [pr_gate] pkg/pluginsdk vet + race..."
  (cd pkg/pluginsdk && CGO_ENABLED=0 go vet ./... && CGO_ENABLED=1 go test -race -count=1 ./...)
  RAN_SCOPES+=("pluginsdk")
fi

# 5. NeoLex 语料门禁
if [ -n "$CORPUS_FILES" ]; then
  ensure_web_dist_placeholder
  echo "==> [pr_gate] NeoLex corpus benchmark gate..."
  CGO_ENABLED=0 go run ./cmd/mp-corpus bench --fail-on-gate --min-throughput 30000
  RAN_SCOPES+=("mp-corpus")
fi

# 6. Web 增量门禁（typecheck + 定向 vitest + build + Tailwind safelist）
if [ -n "$WEB_FILES" ]; then
  echo "==> [pr_gate] Web typecheck + targeted vitest + build..."
  # 隔离 worktree 若缺少 node_modules，自动复用主仓只读软链（避免重复下载）
  if [ ! -d web/node_modules ]; then
    GIT_COMMON_DIR="$(git rev-parse --path-format=absolute --git-common-dir 2>/dev/null || true)"
    MAIN_REPO_ROOT="${GIT_COMMON_DIR%/.git}"
    if [ -n "$MAIN_REPO_ROOT" ] && [ -d "$MAIN_REPO_ROOT/web/node_modules" ]; then
      ln -s "$MAIN_REPO_ROOT/web/node_modules" web/node_modules
    fi
  fi

  (
    cd web
    ./node_modules/.bin/tsc --noEmit

    # 仅定位受影响的前端测试文件，外加设计规范门禁（使用 if/elif 兼容 macOS Bash 3.2）
    WEB_TESTS="$(
      printf '%s\n' "$WEB_FILES" \
        | sed 's|^web/||' \
        | while IFS= read -r wf; do
            if [ -z "$wf" ]; then
              continue
            elif [[ "$wf" == *.test.ts || "$wf" == *.test.tsx ]]; then
              [ -f "$wf" ] && echo "$wf"
            elif [[ "$wf" == src/* ]]; then
              dir="$(dirname "$wf")"
              find "$dir" -maxdepth 1 \( -name '*.test.ts' -o -name '*.test.tsx' \) 2>/dev/null || true
            fi
          done | sort -u
    )"
    if [ -f src/design-system/designSystem.test.tsx ]; then
      WEB_TESTS="$(printf '%s\nsrc/design-system/designSystem.test.tsx\n' "$WEB_TESTS" | awk 'NF && !seen[$0]++')"
    fi
    if [ -n "$WEB_TESTS" ]; then
      echo "==> [pr_gate] Vitest targets: $(echo "$WEB_TESTS" | tr '\n' ' ')"
      # shellcheck disable=SC2086
      ./node_modules/.bin/vitest run $WEB_TESTS
    fi

    ./node_modules/.bin/vite build
    grep -Fq 'lg\:col-span-3' dist/assets/*.css
    grep -Fq 'lg\:col-span-9' dist/assets/*.css
    grep -Fq 'min-w-\[540px\]' dist/assets/*.css
  )
  RAN_SCOPES+=("web")
fi

SCOPE_STR="$(IFS=,; echo "${RAN_SCOPES[*]:-hygiene-only}")"
echo "GATE PASS | base=${BASE_REF} | scopes=${SCOPE_STR}"
