"""Local, single-worker transcription of fixed-length Voice PE wake clips."""

import json
import math
import os
from http.server import BaseHTTPRequestHandler, HTTPServer

import numpy as np
import onnx_asr
import onnxruntime as ort


CLIP_BYTES = 120 * 640  # 2.4 seconds, mono PCM16LE at 16 kHz
MODEL = "nemo-parakeet-tdt-0.6b-v2"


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


def wake_words(result):
    # Parakeet splits words into pieces with a leading space at word boundaries.
    # Exclude punctuation from timing: a trailing comma can span the pause or
    # even the beginning of the next word. Preserve internal punctuation.
    words = []
    pieces = []
    for token, end, logprob in zip(result.tokens, result.end_timestamps, result.logprobs, strict=True):
        if token.startswith(" ") and pieces:
            words.append(combine(pieces))
            if len(words) == 5:
                return words
            pieces = []
        if token.strip():
            pieces.append((token.strip(), end, logprob))
    if pieces:
        words.append(combine(pieces))
    return words


def combine(pieces):
    letters = [(end, score) for text, end, score in pieces if any(c.isalnum() for c in text)]
    if not letters:
        return dict(text="", end=0, confidence=0)
    return dict(
        text="".join(text for text, _, _ in pieces),
        end=min(letters[-1][0], CLIP_BYTES / 32000),
        confidence=math.exp(sum(score for _, score in letters) / len(letters)),
    )


def transcribe(pcm):
    audio = np.frombuffer(pcm, dtype="<i2").astype(np.float32) / 32768
    return wake_words(model.recognize(audio))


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
    model = load_model(device)
    transcribe(bytes(CLIP_BYTES))
    print(f"Wake verifier ready (device={device})", flush=True)
    HTTPServer(("", 8090), Handler).serve_forever()
