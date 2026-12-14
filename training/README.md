# Train a personal wake word for Voice PE

This standalone tool trains [microWakeWord MixedNet](https://github.com/OHF-Voice/micro-wake-word/tree/4665173cd35f1cff9a61e06fc427f124766c488e) on your computer from recordings you provide. It exports a quantized streaming TFLite model and an [ESPHome v2 manifest](https://esphome.io/components/micro_wake_word/). Choose `local` for on-device detection or `verified` to check the device's hits on Hearth too. The `speech` mode uses the server's phrase list and does not require training.

## Prepare the trainer

Use Git and [uv](https://docs.astral.sh/uv/getting-started/installation/). Run these PowerShell commands from the repository root. The first setup downloads several hundred MB, including TensorFlow. Training runs on the CPU. The trainer loads the upstream source directly from the pinned checkout.

```powershell
if (!(Test-Path training/.venv)) { uv venv --python 3.13 training/.venv }
$python = "training/.venv/Scripts/python.exe"
uv pip install --python $python -r training/requirements.txt
if (!(Test-Path training/.upstream)) { git clone https://github.com/OHF-Voice/micro-wake-word training/.upstream }
git -C training/.upstream checkout --detach 4665173cd35f1cff9a61e06fc427f124766c488e
```

On Linux, use `training/.venv/bin/python` and install PortAudio for microphone capture. No server setup or cloud speech service is required. Audio and models stay local. Keep them private and only record people with their consent.

## Collect two kinds of clips

Pick a short, distinctive English phrase such as “Hey Willow”. Start with 50 or more different takes and at least as many clips without the phrase. More varied recordings generally help. The recorder waits for Enter before each take and writes a new WAV from the computer's default microphone.

```powershell
& $python training/record.py positive 50
& $python training/record.py negative 50
```

- **Positive** clips last two seconds. Say only the phrase once, within 1.75 seconds. Record in a quiet space, varying distance, speaker, volume and pace. Listen for clipped speech or loud clicks and discard bad takes.
- **Negative** clips last ten seconds. Include similar sounding phrases, normal conversation, music and representative room noise. Start some clips with a similar phrase spoken at the same volume as your wake phrase. Leave the actual phrase out.

You can also put 16 kHz mono PCM16 WAVs in `training/clips/positive/` and `training/clips/negative/`. The minimum is ten distinct files per class. To train another word, pass the same new `--clips training/clips/another` directory to both recorder commands and the trainer so phrases stay separate.

## Train and evaluate

```powershell
& $python training/train.py "Hey Willow" --epochs 30 --cutoff 0.85
```

The trainer reserves 20% of each class before augmenting the training recordings with speed, gain, timing and background changes. It checks the exported streaming model on the reserved clips and reports phrase hits and false triggers per clip. These are preliminary estimates. A few quiet minutes cannot establish a low false-trigger rate. Try a new set of recordings in another room and listen for false starts over several hours on the device.

If the model misses your voice, collect more examples of those pronunciations. If a similar phrase triggers it, include that phrase as a negative. Use a fresh `--output training/models/run2` for another run. Existing model directories are protected against overwrites.

## Install the model

Copy the two matching files together. The following example assumes the default output directory and a new model name.

```powershell
New-Item -ItemType Directory -Force firmware/models
Copy-Item training/models/hey_willow/hey_willow.* firmware/models/
```

Set these values in the existing `substitutions` section of [hearth-voice-pe.yaml](../firmware/hearth-voice-pe.yaml).

```yaml
wake_mode: local
wake_word_model: models/hey_willow.json
```

For `verified`, also set “Hey Willow” in **Settings → Wake phrases** and enable the wake service. [Validate, compile and upload the firmware](../firmware/README.md#build-and-install). Check the device logs for model-load or memory errors. Test a phrase followed immediately by a command and then a command alone. Adjust `micro.probability_cutoff` in the firmware copy of the JSON in small increments and rebuild. Lower values usually reduce misses and increase false triggers.

## Test the trainer

```powershell
& $python training/test_train.py
$env:TRAIN_SMOKE = "1"
& $python training/test_train.py
```

The optional smoke test trains for one epoch on generated noise, exports the model, checks tensor shapes and types, and runs streaming inference. It does not access the microphone or measure speech recognition quality.
