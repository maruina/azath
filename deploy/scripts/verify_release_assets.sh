#!/bin/sh
# Verify GoReleaser snapshot archives and checksums in a dist directory.
set -eu

dist_dir=${1:-dist}
expected_entries=$(printf '%s\n' azath deploy/systemd/azath.service)
expected_checksums=$(printf '%s\n' azath_linux_amd64.tar.gz azath_linux_arm64.tar.gz)

for archive_name in azath_linux_amd64.tar.gz azath_linux_arm64.tar.gz; do
  archive_path="$dist_dir/$archive_name"
  if [ ! -f "$archive_path" ]; then
    printf 'missing release archive: %s\n' "$archive_path" >&2
    exit 1
  fi
  if ! raw_entries=$(tar -tzf "$archive_path"); then
    printf 'failed to read release archive: %s\n' "$archive_path" >&2
    exit 1
  fi
  actual_entries=$(printf '%s\n' "$raw_entries" | sort)
  if [ "$actual_entries" != "$expected_entries" ]; then
    printf 'unexpected archive entries in %s\n' "$archive_path" >&2
    exit 1
  fi
done

checksums_path="$dist_dir/checksums.txt"
if [ ! -f "$checksums_path" ]; then
  printf 'missing checksums file: %s\n' "$checksums_path" >&2
  exit 1
fi

if ! raw_checksums=$(awk '{print $2}' "$checksums_path"); then
  printf 'failed to read checksums file: %s\n' "$checksums_path" >&2
  exit 1
fi
actual_checksums=$(printf '%s\n' "$raw_checksums" | sort)
if [ "$actual_checksums" != "$expected_checksums" ]; then
  printf 'unexpected checksums entries in %s\n' "$checksums_path" >&2
  exit 1
fi
