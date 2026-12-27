# Hearth for Home Assistant

Hearth provides a native Home Assistant conversation agent. It accepts text
from an Assist pipeline and returns Hearth's reply as the spoken response. The
Assist pipeline continues to provide speech-to-text and text-to-speech.

## Install

Deploy the updated Hearth server first. In Home Assistant 2026.12 or later,
choose **Marketplace → Add from link**, enter `https://github.com/d1vanloon/assistant`,
choose **Integration** if prompted and install Hearth. Restart if prompted.
Existing entries retain their Assist agent ID.

For manual testing instead, copy `custom_components/hearth` into the `custom_components` directory of your
Home Assistant configuration. The resulting directory should be
`<config>/custom_components/hearth`. Restart after copying.

For either installation, go to
**Settings → Devices & services → Add integration**, search for **Hearth**, and
enter the following settings.

- **Server URL**, for example `http://hearth:8080` when Hearth is reachable on
  the same Docker network.
- **Assist API key**, from **Hearth → Settings → Show device keys**.
- **Name**, an optional label for the conversation agent.

The integration checks `GET /api/assist/health` with the provided bearer key
before saving the configuration. The response must be JSON containing
`{"ok": true}`.

## Voice PE controls

Flash the [matching Hearth firmware](../firmware/README.md) on each Voice PE.
Keep the existing voice URL and device key. Proxies must pass WebSocket upgrades
for `/api/voice/control/<id>` alongside existing voice routes. The persistent
socket carries status, commands and speaker audio. Microphone data continues
to use separate voice and wake routes. Stock firmware lacks this connection.

**Protect the Assist key.** It can now control every connected Voice PE on this
server, including enabling capture and starting a session. Use HTTPS and WSS
outside a trusted network. Consider which controls you expose back through MCP.

The server sensor counts active live voice sessions, including browser sessions.
Devices appear automatically. State updates every two seconds, so brief events
can be missed. Offline devices become unavailable. Commands require an online
device and wait for acknowledgement.

- **Assistant** persists across reboots. Turning it off ends sessions and stops
  microphone capture and wake detection. **Hardware mute** independently blocks
  capture. Both allow announcements.
- **Session active** excludes background verification. **Session phase** reports
  idle, verifying, connecting, listening, thinking, speaking or error.
  **Start session** requests a direct start like the center button. Check
  phase to confirm connection. **Stop** cancels a session or media.
- **Idle ring** controls RGB and brightness. Mute, error, volume and session
  indicators take priority.
- **Speaker** supports volume and playback from Home Assistant media sources
  or direct audio URLs on Home Assistant's `allowlist_external_urls`. Avoid
  redirects. Home Assistant uploads up to 16 MiB. Hearth plays the first five
  minutes in 16 kHz mono. **Announcement** uses local English speech (512 UTF-8
  bytes including title). Docker includes FFmpeg and eSpeak NG. For a native
  server install both on PATH. New audio replaces existing media and pauses
  wake detection. End live sessions before playback. The center button stops media.
- **Timer chime** plays three seconds of tones. Use a Timer helper for countdowns.

### Start a conversation from an automation

Use **Hearth → Start conversation** and select the Voice PE **Speaker** entity.
The action opens the microphone without a wake word. Hardware mute and the
Assistant switch still apply. For example, add this action to a bedtime routine.

```yaml
- action: hearth.start_conversation
  target:
    entity_id: media_player.voice_pe_abcdef_speaker
  data:
    prompt: >-
      Say good evening and ask what time I want to wake up tomorrow.
      Wait for my reply. Then ask whether I would like a reminder
      to pack lunch. Ask one question at a time.
```

Supply 1–4096 characters of trusted instructions. Avoid inserting untrusted
text into the prompt. Hearth starts fresh even within the continuation window.
The prompt guides GPT-Live for this session only. Wording and whether the
model speaks first can vary. The action completes when the device accepts
the start request. Check **Session phase** for connection and playback.

Update both the integration and server. Firmware that already supports
**Start session** and sends `X-Hearth-Device-ID` needs no update. The server
accepts `{"action":"start","prompt":"Ask about dinner."}` at
`POST /api/assist/devices/<id>` with the Assist bearer key. It reserves the
prompt for the next direct voice connection from that device for up to six
seconds after acceptance. Omit `prompt` for a listening start.

### Automations

Replace example entity IDs with those assigned to your device.

```yaml
alias: Voice assistant occupancy
triggers:
  - trigger: state
    entity_id: zone.home
  - trigger: state
    entity_id: switch.voice_pe_abcdef_assistant
    from: unavailable
  - trigger: homeassistant
    event: start
conditions:
  - condition: template
    value_template: "{{ is_number(states('zone.home')) }}"
actions:
  - action: "{{ 'switch.turn_off' if states('zone.home') | int == 0 else 'switch.turn_on' }}"
    target:
      entity_id: switch.voice_pe_abcdef_assistant
```

```yaml
alias: Kitchen timer
triggers:
  - trigger: event
    event_type: timer.finished
    event_data:
      entity_id: timer.kitchen
actions:
  - action: button.press
    target:
      entity_id: button.voice_pe_abcdef_timer_chime
```

Use these individual actions in separate scripts or automations.

```yaml
- action: notify.send_message
  target:
    entity_id: notify.voice_pe_abcdef_announcement
  data:
    message: The washing machine is finished.
```

```yaml
- action: button.press
  target:
    entity_id: button.voice_pe_abcdef_start_session
```

## Use with Assist

Open **Settings → Voice assistants**, edit an Assist pipeline, and choose the
Hearth conversation agent. Keep the pipeline's preferred language and its
speech-to-text and text-to-speech providers configured as usual.

For a text-only check, call the `conversation.process` action and select the
Hearth agent. The integration uses the Home Assistant chat log ID from the first
turn onward. Pass the returned `conversation_id` on follow-up requests to keep
the same conversation.

## API contract

The integration sends requests to the configured URL with
`Authorization: Bearer <assist key>`.

```http
GET /api/assist/health
```

```json
{"ok": true}
```

```http
POST /api/assist
Content-Type: application/json
```

```json
{
  "text": "Turn on the kitchen lights",
  "conversation_id": "example-chat-id",
  "language": "en",
  "device_id": null
}
```

Successful requests return JSON with a non-empty `speech` string and an
echoed `conversation_id`. Error responses use `{"error": "..."}` and an HTTP
error status. The integration sends requests
asynchronously and allows up to 180 seconds for a response, matching
long-running Hearth agent tasks.

## Troubleshooting

- **Cannot connect** — Check the URL from the Home Assistant host or container.
  Container DNS names work only when Home Assistant and Hearth share a network.
- **Invalid key** — Confirm the configured Assist API key and that the server
  accepts bearer authentication on the health endpoint.
- **No speech returned** — Check model access in Hearth's connection checks.
- **Slow response** — The integration waits for up to 180 seconds per turn. A
  longer Hearth task will time out and Assist will report that Hearth could not
  process the request.

## Limitations

- Hearth retains its own conversation state for each Home Assistant chat ID.
  It receives only the current text, language, device ID and chat ID.
- Assist uses text turns. Voice PE sessions connect directly to Hearth.
  Configure MCP separately to control Home Assistant devices by voice.
- Assist speaks a generic error and omits detailed provider messages.
