#pragma once

#ifdef USE_ESP32

#include <atomic>
#include <cstdint>

#include <esp_websocket_client.h>
#include <freertos/FreeRTOS.h>
#include <freertos/stream_buffer.h>
#include <freertos/task.h>

#include "esphome/components/microphone/microphone_source.h"
#include "esphome/components/speaker/speaker.h"
#include "esphome/core/automation.h"
#include "esphome/core/component.h"

namespace esphome::gocalis_satellite {

/// What gocalis wants shown, by its place in SIGN_NAMES
enum class Sign : uint8_t { OFF, LISTENING, THINKING, REFUSED, NONE };

/// Keeps a WebSocket to gocalis's "satellite" plugin. What the microphone hears goes out all the
/// time, what comes in is played. Both are mono 16 kHz PCM16, in binary messages. Text messages
/// are signs for the light.
class GocalisSatellite final : public Component {
 public:
  void setup() override;
  void loop() override;
  void dump_config() override;
  float get_setup_priority() const override { return setup_priority::AFTER_WIFI; }

  void set_microphone(microphone::MicrophoneSource *microphone) { this->microphone_ = microphone; }
  void set_speaker(speaker::Speaker *speaker) { this->speaker_ = speaker; }
  void set_url(const char *url) { this->url_ = url; }
  void set_authorization(const char *header) { this->authorization_ = header; }

  bool is_connected() const { return this->connected_; }

  Trigger<> *get_sign_trigger(uint8_t sign) { return &this->sign_triggers_[sign]; }

 protected:
  static constexpr uint32_t RATE = 16000;
  static constexpr size_t FRAME_SAMPLES = RATE / 50;  // 20 ms
  static constexpr size_t FRAME_BYTES = FRAME_SAMPLES * sizeof(int16_t);

  static void websocket_event(void *arg, esp_event_base_t base, int32_t id, void *data);
  static void send_task(void *arg);
  void play_(const uint8_t *data, size_t length);
  void take_sign_(const char *data, size_t length, size_t offset, size_t total);

  microphone::MicrophoneSource *microphone_{nullptr};
  speaker::Speaker *speaker_{nullptr};
  const char *url_{nullptr};
  const char *authorization_{nullptr};

  esp_websocket_client_handle_t client_{nullptr};
  StreamBufferHandle_t heard_{nullptr};  // from the microphone's task to send_task
  std::atomic<bool> connected_{false};

  std::atomic<Sign> sign_{Sign::NONE};  // from the WebSocket's task to loop(); the latest counts
  Trigger<> sign_triggers_[static_cast<size_t>(Sign::NONE)];

  // Only for the WebSocket's task: a sample cut in two by the end of a read, the audio as the
  // speaker takes it, and a sign's name.
  uint8_t half_{0};
  bool has_half_{false};
  int32_t stereo_[FRAME_SAMPLES * 2];
  char sign_name_[16];

  // Audio lost since the last report
  std::atomic<uint32_t> unsent_bytes_{0};
  std::atomic<uint32_t> unplayed_samples_{0};
  uint32_t last_report_{0};
  bool started_{false};
};

}  // namespace esphome::gocalis_satellite

#endif  // USE_ESP32
