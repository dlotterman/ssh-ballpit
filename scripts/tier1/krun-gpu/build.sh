#!/usr/bin/env bash
# Build on the inference host using rootless Podman; no host package changes.
set -euo pipefail
script_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
root=${BALLPIT_KRUN_ROOT:-"$HOME/ballpit-local"}
mkdir -p "$root/krun-build" "$root/krun-gpu"
cp "$script_dir/Containerfile" "$root/krun-build/Containerfile"
cp /usr/lib64/libkrunfw.so.5.6.4 "$root/krun-build/"
podman build --http-proxy=false --cpu-period=100000 --cpu-quota=400000 --memory=6g \
  -t localhost/ballpit-krun-gpu-build:1.17.4 "$root/krun-build"
podman create --name ballpit-krun-bundle localhost/ballpit-krun-gpu-build:1.17.4 /bin/true
podman cp ballpit-krun-bundle:/opt/krun-gpu/. "$root/krun-gpu/"
podman rm ballpit-krun-bundle
install -m 0755 "$script_dir/runtime" "$root/krun-gpu-runtime"
printf 'Runtime staged at %s\n' "$root/krun-gpu-runtime"
printf 'A host administrator must install %s as /usr/libexec/virgl_render_server before using the krun-gpu profile.\n' "$root/krun-gpu/libexec/virgl_render_server"
