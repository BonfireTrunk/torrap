#!/usr/bin/env bash
# check-checksums.sh [--exact] DIR FILE...
# Succeeds only when DIR/checksums.txt lists each FILE exactly once, by its
# full name, and the sha256 of DIR/FILE itself matches the listed one (digests
# in either case). A file named twice by the caller is refused. A file
# missing from the manifest or listed twice fails. With --exact the manifest
# may hold no other record at all, so an extra or malformed line, even an
# unterminated last one, fails too.
set -euo pipefail

exact=0
if [ "${1:-}" = "--exact" ]; then
  exact=1
  shift
fi
dir=${1:?directory holding checksums.txt and the files}
shift
[ "$#" -gt 0 ] || { echo "check-checksums: no files named" >&2; exit 2; }

manifest="$dir/checksums.txt"
[ -f "$manifest" ] || { echo "check-checksums: $manifest is missing" >&2; exit 1; }

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d ' ' -f 1
  else
    shasum -a 256 "$1" | cut -d ' ' -f 1
  fi
}

# Records are "<64 hex>  <name>" or "<64 hex> *<name>"; the name is the whole
# rest of the line, spaces included, and the digest may be in either case.
listed() {
  awk -v f="$1" 'length($0) > 66 && substr($0, 1, 64) ~ /^[0-9a-fA-F]+$/ &&
    (substr($0, 65, 2) == "  " || substr($0, 65, 2) == " *") && substr($0, 67) == f { print tolower(substr($0, 1, 64)) }' "$manifest"
}

if [ "$(printf '%s\n' "$@" | sort | uniq -d | wc -l)" -ne 0 ]; then
  echo "check-checksums: a file is named twice" >&2
  exit 2
fi

for f in "$@"; do
  hashes=$(listed "$f")
  n=$(printf '%s' "$hashes" | grep -c . || true)
  if [ "$n" -ne 1 ]; then
    echo "check-checksums: checksums.txt lists $f $n times, expected once" >&2
    exit 1
  fi
  [ -f "$dir/$f" ] || { echo "check-checksums: $f is missing" >&2; exit 1; }
  got=$(sha256_of "$dir/$f" | tr 'A-F' 'a-f')
  [ "$got" = "$hashes" ] || { echo "check-checksums: $f does not match its checksum" >&2; exit 1; }
done

if [ "$exact" -eq 1 ]; then
  if [ -n "$(tail -c 1 "$manifest")" ]; then
    echo "check-checksums: checksums.txt does not end in a newline" >&2
    exit 1
  fi
  records=$(awk 'END { print NR }' "$manifest")
  if [ "$records" -ne "$#" ]; then
    echo "check-checksums: checksums.txt has $records records, expected exactly $#" >&2
    exit 1
  fi
fi
