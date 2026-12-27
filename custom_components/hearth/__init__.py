"""Hearth conversation and Voice PE integration."""

import voluptuous as vol

from homeassistant.config_entries import ConfigEntry
from homeassistant.const import Platform
from homeassistant.core import HomeAssistant
from homeassistant.helpers import service
from homeassistant.helpers.aiohttp_client import async_get_clientsession

from .api import HearthApi
from .const import CONF_API_KEY, CONF_URL, DOMAIN
from .coordinator import HearthCoordinator

PLATFORMS = [
    Platform.CONVERSATION, Platform.BINARY_SENSOR, Platform.BUTTON, Platform.LIGHT,
    Platform.MEDIA_PLAYER, Platform.NOTIFY, Platform.SENSOR, Platform.SWITCH,
]


async def async_setup(hass: HomeAssistant, config) -> bool:
    """Register the action once across all Hearth servers."""
    service.async_register_platform_entity_service(
        hass, DOMAIN, "start_conversation",
        entity_domain=Platform.MEDIA_PLAYER,
        schema={vol.Required("prompt"): vol.All(str, str.strip, vol.Length(min=1, max=4096))},
        func="async_start_conversation",
    )
    return True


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
