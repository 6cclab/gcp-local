#!/bin/sh
# SessionStart: say when web/node_modules is older than package-lock.json. A
# stale install once lacked CodeMirror and Tailwind, and the console build
# failed on missing modules. It only warns; npm ci is left to whoever needs it.
dir=${CLAUDE_PROJECT_DIR:-.}/web
[ -f "$dir/package-lock.json" ] || exit 0
if [ ! -f "$dir/node_modules/.package-lock.json" ]; then
  echo "web/node_modules is missing. Run npm ci in web/ before working on the console."
elif [ "$dir/package-lock.json" -nt "$dir/node_modules/.package-lock.json" ]; then
  echo "web/node_modules is older than web/package-lock.json. Run npm ci in web/ before working on the console."
fi
exit 0
