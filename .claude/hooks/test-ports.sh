#!/bin/sh
# PreToolUse(Bash): refuse `go test` while something already listens on this
# run's gcp-local test ports. A stack left over from an earlier run answers in
# place of the new one, or makes it fail with "address already in use"; that
# happened in four sessions. Ranges as testPortBase in
# cmd/stackyard/gcp/e2e_helpers_test.go. Playwright checks its own ports
# (web/e2e/setup.ts), and aws-local tests take free ports.
cmd=$(jq -r '.tool_input.command // empty')
printf '%s\n' "$cmd" | grep -Eq '(^|[;&|(]|then|do)[[:space:]]*([A-Z_]+=[^[:space:]]*[[:space:]]+)*go[[:space:]]+test([[:space:]]|$)' || exit 0
offset=$(printf '%s\n' "$cmd" | sed -n 's/.*TEST_PORT_OFFSET=\([0-9][0-9]*\).*/\1/p' | head -1)
[ -n "$offset" ] || offset=${TEST_PORT_OFFSET:-0}
if [ "$offset" -ge 45 ] && [ "$offset" -lt 55 ]; then lo=$((10000 + (offset - 45) * 1000)); else lo=$((20000 + offset * 1000)); fi
hi=$((lo + 999))
busy=$(lsof -nP -iTCP -sTCP:LISTEN 2>/dev/null | awk -v lo="$lo" -v hi="$hi" 'NR > 1 {
  n = split($9, a, ":"); p = a[n] + 0
  if (p >= lo && p <= hi) print $1 " (pid " $2 ") on " p }' | sort -u | head -5)
[ -z "$busy" ] && exit 0
{
  echo "gcp-local test ports $lo-$hi (TEST_PORT_OFFSET=$offset) are in use, probably by a stack an earlier test left running:"
  printf '%s\n' "$busy" | sed 's/^/  /'
  echo "If these are leftover test stacks, kill them and run the tests again. Don't switch to another offset and leave them running."
} >&2
exit 2
