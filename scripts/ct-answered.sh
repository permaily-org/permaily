#!/usr/bin/env bash
# Says when the workflow verify-production last got an answer from the
# Certificate Transparency search, and fails when no run of the last
# PERMAILY_CT_HOURS hours (default 6) did (ADR 0046).
#
#   scripts/ct-answered.sh
#
# A certificate stays in Certificate Transparency, so an answer covers what the
# runs before it could not ask. What cannot go on is nobody asking.
#
# The record is GitHub's: a successful run of the workflow on develop whose step
# "Certificate Transparency answered" ran. A run with no such step does not
# count. Needs gh, with read access to the repository's Actions.
set -euo pipefail

repo=${PERMAILY_REPO:-permaily-org/permaily}
hours=${PERMAILY_CT_HOURS:-6}
[[ $hours =~ ^[1-9][0-9]*$ ]] || { echo "PERMAILY_CT_HOURS must be whole hours" >&2; exit 2; }
since=$(date -u -d "$hours hours ago" +%Y-%m-%dT%H:%M:%SZ)

runs=$(gh api -X GET "repos/$repo/actions/workflows/verify-production.yml/runs" \
  -f branch=develop -f status=success -f "created=>=$since" -F per_page=100 \
  --jq '.workflow_runs[] | "\(.id) \(.created_at)"')
while read -r id at; do
  [[ -n $id ]] || continue
  answered=$(gh api "repos/$repo/actions/runs/$id/jobs" \
    --jq '[.jobs[].steps[] | select(.name == "Certificate Transparency answered" and .conclusion == "success")] | length')
  if [[ $answered -ge 1 ]]; then
    echo "::warning::The Certificate Transparency search did not answer. It last did in the run of $at, which found no certificate outside the enclave."
    exit 0
  fi
done <<<"$runs"
echo "::error::The Certificate Transparency search has answered no run in the last $hours hours: nobody knows whether someone else holds a certificate for the service's names."
exit 1
