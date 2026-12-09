#!/bin/sh
# PostToolUse(Edit|Write): gofmt the Go file just edited. Nothing else checks
# formatting (no CI job runs gofmt), and pkg/console/clouds_test.go had drifted.
f=$(jq -r '.tool_input.file_path // empty')
case "$f" in *.go) [ -f "$f" ] && gofmt -w "$f" 2>&1 >/dev/null | head -5 >&2 ;; esac
exit 0
