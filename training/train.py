"""Train and evaluate a streaming Voice PE microWakeWord model on local recordings."""

import argparse
import hashlib
import json
from pathlib import Path
import sys
from tempfile import TemporaryDirectory
import wave

import numpy as np
from pymicro_features import MicroFrontend

RATE = 16000
STRIDE = 3
WINDOW = 5
ROOT = Path(__file__).resolve().parent


def read_wav(path):
    with wave.open(str(path), "rb") as wav:
        if (wav.getframerate(), wav.getsampwidth(), wav.getnchannels()) != (RATE, 2, 1):
            raise ValueError(f"{path}: expected 16 kHz PCM16 mono WAV")
        audio = np.frombuffer(wav.readframes(wav.getnframes()), dtype="<i2")
    if not RATE // 4 <= len(audio) <= RATE * 60:
        raise ValueError(f"{path}: clips must be 0.25 to 60 seconds long")
    if np.max(np.abs(audio.astype(np.int32))) < 50:
        raise ValueError(f"{path}: silent recording")
    return audio.astype(np.float32) / 32768


def split_data(folder, seen, rng, *, positive=False):
    clips = []
    for path in sorted(folder.glob("*.wav")):
        clip = read_wav(path)
        if positive:
            try:
                phrase(clip)
            except ValueError as error:
                raise ValueError(f"{path}: {error}") from error
        digest = hashlib.sha256(clip).digest()
        if digest in seen:
            raise ValueError(f"{path}: duplicate of {seen[digest]}")
        seen[digest] = path
        clips.append(clip)
    if len(clips) < 10:
        raise ValueError(f"{folder}: supply at least 10 different recordings")
    rng.shuffle(clips)
    count = len(clips) // 5
    return clips[count:], clips[:count]


def features(audio):
    frontend = MicroFrontend()
    pcm = np.clip(audio * 32768, -32768, 32767).astype("<i2").tobytes()
    frames = []
    for offset in range(0, len(pcm) - 319, 320):
        result = frontend.process_samples(pcm[offset:offset + 320])
        if result.features:
            frames.append(result.features)
    return np.asarray(frames, dtype=np.float32)


def phrase(clip):
    # Anchor the positive label just after the phrase, regardless of mic start time.
    active = np.flatnonzero(np.abs(clip) >= np.max(np.abs(clip)) * 0.04)
    clip = clip[max(0, active[0] - 800):active[-1] + 1]
    if len(clip) > RATE * 1.75:
        raise ValueError("Trim positive recordings to a single short phrase (under 1.75 s)")
    return clip


def examples(positive, negative, length, rng):
    # Include clean phrases too. Mixing every positive with another voice
    # teaches the network to detect overlapping speakers instead of the word.
    size = int(RATE * 3.2)
    for clip in positive:
        clip = phrase(clip)
        for take in range(24):
            noise = negative[rng.integers(len(negative))]
            # Sample windows throughout the recording, including the onset.
            end = rng.integers(min(len(noise), RATE // 3), len(noise) + 1)
            background = np.zeros(size, dtype=np.float32)
            segment = noise[max(0, end - size):end]
            background[-len(segment):] = segment * rng.uniform(0.3, 1.3)
            if take % 6 == 0:
                background = np.zeros(size, dtype=np.float32)
            elif take % 6 == 1:
                background = rng.normal(0, rng.uniform(0.0001, 0.003), size)
            yield features(background)[-length:], 0
            background *= rng.uniform(0.1, 0.7)
            speech = np.interp(np.arange(0, len(clip), rng.uniform(0.92, 1.08)),
                               np.arange(len(clip)), clip)
            end = size - rng.integers(800, 3200)
            gain = rng.uniform(0.5, 1.5)
            # Match timing and loudness with non-wake speech. Otherwise the
            # network can learn to classify any new loud sound as a positive.
            other = negative[rng.integers(len(negative))]
            start = rng.integers(max(1, len(other) - len(speech) + 1)) if take % 2 else 0
            other = other[start:start + len(speech)]
            level = np.max(np.abs(speech)) / max(np.max(np.abs(other)), 0.001)
            example = background.copy()
            example[end - len(other):end] += other * gain * level
            yield features(example)[-length:], 0
            background[end - len(speech):end] += speech * gain
            yield features(background)[-length:], 1


class Calibration:
    """Provide representative batches to microWakeWord's TFLite converter."""

    def __init__(self, data, rng):
        self.data = data
        self.rng = rng

    def get_data(self, mode, batch_size, features_length):
        return self.data[self.rng.integers(len(self.data), size=batch_size)], None, None


def train(positive, negative, epochs, rng, work):
    import tensorflow as tf
    # Use the pinned checkout so the trainer can import all streaming layers.
    sys.path.insert(0, str(ROOT / ".upstream"))
    from microwakeword import mixednet, utils
    from microwakeword.layers.modes import Modes

    tf.keras.utils.set_random_seed(42)
    parser = argparse.ArgumentParser()
    mixednet.model_parameters(parser)
    flags = parser.parse_args([
        "--pointwise_filters", "64,64,64,64",
        "--mixconv_kernel_sizes", "[5],[7,11],[9,15],[23]",
        "--residual_connection", "0,0,0,0",
        "--first_conv_kernel_size", "5", "--stride", str(STRIDE),
    ])
    # OHF's 1500 ms configuration needs 50 output frames plus convolution context.
    length = 50 + mixednet.spectrogram_slices_dropped(flags)
    config = dict(train_dir=work, spectrogram_length=length, stride=STRIDE)
    x, y = zip(*examples(positive, negative, length, rng))
    x = np.stack(x)
    model = mixednet.model(flags, shape=(length, 40), batch_size=None)
    model.compile(optimizer="adam", loss="binary_crossentropy", metrics=["accuracy"])
    model.fit(x, np.array(y, dtype=np.float32), epochs=epochs, batch_size=32,
              class_weight={0: 4, 1: 1}, verbose=2)
    utils.convert_model_saved(model, config, "stream", Modes.STREAM_INTERNAL_STATE_INFERENCE)
    utils.convert_saved_model_to_tflite(
        config, Calibration(x, rng), str(Path(work) / "stream"), work, "wake.tflite",
        quantize=True,
    )
    return (Path(work) / "wake.tflite").read_bytes()


def score(model, audio):
    import tensorflow as tf

    # Start with fresh streaming state per recording. Match the Voice PE rolling mean.
    interpreter = tf.lite.Interpreter(model_content=model)
    interpreter.allocate_tensors()
    inp, = interpreter.get_input_details()
    out, = interpreter.get_output_details()
    if (tuple(inp["shape"]) != (1, STRIDE, 40) or inp["dtype"] != np.int8 or
            tuple(out["shape"]) != (1, 1) or out["dtype"] != np.uint8):
        raise ValueError("Expected a quantized streaming microWakeWord model")
    frames = features(np.pad(audio, (RATE * 2, RATE // 2)))
    # Undo pymicro-features' 1/25.6 scaling and apply ESPHome's integer conversion.
    raw = np.rint(frames * 25.6).astype(np.int32)
    data = np.clip((raw * 256 + 333) // 666 - 128, -128, 127).astype(np.int8)
    values = []
    for i in range(0, len(data) - STRIDE + 1, STRIDE):
        interpreter.set_tensor(inp["index"], data[None, i:i + STRIDE])
        interpreter.invoke()
        values.append(int(interpreter.get_tensor(out["index"])[0, 0]))
    return np.convolve(values, np.ones(WINDOW), mode="valid").max() / WINDOW


def manifest(name, label, cutoff):
    return {
        "type": "micro", "version": 2, "wake_word": label, "model": name + ".tflite",
        "author": "Hearth local training", "trained_languages": ["en"],
        "micro": {
            "feature_step_size": 10, "sliding_window_size": WINDOW,
            "tensor_arena_size": 49152, "probability_cutoff": cutoff,
            "minimum_esphome_version": "2024.7.0",
        },
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("label", help="English wake phrase, e.g. 'Hey Willow'")
    parser.add_argument("--epochs", type=int, default=30)
    parser.add_argument("--cutoff", type=float, default=0.85)
    parser.add_argument("--clips", type=Path, default=ROOT / "clips")
    parser.add_argument("--output", type=Path, default=ROOT / "models")
    args = parser.parse_args()
    label = " ".join(args.label.split())
    if not label or not label.isascii() or not label.replace(" ", "").isalpha() or label.lower() == "vad":
        parser.error("use an English wake phrase with letters and spaces, other than 'vad'")
    if args.epochs < 1 or not 0 < args.cutoff < 1:
        parser.error("epochs must be positive and cutoff must be between 0 and 1")
    name = label.lower().replace(" ", "_")
    output = args.output / name
    if output.exists():
        parser.error(f"{output} already exists, choose another --output directory")
    rng = np.random.default_rng(42)
    seen = {}
    try:
        positive, pos_test = split_data(args.clips / "positive", seen, rng, positive=True)
        negative, neg_test = split_data(args.clips / "negative", seen, rng)
        with TemporaryDirectory() as work:
            model = train(positive, negative, args.epochs, rng, work)
    except (ValueError, wave.Error, EOFError) as error:
        parser.error(str(error))
    hits = sum(score(model, audio) > int(args.cutoff * 255) for audio in pos_test)
    false = sum(score(model, audio) > int(args.cutoff * 255) for audio in neg_test)
    print(f"Held-out clips at {args.cutoff}: {hits}/{len(pos_test)} hits, "
          f"{false}/{len(neg_test)} false triggers")
    if not hits or false:
        print("Warning: review the recordings and tune the model before installing it.")
    output.mkdir(parents=True)
    (output / (name + ".tflite")).write_bytes(model)
    metadata = manifest(name, label, args.cutoff)
    (output / (name + ".json")).write_text(json.dumps(metadata, indent=2) + "\n", encoding="utf-8")
    print(f"Model and ESPHome manifest saved to {output}")


if __name__ == "__main__":
    main()
