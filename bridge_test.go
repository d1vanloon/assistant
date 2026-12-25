package main

import (
	"context"
	"strconv"
	"testing"
	"time"
)

func TestVoiceCloseReason(t *testing.T) {
	start := time.Now()
	const idle = 10 * time.Second
	s := voiceSession{last: start}
	if s.closeReason(start.Add(idle), idle) != "" || s.closeReason(start.Add(idle+1), idle) != "idle_timeout" {
		t.Fatal("idle timeout must wait until the interval has elapsed")
	}
	s.ending.deadline = start.Add(replyStartGrace)
	if s.closeReason(s.ending.deadline.Add(-1), idle) != "" || s.closeReason(s.ending.deadline, idle) != "final_reply_finished" {
		t.Fatal("final reply deadline should take effect exactly at the quiet boundary")
	}
	s.pending = 1
	if reason := s.closeReason(start.Add(2*idle), idle); reason != "" {
		t.Fatalf("closing with work outstanding: %s", reason)
	}
}

func TestVoiceToolQueue(t *testing.T) {
	jobs := make(chan functionCall, 9)
	s := voiceSession{port: quietPort{}, jobs: jobs, seen: map[string]bool{}, ending: voiceEnding{deadline: time.Now()}}
	submit := func(id string) error {
		var event liveEvent
		event.Event.Type = "response.output_item.done"
		event.Event.Item = functionCall{Type: "function_call", ID: id, Name: "lights"}
		return s.response(context.Background(), event)
	}
	for i := 0; i < 8; i++ {
		if err := submit(strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := submit("0"); err != nil {
		t.Fatal("duplicate should be ignored even at capacity", err)
	}
	if submit("extra") == nil || len(jobs) != 8 || s.pending != 8 || !s.ending.deadline.IsZero() {
		t.Fatal("only eight distinct actions should be queued and a scheduled close must be canceled")
	}
	for i := 0; i < 8; i++ {
		if got := (<-jobs).ID; got != strconv.Itoa(i) {
			t.Fatalf("job %d has ID %s", i, got)
		}
	}
}
