#!/bin/sh
# Assembles the extension for each browser into extension/dist/<browser>/.
# The sources are identical; only the manifest differs.
set -eu
cd "$(dirname "$0")"

rm -rf dist
for target in chrome firefox; do
  out="dist/$target"
  mkdir -p "$out/icons"
  cp src/* "$out/"
  cp icons/*.png "$out/icons/"
  cp "manifest.$target.json" "$out/manifest.json"

  # A zip is handy for installing or publishing, but optional.
  if command -v zip >/dev/null 2>&1; then
    (cd "$out" && zip -qr "../gogetit-$target.zip" .)
  elif command -v python3 >/dev/null 2>&1; then
    (cd "$out" && python3 -m zipfile -c "../gogetit-$target.zip" ./*)
  fi
  echo "built extension/$out"
done
