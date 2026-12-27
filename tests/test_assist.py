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
            if request.path == "/api/assist/devices":
                return web.json_response({"devices": {"abcdef000001": {}}, "sessions": 1})
            if "id" in request.match_info:
                self.requests.append(await request.read())
                return web.json_response({"ok": True})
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
        app.router.add_get("/api/assist/devices", endpoint)
        app.router.add_post("/api/assist/devices/{id}", endpoint)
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

    async def test_device_api(self):
        api = HearthApi(self.session, self.url, "assist")
        status = await api.async_devices()
        self.assertEqual(status["sessions"], 1)
        await api.async_command("abcdef000001", "media", audio=b"sample")
        self.assertEqual(self.requests, [b"sample"])

    async def test_start_conversation(self):
        import json
        import voluptuous as vol
        from unittest.mock import AsyncMock
        from custom_components.hearth import async_setup
        from custom_components.hearth.media_player import Speaker

        hass = Mock()
        await async_setup(hass, {})
        registration = hass.services.async_register.call_args
        self.assertEqual(registration.args[:2], ("hearth", "start_conversation"))
        schema = registration.args[3]
        target = {"entity_id": "media_player.kitchen"}
        for prompt in ("  ", "x" * 4097):
            with self.assertRaises(vol.Invalid):
                schema({**target, "prompt": prompt})
        fields = schema({**target, "prompt": " Ask about dinner. "})
        coord = Mock(config_entry=SimpleNamespace(entry_id="demo"),
                     api=HearthApi(self.session, self.url, "assist"), async_refresh=AsyncMock())
        speaker = Speaker(coord, "abcdef000001", "speaker")
        await speaker.async_start_conversation(fields["prompt"])
        self.assertEqual(json.loads(self.requests[0]), {"action": "start", "prompt": "Ask about dinner."})

    async def test_device_entities(self):
        from custom_components.hearth import binary_sensor, button, light, media_player, notify, sensor, switch
        from unittest.mock import AsyncMock

        device = "abcdef000001"
        coord = Mock(config_entry=SimpleNamespace(entry_id="demo"), data={"sessions": 2, "devices": {
            device: {"volume": 0.5, "enabled": True, "active": False, "rgb": [1, 2, 3]}
        }}, api=AsyncMock(), async_refresh=AsyncMock())
        entry = Mock(runtime_data=coord)
        entities = []
        for platform in (binary_sensor, button, light, media_player, notify, sensor, switch):
            await platform.async_setup_entry(None, entry, entities.extend)
        by_key = {entity.translation_key: entity for entity in entities}
        self.assertEqual(len(by_key), 11)
        self.assertEqual(by_key[None].native_value, 2)
        self.assertTrue(by_key["assistant"].is_on)
        self.assertEqual(by_key["speaker"].volume_level, 0.5)
        await by_key["assistant"].async_turn_off()
        coord.api.async_command.assert_awaited_with(device, "assistant", enabled=False)
        await by_key["ring"].async_turn_on(brightness=120)
        coord.api.async_command.assert_awaited_with(device, "light", brightness=120, rgb=(1, 2, 3))
        await by_key["chime"].async_press()
        coord.api.async_command.assert_awaited_with(device, "chime")
        await by_key["announcement"].async_send_message("Ready")
        coord.api.async_command.assert_awaited_with(device, "notify", message="Ready")
        coord.data["devices"].clear()
        self.assertFalse(by_key["assistant"].available)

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
