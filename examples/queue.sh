#!/bin/sh
# Exercise the real daemon in a private, temporary queue with small shell jobs.
set -eu
umask 077

bin=${DEVPOOL_BIN:-"${DEVPOOL_HOME:-$HOME/.devpool}/bin/devpool"}
case "$bin" in
    /*) ;;
    *) echo 'Set DEVPOOL_BIN to an absolute path.' >&2; exit 64 ;;
esac
if [ ! -x "$bin" ]; then
    echo 'Run ./scripts/install.sh or specify an absolute DEVPOOL_BIN first.' >&2
    exit 69
fi
work=$(mktemp -d "${TMPDIR:-/tmp}/devpool-example.XXXXXXXX")
work=$(cd "$work" && pwd -P)
export DEVPOOL_HOME="$work/state"
cleanup() {
    if "$bin" down >/dev/null 2>&1; then
        rm -rf "$work"
    else
        echo "Could not stop the demo daemon. Left $work in place." >&2
    fi
}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM

cd "$work"
mkdir -p "$DEVPOOL_HOME/config"
# This estimate applies only to the tiny shell commands below.
cat >"$DEVPOOL_HOME/config/config.yaml" <<'YAML'
estimates_mb:
  custom: 64
pressure:
  recovery_stable_seconds: 2
resources:
  monitor_interval_seconds: 1
YAML

submit() {
    "$bin" run --async --quiet --timeout 90 "$@"
}
first=$(submit --exclusive -- /bin/sh -c 'touch started && while [ ! -f release ]; do sleep 1; done; echo first')
tries=0
while [ ! -f started ]; do
    tries=$((tries + 1))
    if [ "$tries" -eq 5 ]; then
        "$bin" explain "$first"
    fi
    if [ "$tries" -ge 60 ]; then
        "$bin" queue
        exit 124
    fi
    sleep 1
done
second=$(submit -- /bin/sh -c 'echo second; exit 7')
third=$(submit -- /usr/bin/touch unexpected)
"$bin" queue
"$bin" explain "$second"
"$bin" cancel "$third"
code=0
"$bin" result "$third" --wait --quiet || code=$?
[ "$code" -eq 130 ] || exit 1
touch release
"$bin" result "$first" --wait --quiet
"$bin" logs "$first"
code=0
"$bin" result "$second" --wait --follow --quiet || code=$?
[ "$code" -eq 7 ] && [ ! -e unexpected ] || exit 1
"$bin" history --limit 3
echo "OK  first=0  second=7  canceled=130"
