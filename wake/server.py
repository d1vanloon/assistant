"""Local, single-worker transcription of fixed-length Voice PE wake clips."""

import json
import os
from http.server import BaseHTTPRequestHandler, HTTPServer

import numpy as np
from faster_whisper import WhisperModel


CLIP_BYTES = 120 * 640  # 2.4 seconds, mono PCM16LE at 16 kHz


def transcribe(pcm):
    audio = np.frombuffer(pcm, dtype="<i2").astype(np.float32) / 32768
    # Never prime Whisper with the expected phrases. It must hear them independently.
    segments, _ = model.transcribe(
        audio, language="en", beam_size=3, temperature=0,
        condition_on_previous_text=False, word_timestamps=True,
    )
    words = []
    for segment in segments:
        if segment.no_speech_prob > 0.6:
            return []
        for word in segment.words:
            words.append(dict(text=word.word, end=word.end, confidence=word.probability))
    return words


class Handler(BaseHTTPRequestHandler):
    def setup(self):
        super().setup()
        self.connection.settimeout(5)

    def do_GET(self):
        if self.path != "/healthz":
            return self.send_error(404)
        self.reply({"model": "base.en"})

    def do_POST(self):
        if self.path != "/transcribe":
            return self.send_error(404)
        if self.headers.get("Content-Length") != str(CLIP_BYTES):
            return self.send_error(400)
        clip = self.rfile.read(CLIP_BYTES)
        if len(clip) != CLIP_BYTES:
            return self.send_error(400)
        self.reply({"words": transcribe(clip)})

    def reply(self, result):
        data = json.dumps(result, allow_nan=False).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *args):
        pass  # Don't log speech activity.


if __name__ == "__main__":
    device = os.environ.get("WAKE_DEVICE", "cpu")
    if device == "cuda":
        model = WhisperModel("/model", device="cuda", compute_type="float16")
        # Exercise CUDA libraries loaded by inference before accepting requests.
        transcribe(bytes(CLIP_BYTES))
    elif device == "cpu":
        model = WhisperModel("/model", device="cpu", compute_type="int8", cpu_threads=4)
    else:
        raise SystemExit(f"WAKE_DEVICE must be cpu or cuda, got {device!r}")
    print(f"Wake verifier ready (device={device})", flush=True)
    HTTPServer(("", 8090), Handler).serve_forever()
