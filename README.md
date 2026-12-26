# Hearth

![Hearth](custom_components/hearth/brand/icon.png)

Hearth connects a Home Assistant Voice Preview Edition or a browser to GPT-Live. A native Home Assistant conversation agent also accepts turn-based Assist requests. Both paths can control exposed devices through Home Assistant MCP and delegate longer jobs to Hermes.

## Home Assistant Marketplace

Choose **Add from link** and enter `https://github.com/d1vanloon/assistant` as an integration. Requires Home Assistant 2026.12 or later and a running Hearth server. [Installation and automations](docs/home-assistant.md) · [Report issues](https://github.com/d1vanloon/assistant/issues)

The Assist integration also discovers each connected Voice PE running matching Hearth firmware. Control volume, audio playback, announcements, timer chimes, the RGB ring and microphone capture. Start or stop a session and track its phase, activity and hardware mute state.

## Run with Docker Compose

From this directory on Windows, with Docker Desktop running in Linux container mode, run

```powershell
.\Start-Hearth.ps1
```

The script generates a random admin key in a new `.env` file if needed and runs `docker compose up --build -d`. It leaves existing settings alone. On Linux or macOS, use

```sh
if [ ! -e .env ]; then
  (umask 077 && printf 'HEARTH_ADMIN_KEY=%s\n' "$(openssl rand -hex 32)" > .env)
fi
docker compose up --build -d
```

1. Open [Hearth](http://127.0.0.1:8080) on the Docker host. In **Settings**, enter the value after `HEARTH_ADMIN_KEY=` in `.env`. Keep the file private. The browser keeps this key in session storage until you sign out or close the tab.
2. Add an [OpenAI project key](https://developers.openai.com/api/docs/quickstart) with access to GPT-Live and the selected Responses model. Defaults are `gpt-live-1.1`, `marin`, and `gpt-6-luna`. Both models incur API usage. Save settings and use **Check connections**. This checks model endpoints and discovers tools without generating speech or executing actions.
3. Try **Home → Start a conversation** and allow microphone access. Use localhost or HTTPS for browser audio. Try a simple command, then start a new conversation and ask a question with a follow-up.
4. For other devices, publish the service to a reachable private interface. Compose initially binds only to loopback. Add `HEARTH_BIND=192.168.1.50` to `.env` using the Docker host's own LAN address and rerun `docker compose up -d`. Use that address instead of localhost after changing the binding. Prefer a trusted TLS reverse proxy with WebSocket upgrade support and the original Host header. Keep the service off the public internet. HTTP and ws transmit audio and keys in clear text.
5. **Settings → Show device keys** reveals separate Voice PE and Assist keys. Follow the [Voice PE build, USB install and recovery guide](firmware/README.md) and [Home Assistant Assist guide](docs/home-assistant.md). Neither needs the admin key or OpenAI key.

Use `GET /healthz` for liveness and `docker compose down` to stop. The named `hearth-data` volume contains plaintext provider credentials in `/data/config.json`. Protect the Docker host, volume and backups. Keep `.env` across restarts. Changing the admin key also rotates both derived client keys. Update Assist and rebuild the device after rotation. New settings apply on the next conversation or Assist turn.

In **Settings → Model and voice**, set **Continuation window (seconds)** to choose how long you can resume a conversation on the same Voice PE or in the same browser tab. The default is 30 seconds. Choose up to 300 seconds or enter 0 to always start fresh. The window starts when the voice session ends. Hearth keeps up to 16 recent dialogue entries in memory and reuses the Hermes conversation ID during that window. Home Assistant Assist keeps its own conversation history.

### Service logs

```sh
docker compose logs --tail 100 -f hearth wake
```

Use only `hearth` if the wake verifier is disabled. With the published Compose file, add `-f compose.published.yaml` after `docker compose` and use `wake-cuda` for the NVIDIA profile.

- Follow `session_id` across Hearth and Wake to see transcription timing, recognized word counts and confidence, and wake acceptance, rejection, or failure. Device-only wakes and button presses appear as device voice sessions in Hearth.
- For Voice PE, compare `voice_audio_progress` about three seconds after Live opens with `voice_audio_summary` at close. `device_received_ms` counts all device audio including the wake clip. If it stops at 2400 ms after a normal wake, check whether the device resumed sending. `mic_peak_dbfs` measures raw input after the verification window. A value of −96 means no signal was measured. `live_input_ms` and `live_input_peak_dbfs` describe audio written to Live after gain and pacing. `playback_ms` and `playback_peak_dbfs` describe audio returned to the device, including silence. These measurements work with text logging off.
- In Hearth, the same ID follows voice speech detection, listening and speaking states, model delegation, tool calls, and session closure. Assist uses a stable session ID for the conversation and a separate `turn_id` for each request. Tool calls include the name, outcome, and duration, including failures reported by MCP.
- Set `HEARTH_LOG_CONVERSATION_TEXT=true` in `.env` and recreate Hearth with your usual Compose command to include recognized wake words, streamed voice transcript fragments, and Assist input and replies. This setting defaults to `false`. Audio, credentials, tool arguments, and tool results are excluded from these logs. Opting in can record ordinary room speech picked up during a wake attempt. Docker retains existing entries when you turn text logging off.

### Run published images

Set `HEARTH_ADMIN_KEY` in `.env` as above and start Hearth with the standalone [published-image Compose example](compose.published.yaml).

```sh
docker compose -f compose.published.yaml up --pull always -d
```

For custom wake phrases, set `COMPOSE_PROFILES=wake` for CPU or `COMPOSE_PROFILES=wake-cuda` for NVIDIA and rerun the command. Use one Wake profile at a time and stop the active Wake service before switching profiles. See the [NVIDIA host setup](#nvidia-acceleration-for-wake-phrases).

The example pulls the `canary` tag from GitHub Container Registry. Set `HEARTH_IMAGE_TAG` in `.env` to select a published tag for all enabled services. Run `docker login ghcr.io` if the packages require authentication.

## Ending a voice conversation

In the browser and on Voice PE, Hearth can finish after confirming a simple command like “turn on the lights.” For open-ended requests like “tell me about my schedule,” it stays available for follow-ups. Say “that's all I needed, thanks” or sign off in your own words to wrap up. If you interrupt the final reply, Hearth keeps listening.

The models decide from context, so they can miss a cue. You can always end the conversation with the browser button or Voice PE center button. The **Idle timeout** in Settings still applies when the conversation goes quiet (30 seconds by default).

## Connect your home

In Home Assistant, enable the [Model Context Protocol server](https://www.home-assistant.io/integrations/mcp_server/) and expose only the entities you want available to voice. Use a dedicated non-admin account and a long-lived access token. In Hearth, enable the prefilled **home** server, replace the hostname with one resolvable from the container, and enter the token without a Bearer prefix. The general endpoint is `http://homeassistant.local:8123/api/mcp`. Prefer `/api/mcp/assist` when offered for device control only. Docker DNS may require a LAN IP instead of a .local address.

Save, then check connections to see the original tool names. An empty allowlist exposes every discovered tool from that server. To restrict access, enter exact names separated by commas, save, and check again. Start with a read-only state request before controlling a test light. Additional servers use the same Streamable HTTP interface. Tokens are optional for local services that do not require authentication. OAuth negotiation, legacy SSE endpoints and stdio servers are outside this adapter.

## Connect Hermes

Enable the [Hermes API server](https://hermesagent.com/docs/user-guide/features/api-server) on a private network reachable from Hearth and configure its authentication and tools. Set **Hermes URL** to the API root including `/v1`, for example `http://hermes:8642/v1` on a shared network or `http://host.docker.internal:8642/v1` for a reachable Docker Desktop host service. Enter its API server key and model alias, usually `hermes-agent`. Save and check connections. Try “Ask Hermes to research two options for a quiet desk fan and summarize the differences.”

Hearth passes the delegated request to Hermes with a per-conversation session ID. Hermes retains its own profile, tools and permissions. The voice surface returns text summaries. A delegated call can run for up to 140 seconds. Longer work needs a background workflow on the agent. Closing voice cancels outstanding HTTP requests but cannot undo actions or guarantee a remote job has stopped.

**Access matters.** A wake word does not identify a speaker. Anyone within earshot can invoke enabled tools. Restrict capabilities at Home Assistant and Hermes, including what Hermes can do independently of Hearth's MCP allowlist. The prompt asks for confirmation on consequential actions, but this is not an authorization mechanism. Use a dedicated restricted profile for shared rooms.

## Voice PE and Assist

The [firmware](firmware/) includes **Hey Jarvis**. Choose `local` for device-only recognition or press the center button. After [one USB install](firmware/README.md#build-and-install), use [encrypted OTA](firmware/README.md#update-over-wi-fi) to update firmware and models over Wi-Fi. The side switch mutes and closes a session. The dial adjusts playback. The firmware replaces stock ESP32 functionality, so use the recovery link in its guide to return to stock.

For **Hey Jarvis and custom wake phrases**, add `COMPOSE_PROFILES=wake` to `.env`, rerun `docker compose up --build -d`, and enter a phrase such as **Hey Jarvis** under **Settings → Wake phrases**. Save and check connections. Keep the default `wake_mode: speech` in [the Voice PE YAML](firmware/hearth-voice-pe.yaml) and [build and flash it once](firmware/README.md#choose-a-wake-word). You can then change phrases in Settings. Say “Hey Jarvis, turn on the lights” without waiting for a beep.

Speech mode sends short clips of **ordinary room speech** to your Hearth server for local recognition. The device can also send a clip when its built-in model hears the phrase after a missed speech onset. For fewer uploads, use `wake_mode: verified` with a matching device model. You can [train a new microWakeWord model](training/README.md) from your own recordings. In both modes, a failed check ends the attempt before Hearth opens GPT-Live or contacts tools. Local mode, button starts, browser voice and Assist ignore the server phrase list.

**Upgrading speech mode**

Rebuild **both Hearth and Wake** with your usual Compose profile before updating the device. Older firmware still works with the updated server. New installations start with **Hey Jarvis**. Existing settings, including an empty phrase list, are preserved. Check **Settings → Wake phrases** and save any changes. Install the updated firmware using [OTA](firmware/README.md#update-over-wi-fi) or USB. **The firmware now defaults to speech mode**, which checks ordinary speech on your server. Choose `verified` or `local` before building if you prefer the device model to gate uploads.

Say “Hey Jarvis, turn on the lights” in one breath. The light ring stays off during background checks, turns pale blue on acceptance and cyan when Live is ready. Try “Hey Travis” followed by a fresh wake to check recovery. See the [device checks](firmware/README.md#device-acceptance-checks) and [audio regression tests](docs/architecture.md#wake-audio-tests).

The [Assist component](custom_components/hearth/) works independently with existing Home Assistant speech-to-text and text-to-speech providers. Its conversation entity sends text to Hearth. This is also a way to try Hearth with stock Assist devices before reflashing.

See [Architecture and protocol](docs/architecture.md) for design tradeoffs, extension points, limitations and test coverage.

### NVIDIA acceleration for wake phrases

The optional Wake service uses [Parakeet TDT 0.6B v2](https://huggingface.co/nvidia/parakeet-tdt-0.6b-v2) locally. The CPU image includes the int8 model. The GPU image includes full precision weights. To run on an NVIDIA GPU, keep `COMPOSE_PROFILES=wake` in `.env` and run

```sh
docker compose -f compose.yaml -f compose.nvidia.yaml up --build -d
docker compose -f compose.yaml -f compose.nvidia.yaml logs wake
```

The override gives Wake access to one GPU and builds an image with CUDA 12 libraries. On Windows, use Docker Desktop with the WSL 2 backend and an updated NVIDIA driver. On Linux, install an updated NVIDIA driver and configure the NVIDIA Container Toolkit for Docker. [Docker Desktop GPU setup](https://docs.docker.com/desktop/features/gpu/) · [NVIDIA Container Toolkit setup](https://docs.nvidia.com/datacenter/cloud-native/container-toolkit/latest/install-guide.html)

Wake logs `wake_verifier_ready` with `device` set to `cuda` after a startup inference check. Use **Settings → Check connections** to check that Hearth can reach it.

To use the override automatically with `Start-Hearth.ps1` or plain `docker compose` commands, add `COMPOSE_FILE=compose.yaml;compose.nvidia.yaml` to `.env` on Windows, or `COMPOSE_FILE=compose.yaml:compose.nvidia.yaml` on Linux. To switch back to CPU, remove that line if present and run `docker compose -f compose.yaml up --build -d`.

## Development

Go 1.23.5 or newer is sufficient for the server. The browser assets are embedded at build time. No JavaScript package installation is needed.

```powershell
go test -count=1 ./...
go vet ./...
$env:HEARTH_ADMIN_KEY = (go run . keygen).Split('=')[1]
go run .
```

Local runs bind to `127.0.0.1:8080` and use `./data` unless `HEARTH_LISTEN` and `HEARTH_DATA` are set. The development command generates a temporary key for that shell. Use a stable random key when pairing devices.

With Node.js installed, run `node tests/playback.mjs` to check audio playback, interruptions and session endings. Run `node tests/settings.mjs` to check how the settings form builds the configuration payload. Both tests run without a browser, microphone or credentials.

Run the separate Assist tests with `docker build -f tests/Dockerfile -t hearth-assist-test:local .`. The test image installs Home Assistant Core 2026.12.2 and its conversation dependencies. Tests exercise the configuration form and conversation handler with a local HTTP fixture. They do not connect to your home.
