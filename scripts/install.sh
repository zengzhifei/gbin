#!/usr/bin/env sh
# Bootstrap only: the downloaded Go executable owns installation and shell setup.
set -eu
repo=${GBIN_REPO:-zengzhifei/gbin}
version=${GBIN_VERSION:-latest}
case "$(uname -s)" in
  Darwin) os=darwin ;;
  Linux) os=linux ;;
  *) echo 'Unsupported OS: only macOS and Linux are supported.' >&2; exit 1 ;;
esac
case "$(uname -m)" in
  arm64|aarch64) arch=arm64 ;;
  x86_64|amd64) arch=amd64 ;;
  *) echo 'Unsupported architecture.' >&2; exit 1 ;;
esac
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT HUP INT TERM
if [ "$version" = latest ]; then
  base="https://github.com/$repo/releases/latest/download"
else
  base="https://github.com/$repo/releases/download/$version"
fi
curl -fsSL "$base/checksums.txt" -o "$tmp/checksums.txt"
# Locate the exact platform archive in the published manifest, including its version.
archive=
expected=
while read -r checksum filename; do
  case "$filename" in
    gbin-*-"${os}-${arch}".tar.gz)
      if [ -n "$archive" ]; then echo 'Ambiguous release manifest.' >&2; exit 1; fi
      archive=$filename; expected=$checksum ;;
  esac
done < "$tmp/checksums.txt"
if [ -z "$archive" ]; then echo 'Platform archive missing from checksums.txt.' >&2; exit 1; fi
case "$archive" in *'/'*|*'..'*) echo 'Invalid archive name.' >&2; exit 1 ;; esac
curl -fsSL "$base/$archive" -o "$tmp/$archive"
if command -v sha256sum >/dev/null 2>&1; then
  actual=$(sha256sum "$tmp/$archive"); actual=${actual%% *}
else
  actual=$(shasum -a 256 "$tmp/$archive"); actual=${actual%% *}
fi
if [ "$actual" != "$expected" ]; then echo 'SHA256 verification failed.' >&2; exit 1; fi
tar -xzf "$tmp/$archive" -C "$tmp"
"$tmp/${archive%.tar.gz}/gbin" install "$@"
