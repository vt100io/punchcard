#!/usr/bin/env bash
# Exports secrets for `unit` to upload to the server via systemd LoadCredential.
# Run locally at deploy time, never on the server.
#
# Secrets end up at $CREDENTIALS_DIRECTORY/<NAME> in the running service.
# punchcard reads PUNCHCARD_SECRET and GITHUB_APP_PRIVATE_KEY from there.
#
# Each secret is taken from, in order:
#   1. the environment, if it's already set;
#   2. a file, where the GitHub App setup wrote it
#      (~/.config/punchcard/webhook-secret and github-app.pem, or the
#      paths in PUNCHCARD_SECRET_PATH and GITHUB_APP_KEY_PATH);
#   3. 1Password, as documents in the vault $PUNCHCARD_OP_VAULT (default
#      Private): punchcard-webhook-secret and punchcard-github-app.pem.
#      Set OP_ACCOUNT if op knows more than one account.
# so any machine with op signed in can deploy, not only the one that
# created the App.

set -euo pipefail

vault="${PUNCHCARD_OP_VAULT:-Private}"

# secret NAME FILE DOCUMENT prints the secret from FILE if it exists,
# otherwise from the 1Password document DOCUMENT.
secret() {
	if [ -f "$2" ]; then
		cat "$2"
	elif command -v op >/dev/null; then
		op document get "$3" --vault "$vault"
	else
		echo "secrets.sh: no $2 and no op for 1Password: can't read $1" >&2
		exit 1
	fi
}

# The HMAC secret used to verify GitHub webhook signatures.
export PUNCHCARD_SECRET
PUNCHCARD_SECRET="${PUNCHCARD_SECRET:-$(secret PUNCHCARD_SECRET "${PUNCHCARD_SECRET_PATH:-$HOME/.config/punchcard/webhook-secret}" punchcard-webhook-secret)}"

# The GitHub App private key (PEM format) used to authenticate as the app
# and obtain short-lived installation tokens for cloning and posting statuses.
# The app needs: contents:read, statuses:write
export GITHUB_APP_PRIVATE_KEY
GITHUB_APP_PRIVATE_KEY="${GITHUB_APP_PRIVATE_KEY:-$(secret GITHUB_APP_PRIVATE_KEY "${GITHUB_APP_KEY_PATH:-$HOME/.config/punchcard/github-app.pem}" punchcard-github-app.pem)}"
