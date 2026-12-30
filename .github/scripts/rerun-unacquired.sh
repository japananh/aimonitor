#!/usr/bin/env bash
# Rerun a run's failed jobs, only if every one of them never got a runner.
# usage: rerun-unacquired.sh <owner/repo> <run-id> <attempt>
set -euo pipefail

repo=$1
run_id=$2
attempt=$3
max_attempts=4

if ((attempt >= max_attempts)); then
    echo "attempt $attempt of $max_attempts: not rerunning"
    exit 0
fi

jobs=$(gh api --paginate "repos/$repo/actions/runs/$run_id/attempts/$attempt/jobs" \
    --jq '.jobs[] | select(.conclusion != "success" and .conclusion != "skipped") | [.id, (.steps | length), .name] | @tsv')
if [[ -z $jobs ]]; then
    echo "no failed job: not rerunning"
    exit 0
fi

# @tsv escapes tabs and newlines, so a job name cannot add a record or a field.
unacquired=0
while IFS=$'\t' read -r id steps name; do
    # Bash arithmetic runs commands found in its operands.
    if [[ ! $id =~ ^[0-9]+$ || ! $steps =~ ^[0-9]+$ ]]; then
        echo "skipping malformed job record"
        continue
    fi
    # A job that ran a step failed for its own reason, whatever its annotations say.
    if ((steps > 0)); then
        echo "$name ran and failed: not rerunning"
        exit 0
    fi
    notes=$(gh api --paginate "repos/$repo/check-runs/$id/annotations" --jq '.[].message')
    if [[ $notes != *"was not acquired by Runner"* ]]; then
        echo "$name failed for another reason: not rerunning"
        exit 0
    fi
    echo "$name never got a runner"
    unacquired=$((unacquired + 1))
done <<<"$jobs"

if ((unacquired == 0)); then
    echo "no valid failed job: not rerunning"
    exit 0
fi

gh run rerun "$run_id" --failed --repo "$repo"
