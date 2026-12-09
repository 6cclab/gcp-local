#!/bin/sh
# PreToolUse(Bash): refuse `gh pr create` when the branch changes the console's
# source but not pkg/console/dist. The binaries embed dist, so main would ship
# the old console (commit 9b95336 did). Checked per pull request rather than
# per commit: rebuilding dist on every commit made parallel branches conflict.
cmd=$(jq -r '.tool_input.command // empty')
printf '%s\n' "$cmd" | grep -Eq '(^|[;&|(])[[:space:]]*gh[[:space:]]+pr[[:space:]]+create' || exit 0
cd "${CLAUDE_PROJECT_DIR:-.}" || exit 0
base=$(git merge-base HEAD origin/main 2>/dev/null) || exit 0
changed=$(git diff --name-only "$base" HEAD)
printf '%s\n' "$changed" | grep -Eq '^web/(src/|index\.html|public/|vite\.config\.ts|package(-lock)?\.json)' || exit 0
printf '%s\n' "$changed" | grep -q '^pkg/console/dist/' && exit 0
echo "This branch changes the console (web/) but not pkg/console/dist, which the binaries embed. Run npm run build in web/, commit pkg/console/dist, then open the pull request." >&2
exit 2
