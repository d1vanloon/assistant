import os
from pathlib import Path
import tempfile
import unittest
import wave

import numpy as np

import train


class TrainerTest(unittest.TestCase):
    def setUp(self):
        work = tempfile.TemporaryDirectory()
        self.addCleanup(work.cleanup)
        self.path = Path(work.name)
        self.rng = np.random.default_rng(42)

    def write(self, name, index, rate=train.RATE):
        with wave.open(str(self.path / name), "wb") as wav:
            wav.setparams((1, 2, rate, 0, "NONE", "not compressed"))
            wav.writeframes(np.full(8000, index + 100, dtype="<i2").tobytes())

    def test_holdout_and_duplicates(self):
        for i in range(10):
            self.write(f"{i}.wav", i)
        data, test = train.split_data(self.path, {}, self.rng)
        self.assertEqual((len(data), len(test)), (8, 2))
        self.assertFalse({x[0] for x in data} & {x[0] for x in test})
        self.write("duplicate.wav", 0)
        with self.assertRaisesRegex(ValueError, "duplicate"):
            train.split_data(self.path, {}, self.rng)

    def test_bad_sample_rate(self):
        self.write("wrong.wav", 1, 44100)
        with self.assertRaisesRegex(ValueError, "16 kHz"):
            train.read_wav(self.path / "wrong.wav")

    def test_features(self):
        audio = self.rng.normal(0, 0.05, train.RATE)
        examples = train.examples([audio], [audio], 204, self.rng)
        for expected in (0, 0, 1):
            frames, label = next(examples)
            self.assertEqual(frames.shape, (204, 40))
            self.assertEqual(label, expected)

    def test_manifest(self):
        data = train.manifest("hey_willow", "Hey Willow", 0.85)
        self.assertEqual(data["model"], "hey_willow.tflite")
        self.assertEqual(data["version"], 2)
        self.assertEqual(data["micro"]["sliding_window_size"], 5)

    @unittest.skipUnless(os.getenv("TRAIN_SMOKE"), "set TRAIN_SMOKE=1 for TensorFlow")
    def test_export(self):
        audio = self.rng.normal(0, 0.05, train.RATE)
        model = train.train([audio], [audio], 1, self.rng, str(self.path))
        self.assertEqual(model[4:8], b"TFL3")
        self.assertTrue(0 <= train.score(model, audio) <= 255)


if __name__ == "__main__":
    unittest.main()
