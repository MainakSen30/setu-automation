#!/bin/sh
# The local keyring is bind-mounted read-only into /run/secrets with mode 0444
# so a non-root container can read it on any Docker host. LoadKeyring requires
# owner-only permissions, so copy it into the private tmpfs as mode 0400 before
# starting the API. The read-only secret mount remains the only source.
set -eu
if [ "$#" -gt 0 ] && [ "$1" != "/usr/local/bin/setu-api" ]; then
    exec "$@"
fi
install -m 0400 /run/secrets/setu_outbox_keyring.json /tmp/setu-outbox-keyring.json
SETU_OUTBOX_KEYRING_FILE=/tmp/setu-outbox-keyring.json
export SETU_OUTBOX_KEYRING_FILE
if [ "$#" -gt 0 ]; then shift; fi
exec /usr/local/bin/setu-api "$@"
