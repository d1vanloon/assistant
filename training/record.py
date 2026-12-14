"""Collect labeled training WAVs using the computer's default microphone."""

import argparse
from pathlib import Path
import uuid
import wave

import sounddevice as sd

from train import ROOT, RATE


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("kind", choices=("positive", "negative"))
    parser.add_argument("count", type=int)
    parser.add_argument("--clips", type=Path, default=ROOT / "clips")
    args = parser.parse_args()
    if args.count < 1:
        parser.error("choose a positive recording count")
    folder = args.clips / args.kind
    folder.mkdir(parents=True, exist_ok=True)
    seconds = 2 if args.kind == "positive" else 10
    for index in range(args.count):
        input(f"{index + 1}/{args.count} Press Enter to record {seconds} seconds ")
        with sd.RawInputStream(samplerate=RATE, channels=1, dtype="int16") as mic:
            print("Recording...", flush=True)
            pcm, overflow = mic.read(seconds * RATE)
        if overflow:
            raise SystemExit("Microphone overflow, last recording discarded")
        path = folder / f"{uuid.uuid4().hex}.wav"
        with wave.open(str(path), "wb") as wav:
            wav.setparams((1, 2, RATE, 0, "NONE", "not compressed"))
            wav.writeframes(bytes(pcm))
        print(f"Saved {path}")


if __name__ == "__main__":
    main()
