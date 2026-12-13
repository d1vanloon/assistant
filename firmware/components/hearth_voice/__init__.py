from urllib.parse import urlsplit

import esphome.codegen as cg
import esphome.config_validation as cv
from esphome.components import esp32, light, micro_wake_word, microphone, speaker, voice_kit
from esphome.const import CONF_ID, CONF_MICROPHONE, CONF_SPEAKER, CONF_URL

DEPENDENCIES = ["esp32", "wifi", "psram", "voice_kit", "micro_wake_word"]
AUTO_LOAD = ["json", "ring_buffer"]

CONF_DEVICE_KEY = "device_key"
CONF_RING = "ring"
CONF_WAKE_WORD = "wake_word"
CONF_WAKE_MODE = "wake_mode"
CONF_XMOS = "xmos"

hearth_voice_ns = cg.esphome_ns.namespace("hearth_voice")
HearthVoice = hearth_voice_ns.class_("HearthVoice", cg.Component)


def validate_url(value):
    value = cv.string_strict(value)
    if any(not 33 <= ord(character) <= 126 for character in value):
        raise cv.Invalid("Hearth WebSocket URL must contain visible ASCII characters only")
    try:
        url = urlsplit(value)
        port = url.port
    except ValueError as error:
        raise cv.Invalid("Invalid Hearth WebSocket URL") from error
    if (
        url.scheme not in {"ws", "wss"}
        or not url.hostname
        or url.username is not None
        or url.path != "/api/voice"
        or url.query
        or url.fragment
        or port == 0
    ):
        raise cv.Invalid("Use ws://host:8080/api/voice or wss://host/api/voice")
    return url.geturl()


def validate_device_key(value):
    value = cv.string_strict(value)
    if not value or any(not 33 <= ord(character) <= 126 for character in value):
        raise cv.Invalid("Hearth device key must contain visible ASCII characters only")
    return value


CONFIG_SCHEMA = cv.Schema(
    {
        cv.GenerateID(): cv.declare_id(HearthVoice),
        cv.Required(CONF_URL): validate_url,
        cv.Required(CONF_DEVICE_KEY): validate_device_key,
        cv.Required(CONF_MICROPHONE): microphone.microphone_source_schema(),
        cv.Required(CONF_SPEAKER): cv.use_id(speaker.Speaker),
        cv.Required(CONF_WAKE_WORD): cv.use_id(micro_wake_word.MicroWakeWord),
        cv.Optional(CONF_WAKE_MODE, default="local"): cv.one_of("local", "verified", "speech"),
        cv.Required(CONF_RING): cv.use_id(light.LightState),
        cv.Required(CONF_XMOS): cv.use_id(voice_kit.VoiceKit),
    }
).extend(cv.COMPONENT_SCHEMA)

FINAL_VALIDATE_SCHEMA = cv.Schema(
    {
        cv.Required(CONF_MICROPHONE): microphone.final_validate_microphone_source_schema(
            "hearth_voice", sample_rate=16000
        )
    },
    extra=cv.ALLOW_EXTRA,
)


async def to_code(config):
    esp32.add_idf_component(name="espressif/esp_websocket_client", ref="1.8.0")
    esp32.add_idf_sdkconfig_option("CONFIG_MBEDTLS_CERTIFICATE_BUNDLE", True)
    esp32.add_idf_sdkconfig_option("CONFIG_ESP_WS_CLIENT_SEPARATE_TX_LOCK", True)
    esp32.add_idf_sdkconfig_option("CONFIG_ESP_WS_CLIENT_TX_LOCK_TIMEOUT_MS", 200)

    var = cg.new_Pvariable(config[CONF_ID])
    await cg.register_component(var, config)
    cg.add(var.set_url(config[CONF_URL]))
    cg.add(var.set_device_key(config[CONF_DEVICE_KEY]))
    cg.add(var.set_microphone(await microphone.microphone_source_to_code(config[CONF_MICROPHONE])))
    cg.add(var.set_speaker(await cg.get_variable(config[CONF_SPEAKER])))
    cg.add(var.set_wake_word(await cg.get_variable(config[CONF_WAKE_WORD])))
    cg.add(var.set_wake_mode(config[CONF_WAKE_MODE]))
    cg.add(var.set_ring(await cg.get_variable(config[CONF_RING])))
    cg.add(var.set_xmos(await cg.get_variable(config[CONF_XMOS])))
