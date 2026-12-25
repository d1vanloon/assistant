"""Voice session and timer actions."""

from homeassistant.components.button import ButtonEntity

from .coordinator import HearthEntity, discover


async def async_setup_entry(hass, entry, async_add_entities):
    discover(entry, async_add_entities, lambda c, d: [
        Action(c, d, key) for key in ("start", "stop", "chime")
    ])


class Action(HearthEntity, ButtonEntity):
    async def async_press(self):
        await self.command(self.translation_key)
