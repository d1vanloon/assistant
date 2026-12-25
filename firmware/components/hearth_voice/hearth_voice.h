#pragma once

#include <array>
#include <mutex>
#include <string>
#include <string_view>

#include <esp_websocket_client.h>

#include "esphome/components/light/light_state.h"
#include "esphome/components/micro_wake_word/micro_wake_word.h"
#include "esphome/components/microphone/microphone_source.h"
#include "esphome/components/ring_buffer/ring_buffer.h"
#include "esphome/components/speaker/speaker.h"
#include "esphome/components/voice_kit/voice_kit.h"
#include "esphome/core/component.h"
#include "esphome/core/helpers.h"
#include "esphome/core/preferences.h"
#include "capture_queue.h"

namespace esphome::hearth_voice {

class HearthVoice : public Component {
 public:
  void set_url(const std::string &url) { this->url_ = url; }
  void set_device_key(const std::string &key) {
    this->authorization_header_ = "Authorization: Bearer " + key + "\r\n";
  }
  void set_microphone(microphone::MicrophoneSource *mic) { this->mic_ = mic; }
  void set_speaker(speaker::Speaker *speaker) { this->speaker_ = speaker; }
  void set_wake_word(micro_wake_word::MicroWakeWord *wake_word) { this->wake_word_ = wake_word; }
  void set_wake_mode(std::string_view mode) {
    this->verify_wake_ = mode != "local";
    this->speech_trigger_ = mode == "speech";
  }
  void set_ring(light::LightState *ring) { this->ring_ = ring; }
  void set_xmos(voice_kit::VoiceKit *xmos) { this->xmos_ = xmos; }

  void setup() override;
  void loop() override;
  float get_setup_priority() const override { return setup_priority::AFTER_WIFI; }

  void set_muted(bool muted);
  void press_button();
  void adjust_volume(float amount);
  float volume_fraction() const;
  void model_detected();

 protected:
  static constexpr uint32_t ENABLE_KEY = 0x48454152;
  static constexpr float MAX_VOLUME = 0.85f;
  enum class Phase : uint8_t { IDLE, CONNECTING, LISTENING, THINKING, SPEAKING, ERROR };
  enum class Indicator : uint8_t { OFF, OFFLINE, MUTED, CONNECTING, LISTENING, THINKING, SPEAKING, ERROR, VOLUME };

  static constexpr size_t MIC_FRAME_BYTES = 640;  // 20 ms of PCM16 at 16 kHz
  enum class Trigger : uint8_t { NONE, BUTTON, MODEL, SPEECH };
  static constexpr size_t PLAYBACK_BYTES = 512 * 1024;
  static constexpr size_t PLAYBACK_INPUT_SAMPLES = 320;  // 20 ms at 16 kHz
  static constexpr size_t PLAYBACK_OUTPUT_WORDS = PLAYBACK_INPUT_SAMPLES * 3 * 2;

  static void session_task_(void *context);
  static void control_task_(void *context);
  static void control_event_(void *context, esp_event_base_t, int32_t event, void *data);
  void update_control_();
  bool blocked_() const { return muted_ || !enabled_ || media_; }
  ESPPreferenceObject enabled_pref_;
  uint32_t last_report_{0};
  bool enabled_{true}, media_{false}, idle_changed_{false};
  int brightness_{0}, red_{255}, green_{255}, blue_{255};
  uint32_t last_media_{0}, ack_{0};
  bool accepted_command_{false};
  std::string command_, report_;
  void start_pending_();
  void run_session_();
  static void socket_event_(void *context, esp_event_base_t base, int32_t event, void *data);
  void handle_socket_event_(int32_t event, const esp_websocket_event_data_t *data);
  void receive_frame_(const esp_websocket_event_data_t &frame);
  void receive_control_(const uint8_t *data, size_t size);
  void receive_audio_(const uint8_t *data, size_t size);
  void capture_audio_(const microphone::AudioCapture &capture);
  void update_speech_trigger_();

  void fail_session_(const char *reason);
  void stop_session_locked_(bool error);
  void clear_playback_locked_();
  void play_audio_();
  void update_capture_();
  void update_indicator_();

  microphone::MicrophoneSource *mic_{nullptr};
  speaker::Speaker *speaker_{nullptr};
  micro_wake_word::MicroWakeWord *wake_word_{nullptr};
  light::LightState *ring_{nullptr};
  voice_kit::VoiceKit *xmos_{nullptr};
  std::string url_;
  std::string authorization_header_;
  bool verify_wake_{false};
  bool speech_trigger_{false};
  uint32_t last_speech_{0};
  bool speech_armed_{false};
  uint32_t pending_onset_{0};
  bool measuring_speech_{false};
  uint64_t onset_position_{0};
  Trigger pending_{Trigger::NONE};
  uint64_t pending_position_{0};
  Trigger trigger_{Trigger::NONE};
  size_t wake_frames_{120};
  bool accepted_{false};

  // Shared by the ESPHome loop, the two WebSocket tasks and the microphone callback.
  std::mutex state_mutex_;
  RAMUniquePtr<uint8_t[]> capture_storage_;
  CaptureQueue captured_pcm_;
  std::unique_ptr<ring_buffer::RingBuffer> playback_pcm_;
  Phase phase_{Phase::IDLE};
  uint32_t error_until_{0};
  uint32_t playback_generation_{0};
  bool muted_{false};
  bool session_active_{false};
  bool verifying_{false};
  bool worker_running_{false};
  bool connected_{false};
  bool stop_requested_{false};
  bool drain_playback_{false};

  // Written by the WebSocket event task. Reset before starting the next client.
  std::array<uint8_t, 2048> control_message_{};
  size_t control_size_{0};
  uint8_t message_opcode_{0};
  bool control_too_large_{false};

  // ESPHome main-loop state. Speaker and LED methods are called only from this loop.
  std::array<int32_t, PLAYBACK_OUTPUT_WORDS> output_pcm_{};
  size_t output_bytes_{0};
  size_t output_offset_{0};
  uint32_t last_output_progress_{0};
  uint32_t played_generation_{0};
  int32_t previous_sample_{0};
  bool has_previous_sample_{false};
  bool waiting_for_speaker_stop_{false};
  bool capture_running_{false};
  uint32_t volume_until_{0};
  float volume_{0.60f};
  Indicator indicator_{Indicator::OFF};
};

}  // namespace esphome::hearth_voice
