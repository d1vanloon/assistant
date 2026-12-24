"""Generate optional OpenAI speech samples and score local WAVs with Parakeet.

Each <voice>-<row>.wav is mono PCM16. Rows in wake_phrases.tsv are zero-based.
No audio leaves this machine. --openai sends only the selected test sentences.
"""
import argparse
import json
import os
from pathlib import Path
import sys
import urllib.request
import wave

import numpy as np

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "wake"))
import server


def synthesize(folder, cases):
    key = os.environ.get("OPENAI_API_KEY")
    if not key:
        raise SystemExit("Set OPENAI_API_KEY to synthesize test clips.")
    for voice in ("marin", "cedar"):
        for row in (0, 1, 3, 5, 10, 15, 17, 26, 36, 40):
            path = folder / f"openai-{voice}-{row}.wav"
            if path.exists():
                continue
            data = dict(model="gpt-4o-mini-tts", voice=voice, input=cases[row][2],
                        instructions="Speak naturally, like addressing a smart speaker. No extra words.",
                        response_format="wav")
            request = urllib.request.Request(
                "https://api.openai.com/v1/audio/speech", data=json.dumps(data).encode(),
                headers={"Authorization": f"Bearer {key}", "Content-Type": "application/json"})
            with urllib.request.urlopen(request, timeout=30) as response:
                path.write_bytes(response.read())


def candidate(path):
    with wave.open(str(path)) as wav:
        if wav.getnchannels() != 1 or wav.getsampwidth() != 2:
            raise ValueError(f"Expected PCM16 mono in {path}")
        audio = np.frombuffer(wav.readframes(wav.getnframes()), dtype="<i2")
        audio = np.interp(np.arange(0, len(audio), wav.getframerate() / 16000),
                          np.arange(len(audio)), audio)
    # Simulate a VAD firing about 100 ms after speech starts, plus 800 ms history.
    onset = np.flatnonzero(abs(audio) > max(abs(audio)) * 0.03)
    start = max(0, int(onset[0]) - 1600) if len(onset) else 0
    return np.pad(audio[start:], (11200, 64000))[:64000].astype("<i2").tobytes()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("folder", type=Path)
    parser.add_argument("--model", type=Path, required=True, help="local int8 model directory")
    parser.add_argument("--openai", action="store_true", help="generate up to 20 billable AI voice clips")
    args = parser.parse_args()
    cases = [line.split("\t") for line in Path(__file__).with_name("wake_phrases.tsv").read_text().splitlines()]
    args.folder.mkdir(exist_ok=True, parents=True)
    if args.openai:
        synthesize(args.folder, cases)
    paths = sorted(args.folder.glob("*-*.wav"))
    if not paths:
        raise SystemExit("No WAVs found")
    server.model = server.load_model("cpu", args.model)
    with (args.folder / "results.jsonl").open("w", encoding="utf-8") as out:
        for path in paths:
            phrase, expected, _ = cases[int(path.stem.split("-")[-1])]
            pcm = candidate(path)
            windows = [80, 120]
            if len(phrase.split()) >= 2:
                windows.append(200)
            words = [server.transcribe(pcm[:n * 640]) for n in windows]
            print(json.dumps(dict(name=path.stem, phrase=phrase, expected=expected == "1", words=words)),
                  file=out, flush=True)


if __name__ == "__main__":
    main()
