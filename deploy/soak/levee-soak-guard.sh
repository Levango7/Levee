#!/bin/sh
# ExecCondition companion for levee-soak-72h.service.
#
# Exit 0: a start may proceed (fresh run, unfinished run, or unreadable state
#         that the soak binary itself should report as an error).
# Exit 1: the budgeted run is already finished; systemd skips ExecStart and
#         therefore does not re-run the final verify or overwrite the archive.
set -eu
state="${1:-/root/levee-soak/state.json}"
[ -f "$state" ] || exit 0
if grep -Eq '"done"[[:space:]]*:[[:space:]]*true' "$state"; then
	exit 1
fi
exit 0
