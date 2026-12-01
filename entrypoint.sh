#!/bin/bash
# Container entrypoint: run the Go API and nginx side by side and stay PID 1,
# so Docker's stop signal can be forwarded to both of them.
#
# `exec nginx` used to replace this shell, which made the Go child unreachable
# for signals: on `docker stop` nginx exited, the Go process kept running until
# the grace period expired and got SIGKILLed, truncating in-flight uploads and
# downloads. Both processes stay in the background now, this script reaps them,
# and a stop signal is turned into SIGTERM for each child.
set -euo pipefail

log() { printf '[entrypoint] %s\n' "$*" >&2; }

api_pid=""
nginx_pid=""
signal_stop=0
exit_status=0

# SIGTERM a child that is still running. Losing the race against a child that
# just exited is expected, so a failing kill is not an error.
stop_child() {
	local pid=${1-} name=${2-}
	[[ -n $pid ]] || return 0
	if kill -0 "$pid" 2>/dev/null; then
		log "SIGTERM -> ${name} (pid ${pid})"
		kill -TERM "$pid" 2>/dev/null || true
	fi
}

# nginx first: it stops accepting new requests before the API starts draining.
stop_children() {
	stop_child "$nginx_pid" nginx
	stop_child "$api_pid" starstack
}

# A repeated TERM/INT only logs; the main loop below does the reaping either
# way, so the handler stays re-entrant-safe.
# shellcheck disable=SC2329 # invoked indirectly, from the trap handlers below
on_stop_signal() {
	local sig=$1
	if ((signal_stop)); then
		log "received ${sig} again; children are already stopping"
		return 0
	fi
	signal_stop=1
	log "received ${sig}; forwarding SIGTERM to children"
	stop_children
	return 0
}

trap 'on_stop_signal TERM' TERM
trap 'on_stop_signal INT' INT
# The nginx base image declares STOPSIGNAL SIGQUIT; accept it too in case an
# image built without the Dockerfile override is stopped.
trap 'on_stop_signal QUIT' QUIT

# Same topology as before: nginx listens on 80 and reverse-proxies /api/ to the
# API on 127.0.0.1:8080. Only the supervision changes.
starstack &
api_pid=$!
log "starstack started (pid ${api_pid})"

nginx -g 'daemon off;' &
nginx_pid=$!
log "nginx started (pid ${nginx_pid})"

declare -A child_name=(["$api_pid"]="starstack" ["$nginx_pid"]="nginx")
declare -A pending=(["$api_pid"]=1 ["$nginx_pid"]=1)

# Block until both children are gone.
#
# `wait -n` returns when a child exits, and a trapped signal interrupts it as
# well: the handler runs, then wait returns. Either way we check who is still
# alive, stop the survivor after an unexpected exit, and loop to reap the rest.
# The wait is reached again after every interruption, so the traps keep working
# during the whole shutdown.
while ((${#pending[@]} > 0)); do
	rc=0
	wait -n || rc=$?

	gone=()
	for pid in "${!pending[@]}"; do
		if ! kill -0 "$pid" 2>/dev/null; then
			gone+=("$pid")
		fi
	done

	# Nothing exited: an interruption woke the wait and the handler already sent
	# SIGTERM to both children. Block again until they terminate.
	if ((${#gone[@]} == 0)); then
		continue
	fi

	for pid in "${gone[@]}"; do
		unset 'pending[$pid]'
	done

	# Only a child that exits on its own is a failure: during a stop the statuses
	# belong to the teardown and `rc` may be a wait interruption code.
	if ((! signal_stop)); then
		log "${child_name[${gone[0]}]} exited with status ${rc}; stopping the other child"
		if ((rc != 0 && exit_status == 0)); then
			exit_status=$rc
		fi
		stop_children
	fi
done

# Collect anything still unreaped (an interruption can consume the status of
# the wait that produced it) so the container leaves no zombie behind, then
# report the first non-zero status instead of whatever teardown produced.
wait || true

log "all children stopped; exiting with status ${exit_status}"
exit "$exit_status"
