#!/usr/bin/env bash
# Vast vastai/base-image (x86_64). Set PROVISIONING_SCRIPT to this file's URL
# and supply TELA_ORCHESTRATOR_KEY or set TELA_GENERATE_ORCHESTRATOR_KEY=1.
# TELA_BASE_MODEL_URL can override the Ref2VA INT8 checkpoint URL.
# Orchestrator defaults to 127.0.0.1:18080. Use an SSH tunnel or HTTPS proxy.
set +x
set -euo pipefail
umask 077
SECONDS=0

profile='Universal RTX 3090/4090'
root=/workspace/tela-ref2va
models="$root/models"
config=/etc/tela-ref2va
listen_host=${TELA_ORCHESTRATOR_LISTEN_HOST:-127.0.0.1}
vram_budget=${TELA_VRAM_BUDGET:-20gb}
base_url=${TELA_BASE_MODEL_URL:-https://huggingface.co/WarmBloodAban/Minimax-h3_Singularity/resolve/1259cf16cd0b655ba691a32fb46a409142762972/Minimax-h3_Singularity_ref2va_v1.3_int8.safetensors}
codec_url=https://huggingface.co/HikariDawn/CodecOPSD-H3-Ref2VA/resolve/bbed8513c65d06008f07d4e6be7140eab86c6d41/codecopsd_minimax_h3_ref2va.safetensors

fail() { printf 'Tela %s: %s\n' "$profile" "$*" >&2; exit 1; }

[[ $EUID == 0 && $(uname -s) == Linux && $(uname -m) == x86_64 ]] ||
    fail 'run as root on an x86_64 Linux Vast base-image instance'
if [[ -z ${TELA_ORCHESTRATOR_KEY:-} && ${TELA_GENERATE_ORCHESTRATOR_KEY:-} != 1 ]]; then
    fail 'set TELA_ORCHESTRATOR_KEY or enable TELA_GENERATE_ORCHESTRATOR_KEY=1'
fi
[[ ${TELA_ORCHESTRATOR_KEY:-} != *[[:space:]]* ]] ||
    fail 'TELA_ORCHESTRATOR_KEY must not contain spaces'
case "$listen_host" in
    127.0.0.1|0.0.0.0) ;;
    *) fail 'TELA_ORCHESTRATOR_LISTEN_HOST must be 127.0.0.1 or 0.0.0.0' ;;
esac

gpu_report=$(nvidia-smi) || fail 'nvidia-smi could not access a GPU'
[[ $gpu_report =~ CUDA[[:space:]]Version:[[:space:]]+([0-9]+) ]] ||
    fail 'could not determine the host driver CUDA version'
(( BASH_REMATCH[1] >= 13 )) || fail 'cu134 requires a host driver supporting CUDA 13.0 or newer'
cap=$(nvidia-smi --id=0 --query-gpu=compute_cap --format=csv,noheader,nounits)
case "$cap" in
    8.6|8.9) ;;
    *) fail "unsupported GPU compute capability $cap for $profile" ;;
esac

command -v supervisorctl >/dev/null || fail 'use a Vast base-image template with Supervisor'
for dependency in curl ffmpeg ffprobe python3; do
    if ! command -v "$dependency" >/dev/null; then
        apt-get update
        DEBIAN_FRONTEND=noninteractive apt-get install -y ca-certificates curl ffmpeg python3
        break
    fi
done

mkdir -p "$root/releases" "$root/jobs" "$root/logs" "$config" /etc/supervisor/conf.d
exec 9>"$root/provision.lock"
flock -n 9 || fail 'provisioning is already running'

fetch() {
    curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
        --retry 3 --connect-timeout 20 "$@"
}

# Resolve latest once per repository so the asset and its checksum use the same tag.
latest() {
    local repo=$1 url tag
    url=$(fetch -o /dev/null -w '%{url_effective}' "https://github.com/$repo/releases/latest")
    tag=${url#"https://github.com/$repo/releases/tag/"}
    [[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "no stable latest release for $repo"
    printf '%s\n' "$tag"
}

install_release() (
    local repo=$1 tag=$2 asset=$3
    [[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "invalid release tag for $repo"
    local destination="$root/releases/${repo##*/}/$tag"
    if [[ -d $destination ]]; then
        exit 0
    fi
    mkdir -p "$(dirname "$destination")"
    local staging source
    staging=$(mktemp -d "$(dirname "$destination")/.download.XXXXXX")
    trap 'rm -rf -- "$staging"' EXIT
    cd "$staging"
    source="https://github.com/$repo/releases/download/$tag"
    fetch -o "$asset" "$source/$asset"
    fetch -o SHA256SUMS.txt "$source/SHA256SUMS.txt"
    awk -v asset="$asset" '$2 == asset {print}' SHA256SUMS.txt | sha256sum --check -
    if [[ $asset == *.tar.gz ]]; then
        tar -xzf "$asset"
        test -x bin/tela
        rm -- "$asset"
    else
        chmod 0755 "$asset"
    fi
    mv -- "$staging" "$destination"
)

download_weight() {
    local url=$1 destination=$2 url_id partial
    if [[ $url == https://huggingface.co/*/blob/* ]]; then
        url=${url/\/blob\//\/resolve\/}
    fi
    [[ $url == https://* ]] || fail 'model download URLs must use HTTPS'
    mkdir -p "$(dirname "$destination")"
    url_id=$(printf '%s' "$url" | sha256sum)
    url_id=${url_id%% *}
    if [[ -s $destination && -r $destination.url && $(<"$destination.url") == "$url_id" ]]; then
        return
    fi

    partial="$destination.$url_id.part"
    printf 'Downloading %s\n' "${destination##*/}"
    fetch --continue-at - -o "$partial" "$url"
    if ! python3 - "$partial" <<'CHECK_WEIGHT'
import json
import os
import struct
import sys

with open(sys.argv[1], "rb") as weight:
    header_size, = struct.unpack("<Q", weight.read(8))
    if not 2 <= header_size <= 100_000_000:
        raise SystemExit("Invalid safetensors header size")
    header = json.loads(weight.read(header_size))
    data_size = max(tensor["data_offsets"][1] for name, tensor in header.items()
                    if name != "__metadata__")
    if os.fstat(weight.fileno()).st_size != 8 + header_size + data_size:
        raise SystemExit("Truncated or invalid safetensors download")
CHECK_WEIGHT
    then
        rm -- "$partial"
        fail "invalid safetensors data for ${destination##*/}"
    fi
    mv -f -- "$partial" "$destination"
    printf '%s\n' "$url_id" > "$destination.url"
}

tela_tag=${TELA_RELEASE_TAG:-$(latest sfumato-ai/tela)}
orchestrator_tag=${TELA_ORCHESTRATOR_RELEASE_TAG:-$(latest LetsGenLab/tela-orchestrator)}
printf 'Installing Tela %s cu134 and Orchestrator %s on %s (sm_%s)\n' \
    "$tela_tag" "$orchestrator_tag" "$profile" "${cap/./}"
install_release sfumato-ai/tela "$tela_tag" tela-linux-x86_64-cu134.tar.gz
install_release LetsGenLab/tela-orchestrator "$orchestrator_tag" tela-orchestrator-linux-amd64
tela="$root/releases/tela/$tela_tag/bin/tela"
orchestrator="$root/releases/tela-orchestrator/$orchestrator_tag/tela-orchestrator-linux-amd64"

checkpoint="$models/diffusion_models/ref2va.safetensors"
codec="$models/loras/codecopsd_minimax_h3_ref2va.safetensors"
qwen="$models/text_encoders/qwen3vl_32b_minimax_h3_int4.safetensors"
comfy=https://huggingface.co/Comfy-Org/MiniMax-H3/resolve/4b53a35191437de05370da548e59aeabe2a5a09a

export TELA_MODELS="$models" COMFYUI_MODELS=off
download_weight "$base_url" "$checkpoint"
download_weight "$codec_url" "$codec"
download_weight https://huggingface.co/sfumato-ai/MiniMax-H3-INT4/resolve/7b3aca37f1a8447cf60e64108a0e6ae12a5cec2b/text_encoders/qwen3vl_32b_minimax_h3_int4.safetensors "$qwen"
for weight in minimax_h3_video_vae_int8_convrot.safetensors minimax_h3_audio_vae_fp32.safetensors; do
    download_weight "$comfy/vae/$weight" "$models/vae/$weight"
done

doctor=$("$tela" doctor --json) || fail 'Tela doctor failed after installing models'
[[ $doctor =~ \"codec_gazer\"[[:space:]]*:[[:space:]]*true ]] || fail 'Tela cu134 release is missing CodecOPSD support'

# Keep the token outside the workspace and Supervisor configuration.
if [[ -z ${TELA_ORCHESTRATOR_KEY:-} ]]; then
    if [[ -s $config/key.env ]]; then
        source "$config/key.env"
    else
        TELA_ORCHESTRATOR_KEY=$(python3 -c 'import secrets; print(secrets.token_hex(32))')
    fi
fi
export TELA_ORCHESTRATOR_KEY
printf 'export TELA_ORCHESTRATOR_KEY=%q\n' "$TELA_ORCHESTRATOR_KEY" > "$config/key.env"
chmod 0600 "$config/key.env"
{
    printf '#!/bin/bash\nexport TELA_MODELS=%q COMFYUI_MODELS=off\n' "$models"
    printf 'exec'
    printf ' %q' "$tela" serve --listen 127.0.0.1:8765 --checkpoint "$checkpoint" \
        --text-encoder "$qwen" --quant dit=int8 --quant vae-video-dec=int8 \
        --sampler euler --steps 32 --cfg 4.5 --shift 6/3 --vram-budget "$vram_budget" \
        --lora "$codec:1.0:ref" --ref-tokens codec
    printf '\n'
} > "$config/start-tela"
{
    printf '#!/bin/bash\nset -e\nsource %q\n' "$config/key.env"
    printf 'export TELA_ORCHESTRATOR_WORKSPACE=%q\n' "$root/jobs"
    printf 'exec %q -listen %q -tela-port 8765\n' "$orchestrator" "$listen_host:18080"
} > "$config/start-orchestrator"

# Use separate port from Vast's Jupyter and separate process groups for shutdown.
for service in tela orchestrator; do
    cat > "/etc/supervisor/conf.d/tela-ref2va-$service.conf" <<SUPERVISOR
[program:tela-ref2va-$service]
command=/bin/bash $config/start-$service
directory=$root
autostart=true
autorestart=true
stopasgroup=true
killasgroup=true
stdout_logfile=$root/logs/$service.log
redirect_stderr=true
SUPERVISOR
done
supervisorctl reread
supervisorctl update tela-ref2va-tela tela-ref2va-orchestrator
supervisorctl restart tela-ref2va-tela tela-ref2va-orchestrator

# Readiness checks exercise the real listeners without submitting a render.
python3 - <<'CHECK_SERVICES'
import json
import os
import time
import urllib.error
import urllib.request

http = urllib.request.build_opener(urllib.request.ProxyHandler({}))
deadline = time.monotonic() + 300
while time.monotonic() < deadline:
    try:
        with http.open("http://127.0.0.1:8765/health", timeout=5) as health:
            if json.load(health)["status"] != "ok":
                raise ValueError("Tela is not healthy")
        with http.open("http://127.0.0.1:8765/v1/models", timeout=5) as models:
            if "ref2va" not in models.read().decode():
                raise ValueError("Ref2VA is missing")
        with http.open("http://127.0.0.1:18080/health", timeout=5) as health:
            if json.load(health)["status"] != "ok":
                raise ValueError("Orchestrator does not report Tela ready")
        endpoint = "http://127.0.0.1:18080/jobs/tela-provision-readiness"
        for headers, expected in (
            ({}, 401),
            ({"Authorization": "Bearer " + os.environ["TELA_ORCHESTRATOR_KEY"]}, 404),
        ):
            try:
                http.open(urllib.request.Request(endpoint, headers=headers), timeout=5).close()
            except urllib.error.HTTPError as error:
                if error.code == expected:
                    continue
                raise
            raise ValueError("Unexpected Orchestrator readiness response")
        break
    except (OSError, ValueError, KeyError):
        time.sleep(3)
else:
    raise SystemExit("Tela services did not become ready. See /workspace/tela-ref2va/logs/")
CHECK_SERVICES

printf 'Tela %s is ready after %ss. Orchestrator listens on %s:18080.\n' \
    "$profile" "$SECONDS" "$listen_host"
