#!/usr/bin/env bash
#
# download_tinyasr_model.sh — the tinyasr language pack that has Spanish
# (en, es, it, pt; 32 MB) and its VAD, unpacked into models/tinyasr.
#
#   ./scripts/download_tinyasr_model.sh
#
set -euo pipefail

BASE_URL="https://raw.githubusercontent.com/dkaraush/tinyasr/c2e03f26442ab2e4b9e14c3919a85eede2f86d84/models"
APP_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." >/dev/null 2>&1 && pwd)"
OUT_DIR="${1:-$APP_DIR/models/tinyasr}"
mkdir -p "$OUT_DIR"

fetch() { # name, sha256 of the unpacked file
  local tmp="$OUT_DIR/$1.part"
  echo "Downloading $1..."
  curl -fsSL --retry 3 "$BASE_URL/$1.gz" | gunzip -c > "$tmp"
  echo "$2  $tmp" | sha256sum -c --quiet -
  mv "$tmp" "$OUT_DIR/$1"
}

fetch en-es-it-pt.tzf 93d31b5893148bc52012611ad0075fd84d1b51eee5b32bac8fca39fa1c8afdf3
fetch silero_vad.onnx f6f4407b41e05e277e7f5cfd9b9ae957b1dfe763c6076a934734c0b448e09b31
ls -la "$OUT_DIR"
