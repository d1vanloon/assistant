// Run with node tests/playback.mjs. No microphone, browser or provider required.
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { runInNewContext } from 'node:vm';

const contexts = [];
const sockets = [];
const tracks = [];
class AudioContext {
  currentTime = 0;
  sources = [];
  constructor() { contexts.push(this); }
  async resume() {}
  async close() { this.closed = true; }
  createMediaStreamSource() { return { connect() {}, disconnect() {} }; }
  createScriptProcessor() { return { connect() {}, disconnect() {} }; }
  createBuffer(_, length, rate) {
    return { duration: length / rate, getChannelData: () => new Float32Array(length) };
  }
  createBufferSource() {
    const source = {
      connect() {},
      start(time) { this.startTime = time; },
      stop() { this.stopped = true; },
    };
    this.sources.push(source);
    return source;
  }
}
class WebSocket {
  constructor() { sockets.push(this); }
  send(data) { this.auth = JSON.parse(data); }
  close() {}
  receive(data) { this.onmessage({ data }); }
}

const element = { addEventListener() {}, classList: { toggle() {}, add() {}, remove() {} } };
const location = { hash: '', protocol: 'http:', host: 'localhost' };
const page = {
  window: { AudioContext, location, isSecureContext: true, addEventListener() {} },
  document: { querySelector: () => element, querySelectorAll: () => [] },
  navigator: { mediaDevices: { getUserMedia: async () => {
    const track = { stop() { this.stopped = true; } };
    tracks.push(track);
    return { getTracks: () => [track] };
  } } },
  crypto: { randomUUID: () => 'tab-' + sockets.length },
  sessionStorage: { getItem(key) { return this[key]; }, setItem(key, value) { this[key] = value; } },
  location, WebSocket,
};
const app = readFileSync(new URL('../web/app.js', import.meta.url), 'utf8');
runInNewContext(app + '\nconfig = { openai_key: "test" };', page);

const frame = new ArrayBuffer(640); // 20 ms at 16 kHz
for (const end of ['button', 'server', 'disconnect']) {
  await page.startConversation();
  const clock = contexts.at(-1);
  const socket = sockets.at(-1);
  socket.onopen();
  assert.equal(socket.auth.client, 'tab-1', 'reconnects reuse the tab identity');
  clock.currentTime = 0.5;
  socket.receive(frame);
  socket.receive(frame);
  assert.equal(clock.sources[0].startTime, 0.52, 'first frame uses the new audio clock');
  assert.equal(clock.sources[1].startTime, 0.54, 'queued frames stay contiguous');
  socket.receive('{"type":"clear"}');
  assert.ok(clock.sources.every(source => source.stopped));
  socket.receive(frame);
  assert.equal(clock.sources[2].startTime, 0.52, 'interrupt drops queued time');

  clock.currentTime = 30;
  socket.receive(frame);
  if (end === 'button') page.stopConversation();
  if (end === 'server') {
    socket.receive('{"type":"end"}');
    socket.onclose();
    assert.ok(tracks.at(-1).stopped, 'microphone stops immediately');
    assert.ok(!clock.closed && !clock.sources.at(-1).stopped, 'queued speech plays to the end');
    clock.sources.at(-1).onended();
  }
  if (end === 'disconnect') socket.onclose();
  assert.ok(clock.closed && clock.sources.at(-1).stopped);
}
await page.startConversation();
sockets.at(-1).receive(frame);
sockets.at(-1).receive('{"type":"end"}');
const tail = contexts.at(-1).sources.at(-1);
page.stopConversation();
assert.ok(tail.stopped, 'manual stop still works while finishing a reply');
await page.startConversation();
tail.onended();
assert.ok(!contexts.at(-1).closed, 'a late playback callback cannot close the new session');
sockets.at(-2).receive(frame);
assert.equal(contexts.at(-1).sources.length, 0, 'late audio from the old socket is ignored');
sockets.at(-1).receive(frame);
assert.equal(contexts.at(-1).sources[0].startTime, 0.02);
page.stopConversation();
