#include "hearth_voice.h"

#include <algorithm>
#include <cstring>
#include <string_view>

#include <esp_crt_bundle.h>
#include <freertos/task.h>

#include "esphome/components/json/json_util.h"
#include "esphome/components/network/util.h"
#include "esphome/core/hal.h"
#include "esphome/core/log.h"

namespace esphome::hearth_voice {

static const char *const TAG = "hearth_voice";
static constexpr uint32_t CONNECT_TIMEOUT_MS = 6000;
static constexpr uint32_t ERROR_FEEDBACK_MS = 2000;

static constexpr uint8_t TEXT_FRAME = 0x01;
static constexpr uint8_t BINARY_FRAME = 0x02;
static constexpr uint8_t CLOSE_FRAME = 0x08;

void HearthVoice::setup() {
  enabled_pref_ = global_preferences->make_preference<bool>(ENABLE_KEY);
  enabled_pref_.load(&enabled_);
  char mac[MAC_ADDRESS_BUFFER_SIZE];
  get_mac_address_into_buffer(mac);
  this->authorization_header_ += std::string("X-Hearth-Device-ID: ") + mac + "\r\n";
  this->authorization_header_ += "X-Hearth-Mic-Gain: " + std::to_string(this->mic_->get_gain_factor()) + "\r\n";
  // PSRAM holds the request while Hearth verifies the clip and opens Live.
  const size_t capacity = MIC_FRAME_BYTES * (this->verify_wake_ ? 1500 : 350);
  this->capture_storage_ = RAMAllocator<uint8_t>().make_unique_array_for_overwrite(capacity);
  this->captured_pcm_.init(this->capture_storage_.get(), capacity);
  this->playback_pcm_ = ring_buffer::RingBuffer::create(PLAYBACK_BYTES);
  if (!this->capture_storage_ || !this->playback_pcm_) {
    ESP_LOGE(TAG, "Could not allocate audio queues");
    this->mark_failed();
    return;
  }
  this->speaker_->set_audio_stream_info(audio::AudioStreamInfo(32, 2, 48000));
  this->speaker_->set_volume(this->volume_);
  if (xTaskCreate(control_task_, "hearth_control", 4096, this, 3, nullptr) != pdPASS)
    ESP_LOGE(TAG, "Control transport unavailable");
  this->mic_->add_data_callback([this](const microphone::AudioCapture &capture) { this->capture_audio_(capture); });
}

void HearthVoice::loop() {
  if (!network::is_connected()) {
    std::lock_guard lock(this->state_mutex_);
    if (this->session_active_ && !this->stop_requested_) {
      ESP_LOGW(TAG, "Wi-Fi disconnected during the voice session");
      this->stop_session_locked_(true);
    }
  }
  update_control_();
  this->update_capture_();
  if (this->speech_trigger_) {
    this->update_speech_trigger_();
  }
  this->play_audio_();
  this->start_pending_();
  this->update_indicator_();
}

void HearthVoice::update_speech_trigger_() {
  const auto now = millis();
  std::lock_guard lock(this->state_mutex_);
  if (this->blocked_() || !network::is_connected() || this->pending_ == Trigger::BUTTON ||
      (this->session_active_ && (!this->verifying_ || this->accepted_ ||
                                 (this->stop_requested_ && !this->drain_playback_)))) {
    this->speech_armed_ = this->measuring_speech_ = false;
    this->last_speech_ = now;
    return;
  }
  if (!this->wake_word_->get_vad_state()) {
    if (now - this->last_speech_ > 40)
      this->measuring_speech_ = false;
    if (now - this->last_speech_ >= 240)
      this->speech_armed_ = true;
    return;
  }
  if (this->speech_armed_) {
    this->speech_armed_ = false;
    this->measuring_speech_ = true;
    this->pending_onset_ = now;
    // After a short gap avoid including the previous speaker's last word.
    const size_t history_ms = std::min<uint32_t>(800, now - this->last_speech_);
    this->onset_position_ = this->captured_pcm_.history(history_ms * 32);
  }
  this->last_speech_ = now;
  if (this->measuring_speech_ && now - this->pending_onset_ >= 60) {
    this->measuring_speech_ = false;
    if (this->pending_ != Trigger::MODEL) {
      this->pending_ = Trigger::SPEECH;
      this->pending_position_ = this->onset_position_;
    }
  }
}

void HearthVoice::set_muted(bool muted) {
  std::lock_guard lock(this->state_mutex_);
  this->muted_ = muted;
  if (muted) {
    this->pending_ = Trigger::NONE;
    this->captured_pcm_.reset();
    if (this->session_active_)
      this->stop_session_locked_(false);
  }
}

void HearthVoice::press_button() {
  std::lock_guard lock(this->state_mutex_);
  if (media_) {
    media_ = false;
    clear_playback_locked_();
    return;
  }
  if (this->blocked_() || !network::is_connected())
    return;
  if (this->session_active_) {
    // A silent background check should never swallow a direct start.
    const bool background = this->verifying_ && !this->accepted_ && this->speech_trigger_;
    this->stop_session_locked_(false);
    if (!background)
      return;
  }
  this->captured_pcm_.reset();
  this->pending_ = Trigger::BUTTON;
  this->pending_position_ = this->captured_pcm_.position();
}

void HearthVoice::model_detected() {
  std::lock_guard lock(this->state_mutex_);
  if (this->blocked_() || !network::is_connected() || this->pending_ == Trigger::BUTTON ||
      (this->session_active_ && (!this->verifying_ || this->accepted_ ||
                                 (this->stop_requested_ && !this->drain_playback_))))
    return;
  // A hit during an onset check gets a second chance with the model's
  // alignment if that check fails. A successful check clears all retries.
  // A queued onset already has the start of this phrase. Widening the
  // window to 1.8 s could bring the previous utterance back into the clip.
  if (this->pending_ == Trigger::SPEECH &&
      this->captured_pcm_.position() - this->pending_position_ <= 90 * MIC_FRAME_BYTES)
    return;
  this->pending_ = Trigger::MODEL;
  this->pending_position_ = this->captured_pcm_.history((this->verify_wake_ ? 90 : 12) * MIC_FRAME_BYTES);
}

void HearthVoice::adjust_volume(float amount) {
  if (this->is_ready()) {
    this->volume_ = std::clamp(this->volume_ + amount, 0.0f, MAX_VOLUME);
    this->speaker_->set_volume(this->volume_);
    this->volume_until_ = millis() + 900;
  }
}

float HearthVoice::volume_fraction() const { return this->volume_ / MAX_VOLUME; }

void HearthVoice::start_pending_() {
  std::lock_guard lock(this->state_mutex_);
  if (this->pending_ == Trigger::NONE)
    return;
  if (this->blocked_() || !this->is_ready() || this->xmos_->is_failed() || !network::is_connected()) {
    this->pending_ = Trigger::NONE;
    return;
  }
  if (this->session_active_ || this->worker_running_)
    return;
  this->trigger_ = this->pending_;
  this->pending_ = Trigger::NONE;
  if (!this->captured_pcm_.seek(this->pending_position_))
    return;
  this->speech_armed_ = this->measuring_speech_ = false;
  this->verifying_ = this->verify_wake_ && this->trigger_ != Trigger::BUTTON;
  this->wake_frames_ = 120;
  this->accepted_ = false;
  this->connected_ = false;
  this->stop_requested_ = false;
  this->drain_playback_ = false;
  this->session_active_ = true;
  this->worker_running_ = true;
  this->phase_ = this->verifying_ && this->speech_trigger_ ? Phase::IDLE : Phase::CONNECTING;
  if (xTaskCreate(session_task_, "hearth_session", 4096, this, 4, nullptr) != pdPASS) {
    ESP_LOGE(TAG, "Could not start the voice transport task");
    this->worker_running_ = false;
    this->stop_session_locked_(true);
  }
}

void HearthVoice::session_task_(void *context) {
  auto *self = static_cast<HearthVoice *>(context);
  self->run_session_();
  {
    std::lock_guard lock(self->state_mutex_);
    self->worker_running_ = false;
  }
  vTaskDelete(nullptr);
}

void HearthVoice::run_session_() {
  this->control_size_ = 0;
  this->message_opcode_ = 0;
  this->control_too_large_ = false;

  esp_websocket_client_config_t config{};
  // A separate route prevents an older server from treating a candidate as a call.
  auto url = this->url_;
  if (this->verifying_)
    url += this->trigger_ == Trigger::SPEECH ? "/wake?trigger=speech" : "/wake?trigger=model";
  config.uri = url.c_str();
  config.headers = this->authorization_header_.c_str();
  config.disable_auto_reconnect = true;
  config.buffer_size = 2048;
  config.task_stack = 6144;
  config.network_timeout_ms = 3000;
  config.ping_interval_sec = 15;
  config.pingpong_timeout_sec = 30;
  if (this->url_.starts_with("wss://")) {
    config.crt_bundle_attach = esp_crt_bundle_attach;
  }

  esp_websocket_client_handle_t client = esp_websocket_client_init(&config);
  if (client == nullptr) {
    this->fail_session_("Could not initialize WebSocket");
    return;
  }
  if (esp_websocket_register_events(client, WEBSOCKET_EVENT_ANY, socket_event_, this) != ESP_OK ||
      esp_websocket_client_start(client) != ESP_OK) {
    this->fail_session_("Could not start WebSocket");
    esp_websocket_client_destroy(client);
    return;
  }

  std::array<uint8_t, MIC_FRAME_BYTES> frame{};
  const uint32_t started_at = millis();
  size_t sent_frames = 0;
  while (true) {
    size_t size = 0;
    bool connected;
    {
      std::lock_guard lock(this->state_mutex_);
      if (this->stop_requested_) {
        break;
      }
      connected = this->connected_;
      if (this->verifying_ && millis() - started_at >= 29000) {
        this->stop_session_locked_(true);
        break;
      }
      // Hold all audio beyond the verification window until Hearth reports ready.
      if (connected && (!this->verifying_ || sent_frames < this->wake_frames_) &&
          this->captured_pcm_.read(frame.data(), frame.size())) {
        size = frame.size();
      }
    }
    if (size != 0) {
      const int sent = esp_websocket_client_send_bin(client, reinterpret_cast<const char *>(frame.data()), size,
                                                    pdMS_TO_TICKS(1000));
      if (sent != static_cast<int>(size)) {
        this->fail_session_("Microphone frame send failed");
      }
      ++sent_frames;
    } else if (!connected && millis() - started_at >= CONNECT_TIMEOUT_MS) {
      this->fail_session_("WebSocket upgrade timed out");
    } else {
      // Keep transport waits off the ESPHome loop so the ring, mute and speaker remain responsive.
      vTaskDelay(pdMS_TO_TICKS(10));
    }
  }

  if (esp_websocket_client_is_connected(client)) {
    esp_websocket_client_close(client, pdMS_TO_TICKS(250));
  }
  esp_websocket_client_destroy(client);
}

void HearthVoice::socket_event_(void *context, esp_event_base_t, int32_t event, void *data) {
  auto *self = static_cast<HearthVoice *>(context);
  self->handle_socket_event_(event, static_cast<const esp_websocket_event_data_t *>(data));
}

void HearthVoice::handle_socket_event_(int32_t event, const esp_websocket_event_data_t *data) {
  switch (event) {
    case WEBSOCKET_EVENT_CONNECTED: {
      std::lock_guard lock(this->state_mutex_);
      if (!this->stop_requested_) {
        this->connected_ = true;
        if (!this->verifying_) {
          this->phase_ = Phase::LISTENING;
        }
      }
      break;
    }
    case WEBSOCKET_EVENT_DATA:
      if (data != nullptr) {
        this->receive_frame_(*data);
      }
      break;
    case WEBSOCKET_EVENT_CLOSED: {
      std::lock_guard lock(this->state_mutex_);
      if (!this->stop_requested_) {
        this->drain_playback_ = true;
        this->stop_requested_ = true;
      }
      break;
    }
    case WEBSOCKET_EVENT_DISCONNECTED:
    case WEBSOCKET_EVENT_ERROR:
      this->fail_session_("WebSocket disconnected or rejected the upgrade");
      break;
    default:
      break;
  }
}

void HearthVoice::receive_frame_(const esp_websocket_event_data_t &frame) {
  // The IDF client can split a single frame across data events. Continuation frames
  // can also be interleaved with control frames, so keep the original message opcode.
  if (frame.op_code >= CLOSE_FRAME) {
    return;
  }
  if (frame.payload_offset == 0 && frame.op_code != 0) {
    this->message_opcode_ = frame.op_code;
    this->control_size_ = 0;
    this->control_too_large_ = false;
  }
  const auto *bytes = reinterpret_cast<const uint8_t *>(frame.data_ptr);
  if (this->message_opcode_ == BINARY_FRAME && frame.data_len > 0) {
    this->receive_audio_(bytes, frame.data_len);
  } else if (this->message_opcode_ == TEXT_FRAME) {
    if (static_cast<size_t>(frame.data_len) > this->control_message_.size() - this->control_size_) {
      this->control_too_large_ = true;
    } else if (!this->control_too_large_ && frame.data_len > 0) {
      std::memcpy(this->control_message_.data() + this->control_size_, bytes, frame.data_len);
      this->control_size_ += frame.data_len;
    }
  }
  if (frame.fin && frame.payload_offset + frame.data_len == frame.payload_len) {
    if (this->message_opcode_ == TEXT_FRAME && !this->control_too_large_ && this->control_size_ != 0) {
      this->receive_control_(this->control_message_.data(), this->control_size_);
    }
    this->message_opcode_ = 0;
  }
}

void HearthVoice::receive_control_(const uint8_t *data, size_t size) {
  json::parse_json(data, size, [this](JsonObject message) {
    const std::string_view type = message["type"] | "";
    if (type == "error") {
      this->fail_session_(message["message"] | "Hearth reported an error");
      return true;
    }
    std::lock_guard lock(this->state_mutex_);
    if (this->stop_requested_) {
      return true;
    }
    if (type == "wake_more" && this->verifying_) {
      this->wake_frames_ = 200;
    } else if (type == "wake_accepted" && this->verifying_) {
      this->accepted_ = true;
      this->pending_ = Trigger::NONE;
      this->phase_ = Phase::CONNECTING;
    } else if (type == "ready" || type == "listening") {
      if (type == "ready") {
        this->verifying_ = false;
        this->pending_ = Trigger::NONE;
      }
      this->phase_ = Phase::LISTENING;
    } else if (type == "thinking") {
      this->phase_ = Phase::THINKING;
    } else if (type == "speaking") {
      this->phase_ = Phase::SPEAKING;
    } else if (type == "clear") {
      this->clear_playback_locked_();
      this->phase_ = Phase::LISTENING;
    } else if (type == "end") {
      this->drain_playback_ = true;
      this->stop_requested_ = true;
    }
    return true;
  });
}

void HearthVoice::receive_audio_(const uint8_t *data, size_t size) {
  std::lock_guard lock(this->state_mutex_);
  if (!this->stop_requested_) {
    if (this->playback_pcm_->write_without_replacement(data, size, 0, false) != size) {
      ESP_LOGW(TAG, "Speaker queue filled before playback could catch up");
      this->stop_session_locked_(true);
    } else {
      this->phase_ = Phase::SPEAKING;
    }
  }
}

void HearthVoice::capture_audio_(const microphone::AudioCapture &capture) {
  std::lock_guard lock(this->state_mutex_);
  if (this->blocked_() || capture.data.empty()) {
    return;
  }
  const bool idle = !this->session_active_ || this->stop_requested_;
  if (idle && this->session_active_ && this->pending_ != Trigger::BUTTON &&
      !(this->verifying_ && !this->accepted_ && this->drain_playback_))
    return;
  if (!this->captured_pcm_.append(capture.data.data(), capture.data.size(), idle)) {
    ESP_LOGW(TAG, "Microphone queue filled before the network could catch up");
    this->stop_session_locked_(true);
  }
}

void HearthVoice::fail_session_(const char *reason) {
  std::lock_guard lock(this->state_mutex_);
  if (!this->stop_requested_) {
    ESP_LOGW(TAG, "%s", reason);
    this->stop_session_locked_(true);
  }
}

void HearthVoice::stop_session_locked_(bool error) {
  this->pending_ = Trigger::NONE;
  this->measuring_speech_ = false;
  this->speech_armed_ = false;
  this->stop_requested_ = true;
  this->drain_playback_ = false;
  this->captured_pcm_.reset();
  this->clear_playback_locked_();
  this->phase_ = error ? Phase::ERROR : Phase::IDLE;
  if (error) {
    this->error_until_ = millis() + ERROR_FEEDBACK_MS;
  }
}

void HearthVoice::clear_playback_locked_() {
  this->playback_pcm_->reset();
  ++this->playback_generation_;
}

void HearthVoice::play_audio_() {
  std::array<int16_t, PLAYBACK_INPUT_SAMPLES> input{};
  size_t samples = 0;
  bool flush = false;
  {
    std::lock_guard lock(this->state_mutex_);
    if (this->played_generation_ != this->playback_generation_) {
      this->played_generation_ = this->playback_generation_;
      flush = true;
    } else if ((!this->waiting_for_speaker_stop_ || this->speaker_->is_stopped()) &&
               this->output_offset_ == this->output_bytes_) {
      this->waiting_for_speaker_stop_ = false;
      const size_t bytes = std::min(sizeof(input), this->playback_pcm_->available() & ~size_t{1});
      if (bytes != 0) {
        samples = this->playback_pcm_->read(input.data(), bytes) / sizeof(input[0]);
      } else if (this->session_active_ && !this->worker_running_ && this->stop_requested_ &&
                 this->speaker_->is_stopped()) {
        this->session_active_ = false;
        if (this->pending_ != Trigger::BUTTON && !(this->verifying_ && !this->accepted_ && this->drain_playback_)) {
          this->captured_pcm_.reset();
        }
        this->playback_pcm_->reset();
        if (this->drain_playback_) {
          this->phase_ = Phase::IDLE;
        }
      }
    }
  }

  if (flush) {
    this->output_bytes_ = 0;
    this->output_offset_ = 0;
    this->has_previous_sample_ = false;
    this->waiting_for_speaker_stop_ = true;
    this->speaker_->stop();
    return;
  }

  if (samples != 0) {
    // XMOS clocks the playback bus at 48 kHz stereo with 32-bit slots. Interpolate
    // three samples and duplicate them across stereo, preserving phase across frames.
    size_t output_words = 0;
    for (size_t i = 0; i < samples; ++i) {
      const int32_t current = input[i];
      if (!this->has_previous_sample_) {
        this->previous_sample_ = current;
        this->has_previous_sample_ = true;
      }
      for (int32_t step = 1; step <= 3; ++step) {
        const int32_t sample = ((3 - step) * this->previous_sample_ + step * current) / 3;
        const int32_t word = sample * 65536;
        this->output_pcm_[output_words++] = word;
        this->output_pcm_[output_words++] = word;
      }
      this->previous_sample_ = current;
    }
    this->output_bytes_ = output_words * sizeof(this->output_pcm_[0]);
    this->output_offset_ = 0;
    this->last_output_progress_ = millis();
  }

  if (this->output_offset_ < this->output_bytes_) {
    const auto *bytes = reinterpret_cast<const uint8_t *>(this->output_pcm_.data());
    const auto bytes_written = this->speaker_->play(bytes + this->output_offset_,
                                                     this->output_bytes_ - this->output_offset_, 0);
    this->output_offset_ += bytes_written;
    if (bytes_written != 0) {
      this->last_output_progress_ = millis();
    } else if (millis() - this->last_output_progress_ > 2000) {
      std::lock_guard lock(this->state_mutex_);
      ESP_LOGW(TAG, "Speaker stopped accepting audio");
      this->stop_session_locked_(true);
    }
  } else if (this->speaker_->is_stopped()) {
    this->has_previous_sample_ = false;
  }
}

void HearthVoice::update_capture_() {
  bool enabled;
  {
    std::lock_guard lock(this->state_mutex_);
    enabled = !this->xmos_->is_failed() && !this->blocked_();
  }
  if (enabled == this->capture_running_)
    return;
  this->capture_running_ = enabled;
  if (enabled) {
    this->mic_->start();
    this->wake_word_->start();
  } else {
    this->wake_word_->stop();
    this->mic_->stop();
  }
}

void HearthVoice::update_indicator_() {
  Indicator next = Indicator::OFF;
  {
    std::lock_guard lock(this->state_mutex_);
    if (this->muted_) {
      next = Indicator::MUTED;
    } else if (this->xmos_->is_failed()) {
      next = Indicator::ERROR;
    } else if (!network::is_connected()) {
      next = Indicator::OFFLINE;
    } else {
      if (this->phase_ == Phase::ERROR && static_cast<int32_t>(this->error_until_ - millis()) <= 0) {
        this->phase_ = Phase::IDLE;
      }
      switch (this->phase_) {
        case Phase::IDLE:
          if (this->volume_until_ != 0 && static_cast<int32_t>(this->volume_until_ - millis()) > 0) {
            next = Indicator::VOLUME;
          }
          break;
        case Phase::CONNECTING:
          next = Indicator::CONNECTING;
          break;
        case Phase::LISTENING:
          next = Indicator::LISTENING;
          break;
        case Phase::THINKING:
          next = Indicator::THINKING;
          break;
        case Phase::SPEAKING:
          next = Indicator::SPEAKING;
          break;
        case Phase::ERROR:
          next = Indicator::ERROR;
          break;
      }
    }
  }

  if (next == this->indicator_ && !(next == Indicator::OFF && idle_changed_)) {
    return;
  }
  this->indicator_ = next;
  if (next == Indicator::OFF) {
    idle_changed_ = false;
    if (brightness_)
      ring_->turn_on().set_effect("None").set_rgb(red_/255.f, green_/255.f, blue_/255.f)
          .set_brightness(brightness_/255.f).perform();
    else
      ring_->turn_off().perform();
    return;
  }
  auto call = this->ring_->turn_on();
  call.set_effect(next == Indicator::VOLUME ? "Volume Gauge" : "None");
  call.set_brightness(0.30f);
  switch (next) {
    case Indicator::OFFLINE:
      call.set_rgb(1.0f, 0.30f, 0.0f).set_brightness(0.16f);
      break;
    case Indicator::MUTED:
      call.set_rgb(1.0f, 0.0f, 0.0f).set_brightness(0.18f);
      break;
    case Indicator::CONNECTING:
      call.set_rgb(0.50f, 0.70f, 1.0f);
      break;
    case Indicator::LISTENING:
      call.set_rgb(0.0f, 0.70f, 1.0f);
      break;
    case Indicator::THINKING:
      call.set_rgb(0.55f, 0.0f, 1.0f);
      break;
    case Indicator::SPEAKING:
      call.set_rgb(0.02f, 0.80f, 0.42f);
      break;
    case Indicator::ERROR:
      call.set_rgb(1.0f, 0.10f, 0.0f).set_brightness(0.55f);
      break;
    case Indicator::VOLUME:
      call.set_rgb(1.0f, 1.0f, 1.0f).set_color_brightness(1.0f).set_brightness(1.0f);
      break;
    case Indicator::OFF:
      break;
  }
  call.perform();
}

}  // namespace esphome::hearth_voice
