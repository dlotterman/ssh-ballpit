#!/usr/bin/env bash
# Run as an ordinary user on the inference host. Does not modify host packages.
set -euo pipefail
image=ghcr.io/ggml-org/llama.cpp@sha256:dd46bd034a4c7a6596d1ea9834479ac9511721338968816cc670e723f6c5546f
model=Qwen3-4B-Q4_K_M.gguf
revision=bc640142c66e1fdd12af0bd68f40445458f3869b
checksum=7485fe6f11af29433bc51cab58009521f205840f5b4ae3a32fa7f92e8534fdf5
state=${BALLPIT_MODEL_DIR:-"$HOME/ballpit-local/models"}
profile=${2:-krun-cpu}
runtime_root=${BALLPIT_KRUN_ROOT:-"$HOME/ballpit-local"}
case "$profile" in
 krun-cpu) name=ballpit-local-krun-cpu; port=18082; layers=0
   runtime=(--runtime=krun --annotation krun.cpus=4 --annotation krun.ram_mib=5120) ;;
 krun-gpu) name=ballpit-local-krun-gpu; port=18084; layers=99
   runtime=(--runtime="$runtime_root/krun-gpu-runtime" --annotation krun.cpus=4 --annotation krun.ram_mib=5120 --annotation krun.gpu_flags=994 --device /dev/dri/renderD128 --security-opt label=disable -e VK_DRIVER_FILES=/usr/share/vulkan/icd.d/virtio_icd.json) ;;
 gpu) name=ballpit-local-gpu; port=18080; layers=99
   runtime=(--runtime=crun --device /dev/dri/renderD128 --security-opt label=disable --security-opt no-new-privileges --cap-drop=all) ;;
 *) echo 'profile must be krun-cpu, gpu, or krun-gpu' >&2; exit 2 ;;
esac
case "${1:-}" in
 prepare)
  mkdir -p "$state"
  if [[ ! -f "$state/$model" ]]; then
   curl -fL --retry 2 -o "$state/$model.partial" "https://huggingface.co/Qwen/Qwen3-4B-GGUF/resolve/$revision/$model"
   printf '%s  %s\n' "$checksum" "$state/$model.partial" | sha256sum -c -
   mv "$state/$model.partial" "$state/$model"
  fi
  printf '%s  %s\n' "$checksum" "$state/$model" | sha256sum -c -
  podman pull "$image"
  ;;
 start)
  if [[ "$profile" == krun-gpu ]]; then
   test -x "$runtime_root/krun-gpu-runtime"
   if ! cmp -s "$runtime_root/krun-gpu/libexec/virgl_render_server" /usr/libexec/virgl_render_server; then
    echo 'The matching render-server helper must be installed by a host administrator first.' >&2
    exit 1
   fi
  fi
  printf '%s  %s\n' "$checksum" "$state/$model" | sha256sum -c -
  podman run -d --name "$name" "${runtime[@]}" --memory=6g --cpus=4 \
   -p "127.0.0.1:$port:8080" -v "$state:/models:ro,z" "$image" \
   -m "/models/$model" --alias ballpit-local --host 0.0.0.0 --port 8080 \
   -c 2048 -np 1 -ngl "$layers" -t 4 --jinja --reasoning-budget 0
  ;;
 status) podman inspect "$name" --format '{{.State.Status}}'; curl -fsS "http://127.0.0.1:$port/health" ;;
 stop) podman stop -t 10 "$name"; podman rm "$name" ;;
 *) echo "usage: $0 prepare|start|status|stop [krun-cpu|gpu|krun-gpu]" >&2; exit 2 ;;
esac
