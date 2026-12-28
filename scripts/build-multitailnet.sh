#!/usr/bin/env bash
# Copyright (c) Tailscale Inc & contributors
# SPDX-License-Identifier: BSD-3-Clause
#
# Builds the experimental simultaneous-tailnets APK against a local core
# checkout. The checked-in go.mod keeps its published tailscale.com pin, so
# ordinary builds stay portable; this script uses a temporary Go module copy
# that replaces tailscale.com with the core, and never edits go.mod or go.sum.
set -euo pipefail
cd "$(dirname "$0")/.."
core=$(realpath "${1:?Usage: bash scripts/build-multitailnet.sh /path/to/experimental/core}")
: "${ANDROID_HOME:?Set ANDROID_HOME to an SDK with platform android-36 and compile SDK android-37.0}"
export ANDROID_SDK_ROOT="$ANDROID_HOME"

core_rev=$(git -C "$core" rev-parse HEAD)
core_dirty=$(git -C "$core" status --porcelain --untracked-files=no | head -c1)
if [[ -n "$core_dirty" && "${ALLOW_DIRTY_CORE:-}" != 1 ]]; then
  echo "core checkout $core has uncommitted changes; commit them or set ALLOW_DIRTY_CORE=1" >&2
  exit 1
fi
app_rev=$(git rev-parse HEAD)
app_dirty=$(git status --porcelain --untracked-files=no | head -c1)

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
# gomobile builds in its own generated module, so a workspace or -modfile
# override does not reach it. Build from a temporary copy of the Go module.
mod="$tmp/mod"
mkdir -p "$mod"
cp go.mod go.sum "$mod/"
cp -R libtailscale "$mod/"
cat > "$mod/tools.go" <<'GO'
//go:build tools

package tools

import _ "golang.org/x/mobile/bind" // keeps gomobile's runtime through tidy
GO
(cd "$mod" && go mod edit -replace="tailscale.com=$core" && go mod tidy)

tags='not_tailscale_go ts_omit_cachenetmap ts_android_multi_profile'
# Fails if the core lacks any experimental API the app uses, whatever its
# revision; gomobile's errors for this are much harder to read.
ndk=${ANDROID_NDK_HOME:-$(ls -d "$ANDROID_HOME"/ndk/* | sort -V | tail -1)}
toolchain=$(ls -d "$ndk"/toolchains/llvm/prebuilt/*/ | head -1)
(cd "$mod" && GOOS=android GOARCH=arm64 CGO_ENABLED=1 \
  CC="${toolchain}bin/aarch64-linux-android26-clang" go vet -tags "$tags" ./libtailscale)

# mkversion reads the published pin from go.mod; stamp the core actually used.
(cd "$mod" && go build -o "$tmp/mkversion" tailscale.com/cmd/mkversion)
"$tmp/mkversion" | sed \
  -e "s/^VERSION_GIT_HASH=.*/VERSION_GIT_HASH=\"$core_rev\"/" \
  -e "s/-t[0-9a-f]\{9\}-/-t${core_rev:0:9}-/" > tailscale.version
ldflags="-linkmode=external -extldflags=-Wl,-z,max-page-size=16384 $(bash version-ldflags.sh)"
export GOBIN="$PWD/android/build/go/bin"
export PATH="$GOBIN:$PATH"
mkdir -p "$GOBIN" android/libs artifacts
go install golang.org/x/mobile/cmd/gomobile golang.org/x/mobile/cmd/gobind
out="$PWD/android/libs/libtailscale.aar"
(cd "$mod" && gomobile bind -target android/arm64,android/amd64 -androidapi 26 \
  -tags "$tags" -ldflags "$ldflags" -o "$out" ./libtailscale)
bash android/gradlew -p android -PexperimentalMultiProfile=true ktfmtCheck assembleDebug
cp android/build/outputs/apk/debug/android-debug.apk artifacts/tailscale-multitailnet-debug.apk
{
  printf 'Android source: %s%s\n' "$app_rev" "${app_dirty:+ (dirty: uncommitted changes)}"
  printf 'Core source: %s%s\n' "$core_rev" "${core_dirty:+ (dirty: uncommitted changes)}"
  printf 'Go: '; go version
  printf 'Package: com.tailscale.ipn.multitailnet\nABIs: arm64-v8a, x86_64\n'
  sha256sum artifacts/tailscale-multitailnet-debug.apk
} > artifacts/multitailnet-build.txt
cat artifacts/multitailnet-build.txt
