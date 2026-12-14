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

1. Wake starts a fresh socket. A transport implements `voicePort` in [voice.go](../voice.go) or speaks the network protocol below. A reader collects microphone frames during startup. At 20 ms/frame the channel holds about five seconds before applying backpressure.
2. The server loads one configuration snapshot, starts MCP discovery in parallel with connecting to the [GPT-Live primary WebSocket](https://developers.openai.com/api/reference/resources/live/primary-websocket), and sends `session.start`. The selected format is 16 kHz in both directions. No model key reaches the device.
3. Once `session.started` arrives, Hearth forwards base64 PCM in `session.input_audio.append` and decodes `session.output_audio.delta` for playback. It forwards transcript deltas for captions. Input transcripts arriving while speaking flush queued playback. GPT-Live handles the ongoing conversation. This is an interruption heuristic, not word-accurate playback tracking.
4. [Responses delegation](https://developers.openai.com/api/docs/guides/live-delegation) lets the configured text model select a local function. Hearth requests serial calls and dispatches completed `response.output_item.done` items inside `response.event`. A worker runs calls in order without blocking audio. It sends one `response.item.create` with the matching call ID and a `response.create` continuation. Repeated IDs are ignored within that socket.
5. Live delegates sign-offs and standalone commands to the same Responses backend. After a successful self-contained command or a clear sign-off, the backend can call `end_conversation`. This voice-only tool stays out of the device action log. Hearth accepts it only from the current delegation with no outstanding tool work. A new user transcript, delegation or action cancels the scheduled close.
6. [Live transcripts](https://developers.openai.com/api/docs/guides/live-conversations#transcript-deltas) arrive in fragments. A backend result can precede speech. Hearth gives the final reply up to five seconds to start and waits for 1.25 seconds of quiet after the last caption or audible PCM. This is a heuristic. A long pause or network delay can clip a reply. Hearth sends `session.close`, waits up to one second for `session.closed`, then sends the client `end`.
7. The configured idle timeout remains the fallback. Transcripts and delegation activity reset it, as does audible output while finishing. Raw microphone packets never reset it. Outstanding local tool calls suspend the idle timer. The session has a 20-minute ceiling, 64 unique calls and at most eight queued or executing. Closing the socket cancels local work. It cannot recall a command already received by another system.

## Voice PE wake verification

In the optional server-checked modes, the first part of step 1 uses a device-only WebSocket at `/api/voice/wake`. This separate route prevents older Hearth servers from treating speech candidates as direct starts. The regular `/api/voice` route still supports the center button, local-only detection, legacy firmware and browser authentication. A device key grants direct access. Phrase verification reduces accidental starts and provides no speaker authentication.

1. The ESP32 keeps a rolling 1.8 s history. Speech mode arms after 300 ms of quiet, filters brief activity spikes and sends up to 600 ms of history on speech onset. It counts quiet time during verification so a fresh onset in the last 300 ms can still trigger after rejection. When idle, a trained wake-word hit also triggers a check with up to 1.8 s of history. Verified mode uses only this trained trigger. It sends the history and subsequent speech as 120 consecutive 640-byte frames (2.4 s total), then holds further audio in PSRAM. A button start discards idle history. Mute cancels pending work and clears the microphone queue.
2. [Hearth](../wake.go) sends just this clip to the [private verifier](../wake/server.py) using `POST /transcribe` with raw PCM. The verifier has no expected phrase, API key or tools. Parakeet groups subword tokens at spaces and returns up to five words. Word confidence is the geometric mean of token probabilities, and the end time excludes trailing punctuation. A configured phrase must match the initial whole words. The initial spellings “OK” and “okay” are equivalent. Single words require higher confidence. The seven-second deadline covers both receiving the clip and inference.
3. A mismatch sends only `end`. A disabled or failing verifier sends `error` and `end`. Neither path starts discovery or Live. On a mismatch, speech mode keeps only the usual rolling history from audio recorded after the clip. Errors clear the queue.
4. Only an accepted candidate proceeds to step 2 of Live startup. Hearth sends audio from 120 ms before the estimated phrase end through the end of the clip, then signals `ready`. The small overlap protects the first syllable of the command and may include the end of the wake word. The device resumes with frame 121 on the same socket. A timeout or overflow aborts the attempt.

The optional Compose service downloads [Parakeet TDT 0.6B v2](../wake/NOTICE) at build time and runs offline. It defaults to CPU and supports [NVIDIA GPU acceleration](../README.md#nvidia-acceleration-for-wake-phrases). Speech mode can transmit ordinary conversations to the Hearth host. No clip or transcription is saved by Hearth or the verifier. See [setup and tradeoffs](../firmware/README.md#choose-a-wake-word) and [wake integration tests](../wake_test.go).

## Client protocol

Connect to `/api/voice` with a device bearer key on the HTTP upgrade. A same-origin browser instead sends `{"type":"auth","token":"<admin key>"}` as the first message within five seconds. No credentials in URLs. Keep sending silence between utterances. Binary messages are raw signed 16-bit little-endian mono PCM at 16,000 Hz, without a container. Send 640 bytes every 20 ms. The server accepts even messages up to 16 KiB and sends chunks up to 1,280 bytes.

Text events have a `type`, with optional `message` and `role`. Handle `ready`, `listening`, `thinking`, `speaking`, `clear` (flush speaker), `transcript` (append exact fragments by speaker), `tool`, `error` and `end`. On a normal `end`, stop sending microphone audio immediately and let queued playback finish. Close to hang up. Open a fresh socket for the next wake. See [the reference device](../firmware/README.md).

## Shared tools and Assist

[tools.go](../tools.go) assembles a registry per turn or socket. Only registered functions can run. [mcp.go](../mcp.go) implements the [Streamable HTTP transport](https://modelcontextprotocol.io/specification/2025-06-18/basic/transports), negotiating a session, paging through tools, routing namespaced calls and releasing the session. Original names are checked against the case-sensitive allowlist before publication. Up to 128 functions are exposed, in configured order. Failed discovery omits the affected server. Use connection checks to diagnose it.

Hermes implements the `agent` interface through `POST /v1/chat/completions` and uses a random per-conversation `X-Hermes-Session-Id`. To support a different agent, implement `Ask` and register it in `discover`. Agent permissions remain external. The server never automatically retries an ambiguous action after a transport failure.

[assist.go](../assist.go) sends text turns through the Responses API with the same registry and `store:false`. It replays function and reasoning items within a turn, then keeps up to eight spoken exchanges in memory. A conversation expires after 30 minutes of inactivity, checked on the next request. Server restart clears that history. Up to 256 conversations are retained and overlapping requests for one ID are rejected. Home Assistant owns the chat ID. Device ID is accepted for compatibility but room inference is not implemented.

## Boundaries and verification

The web console can change server destinations and credentials, so the admin key is privileged. Device and Assist keys are separate HMAC-derived credentials, shared by all clients of each type. Configuration lives in a local volume. Hearth does not record audio or write transcripts to disk. OpenAI receives active audio, prompts, tool definitions and results. MCP services receive selected calls. Hermes receives delegated task text and may persist history according to its own settings. The browser shows captions until cleared or reloaded.

[Integration tests](../server_test.go) run without vendor credentials against loopback HTTP and WebSocket servers. They exercise secret masking and retention, key separation, MCP initialization, pagination, event streams, filtering, context, audio in both directions, interruption and deduplication. Passing mocks cannot establish hardware acoustics, provider access or compatibility with a particular Home Assistant installation. Perform the hardware checks in the firmware guide and test a read-only request through Assist before enabling control.
