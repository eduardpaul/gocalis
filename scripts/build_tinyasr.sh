#!/usr/bin/env bash
#
# build_tinyasr.sh — build the tinyasr speech recognizer (models.asr.engine:
# tinyasr) into third_party/tinyasr, for "go build -tags tinyasr". Needs git,
# Rust 1.85 or newer (cargo) and network access. Run it again after changing
# TINYASR_COMMIT.
#
#   ./scripts/build_tinyasr.sh
#
set -euo pipefail

# The commit is pinned: the library is young and its C API still changes.
# Its models are pinned to the same one in download_tinyasr_model.sh.
TINYASR_REPO="https://github.com/dkaraush/tinyasr.git"
TINYASR_COMMIT="c2e03f26442ab2e4b9e14c3919a85eede2f86d84"

APP_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." >/dev/null 2>&1 && pwd)"
OUT_DIR="${1:-$APP_DIR/third_party/tinyasr}"

if ! command -v cargo >/dev/null; then
  echo "ERROR: 'cargo' was not found. Install Rust (https://rustup.rs) first." >&2
  exit 1
fi

SRC_DIR="$(mktemp -d)"
trap 'rm -rf "$SRC_DIR"' EXIT

# Only the source: the repository also carries 1.3 GB of models.
echo "==> Fetching tinyasr ${TINYASR_COMMIT:0:7}..."
git -C "$SRC_DIR" init -q
git -C "$SRC_DIR" remote add origin "$TINYASR_REPO"
git -C "$SRC_DIR" sparse-checkout set src include
git -C "$SRC_DIR" fetch -q --depth 1 --filter=blob:none origin "$TINYASR_COMMIT"
git -C "$SRC_DIR" -c advice.detachedHead=false checkout -q FETCH_HEAD

echo "==> Building it (this can take a few minutes on a Pi)..."
(cd "$SRC_DIR" && CARGO_TARGET_DIR="$SRC_DIR/target" cargo build --release --features c-api)

mkdir -p "$OUT_DIR"
cp "$SRC_DIR/target/release/libtinyasr.a" "$SRC_DIR/include/tinyasr.h" "$SRC_DIR/LICENSE" "$OUT_DIR/"
echo "==> Done: $OUT_DIR. Build gocalis with: go build -tags tinyasr ./cmd"
