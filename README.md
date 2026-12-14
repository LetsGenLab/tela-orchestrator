# Tela Orchestrator

Tela Orchestrator is a thin Go HTTP server in front of a local [Tela](https://github.com/sfumato-ai/tela) instance. It adds Bearer authentication, input uploads, and completion callbacks for image and video jobs. It runs as a single binary with workspace files for job state and artifacts.

## Run

Start Tela on `127.0.0.1:8765`. On Linux x64, run:

```sh
curl -fLO https://github.com/LetsGenLab/tela-orchestrator/releases/latest/download/tela-orchestrator-linux-amd64
curl -fLO https://github.com/LetsGenLab/tela-orchestrator/releases/latest/download/SHA256SUMS.txt
sha256sum -c --ignore-missing SHA256SUMS.txt
chmod +x ./tela-orchestrator-linux-amd64
export TELA_ORCHESTRATOR_KEY='replace-with-a-random-secret'
./tela-orchestrator-linux-amd64
```

On Windows x64, download `tela-orchestrator-windows-amd64.exe` from the [GitHub Releases](https://github.com/LetsGenLab/tela-orchestrator/releases/latest) and run it from PowerShell.

```powershell
$env:TELA_ORCHESTRATOR_KEY = 'replace-with-a-random-secret'
.\tela-orchestrator-windows-amd64.exe
```

| Environment variable | Purpose |
| --- | --- |
| `TELA_ORCHESTRATOR_KEY` | Required at startup and for file and job API requests |
| `TELA_ORCHESTRATOR_WORKSPACE` | Directory for uploads, job state, and artifacts. Defaults to `.tela-orcehstrator/` relative to the working directory. |

The service listens on `127.0.0.1:8080` by default. Use `-listen` to change the address and `-tela-port` to change Tela's local port. Both processes need access to the same workspace paths. Use HTTPS at the reverse proxy for remote callers.

For one-click GPU setup on Vast.ai, see the [Vast provisioning guide](scripts/README.md).

## HTTP API

`GET /health` relays the local Tela health status and response body without a Bearer token. Orchestrator returns HTTP `502` if it cannot reach Tela. Send `Authorization: Bearer <key>` for the file and job routes.

| Request | Result |
| --- | --- |
| `POST /files` | Upload one multipart field named `file`. Returns `201` with `file_id`. |
| `POST /jobs` | Create an image or video job. Returns `202` with its initial status. Repeating a job ID returns the existing job with `200`, or `409` while its inputs are being prepared. |
| `GET /jobs/{job_id}` | Get the status, an optional error, and the relative `artifact_url` when completed. Successful jobs include Tela's `elapsed_s` when available. For images this comes from the image response's `tela.wall_ms`. |
| `GET /jobs/{job_id}/artifact` | Download the PNG or MP4. |
| `DELETE /jobs/{job_id}` | Clean up a terminal job, its local inputs and artifact, and its Tela record. Returns `204` for a job that has already been removed. |
| `DELETE /files/{file_id}` | Remove an uploaded file ID. Jobs that already attached the file retain their own copy. |

```sh
curl -fsS http://127.0.0.1:8080/files \
  -H "Authorization: Bearer $TELA_ORCHESTRATOR_KEY" \
  -F 'file=@reference.png'
```

Send a job with a unique `job_id`, a public `callback_url`, and a `params` object with Tela render settings. Set `type` to `image` for a PNG, or use `video` (the default) for an MP4. The optional `inputs` array accepts up to 16 uploaded file IDs and public HTTP(S) URLs, mixed in reference order. Orchestrator streams those inputs as multipart files to local Tela. Image jobs with inputs use Tela's image edit endpoint. Each input is limited to 256 MiB, and Tela's `--max-body-mb` limits the combined upload. A failed input download returns an error before submission. Set `params.model` to an installed model name when you need to select a model other than Tela's default.

```json
{
  "job_id": "video_123",
  "type": "video",
  "callback_url": "https://example.com/tela-callback",
  "inputs": ["https://example.com/reference.png"],
  "params": {
    "prompt": "Ocean waves at golden hour",
    "size": "736x1024",
    "frames": 73
  }
}
```

Video jobs accept `params.options` as an ordered array of Tela `key=value` strings. Orchestrator forwards a JSON array or one multipart field named `options` per entry. Tela validates the options. Setting `params.latent_upscaler` appends `latent-upscaler=<value>` after any explicit options.

For SelfLift with Tela v0.5.21, use the following `params` with the model installed under `latent_upscale_models/`. The base size is 384×672 and the output is 768×1344. The two stages use three steps and one step, so set `steps` to 4.

```json
{
  "prompt": "Ocean waves at golden hour",
  "size": "384x672",
  "frames": 124,
  "steps": 4,
  "options": ["latent-upscaler=minimax_h3_latent_upscaler_3d_conv_v1_bf16.safetensors:3+1:size=768x1344"]
}
```

For native video keyframes, set `first_frame` and optionally `last_frame` on the job object. Each field accepts an uploaded file ID or a public HTTP(S) image URL. Leave `inputs` empty for these jobs. Tela uses the server’s configured checkpoint and sampler. Orchestrator resolves the files using the regular upload and download limits, then forwards them as named multipart parts to Tela v0.5.19's `POST /v1/videos`. The job uses the same status, artifact, callback, and cleanup API.

The service checks active video jobs against local Tela once per second between responses. Image jobs run in the background through Tela's synchronous image API. When a job reaches a terminal state, the service sends a JSON POST to `callback_url` with `{"job_id":"video_123"}`. Return a 2xx response to acknowledge delivery. Failed deliveries and acknowledgements containing `{"status":"pending"}` are retried every 30 seconds, up to three retries after the initial attempt. The attempt count is saved with the job and survives restarts. Callbacks can be delivered more than once. The Bearer token is also used for local Tela requests. Callback requests use their own URL and carry no inbound Authorization header.

On callback, fetch the job status. For a completed job, download its artifact with the same Bearer token, then delete the job once the download is safe. Use a new job ID for a new render. If the status is `submission_unknown`, Tela's acceptance could not be confirmed. The service preserves that status across restart and avoids submitting again automatically.

For direct Machine video, send multipart references and render settings to
stock Tela at `POST /v1/videos`. Register the returned native video ID, the
Machine dispatch UUID, and the callback URL with `POST /jobs/watch`. The
Orchestrator polls the native ID and forwards the terminal notification. A
completed receipt includes `native_artifact_path` for direct download.

See the [host setup](scripts/README.md#direct-machine-video-on-the-existing-orchestrator-address). Both media requests stream through the existing authenticated address without an Orchestrator disk copy.

For terminal video jobs, `elapsed_s` measures the time from when Tela starts executing the job until it finishes. Capture it before cleanup, or read the Orchestrator log by job ID afterward. It excludes queue time, callback delivery, and artifact transfer from Orchestrator to the caller.

## Build

```sh
go test ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o tela-orchestrator-linux-amd64 .
```

GitHub Actions tests Linux and Windows and uploads x64 build artifacts on branch pushes and pull requests. Pushing a `vMAJOR.MINOR.PATCH` tag also publishes both binaries and `SHA256SUMS.txt` to GitHub Releases after the builds pass.
