# Home Assistant Assist integration

Hearth provides a native Home Assistant conversation agent. It accepts text
from an Assist pipeline and returns Hearth's reply as the spoken response. The
Assist pipeline continues to provide speech-to-text and text-to-speech.

## Install

Copy `custom_components/hearth` into the `custom_components` directory of your
Home Assistant configuration. The resulting directory should be
`<config>/custom_components/hearth`. Restart Home Assistant, then go to
**Settings → Devices & services → Add integration**, search for **Hearth**, and
enter the following settings.

- **Server URL**, for example `http://hearth:8080` when Hearth is reachable on
  the same Docker network.
- **Assist API key**, from **Hearth → Settings → Show device keys**.
- **Name**, an optional label for the conversation agent.

The integration checks `GET /api/assist/health` with the provided bearer key
before saving the configuration. The response must be JSON containing
`{"ok": true}`.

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
- The integration exposes a text conversation agent. It does not provide
  direct audio input/output, Home Assistant control tools, or streaming speech.
- Assist speaks a generic error and omits detailed provider messages.
