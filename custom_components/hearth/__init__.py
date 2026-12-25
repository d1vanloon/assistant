"""Hearth conversation and Voice PE integration."""

from homeassistant.config_entries import ConfigEntry
from homeassistant.const import Platform
from homeassistant.core import HomeAssistant
from homeassistant.helpers.aiohttp_client import async_get_clientsession

from .api import HearthApi
from .const import CONF_API_KEY, CONF_URL
from .coordinator import HearthCoordinator

PLATFORMS = [
    Platform.CONVERSATION, Platform.BINARY_SENSOR, Platform.BUTTON, Platform.LIGHT,
    Platform.MEDIA_PLAYER, Platform.NOTIFY, Platform.SENSOR, Platform.SWITCH,
]


async def async_setup_entry(hass: HomeAssistant, entry: ConfigEntry) -> bool:
    """Share one client and one poll per server."""
    api = HearthApi(async_get_clientsession(hass), entry.data[CONF_URL], entry.data[CONF_API_KEY])
    entry.runtime_data = coordinator = HearthCoordinator(hass, entry, api)
    await coordinator.async_config_entry_first_refresh()
    await hass.config_entries.async_forward_entry_setups(entry, PLATFORMS)
    return True


async def async_unload_entry(hass: HomeAssistant, entry: ConfigEntry) -> bool:
    """Unload platforms and discovery listeners."""
    return await hass.config_entries.async_unload_platforms(entry, PLATFORMS)
