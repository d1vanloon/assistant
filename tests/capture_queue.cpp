// Host regression test for the Voice PE transport. Compile with C++17 or later.
#include "../firmware/components/hearth_voice/capture_queue.h"
#include <array>
#include <cassert>

using esphome::hearth_voice::CaptureQueue;

int main() {
  std::array<uint8_t, 16> storage{};
  const uint8_t input[]{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15};
  uint8_t frame[4]{};
  CaptureQueue q;
  q.init(storage.data(), storage.size());
  assert(q.append(input, 14, true));
  assert(q.seek(q.history(6)));
  assert(q.append(input, 8, false));  // wrap
  assert(q.read(frame, 4) && frame[0] == 8);
  const auto onset = q.history(10);
  assert(q.read(frame, 4) && frame[0] == 12 && frame[2] == 0);
  assert(q.read(frame, 4) && frame[0] == 2);
  assert(!q.read(frame, 4));
  assert(q.append(input + 8, 4, false));
  assert(q.seek(onset));  // retry after rejection, including previously sent bytes
  assert(q.read(frame, 4) && frame[0] == 12 && frame[2] == 0);
  assert(q.read(frame, 4) && frame[0] == 2);
  assert(q.read(frame, 4) && frame[0] == 6);
  assert(q.read(frame, 2) && frame[0] == 10);
  q.reset();  // mute/button
  assert(!q.seek(onset));
  assert(q.history(10) == q.position());
  assert(q.append(input, 16, false));
  assert(!q.append(input, 1, false));  // never overwrite a live command
  assert(q.append(input, 1, true));
  assert(!q.seek(q.position() - 17));
}
