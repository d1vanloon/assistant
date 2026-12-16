"""Regression tests for Parakeet token boundaries, independent of model downloads."""

import math
from types import SimpleNamespace
import unittest

from server import CLIP_SIZES, wake_words


def result(tokens, ends, scores=None):
    return SimpleNamespace(tokens=tokens, end_timestamps=ends,
                           logprobs=scores if scores is not None else [0] * len(tokens))


class WakeTests(unittest.TestCase):
    def test_command_boundary(self):
        words = wake_words(result(
            [" He", "y", " J", "ar", "v", "is", ",", " t", "urn"],
            [0.56, 0.72, 0.88, 1.04, 1.2, 1.36, 1.6, 1.68, 1.84],
        ))
        self.assertEqual([w["text"] for w in words], ["Hey", "Jarvis,", "turn"])
        self.assertEqual(words[1]["end"], 1.36)

    def test_confidence(self):
        words = wake_words(result([" He", "y", "!"], [0.2, 0.4, 0.5], [math.log(0.25), 0, -10]))
        self.assertAlmostEqual(words[0]["confidence"], 0.5)

    def test_silence(self):
        self.assertEqual(wake_words(result([], [])), [])

    def test_clip_end(self):
        self.assertEqual(wake_words(result([" computer"], [2.56]))[0]["end"], 2.4)

    def test_window_sizes(self):
        self.assertEqual(set(CLIP_SIZES.values()), {51200, 64000, 76800, 128000})
        for size in CLIP_SIZES.values():
            duration = size / 32000
            words = wake_words(result([" computer"], [duration + 0.16]), duration)
            self.assertEqual(words[0]["end"], duration)

    def test_phrase_limit(self):
        words = wake_words(result([" a"] * 6, [0.2, 0.4, 0.6, 0.8, 1, 1.2]))
        self.assertEqual(len(words), 5)
        self.assertEqual(words[-1]["end"], 1)


if __name__ == "__main__":
    unittest.main()
