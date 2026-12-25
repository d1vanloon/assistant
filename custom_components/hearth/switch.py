"""Voice capture switch."""

from homeassistant.components.switch import SwitchEntity

from .coordinator import HearthEntity, discover


async def async_setup_entry(hass, entry, async_add_entities):
    discover(entry, async_add_entities, lambda c, d: [Assistant(c, d, "assistant")])


class Assistant(HearthEntity, SwitchEntity):
    _attr_icon = "mdi:microphone"

    @property
    def is_on(self):
        return self.status.get("enabled")

    async def async_turn_on(self, **kwargs):
        await self.command("assistant", enabled=True)

    async def async_turn_off(self, **kwargs):
        await self.command("assistant", enabled=False)
