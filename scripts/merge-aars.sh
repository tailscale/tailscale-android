#!/usr/bin/env bash
# Copyright (c) Tailscale Inc & AUTHORS
# SPDX-License-Identifier: BSD-3-Clause

# merge-aars.sh OUT.aar IN.aar... merges gomobile AARs that were each built
# for different Android ABIs into one AAR with all of their native
# libraries. Everything but jni/ comes from the first AAR, so the inputs
# must have been built from the same source, which this checks by
# comparing their Java classes.

set -euo pipefail

if [[ $# -lt 2 ]]; then
    echo "usage: $0 OUT.aar IN.aar..." >&2
    exit 2
fi
out=$(realpath -m "$1")
shift

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

classes() { unzip -p "$1" classes.jar > "$tmp/classes.jar" && unzip -Z1 "$tmp/classes.jar" | sort; }

unzip -q "$1" -d "$tmp/aar"
want=$(classes "$1")
for aar in "${@:2}"; do
    if [[ "$(classes "$aar")" != "$want" ]]; then
        echo "$aar has different Java classes than $1" >&2
        exit 1
    fi
    unzip -q -o "$aar" 'jni/*' -d "$tmp/aar"
done
rm -f "$tmp/classes.jar"

rm -f "$out"
(cd "$tmp/aar" && zip -q -r "$out" .)
echo "Merged $# AARs into $out with: $(cd "$tmp/aar" && echo jni/*/)"
