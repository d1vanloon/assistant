#pragma once

#include <algorithm>
#include <cstdint>
#include <cstring>

namespace esphome::hearth_voice {

// The transport may read past the start of the next utterance before a
// rejection arrives. Keep absolute PCM positions so we can replay that onset
// without splicing a second copy of the audio into the live stream.
// All operations are serialized by HearthVoice's state mutex.
class CaptureQueue {
 public:
  void init(uint8_t *data, size_t capacity) {
    data_ = data;
    capacity_ = capacity;
  }

  void reset() { first_ = read_ = end_; }
  uint64_t position() const { return end_; }
  uint64_t history(size_t bytes) const { return end_ - std::min<uint64_t>(bytes, end_ - first_); }
  bool seek(uint64_t position) {
    if (position < first_ || position > end_)
      return false;
    read_ = position;
    return true;
  }

  bool append(const uint8_t *data, size_t bytes, bool idle) {
    if (bytes > capacity_ || (!idle && end_ - read_ > capacity_ - bytes))
      return false;
    const size_t offset = end_ % capacity_;
    const size_t n = std::min(bytes, capacity_ - offset);
    std::memcpy(data_ + offset, data, n);
    std::memcpy(data_, data + n, bytes - n);
    end_ += bytes;
    if (idle)
      read_ = end_;
    // Keep at most six seconds available for a pending wake.
    first_ = history(std::min<size_t>(capacity_, 6 * 32000));
    return true;
  }

  bool read(uint8_t *data, size_t bytes) {
    if (end_ - read_ < bytes)
      return false;
    const size_t offset = read_ % capacity_;
    const size_t n = std::min(bytes, capacity_ - offset);
    std::memcpy(data, data_ + offset, n);
    std::memcpy(data + n, data_, bytes - n);
    read_ += bytes;
    return true;
  }

 private:
  uint8_t *data_{nullptr};
  size_t capacity_{0};
  uint64_t first_{0}, read_{0}, end_{0};
};

}  // namespace esphome::hearth_voice
