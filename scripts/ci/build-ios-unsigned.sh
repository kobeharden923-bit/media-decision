#!/usr/bin/env bash
set -euo pipefail

PREPARE_ONLY=0
VERSION=""

for arg in "$@"; do
  case "$arg" in
    --prepare-only)
      PREPARE_ONLY=1
      ;;
    -h|--help)
      cat <<'EOF'
Usage: build-ios-unsigned.sh [--prepare-only] [version]

Builds an unsigned iOS .ipa using a patched local copy of egoist/mygo v0.11.1.
  --prepare-only  Apply patch and compile the patched mygo CLI without running an iOS build.
  version         App version without leading 'v' (default: 1.0.0).
EOF
      exit 0
      ;;
    *)
      if [[ -z "$VERSION" ]]; then
        VERSION="$arg"
      else
        echo "unexpected argument: $arg" >&2
        exit 1
      fi
      ;;
  esac
done

VERSION="${VERSION#v}"
if [[ -z "$VERSION" ]]; then
  VERSION="1.0.0"
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
MOBILE_DIR="$REPO_ROOT/mobile"
PATCH_FILE="$SCRIPT_DIR/mygo-v0.11.1-ios-unsigned.patch"

if [[ ! -f "$PATCH_FILE" ]]; then
  echo "missing patch file: $PATCH_FILE" >&2
  exit 1
fi

MYGO_VER="$(cd "$MOBILE_DIR" && go list -m -f '{{.Version}}' github.com/egoist/mygo)"
if [[ "$MYGO_VER" != "v0.11.1" ]]; then
  echo "expected github.com/egoist/mygo@v0.11.1 in mobile/go.mod, got $MYGO_VER (update $PATCH_FILE)" >&2
  exit 1
fi

MYGO_DIR="$(cd "$MOBILE_DIR" && go list -m -f '{{.Dir}}' github.com/egoist/mygo)"
if [[ -z "$MYGO_DIR" || ! -d "$MYGO_DIR" ]]; then
  (cd "$MOBILE_DIR" && go mod download github.com/egoist/mygo)
  MYGO_DIR="$(cd "$MOBILE_DIR" && go list -m -f '{{.Dir}}' github.com/egoist/mygo)"
fi

if [[ -z "$MYGO_DIR" || ! -d "$MYGO_DIR" ]]; then
  echo "failed to locate cached github.com/egoist/mygo directory" >&2
  exit 1
fi

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

cp -R "$MYGO_DIR" "$TMP_DIR/mygo-src"
chmod -R u+w "$TMP_DIR/mygo-src"

patch -p1 -d "$TMP_DIR/mygo-src" < "$PATCH_FILE"
(cd "$TMP_DIR/mygo-src" && go build -o "$TMP_DIR/mygo" ./cmd/mygo)

if [[ "$PREPARE_ONLY" -eq 1 ]]; then
  echo "Patched mygo CLI compiled successfully (prepare-only)."
  exit 0
fi

PREBUILT_ASSETS_DIR="${MYGO_IOS_PREBUILT_ASSETS:-$SCRIPT_DIR/ios-compiled-assets}"
if [[ -d "$PREBUILT_ASSETS_DIR" ]]; then
  export MYGO_IOS_PREBUILT_ASSETS="$PREBUILT_ASSETS_DIR"
fi

(cd "$MOBILE_DIR" && COPYFILE_DISABLE=1 MYGO_IOS_UNSIGNED=1 "$TMP_DIR/mygo" build -platform ios -version "$VERSION" -o dist)

IPA_PATH="$MOBILE_DIR/dist/ios-arm64/decision-studio-${VERSION}-ios-unsigned.ipa"
if [[ ! -f "$IPA_PATH" ]]; then
  echo "expected unsigned IPA not found: $IPA_PATH" >&2
  exit 1
fi

IPA_CONTENTS="$(unzip -l "$IPA_PATH")"
if ! grep -q "Payload/Decision Studio.app/Info.plist" <<<"$IPA_CONTENTS"; then
  echo "Info.plist missing from $IPA_PATH" >&2
  exit 1
fi
if ! grep -q "Payload/Decision Studio.app/Decision Studio" <<<"$IPA_CONTENTS"; then
  echo "app binary missing from $IPA_PATH" >&2
  exit 1
fi
if grep -q "embedded.mobileprovision" <<<"$IPA_CONTENTS"; then
  echo "unexpected embedded.mobileprovision found in unsigned IPA: $IPA_PATH" >&2
  exit 1
fi

echo "Built unsigned IPA: $IPA_PATH"
