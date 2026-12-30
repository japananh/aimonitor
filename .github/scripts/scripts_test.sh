#!/usr/bin/env bash
# Local tests for the scripts in this directory: bash .github/scripts/scripts_test.sh
set -u

here=$(cd "$(dirname "$0")" && pwd)
t=$(mktemp -d) || exit 1
trap 'rm -rf "$t"' EXIT
rc=0

expect() { # <name> <want> <got>
    if [[ $3 == *"$2"* ]]; then
        echo "ok   $1"
    else
        echo "FAIL $1: want '$2', got:"
        printf '%s\n' "$3" | sed 's/^/    /'
        rc=1
    fi
}

# --- rerun-unacquired.sh: a stub gh serves jobs and annotations from files.
mkdir "$t/bin"
cat >"$t/bin/gh" <<'STUB'
#!/usr/bin/env bash
if [[ "$1 $2" == "run rerun" ]]; then
    echo "RERUN $*"
    exit 0
fi
filter=${!#}
case $3 in
    */jobs) jq -r "$filter" "$FIX/jobs.json" ;;
    */annotations) id=${3%/annotations}; jq -r "$filter" "$FIX/${id##*/}.json" ;;
    *) exit 1 ;;
esac
STUB
chmod +x "$t/bin/gh"

lost='The job was not acquired by Runner of type hosted even after multiple attempts'
job() { echo "{\"id\":$1,\"name\":\"job $1\",\"conclusion\":\"$2\",\"steps\":$3}"; }
jobs() { local IFS=,; echo "{\"jobs\":[$*]}" >"$t/jobs.json"; }
note() { echo "[{\"message\":\"$2\"}]" >"$t/$1.json"; }
rerun() { FIX=$t PATH="$t/bin:$PATH" bash "$here/rerun-unacquired.sh" o/r 9 "$1" 2>&1; }

note 1 "$lost"
note 2 "$lost"
note 3 "Process completed with exit code 1."
ran='[{"name":"go test"}]'

jobs "$(job 1 cancelled '[]')" "$(job 2 failure '[]')" "$(job 4 success "$ran")" "$(job 5 skipped '[]')"
expect "all unacquired" "RERUN run rerun 9 --failed --repo o/r" "$(rerun 1)"
expect "third attempt still reruns" "RERUN" "$(rerun 3)"
expect "fourth attempt stops" "attempt 4 of 4: not rerunning" "$(rerun 4)"
jobs "$(job 1 cancelled '[]')" "$(job 3 failure "$ran")"
expect "a real failure beside it" "job 3 ran and failed: not rerunning" "$(rerun 1)"
jobs "$(job 1 failure "$ran")"
expect "a step ran despite the message" "ran and failed: not rerunning" "$(rerun 1)"
jobs "$(job 3 cancelled '[]')"
expect "cancelled for another reason" "failed for another reason" "$(rerun 1)"
note 6 'Canceling since a higher priority waiting request for ci-1 exists'
jobs "$(job 6 cancelled '[]')"
expect "cancelled by concurrency" "failed for another reason" "$(rerun 1)"
jobs "$(job 4 success "$ran")"
expect "nothing failed" "no failed job" "$(rerun 1)"

# A job name comes from the PR, so it must never reach bash arithmetic.
evil=$'build\n1 id[$(touch${IFS}'$t$'/pwned)] y\t$(touch${IFS}'$t'/pwned)'
jq -n --arg n "$evil" '{jobs: [{id: 1, name: $n, conclusion: "failure", steps: []}]}' >"$t/jobs.json"
out=$(rerun 1)
expect "malicious job name is one record" "RERUN" "$out"
expect "malicious job name runs nothing" "absent" "$([[ -e $t/pwned ]] && echo created || echo absent)"
jq -n --arg id "id[\$(touch $t/pwned)]" '{jobs: [{id: $id, name: "x", conclusion: "failure", steps: []}]}' >"$t/jobs.json"
out=$(rerun 1)
expect "non-numeric id is skipped" "skipping malformed job record" "$out"
expect "non-numeric id runs nothing" "absent" "$([[ -e $t/pwned ]] && echo created || echo absent)"
jobs "$(job 1 failure null | sed 's/"id":1/"id":"a"/')" "$(job 2 cancelled null | sed 's/"id":2/"id":"b"/')"
out=$(rerun 1)
expect "all records invalid" "no valid failed job: not rerunning" "$out"
expect "all records invalid: no rerun" "absent" "$([[ $out == *RERUN* ]] && echo rerun || echo absent)"

# --- ci-changes.sh: a merge commit shaped like a pull request checkout.
repo=$t/repo
git init -q -b main "$repo"
g() { git -C "$repo" -c user.name=t -c user.email=t@invalid -c commit.gpgsign=false -c core.hooksPath=/dev/null "$@"; }
mkdir -p "$repo/ui/macos" "$repo/docs" "$repo/scripts"
echo a >"$repo/ui/macos/A.swift"
g add -A && g commit -qm base

changes() { # <event> <path...>: "swift=.. go_macos=.." for a PR touching those paths
    local event=$1 p
    shift
    g checkout -q -B pr main
    for p in "$@"; do
        mkdir -p "$repo/$(dirname "$p")"
        echo change >>"$repo/$p"
    done
    g add -A && g commit -qm pr
    g checkout -q -B merge main && g merge -q --no-ff -m merge pr
    (cd "$repo" && bash "$here/ci-changes.sh" "$event" | tr '\n' ' ')
}

expect "docs only" "swift=false go_macos=false" "$(changes pull_request docs/a.md README.md docs/p.png)"
expect "go only" "swift=false go_macos=true" "$(changes pull_request internal/a.go)"
expect "go and docs" "swift=false go_macos=true" "$(changes pull_request internal/a.go docs/a.md)"
expect "go testdata is not docs" "go_macos=true" "$(changes pull_request internal/x/testdata/golden.md)"
expect "swift source" "swift=true go_macos=true" "$(changes pull_request ui/macos/A.swift)"
expect "bundle script" "swift=true go_macos=true" "$(changes pull_request scripts/bundle-app.sh)"
expect "ci.yml" "swift=true go_macos=true" "$(changes pull_request .github/workflows/ci.yml)"
expect "push runs all" "swift=true go_macos=true" "$(changes push docs/a.md)"
g checkout -q -B pr main && mkdir -p "$repo/docs" && g mv ui/macos/A.swift docs/A.swift && g commit -qm move
g checkout -q -B merge main && g merge -q --no-ff -m merge pr
expect "file moved out of ui/macos" "swift=true" "$(cd "$repo" && bash "$here/ci-changes.sh" pull_request)"

# --- push-cask.sh: a bare repository stands in for the tap.
git init -q --bare -b main "$t/tap.git"
git clone -q "$t/tap.git" "$t/tap" 2>/dev/null
git -C "$t/tap" config commit.gpgsign false
git -C "$t/tap" config core.hooksPath /dev/null
cask() { printf 'cask "aimonitor" do\n  version "%s"\nend\n' "$1" >"$t/cask.rb"; }
push() { bash "$here/push-cask.sh" "$t/cask.rb" "$t/tap" "$1" 2>&1; }
tap_log() { git -C "$t/tap.git" log --format=%s main; }

cask 1.1.9
push v1.1.9 >/dev/null
expect "first push" "Brew cask update for aimonitor version v1.1.9" "$(tap_log)"
cask 1.1.10
push v1.1.10 >/dev/null
expect "1.1.10 is newer than 1.1.9" 'version "1.1.10"' "$(git -C "$t/tap.git" show main:Casks/aimonitor.rb)"
expect "same cask again" "already up to date" "$(push v1.1.10)"
cask 1.1.9
expect "no downgrade" "not pushing" "$(push v1.1.9)"
expect "tag mismatch" "but the tag is v2.0.0" "$(push v2.0.0)"

if ((rc == 0)); then echo PASS; else echo FAIL; fi
exit "$rc"
