#!/bin/sh
# Copy the finished 72h soak evidence somewhere durable.
#
# Runs as the one-shot OnSuccess= companion of levee-soak-72h.service: the soak
# exits 0 only when the wall-clock budget is spent AND the final full-chain
# Verify is valid. Two copies are written:
#   - /root/levee-soak/archive/<UTC stamp>/    (inside WSL)
#   - /mnt/f/Nexus/levee-soak-evidence/        (Windows-visible, survives a
#     distro reset; skipped when F: is not mounted)
set -eu
SRC=/root/levee-soak
STAMP=$(date -u +%Y%m%dT%H%M%SZ)
LOCAL="$SRC/archive/$STAMP"
mkdir -p "$LOCAL"
cp "$SRC/summary.json" "$SRC/state.json" "$SRC/soak.log" "$LOCAL/"
{
  echo "archived_at=$STAMP"
  grep -E '"done"|"final_count"|"final_valid"|"elapsed_seconds"' "$SRC/state.json" "$SRC/summary.json" || true
} > "$LOCAL/README.txt"
if [ -d /mnt/f/Nexus ]; then
  DEST_WIN=/mnt/f/Nexus/levee-soak-evidence
  mkdir -p "$DEST_WIN"
  cp "$LOCAL/summary.json" "$LOCAL/state.json" "$LOCAL/soak.log" "$LOCAL/README.txt" "$DEST_WIN/"
fi
