"""Config flow for Hearth."""

from __future__ import annotations

from typing import Any

import voluptuous as vol
from homeassistant import config_entries
from homeassistant.const import CONF_NAME
from homeassistant.core import HomeAssistant
from homeassistant.helpers.aiohttp_client import async_get_clientsession
from homeassistant.helpers.selector import TextSelector, TextSelectorConfig, TextSelectorType

from .api import HearthApi, HearthApiError, HearthAuthError, normalize_url
from .const import CONF_API_KEY, CONF_URL, DEFAULT_NAME, DOMAIN


class HearthConfigFlow(config_entries.ConfigFlow, domain=DOMAIN):
    """Set up a Hearth server."""

    VERSION = 1

    async def async_step_reauth(self, entry_data):
        """Replace a revoked Assist key."""
        return await self.async_step_reauth_confirm()

    async def async_step_reauth_confirm(self, user_input=None):
        entry = self._get_reauth_entry()
        errors = {}
        if user_input is not None:
            try:
                await _validate_input(self.hass, entry.data[CONF_URL], user_input[CONF_API_KEY])
            except HearthAuthError:
                errors["base"] = "invalid_auth"
            except HearthApiError:
                errors["base"] = "cannot_connect"
            else:
                return self.async_update_reload_and_abort(entry, data_updates=user_input)
        return self.async_show_form(
            step_id="reauth_confirm",
            data_schema=vol.Schema({
                vol.Required(CONF_API_KEY): TextSelector(TextSelectorConfig(type=TextSelectorType.PASSWORD))
            }),
            errors=errors,
        )

    async def async_step_user(
        self, user_input: dict[str, Any] | None = None
    ) -> config_entries.ConfigFlowResult:
        """Collect the server URL and Assist API key."""
        errors: dict[str, str] = {}
        if user_input is not None:
            try:
                url = normalize_url(user_input[CONF_URL])
                await _validate_input(self.hass, url, user_input[CONF_API_KEY])
            except ValueError:
                errors["base"] = "invalid_url"
            except HearthApiError as err:
                errors["base"] = (
                    "invalid_auth"
                    if isinstance(err, HearthAuthError)
                    else "cannot_connect"
                )
            else:
                await self.async_set_unique_id(url)
                self._abort_if_unique_id_configured()
                return self.async_create_entry(
                    title=user_input.get(CONF_NAME) or DEFAULT_NAME,
                    data={
                        CONF_URL: url,
                        CONF_API_KEY: user_input[CONF_API_KEY],
                        CONF_NAME: user_input.get(CONF_NAME) or DEFAULT_NAME,
                    },
                )

        return self.async_show_form(
            step_id="user",
            data_schema=vol.Schema(
                {
                    vol.Required(CONF_URL, default="http://hearth:8080"): str,
                    vol.Required(CONF_API_KEY): TextSelector(
                        TextSelectorConfig(type=TextSelectorType.PASSWORD)
                    ),
                    vol.Optional(CONF_NAME, default=DEFAULT_NAME): str,
                }
            ),
            errors=errors,
        )


async def _validate_input(hass: HomeAssistant, url: str, api_key: str) -> None:
    """Check server connectivity before creating the config entry."""
    api = HearthApi(async_get_clientsession(hass), url, api_key, timeout=10)
    await api.async_check_health()
