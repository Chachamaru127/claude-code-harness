#!/bin/bash
# test-harness-loop-flow.sh
# harness-loop flow.md の contract_path / reviewer_profile / advisor 導線の回帰テスト

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_ROOT="$(dirname "${SCRIPT_DIR}")"
FLOW_FILE="${PROJECT_ROOT}/skills/harness-loop/references/flow.md"
SCRIPT_PATH_SURFACES=(
  "${PROJECT_ROOT}/skills/harness-work/SKILL.md"
  "${PROJECT_ROOT}/skills-codex/harness-work/SKILL.md"
  "${PROJECT_ROOT}/skills-codex/harness-loop/SKILL.md"
  "${PROJECT_ROOT}/codex/.codex/skills/harness-work/SKILL.md"
  "${PROJECT_ROOT}/codex/.codex/skills/harness-loop/SKILL.md"
  "${PROJECT_ROOT}/.agents/skills/harness-work/SKILL.md"
  "${PROJECT_ROOT}/.agents/skills/harness-loop/SKILL.md"
  "${PROJECT_ROOT}/opencode/skills/harness-work/SKILL.md"
  "${PROJECT_ROOT}/opencode/skills/harness-loop/SKILL.md"
)

fail() {
  echo "FAIL: $1" >&2
  exit 1
}

[ -f "${FLOW_FILE}" ] || fail "flow.md が見つかりません"

# Execute the shipped pickup step from a host project, not the plugin directory.
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT
pickup() (
  cd "$TMP_DIR"
  export HARNESS_PLUGIN_ROOT="$PROJECT_ROOT"
  awk '/^### Step 1:/{step=1} step && /^```bash$/{code=1; next} code && /^```$/{exit} code' "$FLOW_FILE" > pickup.sh
  bash -eu -c 'source ./pickup.sh; printf "%s" "${task_id:-}"'
)
cat > "$TMP_DIR/Plans.md" <<'EOF'
<!-- Add tasks with cc:wip here. -->
| `cc:todo` / `cc:TODO` | Not started | Impl |
| Example | Meaning | Owner | Notes | Status |
| EXAMPLE | legend only | - | - | cc:wip |
<!-- retired rows:
| Task | Content | DoD | Depends | Status |
| 1 | old | - | - | cc:todo |
-->
```markdown
| ID | Task | DoD | Depends | Status |
| 2 | example | - | - | cc:wip |
```
| Task | Content | DoD | Depends | Status |
|------|---------|-----|---------|--------|
| 3 | cc:wip | cc:todo | - | cc:done [abc1234] |
| 4 | not a protocol value | - | - | cc:todo-later |
EOF
[ -z "$(pickup)" ] || fail 'picked a task from marker prose or an inactive row'
for marker in cc:todo cc:wip cc:TODO cc:WIP; do
  cp "$TMP_DIR/Plans.md" "$TMP_DIR/inactive.md"
  printf '| T-5.1 | first | check A \\| B | - | %s |\n| 6 | second | - | - | cc:todo |\n' "$marker" >> "$TMP_DIR/Plans.md"
  [ "$(pickup)" = 'T-5.1' ] || fail "did not extract the first task ID for $marker"
  mv "$TMP_DIR/inactive.md" "$TMP_DIR/Plans.md"
done

grep -q 'CONTRACT_PATH=".claude/state/contracts/${task_id}.sprint-contract.json"' "${FLOW_FILE}" \
  || fail "Step 2 に CONTRACT_PATH 初期化がありません"

if grep -q 'task_contract_path' "${FLOW_FILE}"; then
  fail "flow.md に削除済みの task_contract_path 参照が残っています"
fi

grep -q 'REVIEWER_PROFILE=$(jq -r '\''\.review\.reviewer_profile // "static"'\'' "${CONTRACT_PATH}"' "${FLOW_FILE}" \
  || fail "reviewer_profile 読み取りが CONTRACT_PATH を参照していません"

grep -q 'generate-browser-review-artifact.sh" "${CONTRACT_PATH}"' "${FLOW_FILE}" \
  || fail "browser profile 分岐が CONTRACT_PATH を使っていません"

grep -q '### Step 4.5: Advisor consult（必要時のみ）' "${FLOW_FILE}" \
  || fail "advisor consult ステップがありません"

grep -q 'bash "${HARNESS_PLUGIN_ROOT}/scripts/run-advisor-consultation.sh" \\' "${FLOW_FILE}" \
  || fail "advisor consultation wrapper の呼び出しがありません"

if grep -Eq '(^|[[:space:]`"])scripts/(generate-sprint-contract|enrich-sprint-contract|ensure-sprint-contract-ready|detect-review-plateau|run-advisor-consultation)\.(js|sh)' "${FLOW_FILE}"; then
  fail "plugin bundle root を通さない bare scripts/ 呼び出しが残っています"
fi

for surface in "${SCRIPT_PATH_SURFACES[@]}"; do
  [ -f "${surface}" ] || continue
  if grep -Eq 'node scripts/(generate-sprint-contract)\.js|bash scripts/(codex-companion|auto-checkpoint|review-ai-residuals)\.sh|bash\("scripts/|&& scripts/|`scripts/(enrich-sprint-contract|ensure-sprint-contract-ready|run-contract-review-checks|write-review-result|review-ai-residuals)\.sh`' "${surface}"; then
    fail "${surface#${PROJECT_ROOT}/} に plugin bundle root を通さない bare scripts/ 呼び出しが残っています"
  fi
done

grep -q 'PLAN` / `CORRECTION` は次の executor prompt 先頭に advice を入れて再実行' "${FLOW_FILE}" \
  || fail "PLAN / CORRECTION の説明がありません"

grep -q '同じ `trigger_hash` は 1 回だけ相談する' "${FLOW_FILE}" \
  || fail "trigger_hash による重複抑止の説明がありません"

echo "test-harness-loop-flow: ok"
