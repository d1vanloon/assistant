"""Local, single-worker transcription of bounded Voice PE wake clips."""

import json
import logging
import math
import os
import re
import time
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, HTTPServer

import numpy as np
import onnx_asr
import onnxruntime as ort


CLIP_BYTES = 120 * 640  # 2.4 seconds, mono PCM16LE at 16 kHz
# Speech and model previews, legacy/full clip, long phrase continuation.
CLIP_SIZES = {str(frames * 640): frames * 640 for frames in (80, 100, 120, 200)}
MODEL = "nemo-parakeet-tdt-0.6b-v2"
LOGGER = logging.getLogger("wake-verifier")


def log_event(level, event, **fields):
    LOGGER.log(level, json.dumps({
        "time": datetime.now(timezone.utc).isoformat(),
        "level": logging.getLevelName(level),
        "service": "wake-verifier",
        "msg": event,
        **fields,
    }))


def load_model(device, path="/model"):
    if device not in ("cpu", "cuda"):
        raise ValueError(f"WAKE_DEVICE must be cpu or cuda, got {device!r}")
    cuda = device == "cuda"
    if cuda:
        ort.preload_dlls(directory="")
    options = ort.SessionOptions()
    options.intra_op_num_threads = 4
    options.add_session_config_entry("session.intra_op.allow_spinning", "0")
    recognizer = onnx_asr.load_model(
        MODEL, path=path, quantization=None if cuda else "int8",
        providers=["CUDAExecutionProvider" if cuda else "CPUExecutionProvider"],
        sess_options=options,
    ).with_timestamps()
    # ONNX Runtime can silently fall back to CPU if CUDA libraries are missing.
    if cuda and "CUDAExecutionProvider" not in recognizer.asr._encoder.get_providers():
        raise RuntimeError("Parakeet encoder could not start on CUDA")
    return recognizer


def wake_words(result, duration=CLIP_BYTES / 32000):
    # Parakeet splits words into pieces with a leading space at word boundaries.
    # Exclude punctuation from timing: a trailing comma can span the pause or
    # even the beginning of the next word. Preserve internal punctuation.
    words = []
    pieces = []
    for token, end, logprob in zip(result.tokens, result.end_timestamps, result.logprobs, strict=True):
        if token.startswith(" ") and pieces:
            words.append(combine(pieces, duration))
            if len(words) == 5:
                return words
            pieces = []
        if token.strip():
            pieces.append((token.strip(), end, logprob))
    if pieces:
        words.append(combine(pieces, duration))
    return words


def combine(pieces, duration):
    letters = [(end, score) for text, end, score in pieces if any(c.isalnum() for c in text)]
    if not letters:
        return dict(text="", end=0, confidence=0)
    return dict(
        text="".join(text for text, _, _ in pieces),
        end=min(letters[-1][0], duration),
        confidence=math.exp(sum(score for _, score in letters) / len(letters)),
    )


def transcribe(pcm):
    audio = np.frombuffer(pcm, dtype="<i2").astype(np.float32) / 32768
    return wake_words(model.recognize(audio), len(pcm) / 32000)


class Handler(BaseHTTPRequestHandler):
    def setup(self):
        super().setup()
        self.connection.settimeout(5)

    def do_GET(self):
        if self.path != "/healthz":
            return self.send_error(404)
        self.reply({"model": MODEL})

    def do_POST(self):
        if self.path != "/transcribe":
            return self.send_error(404)
        start = time.monotonic()
        session_id = self.headers.get("X-Hearth-Session-ID", "")
        fields = {"session_id": session_id} if re.fullmatch(r"[0-9a-f]{32}", session_id) else {}
        size = CLIP_SIZES.get(self.headers.get("Content-Length"))
        if size is None:
            log_event(logging.WARNING, "wake_clip_rejected", reason="invalid_content_length", **fields)
            return self.send_error(400)
        try:
            clip = self.rfile.read(size)
        except OSError as exc:
            log_event(logging.WARNING, "wake_clip_read_failed", error_type=type(exc).__name__, **fields)
            return
        if len(clip) != size:
            log_event(logging.WARNING, "wake_clip_rejected", reason="incomplete_clip",
                      audio_bytes=len(clip), **fields)
            return self.send_error(400)
        log_event(logging.INFO, "wake_transcription_started", audio_ms=size // 32, **fields)
        inference_start = time.monotonic()
        try:
            words = transcribe(clip)
            data = json.dumps({"words": words}, allow_nan=False).encode()
        except Exception as exc:
            log_event(logging.ERROR, "wake_transcription_failed", error_type=type(exc).__name__,
                      duration_ms=round((time.monotonic() - start) * 1000), **fields)
            return self.send_error(500)
        log_event(logging.INFO, "wake_transcription_completed", word_count=len(words),
                  duration_ms=round((time.monotonic() - start) * 1000),
                  inference_ms=round((time.monotonic() - inference_start) * 1000), **fields)
        try:
            self.reply_json(data)
        except OSError as exc:
            log_event(logging.WARNING, "wake_response_write_failed", error_type=type(exc).__name__, **fields)

    def reply(self, result):
        self.reply_json(json.dumps(result, allow_nan=False).encode())

    def reply_json(self, data):
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, *args):
        pass  # Use explicit events so liveness probes and raw request lines stay out of the logs.


if __name__ == "__main__":
    logging.basicConfig(level=logging.INFO, format="%(message)s")
    device = os.environ.get("WAKE_DEVICE", "cpu")
    start = time.monotonic()
    log_event(logging.INFO, "wake_verifier_starting", device=device, model=MODEL)
    model = load_model(device)
    for size in CLIP_SIZES.values():
        transcribe(bytes(size))
    with HTTPServer(("", 8090), Handler) as server:
        log_event(logging.INFO, "wake_verifier_ready", device=device, model=MODEL,
                  duration_ms=round((time.monotonic() - start) * 1000))
        server.serve_forever()
