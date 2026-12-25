package main

import (
	"context"
	"encoding/binary"
	"log/slog"
	"math"
	"sync/atomic"
	"time"
)

// The wire format is mono signed PCM16LE in 20 ms frames.
const (
	pcmSampleRate     = 16000
	pcmSampleBytes    = 2
	pcmBytesPerSecond = pcmSampleRate * pcmSampleBytes
	pcmBytesPerMS     = pcmBytesPerSecond / 1000
	pcmFrameBytes     = 20 * pcmBytesPerMS
)

// Voice PE sends 16 kHz mono PCM16. The device and the server both buffer
// microphone audio during startup. Live needs one continuous sample clock.
type deviceInput struct {
	tail     []byte
	gain     int
	received *atomic.Int64 // includes the wake clip, even the part kept local
	micPeak  atomic.Int32  // raw microphone after the verifier's window
	skipped  atomic.Int64
}

// Leave the mic open for interruptions while reducing feedback by 12 dB.
func attenuatePlaybackLeak(pcm []byte) {
	for len(pcm) >= 2 {
		x := int16(binary.LittleEndian.Uint16(pcm))
		binary.LittleEndian.PutUint16(pcm, uint16(x/4))
		pcm = pcm[2:]
	}
}

func pcmPeak(pcm []byte) int {
	peak := 0
	for len(pcm) >= 2 {
		x := int(int16(binary.LittleEndian.Uint16(pcm)))
		peak = max(peak, x, -x)
		pcm = pcm[2:]
	}
	return peak
}

func audiblePCM(data []byte) bool {
	for len(data) >= 2 {
		sample := int16(binary.LittleEndian.Uint16(data))
		if sample > 256 || sample < -256 {
			return true
		}
		data = data[2:]
	}
	return false
}

func dbFS(peak int) int {
	if peak == 0 {
		return -96
	}
	return int(math.Round(20 * math.Log10(float64(peak)/32768)))
}

// Use the verified speech as a level reference. Aim for about -6 dBFS
// peak. Distant speech on the Voice PE can peak below -55 dBFS.
// Only boost this far after verification, never for an empty clip.
func wakeGain(clip []byte, micGain int) int {
	peak := pcmPeak(clip)
	if peak == 0 {
		return 1
	}
	return max(1, min(48/micGain, 16384/peak))
}

// Limit gain immediately for louder sounds, then recover slowly. Never
// normalize each frame independently, which would pump up room noise.
func amplifyPCM(frame []byte, peak int, gain, target float64) float64 {
	gain = min(target, gain+max(0.04, gain*0.02), max(1, 30000/float64(max(1, peak))))
	if gain > 1 {
		for len(frame) >= 2 {
			x := int16(binary.LittleEndian.Uint16(frame))
			binary.LittleEndian.PutUint16(frame, uint16(int16(float64(x)*gain)))
			frame = frame[2:]
		}
	}
	return gain
}

func (d *deviceInput) stream(ctx context.Context, mic <-chan []byte) <-chan []byte {
	out := make(chan []byte)
	go func() {
		defer close(out)
		timer := time.NewTimer(0)
		defer timer.Stop()
		next := time.Now()
		pending := d.tail
		gain := float64(d.gain)
		quiet := 0
		for {
			if len(pending) == 0 {
				select {
				case <-ctx.Done():
					return
				case b, ok := <-mic:
					if !ok {
						return
					}
					// Only this goroutine updates the peak. The bridge can
					// read it while playback and input are in progress.
					d.micPeak.Store(max(d.micPeak.Load(), int32(pcmPeak(b))))
					pending = b
				}
			}
			n := min(len(pending), pcmFrameBytes)
			frame := pending[:n]
			pending = pending[n:]
			peak := pcmPeak(frame)
			// Retire startup delay only during sustained near-silence.
			// Keep 300 ms of the pause and some queued lead-in to the
			// next utterance. Never skip the ongoing real-time stream.
			if peak <= 3 || peak*d.gain <= 96 {
				quiet += n
				if quiet > 300*pcmBytesPerMS && len(mic) > 5 {
					d.skipped.Add(int64(n))
					continue
				}
			} else {
				quiet = 0
			}
			gain = amplifyPCM(frame, peak, gain, float64(d.gain))
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			select {
			case <-ctx.Done():
				return
			case out <- frame:
			}
			// Carry normal timer jitter forward, but never repay a network
			// stall with a burst of late frames.
			now := time.Now()
			if now.Sub(next) > 5*time.Millisecond {
				next = now
			}
			next = next.Add(time.Duration(n) * time.Second / pcmBytesPerSecond)
			timer.Reset(time.Until(next))
		}
	}()
	return out
}

type audioLevels struct {
	inputBytes, inputPeak   int
	outputBytes, outputPeak int
}

func (a *audioLevels) report(log *slog.Logger, event string, d *deviceInput) {
	log.Info(event, "device_received_ms", d.received.Load()/pcmBytesPerMS, "target_gain", d.gain,
		"mic_peak_dbfs", dbFS(int(d.micPeak.Load())), "quiet_skipped_ms", d.skipped.Load()/pcmBytesPerMS,
		"live_input_ms", a.inputBytes/pcmBytesPerMS, "live_input_peak_dbfs", dbFS(a.inputPeak),
		"playback_ms", a.outputBytes/pcmBytesPerMS, "playback_peak_dbfs", dbFS(a.outputPeak))
}
