"""Session and physical mute state."""

from homeassistant.components.binary_sensor import BinarySensorEntity

from .coordinator import HearthEntity, discover


async def async_setup_entry(hass, entry, async_add_entities):
    discover(entry, async_add_entities, lambda c, d: [
        Indicator(c, d, key) for key in ("active", "muted")
    ])


class Indicator(HearthEntity, BinarySensorEntity):
    @property
    def is_on(self):
        return self.status.get(self.translation_key)
