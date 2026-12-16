package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"
	"time"
)

func TestDeviceGain(t *testing.T) {
	for _, tc := range []struct {
		sample int16
		gain   int
	}{
		{0, 8}, {-500, 8}, {4096, 4}, {-8192, 2}, {20000, 1}, {-32768, 1},
	} {
		frame := binary.LittleEndian.AppendUint16(nil, uint16(tc.sample))
		gain := wakeGain(frame)
		if gain != tc.gain {
			t.Errorf("sample %d got gain %d, want %d", tc.sample, gain, tc.gain)
		}
		amplifyPCM(frame, pcmPeak(frame), float64(gain), float64(gain))
		if got := int16(binary.LittleEndian.Uint16(frame)); int(got) != int(tc.sample)*tc.gain {
			t.Errorf("sample %d became %d", tc.sample, got)
		}
	}
	loud := []byte{0x20, 0x4e, 0xe0, 0xb1} // +20000 and -20000
	g := amplifyPCM(loud, pcmPeak(loud), 8, 8)
	if g != 1.5 || pcmPeak(loud) != 30000 || int16(binary.LittleEndian.Uint16(loud[2:])) != -30000 {
		t.Fatal("louder speech clipped or wrapped")
	}
	if next := amplifyPCM([]byte{0, 0}, 0, g, 8); next <= g || next >= 2 {
		t.Fatal("gain should recover gradually")
	}
}

func TestDeviceCatchUp(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// The device releases a queued command after a long, silent wake tail.
	// Keep part of the pause, all of the command, and real-time silence.
	d := deviceInput{tail: make([]byte, 38*wakeFrameBytes), gain: 4}
	mic := make(chan []byte, 10)
	for i := 0; i < cap(mic); i++ {
		mic <- bytes.Repeat([]byte{byte(100 + i), 0}, wakeFrameBytes/2)
	}
	stream := d.stream(ctx, mic)
	for i := 0; i < 15; i++ {
		if b := <-stream; len(b) != wakeFrameBytes || pcmPeak(b) != 0 {
			t.Fatal("lost initial pause")
		}
	}
	for i := 0; i < cap(mic); i++ {
		if b := <-stream; len(b) != wakeFrameBytes || pcmPeak(b) != 4*(100+i) {
			t.Fatalf("missing command frame %d", i)
		}
	}
	if d.skipped.Load() != 23*wakeFrameBytes || d.micPeak.Load() != 109 {
		t.Fatal("incorrect audio measurements")
	}
	for i := 0; i < 18; i++ {
		mic <- make([]byte, wakeFrameBytes)
		if b := <-stream; len(b) != wakeFrameBytes || pcmPeak(b) != 0 {
			t.Fatal("lost real-time silence")
		}
	}
	cancel()
	select {
	case _, ok := <-stream:
		if ok {
			t.Fatal("unexpected audio after cancellation")
		}
	case <-time.After(time.Second):
		t.Fatal("input worker survived cancellation")
	}
}
