# Vast.ai provisioning

Both scripts install the latest Tela `cu134` and Tela Orchestrator Linux amd64 releases, verify their published SHA-256 checksums, download the Ref2VA INT8 weights, and start both services under Supervisor. Use a `vastai/base-image` template on an x86-64 host with an NVIDIA driver that reports CUDA 13.0 or newer. The default weights take about 55 GB. Allow additional space for the base image, logs, and job outputs.

| Script | GPU | Default Tela VRAM budget |
| --- | --- | --- |
| [provision-blackwell.sh](provision-blackwell.sh) | RTX 5090 and other `sm_120` Blackwell cards | `auto` |
| [provision-universal.sh](provision-universal.sh) | RTX 3090 (`sm_86`) and RTX 4090 (`sm_89`) | `20gb` |

## Launch

1. Create a Vast template based on `vastai/base-image`.
2. Set `PROVISIONING_SCRIPT` to the raw GitHub URL of your chosen script. Open the script above and use its **Raw** link.
3. Add `TELA_ORCHESTRATOR_KEY` as a private environment variable. Clients send it in the `Authorization: Bearer <token>` header.
4. Launch the instance. Provisioning reports readiness when Tela is healthy, the model is listed, and the Orchestrator authentication check passes.

| Environment variable | Behavior |
| --- | --- |
| `TELA_ORCHESTRATOR_KEY` | Required Bearer token. |
| `TELA_BASE_MODEL_URL` | Optional HTTPS URL for a Ref2VA INT8 safetensors checkpoint. Hugging Face `/blob/` links are converted to download URLs. Defaults to [Singularity Ref2VA v1.3 INT8](https://huggingface.co/WarmBloodAban/Minimax-h3_Singularity/blob/main/Minimax-h3_Singularity_ref2va_v1.3_int8.safetensors). |
| `TELA_VRAM_BUDGET` | Optional Tela VRAM budget override, such as `16gb`. |
| `TELA_ORCHESTRATOR_LISTEN_HOST` | Defaults to `127.0.0.1`. Set to `0.0.0.0` if an HTTPS reverse proxy needs to reach Orchestrator over the container network. |

Tela listens on `127.0.0.1:8765`. Orchestrator listens on port `18080`. For direct access from your own machine, set `VAST_HOST` and `VAST_SSH_PORT` to the values shown by Vast, then forward the port over SSH.

```sh
ssh -N -L 18080:127.0.0.1:18080 -p "$VAST_SSH_PORT" "root@$VAST_HOST"
```

Send requests to `http://127.0.0.1:18080` through the tunnel. See the [Orchestrator HTTP API](../README.md#http-api) for job submission and callbacks.

## Model and logs

Both profiles use Ref2VA INT8 with Euler sampling and the [CodecOPSD Ref2VA LoRA](https://huggingface.co/HikariDawn/CodecOPSD-H3-Ref2VA/resolve/main/codecopsd_minimax_h3_ref2va.safetensors). PiFlow compatibility with this checkpoint has not been verified.

Weights are stored under `/workspace/tela-ref2va/models` and reused when provisioning runs again on the same storage. Logs are in `/workspace/tela-ref2va/logs/tela.log` and `/workspace/tela-ref2va/logs/orchestrator.log`.


## Direct Machine video ingress

1. Install the Tela build that supports `PUT /v1/videos/vid_{dispatch_uuid}`
   and keep its listener on loopback. Set `--api-key-file` or `TELA_API_KEY`
   to the same secret the local Orchestrator uses. Restart in a drained window.
2. Include [nginx-direct-video.conf](nginx-direct-video.conf) in the GPU
   origin's HTTPS server. Keep the current control routes pointed at
   Orchestrator. The include uses port 18080 for Orchestrator and 8765 for
   native Tela. Use the host's actual loopback ports. Nginx needs
   `--with-http_auth_request_module`.
3. Build and deploy support in the staging Machine Worker before setting
   `TELA_ORCHESTRATOR_DIRECT_VIDEO_ARTIFACT=1` on that GPU host. On enable,
   Machine video submissions go straight to native Tela. Orchestrator handles
   watch registration, polling, callbacks, authorization, and cleanup commands.
4. Confirm the public ingress rejects unauthenticated submission and content
   requests. For an authenticated probe on an unused UUID, submit an empty
   JSON body. Tela should reject the missing prompt without starting work.
   Test the exact catalog workloads only within their approved budget.

For rollback, stop new direct submissions and keep native content routes
available until direct jobs settle and clean up. Drain direct jobs before
restarting Tela because its active job registry is process-local.
