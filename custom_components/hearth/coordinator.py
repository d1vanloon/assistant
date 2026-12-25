"""Discover devices on connect and keep disconnected entities unavailable."""

from datetime import timedelta
import logging

from homeassistant.core import callback
from homeassistant.exceptions import ConfigEntryAuthFailed, HomeAssistantError
from homeassistant.helpers.device_registry import DeviceInfo
from homeassistant.helpers.update_coordinator import CoordinatorEntity, DataUpdateCoordinator, UpdateFailed

from .api import HearthApiError, HearthAuthError
from .const import DOMAIN


class HearthCoordinator(DataUpdateCoordinator):
    def __init__(self, hass, entry, api):
        super().__init__(
            hass, logging.getLogger(__name__), config_entry=entry, name=DOMAIN,
            update_interval=timedelta(seconds=2), always_update=False,
        )
        self.api = api

    async def _async_update_data(self):
        try:
            return await self.api.async_devices()
        except HearthAuthError as err:
            raise ConfigEntryAuthFailed(str(err)) from err
        except HearthApiError as err:
            raise UpdateFailed(str(err)) from err


def discover(entry, add, factory):
    """Set up each device once per platform, including late arrivals."""
    coordinator = entry.runtime_data
    known = set()

    @callback
    def check():
        for device in coordinator.data["devices"].keys() - known:
            known.add(device)
            add(factory(coordinator, device))

    entry.async_on_unload(coordinator.async_add_listener(check))
    check()


class HearthEntity(CoordinatorEntity[HearthCoordinator]):
    _attr_has_entity_name = True

    def __init__(self, coordinator, device, key):
        super().__init__(coordinator)
        self.device = device
        identifier = f"{coordinator.config_entry.entry_id}_{device}"
        self._attr_unique_id = f"{identifier}_{key}"
        self._attr_translation_key = key
        self._attr_device_info = DeviceInfo(
            identifiers={(DOMAIN, identifier)}, name=f"Voice PE {device[-6:]}",
            manufacturer="Nabu Casa", model="Voice Preview Edition",
        )

    @property
    def available(self):
        return super().available and self.device in self.coordinator.data["devices"]

    @property
    def status(self):
        return self.coordinator.data["devices"].get(self.device, {})

    async def command(self, action, **fields):
        try:
            await self.coordinator.api.async_command(self.device, action, **fields)
        except HearthApiError as err:
            raise HomeAssistantError(str(err)) from err
        await self.coordinator.async_refresh()
