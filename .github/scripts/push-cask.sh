#!/usr/bin/env bash
# Commit a released cask into a checkout of the Homebrew tap and push it.
# usage: push-cask.sh <cask-file> <tap-dir> <tag>
set -euo pipefail

cask=$1
tap=$2
tag=$3
dest=$tap/Casks/aimonitor.rb

version_of() { sed -n 's/^ *version "\(.*\)"$/\1/p' "$1"; }

new=$(version_of "$cask")
if [[ $new != "${tag#v}" ]]; then
    echo "cask has version '$new' but the tag is $tag" >&2
    exit 1
fi

# Publishing an old draft late must not downgrade the tap.
if [[ -f $dest ]]; then
    old=$(version_of "$dest")
    if [[ $(printf '%s\n%s\n' "$old" "$new" | sort -V | tail -n 1) != "$new" ]]; then
        echo "tap already has $old, newer than $new: not pushing"
        exit 0
    fi
fi

mkdir -p "$tap/Casks"
cp "$cask" "$dest"
git -C "$tap" add Casks/aimonitor.rb
if git -C "$tap" diff --cached --quiet; then
    echo "tap is already up to date"
    exit 0
fi
git -C "$tap" \
    -c user.name='github-actions[bot]' \
    -c user.email='41898282+github-actions[bot]@users.noreply.github.com' \
    commit -m "Brew cask update for aimonitor version $tag"
git -C "$tap" push
