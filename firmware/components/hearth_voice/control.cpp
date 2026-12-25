#include "hearth_voice.h"

#include <esp_crt_bundle.h>
#include <freertos/task.h>
#include "esphome/components/json/json_util.h"
#include "esphome/components/network/util.h"
#include "esphome/core/hal.h"
#include "esphome/core/preferences.h"

namespace esphome::hearth_voice {

// Never send microphone data on this socket. Keep network waits off the main loop.
void HearthVoice::control_task_(void *context) {
  auto *self = static_cast<HearthVoice *>(context);
  char mac[MAC_ADDRESS_BUFFER_SIZE];
  get_mac_address_into_buffer(mac);
  const auto url = self->url_ + "/control/" + mac;
  esp_websocket_client_config_t cfg{};
  cfg.uri = url.c_str();
  cfg.headers = self->authorization_header_.c_str();
  cfg.buffer_size = 2048;
  cfg.network_timeout_ms = 3000;
  cfg.reconnect_timeout_ms = 5000;
  if (url.starts_with("wss://"))
    cfg.crt_bundle_attach = esp_crt_bundle_attach;
  while (!network::is_connected())
    vTaskDelay(pdMS_TO_TICKS(500));
  auto client = esp_websocket_client_init(&cfg);
  if (client && esp_websocket_register_events(client, WEBSOCKET_EVENT_ANY, control_event_, self) == ESP_OK &&
      esp_websocket_client_start(client) == ESP_OK) {
    for (;;) {
      vTaskDelay(pdMS_TO_TICKS(350));
      if (!esp_websocket_client_is_connected(client))
        continue;
      std::string report;
      {
        std::lock_guard lock(self->state_mutex_);
        report = self->report_;
      }
      if (!report.empty())
        esp_websocket_client_send_text(client, report.data(), report.size(), pdMS_TO_TICKS(1000));
    }
  }
  if (client)
    esp_websocket_client_destroy(client);
  vTaskDelete(nullptr);
}

void HearthVoice::control_event_(void *context, esp_event_base_t, int32_t event, void *data) {
  auto *self = static_cast<HearthVoice *>(context);
  if (event != WEBSOCKET_EVENT_DATA)
    return;
  auto &frame = *static_cast<esp_websocket_event_data_t *>(data);
  std::lock_guard lock(self->state_mutex_);
  if (frame.op_code == 1 && frame.payload_len == frame.data_len && frame.data_len > 0 && frame.data_len < 512)
    self->command_.assign(frame.data_ptr, frame.data_len);
  if (frame.op_code == 2 && self->media_ && frame.data_len > 0) {
    self->last_media_ = millis();
    self->playback_pcm_->write_without_replacement(reinterpret_cast<const uint8_t *>(frame.data_ptr),
                                                  frame.data_len, 0, false);
  }
}

void HearthVoice::update_control_() {
  std::string command;
  {
    std::lock_guard lock(state_mutex_);
    command.swap(command_);
  }
  if (!command.empty()) {
    json::parse_json(reinterpret_cast<const uint8_t *>(command.data()), command.size(), [this](JsonObject obj) {
      std::string_view action = obj["action"] | "";
      ack_ = obj["seq"].as<uint32_t>();
      accepted_command_ = true;
      if (action == "volume") {
        adjust_volume((obj["volume"].as<float>() - volume_fraction()) * MAX_VOLUME);
      } else if (action == "light") {
        brightness_ = obj["brightness"].as<int>();
        red_ = obj["rgb"][0].as<int>();
        green_ = obj["rgb"][1].as<int>();
        blue_ = obj["rgb"][2].as<int>();
        idle_changed_ = true;
      } else {
        std::lock_guard lock(state_mutex_);
        if (action == "assistant") {
          enabled_ = obj["enabled"].as<bool>();
          if (!enabled_) {
            pending_ = Trigger::NONE;
            captured_pcm_.reset();
            if (session_active_)
              stop_session_locked_(false);
          }
          accepted_command_ = enabled_pref_.save(&enabled_) && global_preferences->sync();
        } else if (action == "stop") {
          media_ = false;
          stop_session_locked_(false);
        } else if (action == "start" && !blocked_() && !xmos_->is_failed() &&
                   (!session_active_ || (verifying_ && !accepted_))) {
          if (session_active_)
            stop_session_locked_(false);
          captured_pcm_.reset();
          pending_ = Trigger::BUTTON;
          pending_position_ = captured_pcm_.position();
        } else if (action == "play" && !session_active_ && !xmos_->is_failed()) {
          pending_ = Trigger::NONE;
          captured_pcm_.reset();
          clear_playback_locked_();
          media_ = true;
          last_media_ = millis();
        } else {
          accepted_command_ = false;
        }
      }
      return true;
    });
  }

  if (command.empty() && millis() - last_report_ < 100)
    return;
  last_report_ = millis();
  static constexpr const char *phases[] = {"idle", "connecting", "listening", "thinking", "speaking", "error"};
  std::lock_guard lock(state_mutex_);
  if (media_ && millis() - last_media_ > 1200 && !playback_pcm_->available() && speaker_->is_stopped())
    media_ = false;
  char status[320];
  snprintf(status, sizeof(status),
           R"({"ack":%lu,"ok":%s,"enabled":%s,"muted":%s,"active":%s,"playing":%s,"phase":"%s","volume":%.3f,"brightness":%d,"rgb":[%d,%d,%d]})",
           static_cast<unsigned long>(ack_), accepted_command_ ? "true" : "false", enabled_ ? "true" : "false",
           muted_ ? "true" : "false", session_active_ && (!verifying_ || accepted_) ? "true" : "false",
           media_ ? "true" : "false", xmos_->is_failed() ? "error" : verifying_ && session_active_ && !accepted_
               ? "verifying" : phases[static_cast<int>(phase_)],
           volume_fraction(), brightness_, red_, green_, blue_);
  report_ = status;
}

}  // namespace esphome::hearth_voice
