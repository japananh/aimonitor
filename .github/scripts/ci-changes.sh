#!/usr/bin/env bash
# Print which macOS jobs ci.yml has to run, as GITHUB_OUTPUT lines.
# usage: ci-changes.sh <event-name>
set -euo pipefail

swift=true
go_macos=true
# Only pull requests are filtered: a push to main runs everything.
if [[ $1 == pull_request ]]; then
    # HEAD is the PR merge commit, so its first parent is the base branch.
    # --no-renames lists the old path too when a file moves out of a watched one.
    files=$(git -c core.quotePath=false diff --name-only --no-renames HEAD^1 HEAD)
    if [[ -n $files ]]; then
        grep -qE '^(ui/macos/|scripts/bundle-app\.sh$|\.github/workflows/ci\.yml$|\.github/scripts/ci-changes\.sh$)' <<<"$files" || swift=false
        # Go tests read testdata, so a .md there is not docs.
        grep -qE '(^|/)testdata/' <<<"$files" || grep -qvE '^docs/|\.md$' <<<"$files" || go_macos=false
    fi
fi
echo "swift=$swift"
echo "go_macos=$go_macos"
