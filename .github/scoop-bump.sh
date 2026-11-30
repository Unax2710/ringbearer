#!/bin/sh
# Points the Scoop manifest (bucket/ringbearer.json) at a release and opens a PR for it: main only takes PRs.
# Usage: scoop-bump.sh <version without v> <checksums.txt>. DRY=1: rewrite the file only (CI dry run).
set -eu
v=$1
sums=$2
case $v in *-*) echo "pre-release $v: Scoop manifest left alone"; exit 0 ;; esac

h64=$(grep '_windows_amd64\.zip$' "$sums" | cut -d' ' -f1)
harm=$(grep '_windows_arm64\.zip$' "$sums" | cut -d' ' -f1)
[ -n "$h64" ] && [ -n "$harm" ] || { echo "no Windows archives in $sums" >&2; exit 1; }
base=https://github.com/Unax2710/ringbearer/releases/download/v$v
jq --indent 4 --arg v "$v" \
  --arg u64 "$base/ringbearer_${v}_windows_amd64.zip" --arg h64 "$h64" \
  --arg uarm "$base/ringbearer_${v}_windows_arm64.zip" --arg harm "$harm" \
  '.version = $v
   | .architecture."64bit".url = $u64 | .architecture."64bit".hash = $h64
   | .architecture.arm64.url = $uarm | .architecture.arm64.hash = $harm' \
  bucket/ringbearer.json > bucket/ringbearer.json.tmp
mv bucket/ringbearer.json.tmp bucket/ringbearer.json
[ "${DRY:-}" = 1 ] && { git --no-pager diff --stat; exit 0; }

branch=scoop-v$v
git switch -c "$branch"
git -c user.name='github-actions[bot]' -c user.email='41898282+github-actions[bot]@users.noreply.github.com' \
  commit -q -m "Scoop: $v" bucket/ringbearer.json
git push -q "https://x-access-token:$GH_TOKEN@github.com/$GITHUB_REPOSITORY.git" "$branch"
gh pr create --base main --head "$branch" --title "Scoop: $v" \
  --body "Bucket manifest pointed at v$v, hashes from the release's checksums.txt (opened by release.yml)."
# A PR opened with GITHUB_TOKEN starts no workflow; workflow_dispatch is the exception, so CI runs on the branch.
gh workflow run ci --ref "$branch"
