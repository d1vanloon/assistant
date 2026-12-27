"""Play HA media sources or allowlisted audio through Hearth."""

from aiohttp import ClientError, ClientTimeout
from homeassistant.components import media_source
from homeassistant.components.media_player import (
    MediaPlayerDeviceClass, MediaPlayerEntity, MediaPlayerEntityFeature,
    MediaPlayerState, async_process_play_media_url,
)
from homeassistant.exceptions import HomeAssistantError
from homeassistant.helpers.aiohttp_client import async_get_clientsession

from .coordinator import HearthEntity, discover

MAX_AUDIO = 16 << 20


async def async_setup_entry(hass, entry, async_add_entities):
    discover(entry, async_add_entities, lambda c, d: [Speaker(c, d, "speaker")])


class Speaker(HearthEntity, MediaPlayerEntity):
    _attr_device_class = MediaPlayerDeviceClass.SPEAKER
    _attr_supported_features = (
        MediaPlayerEntityFeature.VOLUME_SET | MediaPlayerEntityFeature.VOLUME_STEP
        | MediaPlayerEntityFeature.PLAY_MEDIA | MediaPlayerEntityFeature.STOP
    )

    @property
    def state(self):
        if self.status.get("playing") or self.status.get("phase") == "speaking":
            return MediaPlayerState.PLAYING
        return MediaPlayerState.IDLE

    @property
    def volume_level(self):
        return self.status.get("volume")

    async def async_set_volume_level(self, volume):
        await self.command("volume", volume=volume)

    async def async_start_conversation(self, prompt: str):
        """Ask Live to open a new conversation on this speaker."""
        await self.command("start", prompt=prompt)

    async def async_media_stop(self):
        await self.command("stop")

    async def async_play_media(self, media_type, media_id, **kwargs):
        if media_source.is_media_source_id(media_id):
            media = await media_source.async_resolve_media(self.hass, media_id, self.entity_id)
            media_id = media.url
        elif not self.hass.config.is_allowed_external_url(media_id):
            raise HomeAssistantError("Use a media source or an allowlisted URL")
        url = async_process_play_media_url(self.hass, media_id)
        audio = bytearray()
        try:
            async with async_get_clientsession(self.hass).get(
                url, timeout=ClientTimeout(total=30), allow_redirects=False
            ) as response:
                if response.status != 200:
                    raise HomeAssistantError(f"Media returned HTTP {response.status}")
                async for chunk in response.content.iter_chunked(65536):
                    audio.extend(chunk)
                    if len(audio) > MAX_AUDIO:
                        raise HomeAssistantError("Audio exceeds 16 MiB")
        except (ClientError, TimeoutError) as err:
            raise HomeAssistantError("Cannot read audio") from err
        await self.command("media", audio=bytes(audio))
