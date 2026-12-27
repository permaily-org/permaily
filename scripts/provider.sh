#!/usr/bin/env bash
# Gives the enclave the application registered at Google, GitHub, Meta or
# Microsoft, so people can sign in with it, or one of the mail applications
# (google-mail, microsoft-mail: ADR 0042, "The applications"), so mailboxes
# can be connected to Gmail or Outlook; takes one away; or lists which are
# set. A mail application is taken only with the client id the running image
# compiles (deploy/enclave.json's providers.google.client_id or
# providers.microsoft.client_id), and may be set while providers are dormant.
# The secret goes to the enclave over TLS and is kept there sealed:
# it is never answered back, and this script never prints it. Before it sends
# anything, it verifies the enclave with permaily-verify, and the token and the
# secret then go only to the TLS key that verification attested
# (scripts/attested.sh): never to another server, even one with a valid
# certificate for the name. When the enclave does not verify, nothing is sent.
#
#   scripts/provider.sh                                   which are set, with their client ids
#   scripts/provider.sh set google <client-id>            the secret is read from standard input
#   scripts/provider.sh set google <client-id> <file>     the secret is read from a file
#   scripts/provider.sh remove google                     the provider is off from then
#   scripts/provider.sh set google-mail <client-id>       Gmail's mail application (its own Google Cloud project)
#
# The secret is never an argument: arguments are seen by every process of the
# machine, and stay in the shell's history. From a terminal it is asked for
# without being shown; otherwise pipe it in (pass show permaily/google | scripts/provider.sh set google <client-id>).
#
# Environment:
#   PERMAILY_API          base URL of the enclave (default https://api.permaily.com)
#   PERMAILY_ADMIN_TOKEN  admin token (default: ~/.config/permaily/admin-token)
#   PERMAILY_CA_FILE      extra CA certificate, for a staging image
#   PERMAILY_STAGING=1    a staging image in the providers' staging mode, with PERMAILY_STAGING_TEST_SUBJECTS
#                         and PERMAILY_STAGING_READY: verified as staging, never as production (scripts/attested.sh)
#   PERMAILY_PCRS         pcrs.json of the release the enclave runs, and/or PERMAILY_RELEASE, its tag
#                         (alone, the release's pcrs.json authenticated by its build provenance, that very file):
#                         nothing is sent before permaily-verify attests the enclave against it
#   PERMAILY_VERIFY       permaily-verify binary (default: built from the commit PERMAILY_RELEASE's build provenance
#                         names, never from its tag, fetched into a private repository and built in a fixed Go
#                         environment; or else from this checkout, trusted as the running release's)
#   PERMAILY_DEV_UNVERIFIED=1  for an enclave in dev mode on this machine (scripts/attested.sh)
#
# Needs curl and jq; go and git 2.32 or later unless PERMAILY_VERIFY is set; gh with PERMAILY_RELEASE,
# unless PERMAILY_VERIFY and PERMAILY_PCRS are both set.
set -euo pipefail

usage() { sed -n '2,41p' "$0"; exit 2; }

action=${1:-list}
provider=${2:-}
case $action in
  list) [[ $# -le 1 ]] || usage ;;
  set) [[ $# -eq 3 || $# -eq 4 ]] || usage ;;
  remove) [[ $# -eq 2 ]] || usage ;;
  *) usage ;;
esac
if [[ $action != list && ! $provider =~ ^(google|github|meta|microsoft|google-mail|microsoft-mail)$ ]]; then
  echo "$provider is not a provider: google, github, meta, microsoft, google-mail or microsoft-mail" >&2
  exit 2
fi

api=${PERMAILY_API:-https://api.permaily.com}
# What is written here holds the secret for a moment: nobody else reads it.
umask 077
# shellcheck source=scripts/attested.sh
source "$(dirname "$0")/attested.sh"
work=$(mktemp -d)
trap attested_cleanup EXIT
load_token
attest

# ask <method> <path> [file with the body] writes the answer to
# $work/response.json and its status to $code.
ask() {
  code=$(enclave_curl --token -o "$work/response.json" -w '%{http_code}' -X "$1" \
    ${3:+-H "Content-Type: application/json" --data-binary "@$3"} "$api$2") || exit 1
}

# refused prints why the enclave said no: its reason, and nothing else of the
# answer, which is never printed whole after a request that held a secret.
refused() {
  enclave_error "$work/response.json"
  echo "the enclave at $api $1 (HTTP $code)" >&2
  exit 1
}

case $action in
  list)
    ask GET /v1/admin/providers
    [[ $code == 200 ]] || refused "did not list the providers"
    jq -r '
      (.providers | map({key: .provider, value: .}) | from_entries) as $set
      | ["google", "github", "meta", "microsoft"][]
      | . as $name
      | if $set[$name] then "\($name + " " * (10 - ($name | length)))on   \($set[$name].client_id)  (set \($set[$name].set_at[0:16] | sub("T"; " ")) UTC)"
        else "\($name + " " * (10 - ($name | length)))off" end' "$work/response.json"
    # The mail applications, each at its own path: 404 is not set.
    for name in google-mail microsoft-mail; do
      ask GET "/v1/admin/providers/$name"
      case $code in
        200) jq -r --arg name "$name" '"\($name + " " * (16 - ($name | length)))on   \(.client_id | strings | gsub("[[:cntrl:]]"; " "))  (set \(.set_at[0:16] | sub("T"; " ")) UTC)"' "$work/response.json" ;;
        404) printf '%-16s off\n' "$name" ;;
        *) refused "did not say whether $name is set" ;;
      esac
    done
    ;;
  set)
    client_id=$3
    secret_file=${4:-}
    if [[ -n $secret_file ]]; then
      [[ -r $secret_file ]] || { echo "cannot read $secret_file" >&2; exit 2; }
      cat -- "$secret_file" > "$work/secret"
    elif [[ -t 0 ]]; then
      read_secret "Client secret of the $provider application: " "$work/secret"
    else
      cat > "$work/secret"
    fi
    # The file may end with a line break, which is no part of the secret.
    jq -n --arg id "$client_id" --rawfile secret "$work/secret" \
      '{client_id: $id, client_secret: ($secret | sub("[\r\n]+$"; ""))}' > "$work/body.json"
    rm -f "$work/secret"
    ask PUT "/v1/admin/providers/$provider" "$work/body.json"
    rm -f "$work/body.json"
    [[ $code == 200 ]] || refused "did not take the application of $provider"
    echo "$provider is on at $api, with client id $(jq -r '.client_id | strings | gsub("[[:cntrl:]]"; " ")' "$work/response.json")." >&2
    ;;
  remove)
    ask DELETE "/v1/admin/providers/$provider"
    [[ $code == 204 ]] || refused "did not remove the application of $provider"
    echo "$provider is off at $api. The accounts that linked it keep it, for when it is on again." >&2
    ;;
esac
