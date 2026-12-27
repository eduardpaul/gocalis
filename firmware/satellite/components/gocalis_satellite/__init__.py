"""The device's end of gocalis's "satellite" plugin: microphone out, speaker in."""

from esphome import automation
import esphome.codegen as cg
from esphome.components import esp32, microphone, speaker
import esphome.config_validation as cv
from esphome.const import CONF_ID, CONF_MICROPHONE, CONF_SPEAKER, CONF_URL

AUTO_LOAD = ["audio"]
DEPENDENCIES = ["esp32", "microphone", "network", "speaker"]

CONF_TOKEN = "token"
RATE = 16000

# In the order of the component's Sign
SIGNS = ["on_off", "on_listening", "on_thinking", "on_refused"]

GocalisSatellite = cg.esphome_ns.namespace("gocalis_satellite").class_(
    "GocalisSatellite", cg.Component
)


def _url(value):
    value = cv.string_strict(value)
    if not value.startswith("ws://"):
        raise cv.Invalid("must be ws://<gocalis address>:<the plugin's port>")
    return value


CONFIG_SCHEMA = cv.All(
    cv.Schema(
        {
            cv.GenerateID(): cv.declare_id(GocalisSatellite),
            cv.Required(CONF_URL): _url,
            cv.Required(CONF_TOKEN): cv.All(cv.string_strict, cv.Length(min=1)),
            cv.Required(CONF_MICROPHONE): microphone.microphone_source_schema(
                min_bits_per_sample=16,
                max_bits_per_sample=16,
                min_channels=1,
                max_channels=1,
            ),
            cv.Required(CONF_SPEAKER): cv.use_id(speaker.Speaker),
            **{
                cv.Optional(sign): automation.validate_automation(single=True)
                for sign in SIGNS
            },
        }
    ).extend(cv.COMPONENT_SCHEMA),
    cv.only_on_esp32,
)

FINAL_VALIDATE_SCHEMA = cv.Schema(
    {
        cv.Required(
            CONF_MICROPHONE
        ): microphone.final_validate_microphone_source_schema(
            "gocalis_satellite", sample_rate=RATE
        ),
    },
    extra=cv.ALLOW_EXTRA,
)


async def to_code(config):
    var = cg.new_Pvariable(config[CONF_ID])
    await cg.register_component(var, config)
    mic = await microphone.microphone_source_to_code(config[CONF_MICROPHONE])
    cg.add(var.set_microphone(mic))
    cg.add(var.set_speaker(await cg.get_variable(config[CONF_SPEAKER])))
    cg.add(var.set_url(config[CONF_URL]))
    cg.add(var.set_authorization(f"Authorization: Bearer {config[CONF_TOKEN]}\r\n"))
    for index, sign in enumerate(SIGNS):
        if sign in config:
            await automation.build_automation(
                var.get_sign_trigger(index), [], config[sign]
            )
    esp32.add_idf_component(name="espressif/esp_websocket_client", ref="1.9.0")
    # The microphone is sent while the speaker's audio comes in.
    esp32.add_idf_sdkconfig_option("CONFIG_ESP_WS_CLIENT_SEPARATE_TX_LOCK", True)
