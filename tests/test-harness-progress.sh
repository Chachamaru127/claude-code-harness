#!/bin/bash
# tests/test-harness-progress.sh
# Phase 65.4.1 - harness-progress skill + progress-snapshot.v1 の機械検証
#
# 検証ケース (Plans.md §65.4.1 DoD a-d):
#   (a) skills/harness-progress/SKILL.md 存在 + 必須 frontmatter
#   (b) progress-snapshot.v1 schema が JSON Schema として valid
#   (c) Plans.md fixture から cc:WIP / cc:TODO / cc:完了 件数を反映
#   (d) 各 status 含む fixture Plans.md で snapshot HTML が正しい % 表示

set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

SKILL_MD="$ROOT_DIR/skills/harness-progress/SKILL.md"
SCHEMA="$ROOT_DIR/skills/harness-progress/schemas/progress-snapshot.v1.schema.json"
SNAPSHOT_SCRIPT="$ROOT_DIR/scripts/progress-snapshot.sh"
RENDER_SCRIPT="$ROOT_DIR/scripts/render-html.sh"
TEMPLATE="$ROOT_DIR/templates/html/progress.html.template"

PASS=0
FAIL=0
FAIL_MESSAGES=()

# 既存ケースは日本語テンプレートの文言を検証するため ja に固定する (repo の config は en)
export CONFIG_FILE="/nonexistent/.claude-code-harness.config.yaml"
export CLAUDE_CODE_HARNESS_LANG=ja

pass() { PASS=$((PASS + 1)); echo "✓ $1"; }
fail() { FAIL=$((FAIL + 1)); FAIL_MESSAGES+=("$1"); echo "✗ $1" >&2; }

# ============================================================
# (a) SKILL.md 存在 + frontmatter
# ============================================================

if [[ -f "$SKILL_MD" ]]; then
  pass "(a) skills/harness-progress/SKILL.md exists"
else
  fail "(a) SKILL.md missing"
  echo "PASS=$PASS FAIL=$FAIL"; exit 1
fi

if grep -q "^name: harness-progress" "$SKILL_MD"; then
  pass "(a) SKILL.md frontmatter: name = harness-progress"
else
  fail "(a) SKILL.md frontmatter name missing"
fi

# docs/cognitive-load-surfaces.md は `/harness-progress` を発注者が打つ
# コマンドとして記載しており、frontmatter にも argument-hint がある。
# user-invocable: false だとその導線が成立しないため true を pin する
# (Phase 127.3。plan-brief / accept 側は各 skill のテストが同じ pin を持つ)
if grep -q "^user-invocable: true" "$SKILL_MD"; then
  pass "(a) SKILL.md frontmatter: user-invocable = true (発注者が /harness-progress で起動できる)"
else
  fail "(a) SKILL.md frontmatter missing 'user-invocable: true'"
fi

if grep -q "^description:" "$SKILL_MD" && grep -q "^description-en:" "$SKILL_MD"; then
  pass "(a) SKILL.md has both description + description-en (i18n gate)"
else
  fail "(a) SKILL.md missing description / description-en"
fi

# i18n consistency: description == description-en (literal match)
DESC_JA="$(awk '/^description:/{sub(/^description: */, ""); gsub(/^"|"$/, ""); print; exit}' "$SKILL_MD")"
DESC_EN="$(awk '/^description-en:/{sub(/^description-en: */, ""); gsub(/^"|"$/, ""); print; exit}' "$SKILL_MD")"
if [[ "$DESC_JA" == "$DESC_EN" ]]; then
  pass "(a) description == description-en (i18n gate compatible)"
else
  fail "(a) description and description-en differ (i18n gate may fail)"
fi

# ============================================================
# (b) JSON Schema validity
# ============================================================

if [[ -f "$SCHEMA" ]]; then
  pass "(b) schema file exists"
else
  fail "(b) schema file missing"
fi

# JSON parse + JSON Schema field presence
if jq -e '
  ."$schema" == "https://json-schema.org/draft/2020-12/schema" and
  .title == "progress-snapshot.v1" and
  (.required | type == "array") and
  (.properties.schema.const == "progress-snapshot.v1") and
  (.properties.progress_pct.minimum == 0) and
  (.properties.progress_pct.maximum == 100)
' "$SCHEMA" >/dev/null 2>&1; then
  pass "(b) schema is valid JSON Schema 2020-12 with progress-snapshot.v1 contract"
else
  fail "(b) schema validation failed"
fi

# ============================================================
# (c)(d) Fixture Plans.md → snapshot → HTML
# ============================================================

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/test-progress.XXXXXX")"
trap 'rm -rf "$TMP_DIR"' EXIT

# Case 1: 各 status 含む fixture (TODO 2 / WIP 1 / 完了 1 = 計 4、25%)
FIXTURE1="$TMP_DIR/plans1-mixed.md"
cat > "$FIXTURE1" <<'PLANS'
# Plans

| Task | 内容 | DoD | Depends | Status |
|------|------|-----|---------|--------|
| 99.1.1 | 最初のテスト task | DoD T-001 | - | cc:完了 [a1b2c3d] |
| 99.1.2 | 進行中の task | DoD T-002 | - | cc:WIP |
| 99.1.3 | 未着手 task A | DoD T-003 | - | cc:TODO |
| 99.1.4 | 未着手 task B | DoD T-004 | - | cc:TODO |
PLANS

SNAP1="$TMP_DIR/snap1.json"
bash "$SNAPSHOT_SCRIPT" --plans "$FIXTURE1" --project "case1" > "$SNAP1"

# Schema validation: snapshot is parseable + has expected fields
if jq -e '
  .schema == "progress-snapshot.v1" and
  .project == "case1" and
  .progress_pct == 25 and
  (.todo_tasks | length == 2) and
  (.wip_tasks | length == 1) and
  (.done_tasks | length == 1) and
  (.done_tasks[0].commit == "a1b2c3d")
' "$SNAP1" >/dev/null 2>&1; then
  pass "(c) Case 1 (TODO=2 / WIP=1 / 完了=1): counts and 25% correct"
else
  fail "(c) Case 1: snapshot incorrect. content: $(cat "$SNAP1")"
fi

if jq -e '.current_task | test("進行中の task")' "$SNAP1" >/dev/null; then
  pass "(c) Case 1: current_task = WIP の最初の項目"
else
  fail "(c) Case 1: current_task wrong"
fi

# Render to HTML
HTML1="$TMP_DIR/html1.html"
if bash "$RENDER_SCRIPT" --template progress --data "$SNAP1" --out "$HTML1" 2>"$TMP_DIR/r1-stderr.txt"; then
  pass "(d) Case 1: HTML render exit 0"
else
  fail "(d) Case 1: render failed. stderr: $(cat "$TMP_DIR/r1-stderr.txt")"
fi

if grep -q "25%" "$HTML1" && grep -q ">1</strong>件 完了" "$HTML1" && grep -q ">2</strong>件 未着手" "$HTML1"; then
  pass "(d) Case 1: HTML contains 25%, '1件 完了', '2件 未着手'"
else
  fail "(d) Case 1: HTML missing expected count display"
fi

HTML1_EN="$TMP_DIR/html1-en.html"
CLAUDE_CODE_HARNESS_LANG=en bash "$RENDER_SCRIPT" --template progress --data "$SNAP1" --out "$HTML1_EN" 2>"$TMP_DIR/r1-en-stderr.txt"
if grep -q '<html lang="en">' "$HTML1_EN" && grep -q ">1</strong> done" "$HTML1_EN" \
  && grep -q "Tasks complete" "$HTML1_EN" && ! grep -q "タスク完了率\|現在のタスク\|この artifact の根拠" "$HTML1_EN"; then
  pass "(d) Case 1: i18n.language=en renders progress.en.html.template"
else
  fail "(d) Case 1: English render missing or still Japanese. stderr: $(cat "$TMP_DIR/r1-en-stderr.txt")"
fi

# Case 2: 全 完了 (100%)
FIXTURE2="$TMP_DIR/plans2-all-done.md"
cat > "$FIXTURE2" <<'PLANS'
# Plans

| Task | 内容 | DoD | Depends | Status |
|------|------|-----|---------|--------|
| 1 | task 1 | dod | - | cc:完了 [aaaaaaa] |
| 2 | task 2 | dod | - | cc:done [bbbbbbb] |
PLANS

SNAP2="$TMP_DIR/snap2.json"
bash "$SNAPSHOT_SCRIPT" --plans "$FIXTURE2" --project "case2" > "$SNAP2"

if jq -e '.progress_pct == 100 and [.done_tasks[].commit] == ["aaaaaaa", "bbbbbbb"] and .current_task == ""' "$SNAP2" >/dev/null; then
  pass "(c) Case 2 (all done): both marker forms retain their commit hashes"
else
  fail "(c) Case 2: incorrect"
fi

# Case 3: タスクゼロ (0%)
FIXTURE3="$TMP_DIR/plans3-empty.md"
cat > "$FIXTURE3" <<'PLANS'
# Plans

| Task | 内容 | DoD | Depends | Status |
|------|------|-----|---------|--------|
PLANS

SNAP3="$TMP_DIR/snap3.json"
bash "$SNAPSHOT_SCRIPT" --plans "$FIXTURE3" --project "case3" > "$SNAP3"

if jq -e '.progress_pct == 0 and (.todo_tasks | length == 0) and (.wip_tasks | length == 0) and (.done_tasks | length == 0)' "$SNAP3" >/dev/null; then
  pass "(c) Case 3 (empty Plans.md): progress_pct=0, all arrays empty"
else
  fail "(c) Case 3: incorrect"
fi

# Case 4: pm:* status は無視 (TODO/WIP/完了 のみカウント)
FIXTURE4="$TMP_DIR/plans4-pm-mixed.md"
cat > "$FIXTURE4" <<'PLANS'
# Plans

| Task | 内容 | DoD | Depends | Status |
|------|------|-----|---------|--------|
| 1 | task 1 | dod | - | cc:完了 [aaaaaaa] |
| 2 | task 2 | dod | - | pm:依頼中 |
| 3 | task 3 | dod | - | pm:確認済 |
| 4 | task 4 | dod | - | cc:TODO |
| 5 | task 5 | dod | - | pm:requested |
| 6 | task 6 | dod | - | pm:approved |
PLANS

SNAP4="$TMP_DIR/snap4.json"
bash "$SNAPSHOT_SCRIPT" --plans "$FIXTURE4" --project "case4" > "$SNAP4"

if jq -e '.progress_pct == 50 and (.done_tasks | length == 1) and (.todo_tasks | length == 1) and (.wip_tasks | length == 0)' "$SNAP4" >/dev/null; then
  pass "(c) Case 4 (pm:* mixed): pm:* ignored, 50% (1/2) calculated correctly"
else
  fail "(c) Case 4: incorrect. snapshot: $(cat "$SNAP4")"
fi

# ============================================================
# Phase 136.2: writing_lint_pending (承認待ちキュー表示)
# ============================================================

# (c) schema additive: writing_lint_pending は required に無い optional field
if jq -e '
  (.properties.writing_lint_pending.type == "array") and
  (.required | index("writing_lint_pending") == null)
' "$SCHEMA" >/dev/null 2>&1; then
  pass "(c) schema: writing_lint_pending is additive (optional array, not in required[])"
else
  fail "(c) schema: writing_lint_pending missing or incorrectly marked required"
fi

# (a) pending fixture → snapshot → HTML に approve コマンド文字列が出る
PROPOSALS_PENDING="$TMP_DIR/proposals-pending.jsonl"
cat > "$PROPOSALS_PENDING" <<'JSONL'
{"id": "wl-fixture-1", "pattern": "以下の点をご確認ください", "good": "本題から直接書く", "status": "pending"}
JSONL

SNAP5="$TMP_DIR/snap5.json"
bash "$SNAPSHOT_SCRIPT" --plans "$FIXTURE1" --project "case5" \
  --writing-lint-proposals "$PROPOSALS_PENDING" > "$SNAP5"

if jq -e '
  (.writing_lint_pending | length == 1) and
  (.writing_lint_pending[0].approve_command == "scripts/writing-rule-approve.sh --id wl-fixture-1") and
  (.writing_lint_pending[0].pending_count == 1)
' "$SNAP5" >/dev/null 2>&1; then
  pass "(a) Case 5: snapshot writing_lint_pending has 1 item with correct approve_command"
else
  fail "(a) Case 5: snapshot incorrect. content: $(cat "$SNAP5")"
fi

HTML5="$TMP_DIR/html5.html"
bash "$RENDER_SCRIPT" --template progress --data "$SNAP5" --out "$HTML5" 2>"$TMP_DIR/r5-stderr.txt"

if grep -qF "scripts/writing-rule-approve.sh --id wl-fixture-1" "$HTML5"; then
  pass "(a) Case 5: rendered HTML contains the copy-paste approve command string"
else
  fail "(a) Case 5: rendered HTML missing approve command string"
fi

if grep -q "ボタンではありません" "$HTML5"; then
  pass "(a) Case 5: rendered HTML notes it is not a clickable button"
else
  fail "(a) Case 5: rendered HTML missing the 'not a button' notice"
fi

# (b) pending 0 件 → セクション非表示 (見出し・行が出ない)
PROPOSALS_EMPTY="$TMP_DIR/proposals-empty.jsonl"
: > "$PROPOSALS_EMPTY"

SNAP6="$TMP_DIR/snap6.json"
bash "$SNAPSHOT_SCRIPT" --plans "$FIXTURE1" --project "case6" \
  --writing-lint-proposals "$PROPOSALS_EMPTY" > "$SNAP6"

if jq -e '.writing_lint_pending | length == 0' "$SNAP6" >/dev/null 2>&1; then
  pass "(b) Case 6: snapshot writing_lint_pending is empty array when no pending proposals"
else
  fail "(b) Case 6: snapshot writing_lint_pending not empty. content: $(cat "$SNAP6")"
fi

HTML6="$TMP_DIR/html6.html"
bash "$RENDER_SCRIPT" --template progress --data "$SNAP6" --out "$HTML6" 2>"$TMP_DIR/r6-stderr.txt"

if grep -q 'class="wl-row"' "$HTML6" || grep -q "承認待ちの表現ルール" "$HTML6"; then
  fail "(b) Case 6: rendered HTML shows the pending queue section despite 0 pending items"
else
  pass "(b) Case 6: rendered HTML hides the pending queue section (no wl-row / heading text)"
fi

# ============================================================
# Phase 140.2: deferred_ops_pending (保留中の削除操作キュー表示)
# ============================================================

# (c) schema additive: deferred_ops_pending は required に無い optional field
if jq -e '
  (.properties.deferred_ops_pending.type == "array") and
  (.required | index("deferred_ops_pending") == null)
' "$SCHEMA" >/dev/null 2>&1; then
  pass "(c) schema: deferred_ops_pending is additive (optional array, not in required[])"
else
  fail "(c) schema: deferred_ops_pending missing or incorrectly marked required"
fi

# (a) pending fixture → snapshot → HTML に approve コマンド文字列が出る
DEFERRED_FIXTURE="$TMP_DIR/deferred-ops.jsonl"
cat > "$DEFERRED_FIXTURE" <<'JSONL'
{"id": "abc123def456", "timestamp": "2026-08-31T00:00:00Z", "command": "cd /tmp/x && rm -rf ./build/*", "rule_id": "R05:confirm-rm-rf", "policy": "defer", "reason": "backstop", "status": "pending"}
{"id": "eeee00001111", "timestamp": "2026-08-31T00:01:00Z", "command": "rm -rf ./dist/*", "rule_id": "R05:confirm-rm-rf", "policy": "defer", "reason": "backstop", "status": "consumed"}
JSONL

SNAP7="$TMP_DIR/snap7.json"
bash "$SNAPSHOT_SCRIPT" --plans "$FIXTURE1" --project "case7" \
  --deferred-ops "$DEFERRED_FIXTURE" > "$SNAP7"

if jq -e '
  (.deferred_ops_pending | length == 1) and
  (.deferred_ops_pending[0].id == "abc123def456") and
  (.deferred_ops_pending[0].approve_command == "bin/harness deferred approve abc123def456") and
  (.deferred_ops_pending[0].pending_count == 1)
' "$SNAP7" >/dev/null 2>&1; then
  pass "(a) Case 7: snapshot deferred_ops_pending has only pending items with approve_command"
else
  fail "(a) Case 7: snapshot incorrect. content: $(cat "$SNAP7")"
fi

HTML7="$TMP_DIR/html7.html"
bash "$RENDER_SCRIPT" --template progress --data "$SNAP7" --out "$HTML7" 2>"$TMP_DIR/r7-stderr.txt"

if grep -qF "bin/harness deferred approve abc123def456" "$HTML7"; then
  pass "(a) Case 7: rendered HTML contains the copy-paste deferred approve command"
else
  fail "(a) Case 7: rendered HTML missing deferred approve command string"
fi

# (b) pending 0 件 (consumed のみ) → セクション非表示
DEFERRED_EMPTY="$TMP_DIR/deferred-ops-empty.jsonl"
printf '{"id": "eeee00001111", "status": "consumed", "command": "x"}\n' > "$DEFERRED_EMPTY"

SNAP8="$TMP_DIR/snap8.json"
bash "$SNAPSHOT_SCRIPT" --plans "$FIXTURE1" --project "case8" \
  --deferred-ops "$DEFERRED_EMPTY" > "$SNAP8"

if jq -e '.deferred_ops_pending | length == 0' "$SNAP8" >/dev/null 2>&1; then
  pass "(b) Case 8: snapshot deferred_ops_pending is empty when nothing is pending"
else
  fail "(b) Case 8: snapshot deferred_ops_pending not empty. content: $(cat "$SNAP8")"
fi

HTML8="$TMP_DIR/html8.html"
bash "$RENDER_SCRIPT" --template progress --data "$SNAP8" --out "$HTML8" 2>"$TMP_DIR/r8-stderr.txt"

if grep -q 'class="do-row"' "$HTML8" || grep -q "保留中の削除操作" "$HTML8"; then
  fail "(b) Case 8: rendered HTML shows the deferred-ops section despite 0 pending items"
else
  pass "(b) Case 8: rendered HTML hides the deferred-ops section when nothing is pending"
fi

# fixture 無し (default path 不在) でも snapshot は落ちず [] fallback
SNAP9="$TMP_DIR/snap9.json"
bash "$SNAPSHOT_SCRIPT" --plans "$FIXTURE1" --project "case9" > "$SNAP9"
if jq -e '.deferred_ops_pending | length == 0' "$SNAP9" >/dev/null 2>&1; then
  pass "(b) Case 9: missing deferred-ops file falls back to empty array"
else
  fail "(b) Case 9: missing deferred-ops file did not fall back. content: $(cat "$SNAP9")"
fi

# ============================================================
# 共通: missing Plans.md → exit 1
# ============================================================

if bash "$SNAPSHOT_SCRIPT" --plans "/nonexistent/Plans.md" --project "x" >/dev/null 2>"$TMP_DIR/missing-stderr.txt"; then
  fail "missing Plans.md: expected exit 1"
else
  pass "missing Plans.md: exit 1 as expected"
fi

if grep -q "Plans.md not found" "$TMP_DIR/missing-stderr.txt"; then
  pass "missing Plans.md: stderr contains 'Plans.md not found'"
else
  fail "missing Plans.md: stderr missing expected text"
fi

# ============================================================
# 共通: missing args → exit 2
# ============================================================

if bash "$SNAPSHOT_SCRIPT" --plans Plans.md >/dev/null 2>&1; then
  fail "missing --project: expected exit 2"
else
  pass "missing --project: exit non-zero as expected"
fi

# ============================================================
# Result
# ============================================================

echo ""
echo "============================================================"
echo "Test Summary (test-harness-progress.sh)"
echo "============================================================"
echo "PASS: $PASS"
echo "FAIL: $FAIL"

if [[ $FAIL -gt 0 ]]; then
  echo ""
  echo "Failed tests:"
  for msg in "${FAIL_MESSAGES[@]}"; do
    echo "  - $msg"
  done
  exit 1
fi

exit 0
