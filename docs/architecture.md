# Hearth architecture

```mermaid
flowchart LR
  V[Voice PE] <-->|16 kHz PCM| H[Hearth]
  H <-->|Optional wake clip and word timings| W[Local Parakeet]
  B[Browser mic] <-->|16 kHz PCM| H
  A[Assist STT and TTS] <--> C[Conversation entity]
  C <-->|JSON turns| H
  H <-->|Live WebSocket| L[GPT-Live]
  L <-->|delegation| R[Responses model]
  H <-->|Assist turns| R
  H <-->|Streamable HTTP| M[Home Assistant MCP and other servers]
  H <-->|Chat Completions| G[Hermes API server]
  B -->|Admin API| H
```

## Why this shape

[ha-openai-realtime](https://github.com/craig-b/ha-openai-realtime) demonstrates a dedicated Voice PE firmware and Home Assistant integration. [maxmaxme/voice-assistant](https://github.com/maxmaxme/voice-assistant) brings voice, a web panel and MCP into one service. [The stock-firmware approach](https://github.com/hiddenswitch/homeassistant-realtime-voice-component) is attractive for existing Assist pipelines. Hearth separates the native duplex path from the turn-based path so the device can keep streaming during playback, while stock Assist clients keep their configured STT and TTS.

[LiveKit Agents](https://github.com/livekit/agents) is a useful base for rooms, WebRTC and media routing. In this design one device speaks to one model at a time. A single Go process can accept the device stream, reach private services directly and serve the browser without an additional media server. The tradeoff is that Hearth owns queueing, timing, reconnect behavior and device audio quality. ESPHome supplies the board drivers, network, local wake word and build system.

## Live sessions

[server.go](../server.go) registers the HTTP routes. [voice.go](../voice.go) authenticates clients and handles their WebSocket frames. [live.go](../live.go) manages the upstream connection and [bridge.go](../bridge.go) coordinates the two streams. The bridge loop owns session state. A separate worker executes local calls in order and returns results over a channel.

1. Wake starts a fresh socket. A transport implements `voicePort` in [voice.go](../voice.go) or speaks the network protocol below. A reader collects microphone frames during startup. At 20 ms/frame the channel holds about five seconds before applying backpressure.
2. The server loads one configuration snapshot, starts MCP discovery in parallel with connecting to the [GPT-Live primary WebSocket](https://developers.openai.com/api/reference/resources/live/primary-websocket), and sends `session.start`. The selected format is 16 kHz in both directions. No model key reaches the device.
3. Once `session.started` arrives, Hearth forwards base64 PCM in `session.input_audio.append` and decodes `session.output_audio.delta` for playback. It forwards transcript deltas for captions. Input transcripts arriving while speaking flush queued playback. GPT-Live handles the ongoing conversation. This is an interruption heuristic, not word-accurate playback tracking.
4. [Responses delegation](https://developers.openai.com/api/docs/guides/live-delegation) lets the configured text model select a local function. Hearth requests serial calls and dispatches completed `response.output_item.done` items inside `response.event`. A worker runs calls in order without blocking audio. It sends one `response.item.create` with the matching call ID and a `response.create` continuation. Repeated IDs are ignored within that socket.
5. Live delegates sign-offs and standalone commands to the same Responses backend. After a successful self-contained command or a clear sign-off, the backend can call `end_conversation`. This voice-only tool stays out of the device action log. Hearth accepts it only from the current delegation with no outstanding tool work. A new user transcript, delegation or action cancels the scheduled close.
6. [Live transcripts](https://developers.openai.com/api/docs/guides/live-conversations#transcript-deltas) arrive in fragments. A backend result can precede speech. Hearth gives the final reply up to five seconds to start and waits for 1.25 seconds of quiet after the last caption or audible PCM. This is a heuristic. A long pause or network delay can clip a reply. Hearth sends `session.close`, waits up to one second for `session.closed`, then sends the client `end`.
7. The configured idle timeout remains the fallback. Transcripts and delegation activity reset it, as does audible output while finishing. Raw microphone packets never reset it. Outstanding local tool calls suspend the idle timer. The session has a 20-minute ceiling, 64 unique calls and at most eight queued or executing. Closing the socket cancels local work. It cannot recall a command already received by another system.

## Voice PE wake verification

In the optional server-checked modes, the first part of step 1 uses a device-only WebSocket at `/api/voice/wake`. This separate route prevents older Hearth servers from treating speech candidates as direct starts. The regular `/api/voice` route still supports the center button, local-only detection, legacy firmware and browser authentication. A device key grants direct access. Phrase verification reduces accidental starts and provides no speaker authentication.

1. Speech mode arms after 240 ms of quiet. It keeps up to 800 ms before the VAD onset, bounded by the preceding quiet interval, and requires 60 ms of activity. Model hits use up to 1.8 s of history. Verified mode uses only model hits. The microphone queue retains up to six seconds of history by position so a new wake can survive another check and socket shutdown. A button start excludes prior audio. Mute clears pending triggers and queued audio.
2. The device adds `?trigger=speech` or `?trigger=model` and sends up to 120 consecutive 640-byte frames. [Hearth](../wake.go) sends the first 80 or 100 frames respectively to the [local verifier](../wake/server.py) at `POST /transcribe`. Parakeet receives raw PCM without expected text or credentials. It groups subword tokens at spaces, calculates geometric mean confidence and excludes trailing punctuation from the end time. A whole-word prefix of at least two words with confidence ≥0.95 per word and 200 ms of trailing audio can start Live immediately.
3. Otherwise Hearth retries with all 120 frames (2.4 s). If the first two words match a longer phrase, `wake_more` allows up to 200 frames (4 s). A two-word phrase can also get one local four-second retry when the second word matches at ≥0.95 confidence and either the preview matched both words or the device model fired. That retry must independently match both words by 2.4 s with confidences ≥0.85 and ≥0.95. Other full checks require 0.35 confidence per word or 0.85 for a single-word phrase. Initial “OK” and “okay” are equivalent. Legacy clients omit the query and use a single 120-frame check. The entire check has a nine-second deadline.
4. A mismatch sends only `end`. Errors send `error` and `end`. Neither path contacts Live or tools. For updated firmware, `wake_accepted` lights the ring while Live starts. After `session.started`, Hearth sends `ready` immediately. It streams audio from the end of the final spoken wake token through the recognized window, then drains frames already in transit in order. The device continues from its next unsent frame. Timeout or overflow aborts the session.

[Device input](../device_audio.go) uses a single [sample clock](https://developers.openai.com/api/docs/guides/voice-websockets) for buffered and incoming audio. Hearth sends at most 20 ms per append, with the return audio path active throughout. When a backlog exists, it can shorten pauses after 300 ms of near-silence (peak at or below 96 PCM units at target gain or 3 before amplification). It keeps sending silence when caught up. The Voice PE applies 4× gain before converting XMOS samples to PCM16 and reports it in the X-Hearth-Mic-Gain header. Older firmware defaults to 1×. Hearth accounts for this when setting the combined gain, targeting at most 48× for verified speech and 4× for button or device-only starts. A limiter reduces gain for louder frames and restores it gradually. For verified sessions, incoming frames are attenuated by 12 dB while the device is receiving audible playback and for 350 ms afterward. This reduces speaker leakage while leaving the microphone open. Browser audio bypasses this processing.

The optional Compose service downloads [Parakeet TDT 0.6B v2](../wake/NOTICE) at build time and runs offline. It defaults to CPU and supports [NVIDIA GPU acceleration](../README.md#nvidia-acceleration-for-wake-phrases). Speech mode can transmit ordinary conversations to the Hearth host. No clip or transcription is saved by Hearth or the verifier. See [setup and tradeoffs](../firmware/README.md#choose-a-wake-word) and [wake integration tests](../wake_test.go).

## Client protocol

Connect to `/api/voice` with a device bearer key on the HTTP upgrade. A same-origin browser instead sends `{"type":"auth","token":"<admin key>"}` as the first message within five seconds. No credentials in URLs. Keep sending silence between utterances. Binary messages are raw signed 16-bit little-endian mono PCM at 16,000 Hz, without a container. Send 640 bytes every 20 ms. The server accepts even messages up to 16 KiB and sends chunks up to 1,280 bytes.

Text events have a `type`, with optional `message` and `role`. Handle `ready`, `listening`, `thinking`, `speaking`, `clear` (flush speaker), `transcript` (append exact fragments by speaker), `tool`, `error` and `end`. On a normal `end`, stop sending microphone audio immediately and let queued playback finish. Close to hang up. Open a fresh socket for the next wake. See [the reference device](../firmware/README.md).

## Shared tools and Assist

[tools.go](../tools.go) assembles a registry per turn or socket. Only registered functions can run. [mcp.go](../mcp.go) implements the [Streamable HTTP transport](https://modelcontextprotocol.io/specification/2025-06-18/basic/transports), negotiating a session, paging through tools, routing namespaced calls and releasing the session. Original names are checked against the case-sensitive allowlist before publication. Up to 128 functions are exposed, in configured order. Failed discovery omits the affected server. Use connection checks to diagnose it.

[Hermes](../hermes.go) uses `POST /v1/chat/completions` and a random per-conversation `X-Hermes-Session-Id`. To support another agent, register its schema and handler with `cat.add` in `discover`. Agent permissions remain external. [The shared HTTP client](../outbound.go) rejects redirects to keep credentials on the configured endpoint. The server never automatically retries an ambiguous action after a transport failure.

[assist.go](../assist.go) sends text turns through the Responses API with the same registry and `store:false`. It replays function and reasoning items within a turn, then keeps up to eight spoken exchanges in memory. A conversation expires after 30 minutes of inactivity, checked on the next request. Server restart clears that history. Up to 256 conversations are retained and overlapping requests for one ID are rejected. Home Assistant owns the chat ID. Device ID is accepted for compatibility but room inference is not implemented.

## Boundaries and verification

The web console can change server destinations and credentials, so the admin key is privileged. Device and Assist keys are separate HMAC-derived credentials, shared by all clients of each type. Configuration lives in a local volume. Hearth does not record audio or write transcripts to disk. OpenAI receives active audio, prompts, tool definitions and results. MCP services receive selected calls. Hermes receives delegated task text and may persist history according to its own settings. The browser shows captions until cleared or reloaded.

[Integration tests](../server_test.go) run without vendor credentials against loopback HTTP and WebSocket servers. They exercise secret masking and retention, key separation, MCP initialization, pagination, event streams, filtering, context, audio in both directions, interruption and deduplication. Passing mocks cannot establish hardware acoustics, provider access or compatibility with a particular Home Assistant installation. Perform the hardware checks in the firmware guide and test a read-only request through Assist before enabling control.

## Wake audio tests

Run `go test ./...` for simulated verifier and Live tests. Compile and run `tests/capture_queue.cpp` with a C++17 compiler for microphone wraparound, rejection, overflow and reset checks.

For a real CPU recognition run, use the Python packages and local int8 model from [the Wake build](../wake/Dockerfile). Put mono PCM16 WAV files named `<voice>-<row>.wav` in `.cache/wake-eval`. Rows in [wake_phrases.tsv](../tests/wake_phrases.tsv) start at zero and give the configured phrase, expected activation (1 or 0) and spoken text. To generate 20 AI voice samples with OpenAI, set `OPENAI_API_KEY` in the process environment and add `--openai` to the first command. This optional step sends only test sentences to the speech API and incurs usage charges.

```powershell
python tests/wake_samples.py .cache/wake-eval --model /path/to/local/int8/model
$env:HEARTH_WAKE_SAMPLES = '.cache/wake-eval/results.jsonl'
go test -v -run '^TestWakeSamples$'
```

The test simulates a speech onset and runs actual Parakeet decodes through the Go matcher. It measures recognition on those clips. It does not exercise the hardware VAD, room acoustics, Wi-Fi or Live.
