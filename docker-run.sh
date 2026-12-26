#!/bin/sh
# Starts the bridge in its container. Everything it keeps is in /data: map a folder of the host there.
#
#   first run   no config.yaml yet: one is written, with what the environment says filled in
#   next run    no registration.yaml yet: it is written, for the Matrix server to read
#   after that  the bridge runs, with the extra arguments in BRIDGE_ARGS if any
#
# The first two runs end by themselves, each saying what to do next.
set -eu

BIN="${BRIDGE_BIN:-/usr/bin/matrix-cantibeam}"
DATA="${BRIDGE_DATA:-/data}"
CONFIG="$DATA/config.yaml"
REGISTRATION="$DATA/registration.yaml"

# Replaces one whole line of the config that is still as the example has it.
set_line() {
    # $1: the line as it is in the example, $2: the line to put in its place
    awk -v old="$1" -v new="$2" '$0 == old && !done { print new; done = 1; next } { print }' "$CONFIG" > "$CONFIG.new"
    mv "$CONFIG.new" "$CONFIG"
}

if [ ! -f "$CONFIG" ]; then
    "$BIN" -c "$CONFIG" -e
    # What a container needs: listen on every address, and keep the database and the log in /data.
    set_line '    hostname: 127.0.0.1' '    hostname: 0.0.0.0'
    set_line '    type: postgres' '    type: sqlite3-fk-wal'
    set_line '    uri: postgres://user:password@host/database?sslmode=disable' "    uri: file:$DATA/matrix-cantibeam.db?_txlock=immediate"
    set_line '          filename: ./logs/bridge.log' "          filename: $DATA/logs/bridge.log"
    # What the environment says about the Matrix server.
    if [ -n "${MATRIX_HOMESERVER_URL:-}" ]; then
        set_line '    address: http://example.localhost:8008' "    address: $MATRIX_HOMESERVER_URL"
    fi
    if [ -n "${MATRIX_DOMAIN:-}" ]; then
        set_line '    domain: example.com' "    domain: $MATRIX_DOMAIN"
        set_line '        "example.com": user' "        \"$MATRIX_DOMAIN\": user"
    fi
    if [ -n "${BRIDGE_ADDRESS:-}" ]; then
        set_line '    address: http://localhost:29345' "    address: $BRIDGE_ADDRESS"
    fi
    if [ -n "${BRIDGE_ADMIN:-}" ]; then
        set_line '        "@admin:example.com": admin' "        \"$BRIDGE_ADMIN\": admin"
    fi
    if [ -n "${CANTIBEAM_PORTAL_URL:-}" ]; then
        set_line '    portal_url: https://portal.cantibeam.com' "    portal_url: $CANTIBEAM_PORTAL_URL"
    fi
    echo
    echo "Wrote $CONFIG."
    if [ -z "${MATRIX_HOMESERVER_URL:-}" ] || [ -z "${MATRIX_DOMAIN:-}" ]; then
        echo "Open it and fill in at least homeserver.address, homeserver.domain, appservice.address"
        echo "and bridge.permissions. Then start the container again."
        exit 0
    fi
    echo "It was filled in from the environment. Have a look at it, then start the container again."
    exit 0
fi

if [ ! -f "$REGISTRATION" ]; then
    "$BIN" -g -c "$CONFIG" -r "$REGISTRATION"
    echo
    echo "Wrote $REGISTRATION."
    echo "Tell your Matrix server about this file (see the README), restart the Matrix server,"
    echo "and start the container again."
    exit 0
fi

cd "$DATA"
if [ "$(id -u)" = "0" ] && command -v su-exec > /dev/null; then
    # Not as root: as the user who owns the files, or the one the environment names.
    owner="${UID_GID:-$(stat -c '%u:%g' "$CONFIG")}"
    if [ "$owner" = "0:0" ]; then
        owner="1337:1337"
    fi
    chown -R "$owner" "$DATA"
    # shellcheck disable=SC2086
    exec su-exec "$owner" "$BIN" -c "$CONFIG" -r "$REGISTRATION" ${BRIDGE_ARGS:-}
fi
# shellcheck disable=SC2086
exec "$BIN" -c "$CONFIG" -r "$REGISTRATION" ${BRIDGE_ARGS:-}
