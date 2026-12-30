# 0046 When the Certificate Transparency search does not answer

Status: Accepted
Date: 2026-12-30

This amends how the scheduled verification of [ADR 0013](0013-authorize-releases-without-editing-the-key-policy.md) and the port 25 check of [ADR 0038](0038-the-port-25-check-on-its-own-instance.md) read the verifier's result. The verifier does not change.

## Why

`permaily-verify` asks Cert Spotter's public API which certificates exist for the service's names. On 2026-12-29 and 30 that API answered `503` ("temporarily unavailable due to high demand") to 12 runs of `verify-production`. Every other check had passed, but each run was a failure, and a failed run is an incident by definition. Alarms that are not incidents teach people to ignore the ones that are. The script also went on to try the previous release, so its report ended in a PCR mismatch that meant nothing.

Passing whenever the search is silent would be worse: nobody would notice that the check had stopped.

## Decision

1. `scripts/verify-production.sh` runs the verifier again after 30, 60 and 120 seconds when the search not answering is all that failed: a `429`, a `5xx` or no answer. The CAA records are checked before the search is asked, so they passed. A certificate with another key, a malformed answer, any other status or any other failed check is a failure at once.
2. If the search never answers, the script exits 3 and says that the run does not know whether someone else holds a certificate. It does not try the previous release.
3. The workflow then passes with a warning if a run of the last **6 hours** got an answer, and fails if none did (`scripts/ct-answered.sh`). The record is GitHub's own: a step named "Certificate Transparency answered" that runs only when every check passed. No state is kept anywhere else, and anybody can read it.
4. The port 25 check stays quiet on exit 3: port 25 was checked, and the workflow watches the search.

## What this costs

A certificate issued to someone else can go unreported for up to six hours longer than the half hour it takes when the search answers. It is not lost: it stays in Certificate Transparency, so the next answer shows it. Six hours is longer than the longest gap seen between two answers in that outage (three hours) and short enough to be noticed the same day.

The first runs after this is merged have no step to find, so they fail until the search answers once.

## Not chosen

- **Another search as a fallback.** crt.sh was slower and less reliable than Cert Spotter on the same day (timeouts and `429`), and its answers do not hold the hash of the key.
- **Cert Spotter's paid plan**, which has priority. It needs a secret in the workflow and is still one service. It is the next step if the warnings become frequent.
- **Retrying inside the verifier.** It would reach production's checks only with a release, and whoever runs it by hand can run it again.
