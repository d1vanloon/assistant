"""Idle LED ring. Firmware gives privacy and activity indicators priority."""

from homeassistant.components.light import ATTR_BRIGHTNESS, ATTR_RGB_COLOR, ColorMode, LightEntity

from .coordinator import HearthEntity, discover


async def async_setup_entry(hass, entry, async_add_entities):
    discover(entry, async_add_entities, lambda c, d: [Ring(c, d, "ring")])


class Ring(HearthEntity, LightEntity):
    _attr_color_mode = ColorMode.RGB
    _attr_supported_color_modes = {ColorMode.RGB}

    @property
    def is_on(self):
        return bool(self.brightness)

    @property
    def brightness(self):
        return self.status.get("brightness")

    @property
    def rgb_color(self):
        return tuple(self.status.get("rgb", [255, 255, 255]))

    async def async_turn_on(self, **kwargs):
        await self.command(
            "light", brightness=kwargs.get(ATTR_BRIGHTNESS, self.brightness or 255),
            rgb=kwargs.get(ATTR_RGB_COLOR, self.rgb_color),
        )

    async def async_turn_off(self, **kwargs):
        await self.command("light", brightness=0, rgb=self.rgb_color)
