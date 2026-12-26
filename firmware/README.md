# Hearth firmware for Home Assistant Voice Preview Edition

[Home Assistant controls](../docs/home-assistant.md) use a persistent WebSocket alongside voice sessions. The Assist key can enable capture and start sessions. Physical mute overrides remote starts. Update the server before flashing.

Hearth uses the Voice Preview Edition’s dual microphones, XMOS audio processor, internal speaker, center button, volume dial, and LED ring. The included device model detects **Hey Jarvis**. [Choose the wake mode](#choose-a-wake-word) before building. The center button starts a session directly or cancels an active one. Hearth keeps the microphone stream open while playing replies so you can interrupt or ask a follow-up without saying the wake word again.

## Build and install

1. Install Git and [uv](https://docs.astral.sh/uv/getting-started/installation/). Run the commands below in PowerShell from the repository root. uv installs Python 3.13 if needed and runs the pinned ESPHome version. **Upgrading from earlier Hearth firmware?** Keep your existing secrets and add the OTA key in step 2. Install this version over USB once to enable network updates.

   ```powershell
   if (!(Test-Path firmware\secrets.yaml)) {
       Copy-Item -LiteralPath firmware\secrets.example.yaml -Destination firmware\secrets.yaml
   }
   ```

2. Edit `firmware/secrets.yaml`. Set your 2.4 GHz Wi-Fi credentials, the Hearth server’s LAN address, and the device key configured on the server. Use a URL such as `ws://192.168.1.50:8080/api/voice`. Keep the secrets file and compiled binaries private because the binary embeds the credentials. Use `ws://` on a trusted LAN. For `wss://` behind a TLS proxy, use a server certificate trusted by the ESP-IDF certificate bundle and add an ESPHome [SNTP time source](https://esphome.io/components/time/sntp/) so the device can validate the certificate dates.

   For a new device or a secrets file without an OTA key, generate a unique key once. Copy the output into `firmware/secrets.yaml`, replacing the example line if present. Keep the same key for subsequent builds.

   ```powershell
   uv run --no-project --python 3.13 python -c "import base64, secrets; print('ota_encryption_key:', base64.b64encode(secrets.token_bytes(32)).decode())"
   ```

3. Validate and compile. The first build downloads the ESP32 toolchain, board component, and wake-word models. Use a short checkout path on Windows if CMake reports an object path limit.

   ```powershell
   uv tool run --python 3.13 --from 'esphome==2026.11.3' esphome config firmware\hearth-voice-pe.yaml
   uv tool run --python 3.13 --from 'esphome==2026.11.3' esphome compile firmware\hearth-voice-pe.yaml
   ```

4. Connect the Voice PE with a USB data cable. Replace `COM5` with its actual serial port and upload. If the serial port is missing during upload, hold the center button while reconnecting USB, then release it. This replaces the stock ESP32 firmware and uses an 8 MB flash layout that fits both Voice PE flash capacities. Hearth uses the factory XMOS firmware for audio processing. The [official USB installer](https://esphome.github.io/home-assistant-voice-pe/) can restore the stock ESP32 firmware.

   ```powershell
   uv tool run --python 3.13 --from 'esphome==2026.11.3' esphome upload firmware\hearth-voice-pe.yaml --device COM4
   uv tool run --python 3.13 --from 'esphome==2026.11.3' esphome logs firmware\hearth-voice-pe.yaml --device COM4
   ```

### Update over Wi-Fi

After the USB install, use [encrypted ESPHome OTA](https://esphome.io/components/ota/esphome/) for firmware and model changes. Find the Voice PE’s IP in your router’s client list or the USB logs. Replace `192.168.1.80` below with that address. End any conversation, slide the mute switch on, and leave the device powered throughout the upload and reboot.

```powershell
uv tool run --python 3.13 --from 'esphome==2026.11.3' esphome compile firmware\hearth-voice-pe.yaml
uv tool run --python 3.13 --from 'esphome==2026.11.3' esphome upload firmware\hearth-voice-pe.yaml --device 192.168.1.181
```

Wait for the device to reconnect, unmute and test a button start and wake phrase. Keep TCP port 3232 accessible only on your trusted LAN. The upload uses `ota_encryption_key` from your secrets file. If you lose the key, change the flash layout or cannot reach the device over Wi-Fi, repeat the USB install. [ESPHome safe mode](https://esphome.io/components/safe_mode/) also allows an OTA retry after repeated boot failures when Wi-Fi is reachable.

### Choose a wake word

Set `substitutions.wake_mode` in `hearth-voice-pe.yaml` before compiling. Keep the device URL ending in `/api/voice` for all modes.

| Mode | What opens a connection | How to change phrases |
| --- | --- | --- |
| `local` | A trained microWakeWord hit starts Live directly | Change the device model and reflash |
| `speech` | Voice activity after 300 ms of quiet or a trained model hit sends a candidate clip to Hearth | Edit **Settings → Wake phrases** at any time. No custom model needed |
| `verified` | A microWakeWord hit sends a candidate clip to Hearth | Use a trained model and enter the same phrase in Settings |

**Server setup for speech and verified modes**

1. Add `COMPOSE_PROFILES=wake` to the server's `.env` file and run `docker compose up --build -d`. The optional service downloads [Parakeet TDT 0.6B v2](https://huggingface.co/istupakov/parakeet-tdt-0.6b-v2-onnx) at build time and runs [onnx-asr](https://github.com/istupakov/onnx-asr) on the server CPU by default. See [NVIDIA acceleration](../README.md#nvidia-acceleration-for-wake-phrases) for GPU setup. No verifier port is published. If running Go separately, set `HEARTH_WAKE_URL` to the private base URL of this service.
2. In **Settings → Wake phrases**, enter one short English phrase per line, up to ten. Use one to five words, letters and spaces only. Save and use **Check connections** to confirm the wake verifier is reachable. The list applies to all server-checked Voice PE devices. Clearing it blocks these wakes. It does not stop uploads. To stop uploads, mute or switch back to local firmware.
3. Compile and upload the selected mode. Say “Hey Jarvis, turn on the lights” in one breath. The ring stays pale blue during verification. A match starts Live automatically with the buffered request. A mismatch returns to idle silently. An unavailable verifier or missing configuration shows an error. The button still works.

**Privacy and accuracy.** Speech mode sends 2.4 seconds of audio for each eligible speech onset or backup device model hit, even when nobody is addressing Hearth. The server checks both types against the same list. It can request up to 4 seconds total to resolve a partial long phrase or conflicting readings of a two-word phrase. Changing the list takes effect immediately. To change the backup detector, update `wake_word_model` and rebuild. Verified mode waits for the trained phrase first. Neither mode streams idle audio continuously. Use a trusted network or WSS. Clips are checked in memory. A mistaken acceptance can still start Live, so restrict your exposed tools.

Start with a distinctive two-word phrase after a brief pause. Hearth checks the first words of the clip and ignores case and surrounding punctuation. The phrase needs to fit in roughly 1.8 seconds. Uncommon names can be difficult for English speech recognition. For “Okay Nabu”, try `wake_mode: local` with `wake_word_model: okay_nabu`. The assistant can still speak other languages after activation.

**Trained device models**

[Train a custom model](../training/README.md) or use a compatible published one.

Set `substitutions.wake_word_model` in `hearth-voice-pe.yaml` to an ESPHome model name, a model-manifest URL, or a relative path such as `models/hey_hearth.json`. For a custom model, use a streaming microWakeWord manifest and its quantized `.tflite` model. Put both files in `firmware/models/` and use the model filename in the manifest’s `model` field. Rebuild and upload the firmware. The published model defines the phrase the device recognizes. [ESPHome microWakeWord configuration](https://esphome.io/components/micro_wake_word/)

### Controls and light ring

| Control or color | Behavior |
| --- | --- |
| Center button | Start or cancel a conversation |
| Side mute switch | Physically mute the microphones, close an active session, and pause wake-word recognition |
| Rotary dial | Adjust playback volume |
| Off | Idle and ready for the local wake word |
| Amber | Waiting for Wi-Fi |
| Pale blue | Connecting to Hearth or checking a wake phrase |
| Cyan | Listening |
| Purple | Processing the request |
| Green | Receiving or playing a response |
| Dim red | Hardware mute |
| Bright red-orange | Connection, audio, or XMOS fault |

## Wire protocol

- Upgrade `/api/voice` for direct starts or `/api/voice/wake` for candidates with `Authorization: Bearer <device key>`. A reverse proxy must preserve both paths and `X-Hearth-Device-ID`. A new socket on the same device resumes recent dialogue within the configured continuation window (30 seconds by default). Older firmware falls back to the peer IP address, so devices behind a shared proxy can share context until updated.
- For a candidate, send exactly 120 microphone frames and keep recording locally. Only `ready` releases the queued audio. An `end` before `ready` discards it. See the [verification protocol](../docs/architecture.md#voice-pe-wake-verification).
- Binary messages carry raw signed PCM16 little-endian mono at 16,000 Hz in both directions. The microphone sends 20 ms frames once upgraded. The firmware selects the XMOS channel used for local recognition and converts incoming server audio to the native 48 kHz stereo speaker bus.
- Text messages carry a JSON `type`. `ready` and `listening` show cyan, `thinking` shows purple, and `speaking` shows green. `clear` discards buffered playback and stops the speaker while keeping the microphone live. `end` closes the stream and drains buffered playback. `error` stops playback and closes the stream.
- The speaker queue holds about 16 seconds of 16 kHz audio. Long replies should stream at a pace that lets playback catch up. Queue overflow closes the session and shows an error.

## Device acceptance checks

For server verification, try the phrase and a command without a pause. Check that the first verb reaches the assistant. In speech mode try the command alone and a similar sounding phrase. Try a fresh wake after a rejected clip. If the ring never turns pale blue, check the mute switch, Wi-Fi and the configured device model. If the ring turns pale blue and returns to idle, check the exact phrase in Settings. A bright error ring calls for **Check connections**. In verified mode temporarily set an unrelated phrase in Settings and trigger the device model. Check for a silent return to idle, then restore the phrase. Mute during the pale blue phase and confirm no reply. Stop the wake service and check that automatic starts fail while the center button still works. Restart the service and try again.

With Hearth running and the device connected to Wi-Fi, trigger with the center button and with the selected wake word. Check that the server receives 16 kHz audio and the internal speaker plays a reply at normal speed. Speak over a long reply and check that playback cuts out when the server sends `clear`, then confirm the next response still plays. Check interruption at your usual playback volume, since some speaker audio can remain audible to the microphones even with echo cancellation. Try a follow-up within the server’s inactivity window. Check that sliding mute or pressing the center button cancels the session, muting blocks wake and button starts, and unmuting allows a fresh session. Turn the dial during playback and try an idle timeout and a server restart. The next wake should open a new connection in each case. [Voice PE echo cancellation discussion](https://github.com/esphome/home-assistant-voice-pe/issues/524)

The board pins, codec settings, and XMOS component come from the [Voice PE 26.9.0 release](https://github.com/esphome/home-assistant-voice-pe/tree/26.9.0). The transport uses [Espressif’s WebSocket client](https://components.espressif.com/components/espressif/esp_websocket_client/versions/1.8.0).
