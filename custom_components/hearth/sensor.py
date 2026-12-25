"""Current device activity."""

from homeassistant.components.sensor import SensorEntity

from homeassistant.helpers.update_coordinator import CoordinatorEntity

from .coordinator import HearthEntity, discover


async def async_setup_entry(hass, entry, async_add_entities):
    async_add_entities([Sessions(entry)])
    discover(entry, async_add_entities, lambda c, d: [Phase(c, d, "phase")])


class Phase(HearthEntity, SensorEntity):
    @property
    def native_value(self):
        return self.status.get("phase")


class Sessions(CoordinatorEntity, SensorEntity):
    """Include live browser sessions and devices without a control socket."""

    _attr_icon = "mdi:account-voice"

    def __init__(self, entry):
        super().__init__(entry.runtime_data)
        self._attr_unique_id = f"{entry.entry_id}_sessions"
        self._attr_name = f"{entry.title} active voice sessions"

    @property
    def native_value(self):
        return self.coordinator.data.get("sessions")
