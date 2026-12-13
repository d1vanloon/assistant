"""Conversation entity backed by Hearth."""

from __future__ import annotations

from typing import Literal

from homeassistant.components import conversation
from homeassistant.const import MATCH_ALL
from homeassistant.core import HomeAssistant
from homeassistant.helpers import intent
from homeassistant.helpers.aiohttp_client import async_get_clientsession
from homeassistant.helpers.entity_platform import AddEntitiesCallback
from homeassistant.config_entries import ConfigEntry

from .api import HearthApi, HearthApiError
from .const import CONF_API_KEY, CONF_URL, DEFAULT_NAME


async def async_setup_entry(
    hass: HomeAssistant,
    entry: ConfigEntry,
    async_add_entities: AddEntitiesCallback,
) -> None:
    """Set up the Hearth conversation entity."""
    api = HearthApi(
        async_get_clientsession(hass),
        entry.data[CONF_URL],
        entry.data[CONF_API_KEY],
    )
    async_add_entities([HearthConversationEntity(entry, api)])


class HearthConversationEntity(conversation.ConversationEntity):
    """Expose Hearth as a native Assist conversation agent."""

    _attr_has_entity_name = True
    _attr_name = None

    def __init__(self, entry: ConfigEntry, api: HearthApi) -> None:
        """Initialize the entity."""
        self._api = api
        self._attr_unique_id = entry.entry_id
        self._attr_name = entry.data.get("name", DEFAULT_NAME)

    @property
    def supported_languages(self) -> list[str] | Literal["*"]:
        """Hearth accepts the language selected by the Assist pipeline."""
        return MATCH_ALL

    async def _async_handle_message(
        self,
        user_input: conversation.ConversationInput,
        chat_log: conversation.ChatLog,
    ) -> conversation.ConversationResult:
        """Send the user turn to Hearth and return its spoken reply."""
        response = intent.IntentResponse(language=user_input.language)
        try:
            result = await self._api.async_process(
                text=user_input.text,
                conversation_id=chat_log.conversation_id,
                language=user_input.language,
                device_id=user_input.device_id,
            )
        except HearthApiError:
            speech = "Hearth could not process that request."
            response.async_set_error(
                intent.IntentResponseErrorCode.UNKNOWN,
                speech,
            )
            chat_log.async_add_assistant_content_without_tools(
                conversation.AssistantContent(
                    agent_id=user_input.agent_id or self.entity_id,
                    content=speech,
                )
            )
            return conversation.ConversationResult(
                response=response,
                conversation_id=chat_log.conversation_id,
                continue_conversation=chat_log.continue_conversation,
            )

        speech = result["speech"]
        response.async_set_speech(speech)
        chat_log.async_add_assistant_content_without_tools(
            conversation.AssistantContent(
                agent_id=user_input.agent_id or self.entity_id,
                content=speech,
            )
        )
        return conversation.ConversationResult(
            response=response,
            conversation_id=chat_log.conversation_id,
            continue_conversation=chat_log.continue_conversation,
        )
