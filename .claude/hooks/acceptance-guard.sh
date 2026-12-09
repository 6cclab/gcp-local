#!/bin/sh
# PreToolUse(Bash): an IaC acceptance run covers one binary and sets -timeout.
# Both at once overloaded a laptop (each example holds a stack, Terraform and
# a provider), and Go's default 10-minute timeout killed runs mid-apply and
# left their stacks running.
cmd=$(jq -r '.tool_input.command // empty')
# Only the command itself, not text that mentions it (a commit message, a
# quoted argument, a heredoc): the variable among the assignments before
# `go test`, at the start of a line or after ; & | (. The checks below read
# only that command's own words.
run=$(printf '%s\n' "$cmd" | grep -Eo '(^|[;&|(])[[:space:]]*([A-Za-z_]+=[^[:space:]]*[[:space:]]+)*STACKYARD_IAC_TESTS=1[[:space:]]+([A-Za-z_]+=[^[:space:]]*[[:space:]]+)*go[[:space:]]+test[^;&|]*' | head -1)
[ -n "$run" ] || exit 0
if printf '%s\n' "$run" | grep -Eq '(^|[[:space:]])\./(cmd/)?\.\.\.([[:space:]]|$)' ||
   { printf '%s\n' "$run" | grep -q 'cmd/stackyard/gcp' && printf '%s\n' "$run" | grep -q 'cmd/stackyard/aws'; }; then
  echo "This runs the acceptance test for gcp-local and aws-local at once, which overloads the machine. Run one binary per command (./cmd/stackyard/gcp or ./cmd/stackyard/aws), and only the examples you changed (.claude/rules/acceptance.md)." >&2
  exit 2
fi
if ! printf '%s\n' "$run" | grep -Eq -- '-timeout[= ]'; then
  echo "Add -timeout (for example -timeout 30m) to the acceptance run. Go's default of 10 minutes stops it mid-apply and leaves its stacks running." >&2
  exit 2
fi
exit 0
