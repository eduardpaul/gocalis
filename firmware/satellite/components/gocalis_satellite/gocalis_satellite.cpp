#include "gocalis_satellite.h"

#ifdef USE_ESP32

#include <algorithm>
#include <cstring>

#include "esphome/components/network/util.h"
#include "esphome/core/hal.h"
#include "esphome/core/log.h"

namespace esphome::gocalis_satellite {

static const char *const TAG = "gocalis_satellite";

// What the microphone hears while the network holds back is kept for this long
static constexpr size_t HEARD_MS = 400;
static const char *const SIGN_NAMES[] = {"off", "listening", "thinking", "refused"};
static constexpr uint32_t REPORT_INTERVAL_MS = 10000;
// The WebSocket client gives the connection up when a send takes longer. Below its reconnect
// time, so that no send is still waiting on the old connection when the new one opens.
static constexpr uint32_t RECONNECT_MS = 2000;
static constexpr TickType_t SEND_TIMEOUT = pdMS_TO_TICKS(RECONNECT_MS - 200);
// gocalis sends at the speaker's pace, so its buffer is full only when something is wrong
static constexpr TickType_t PLAY_TIMEOUT = pdMS_TO_TICKS(100);

void GocalisSatellite::setup() {
  this->heard_ = xStreamBufferCreate(FRAME_BYTES * HEARD_MS / 20, FRAME_BYTES);
  if (this->heard_ == nullptr) {
    this->mark_failed(LOG_STR("No memory for the microphone's buffer"));
    return;
  }

  esp_websocket_client_config_t config{};
  config.uri = this->url_;
  config.headers = this->authorization_;
  config.reconnect_timeout_ms = RECONNECT_MS;
  config.network_timeout_ms = 5000;
  config.enable_close_reconnect = true;
  config.ping_interval_sec = 5;
  config.pingpong_timeout_sec = 10;
  config.buffer_size = 2048;
  config.task_stack = 6144;
  this->client_ = esp_websocket_client_init(&config);
  if (this->client_ == nullptr) {
    this->mark_failed(LOG_STR("WebSocket setup failed"));
    return;
  }
  esp_websocket_register_events(this->client_, WEBSOCKET_EVENT_ANY, &GocalisSatellite::websocket_event, this);

  this->microphone_->add_data_callback([this](const microphone::AudioCapture &capture) {
    if (!this->connected_)
      return;
    const size_t sent = xStreamBufferSend(this->heard_, capture.data.data(), capture.data.size(), 0);
    this->unsent_bytes_ += capture.data.size() - sent;
  });
  if (xTaskCreate(GocalisSatellite::send_task, "satellite_send", 6144, this, 5, nullptr) != pdPASS) {
    this->mark_failed(LOG_STR("No memory for the sending task"));
    return;
  }

  this->speaker_->set_audio_stream_info(audio::AudioStreamInfo(32, 2, RATE));
  this->speaker_->start();
  this->microphone_->start();
}

void GocalisSatellite::loop() {
  // Started once the network is up; from then on it connects again by itself
  if (this->client_ != nullptr && !this->started_ && network::is_connected()) {
    this->started_ = true;
    const esp_err_t err = esp_websocket_client_start(this->client_);
    if (err != ESP_OK)
      this->mark_failed(LOG_STR("WebSocket start failed"));
  }

  const Sign sign = this->sign_.exchange(Sign::NONE);
  if (sign != Sign::NONE)
    this->sign_triggers_[static_cast<size_t>(sign)].trigger();

  const uint32_t now = millis();
  if (now - this->last_report_ < REPORT_INTERVAL_MS)
    return;
  this->last_report_ = now;
  // The echo canceller's reference has to run all the time
  if (this->speaker_->is_stopped())
    this->speaker_->start();
  const uint32_t unsent = this->unsent_bytes_.exchange(0) / sizeof(int16_t);
  const uint32_t unplayed = this->unplayed_samples_.exchange(0);
  if (unsent != 0 || unplayed != 0) {
    ESP_LOGW(TAG, "Audio lost in the last 10 s: %u ms not sent, %u ms not played", (unsigned) (unsent * 1000 / RATE),
             (unsigned) (unplayed * 1000 / RATE));
  }
}

void GocalisSatellite::dump_config() {
  ESP_LOGCONFIG(TAG,
                "Gocalis satellite:\n"
                "  gocalis: %s",
                this->url_);
}

void GocalisSatellite::websocket_event(void *arg, esp_event_base_t base, int32_t id, void *data) {
  auto *self = static_cast<GocalisSatellite *>(arg);
  auto *event = static_cast<esp_websocket_event_data_t *>(data);
  switch (id) {
    case WEBSOCKET_EVENT_CONNECTED:
      ESP_LOGI(TAG, "Connected to gocalis");
      self->has_half_ = false;
      self->connected_ = true;
      break;
    case WEBSOCKET_EVENT_DISCONNECTED:
    case WEBSOCKET_EVENT_CLOSED:
      if (self->connected_.exchange(false)) {
        ESP_LOGW(TAG, "Disconnected from gocalis");
        self->sign_ = Sign::OFF;
      }
      break;
    case WEBSOCKET_EVENT_ERROR:
      if (event->error_handle.esp_ws_handshake_status_code == 401)
        ESP_LOGE(TAG, "gocalis refuses the token");
      break;
    case WEBSOCKET_EVENT_DATA:
      // Binary, or the continuation of a binary message
      if (event->op_code == 0x2 || event->op_code == 0x0)
        self->play_(reinterpret_cast<const uint8_t *>(event->data_ptr), event->data_len);
      if (event->op_code == 0x1)
        self->take_sign_(event->data_ptr, event->data_len, event->payload_offset, event->payload_len);
      break;
    default:
      break;
  }
}

void GocalisSatellite::play_(const uint8_t *data, size_t length) {
  size_t samples = 0;
  auto flush = [&]() {
    const size_t bytes = samples * 2 * sizeof(int32_t);
    const size_t played = this->speaker_->play(reinterpret_cast<const uint8_t *>(this->stereo_), bytes, PLAY_TIMEOUT);
    this->unplayed_samples_ += (bytes - std::min(played, bytes)) / (2 * sizeof(int32_t));
    samples = 0;
  };
  for (size_t i = 0; i < length; i++) {
    if (!this->has_half_) {
      this->half_ = data[i];
      this->has_half_ = true;
      continue;
    }
    this->has_half_ = false;
    const auto sample = static_cast<int16_t>(this->half_ | (data[i] << 8));
    // The XMOS chip takes 32-bit stereo; the same voice goes to both sides
    this->stereo_[2 * samples] = this->stereo_[2 * samples + 1] = static_cast<int32_t>(sample) * 65536;
    if (++samples == FRAME_SAMPLES)
      flush();
  }
  if (samples != 0)
    flush();
}

void GocalisSatellite::take_sign_(const char *data, size_t length, size_t offset, size_t total) {
  // A read may end in the middle of the word
  if (total > sizeof(this->sign_name_) || offset + length > total)
    return;
  memcpy(this->sign_name_ + offset, data, length);
  if (offset + length < total)
    return;
  for (size_t i = 0; i < static_cast<size_t>(Sign::NONE); i++) {
    if (total == strlen(SIGN_NAMES[i]) && memcmp(this->sign_name_, SIGN_NAMES[i], total) == 0) {
      ESP_LOGD(TAG, "Sign: %s", SIGN_NAMES[i]);
      this->sign_ = static_cast<Sign>(i);
      return;
    }
  }
}

void GocalisSatellite::send_task(void *arg) {
  auto *self = static_cast<GocalisSatellite *>(arg);
  uint8_t frame[FRAME_BYTES];
  size_t filled = 0;
  while (true) {
    filled += xStreamBufferReceive(self->heard_, frame + filled, FRAME_BYTES - filled, portMAX_DELAY);
    if (filled < FRAME_BYTES)
      continue;
    filled = 0;
    if (!self->connected_)
      continue;  // heard before the connection was lost
    const int sent = esp_websocket_client_send_bin(self->client_, reinterpret_cast<const char *>(frame), FRAME_BYTES,
                                                   SEND_TIMEOUT);
    if (sent != static_cast<int>(FRAME_BYTES))
      self->unsent_bytes_ += FRAME_BYTES;
  }
}

}  // namespace esphome::gocalis_satellite

#endif  // USE_ESP32
