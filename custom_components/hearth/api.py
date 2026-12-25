"""HTTP client for the Hearth Assist API."""

from __future__ import annotations

import asyncio
import re
from typing import Any
from urllib.parse import urlsplit, urlunsplit

from aiohttp import ClientError, ClientSession, ClientTimeout

from .const import DEFAULT_TIMEOUT


class HearthApiError(Exception):
    """Raised when Hearth returns an invalid or unsuccessful response."""


class HearthAuthError(HearthApiError):
    """The key needs to be replaced."""


def normalize_url(url: str) -> str:
    """Normalize a server URL and reject values that cannot be used safely."""
    value = url.strip().rstrip("/")
    parsed = urlsplit(value)
    if (
        parsed.scheme not in ("http", "https")
        or not parsed.hostname
        or parsed.username
        or parsed.password
        or parsed.query
        or parsed.fragment
    ):
        raise ValueError(
            "Enter an HTTP or HTTPS URL without credentials or query parameters"
        )
    return urlunsplit((parsed.scheme, parsed.netloc, parsed.path.rstrip("/"), "", ""))


class HearthApi:
    """Minimal asynchronous client for Hearth's conversation endpoints."""

    def __init__(
        self,
        session: ClientSession,
        url: str,
        api_key: str,
        *,
        timeout: int = DEFAULT_TIMEOUT,
    ) -> None:
        self._session = session
        self._url = normalize_url(url)
        self._headers = {"Authorization": f"Bearer {api_key}"}
        self._timeout = ClientTimeout(total=timeout, connect=10)

    async def async_check_health(self) -> None:
        """Verify the server is reachable and the key is accepted."""
        payload = await self._request("GET", "/api/assist/health")
        if not isinstance(payload, dict) or payload.get("ok") is not True:
            raise HearthApiError("The Hearth server returned an invalid health response")

    async def async_devices(self):
        """Older conversation-only servers have no devices endpoint."""
        result = await self._request("GET", "/api/assist/devices", timeout=ClientTimeout(total=6))
        if not isinstance(result, dict) or not isinstance(result.get("devices"), dict):
            raise HearthApiError("Invalid device response")
        if any(
            not re.fullmatch("[0-9a-f]{12}", key) or not isinstance(state, dict)
            for key, state in result["devices"].items()
        ):
            raise HearthApiError("Invalid device list")
        return result

    async def async_command(self, device, action, **fields):
        """Send one command without retrying side effects."""
        if action == "media":
            body = {
                "data": fields["audio"],
                "headers": {**self._headers, "Content-Type": "application/octet-stream"},
            }
        else:
            body = {"json": {"action": action, **fields}}
        await self._request(
            "POST", f"/api/assist/devices/{device}", timeout=ClientTimeout(total=30), **body
        )

    async def async_process(
        self,
        *,
        text: str,
        conversation_id: str | None,
        language: str,
        device_id: str | None,
    ) -> dict[str, Any]:
        """Send a turn and return its speech and conversation identifier."""
        payload = await self._request(
            "POST",
            "/api/assist",
            json={
                "text": text,
                "conversation_id": conversation_id,
                "language": language,
                "device_id": device_id,
            },
        )
        if not isinstance(payload, dict):
            raise HearthApiError("The Hearth server returned an invalid response")
        if error := payload.get("error"):
            raise HearthApiError(str(error))
        speech = payload.get("speech")
        response_conversation_id = payload.get("conversation_id")
        if not isinstance(speech, str) or not speech.strip():
            raise HearthApiError("The Hearth server response did not include speech")
        if response_conversation_id is not None and not isinstance(
            response_conversation_id, str
        ):
            raise HearthApiError("The Hearth server returned an invalid conversation ID")
        return payload

    async def _request(self, method: str, path: str, **kwargs: Any) -> Any:
        """Send a request and decode its JSON response."""
        try:
            async with self._session.request(
                method,
                f"{self._url}{path}",
                headers=kwargs.pop("headers", self._headers),
                timeout=kwargs.pop("timeout", self._timeout),
                allow_redirects=False,
                **kwargs,
            ) as response:
                if response.status in (401, 403):
                    raise HearthAuthError("The Hearth API key was rejected")
                if response.status == 404 and path == "/api/assist/devices":
                    await self.async_check_health()
                    return {"devices": {}, "sessions": None}
                try:
                    payload = await response.json(content_type=None)
                except (ValueError, ClientError) as err:
                    raise HearthApiError("The Hearth server returned invalid JSON") from err
                if response.status >= 300:
                    if isinstance(payload, dict) and payload.get("error"):
                        message = str(payload["error"])
                    else:
                        message = f"The Hearth server returned HTTP {response.status}"
                    raise HearthApiError(message)
                return payload
        except (ClientError, asyncio.TimeoutError) as err:
            raise HearthApiError("Could not connect to the Hearth server") from err
