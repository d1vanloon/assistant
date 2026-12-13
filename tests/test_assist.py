"""Run the native Assist handler against Home Assistant Core and loopback HTTP."""

from types import SimpleNamespace
from unittest import IsolatedAsyncioTestCase
from unittest.mock import Mock

from aiohttp import ClientSession, web
from aiohttp.test_utils import TestServer
from homeassistant.components import conversation
from homeassistant.helpers import intent

from custom_components.hearth.api import HearthApi, HearthApiError
from custom_components.hearth.config_flow import HearthConfigFlow
from custom_components.hearth.conversation import HearthConversationEntity


class AssistTest(IsolatedAsyncioTestCase):
    async def asyncSetUp(self):
        self.requests = []

        async def endpoint(request):
            if request.headers.get("Authorization") != "Bearer assist":
                return web.json_response({"error": "Invalid access key"}, status=401)
            if request.method == "GET":
                return web.json_response({"ok": True})
            payload = await request.json()
            self.requests.append(payload)
            return web.json_response(
                {"speech": "It's on.", "conversation_id": payload["conversation_id"]}
            )

        app = web.Application()
        app.router.add_get("/api/assist/health", endpoint)
        app.router.add_post("/api/assist", endpoint)
        server = TestServer(app)
        await server.start_server()
        self.addAsyncCleanup(server.close)
        self.url = str(server.make_url("/"))
        self.session = ClientSession()
        self.addAsyncCleanup(self.session.close)

    async def test_config_and_health(self):
        flow = HearthConfigFlow()
        form = await flow.async_step_user()
        self.assertEqual(form["step_id"], "user")
        await HearthApi(self.session, self.url, "assist").async_check_health()
        with self.assertRaisesRegex(HearthApiError, "key was rejected"):
            await HearthApi(self.session, self.url, "wrong").async_check_health()

    async def test_turn(self):
        entry = SimpleNamespace(data={}, entry_id="demo")
        entity = HearthConversationEntity(entry, HearthApi(self.session, self.url, "assist"))
        self.assertIsInstance(entity, conversation.ConversationEntity)
        chat = Mock(spec=conversation.ChatLog)
        chat.conversation_id = "first-turn"
        chat.continue_conversation = False
        utterance = SimpleNamespace(
            text="Is the light on?", language="en", conversation_id=None,
            agent_id="conversation.hearth", device_id="satellite",
        )
        reply = await entity._async_handle_message(utterance, chat)
        self.assertEqual(reply.conversation_id, "first-turn")
        self.assertEqual(self.requests[0]["conversation_id"], reply.conversation_id)
        self.assertEqual(reply.response.speech["plain"]["speech"], "It's on.")
        chat.async_add_assistant_content_without_tools.assert_called_once()
        bad = HearthConversationEntity(entry, HearthApi(self.session, self.url, "wrong"))
        error = await bad._async_handle_message(utterance, chat)
        self.assertEqual(error.response.response_type, intent.IntentResponseType.ERROR)
