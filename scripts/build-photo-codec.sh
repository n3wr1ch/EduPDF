#!/bin/sh
# Only needed to refresh the small prebuilt web-only decoder.
set -eu
cd "$(dirname "$0")/../web-codec"
RUSTFLAGS="-C target-feature=+simd128" cargo build --locked --target wasm32-unknown-unknown --release
install -m 644 target/wasm32-unknown-unknown/release/edupdf_photo.wasm ../frontend/src/lib/web/photo.wasm
