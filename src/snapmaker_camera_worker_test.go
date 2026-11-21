package main

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestEvaluateSnapmakerKeepalive(t *testing.T) {
	t0 := time.Date(2026, 11, 21, 12, 0, 0, 0, time.UTC)
	printing := SnapmakerCameraInput{Printing: true, Host: "192.168.11.254"}
	idle := SnapmakerCameraInput{Printing: false, Host: "192.168.11.254"}

	t.Run("sends immediately when printing starts, then every minute", func(t *testing.T) {
		state := &SnapmakerCameraState{}
		assert.True(t, EvaluateSnapmakerKeepalive(state, printing, t0))
		assert.False(t, EvaluateSnapmakerKeepalive(state, printing, t0.Add(59*time.Second)))
		assert.True(t, EvaluateSnapmakerKeepalive(state, printing, t0.Add(time.Minute)))
	})

	t.Run("never sends while not printing", func(t *testing.T) {
		state := &SnapmakerCameraState{}
		assert.False(t, EvaluateSnapmakerKeepalive(state, idle, t0))
		assert.False(t, EvaluateSnapmakerKeepalive(state, idle, t0.Add(time.Hour)))
	})

	t.Run("a new print wakes the camera at once", func(t *testing.T) {
		state := &SnapmakerCameraState{}
		assert.True(t, EvaluateSnapmakerKeepalive(state, printing, t0))
		assert.False(t, EvaluateSnapmakerKeepalive(state, idle, t0.Add(10*time.Second)))
		assert.True(t, EvaluateSnapmakerKeepalive(state, printing, t0.Add(20*time.Second)))
	})

	t.Run("no host means nothing to send", func(t *testing.T) {
		state := &SnapmakerCameraState{}
		assert.False(t, EvaluateSnapmakerKeepalive(state, SnapmakerCameraInput{Printing: true}, t0))
	})
}

func TestExtractSnapmakerCameraInput(t *testing.T) {
	data := DisplayData{TopicData: map[string]any{
		TopicSnapmakerPrintState:  &StringTopicData{Current: "printing"},
		TopicSnapmakerSnapshotURL: &StringTopicData{Current: `"http://192.168.11.254/webcam/snapshot.jpg"`},
	}}
	assert.Equal(t, SnapmakerCameraInput{Printing: true, Host: "192.168.11.254"}, ExtractSnapmakerCameraInput(data))

	// The pre-seeded sentinels: not printing, no host.
	data = DisplayData{TopicData: map[string]any{
		TopicSnapmakerPrintState:  &StringTopicData{Current: "unknown"},
		TopicSnapmakerSnapshotURL: &StringTopicData{Current: ""},
	}}
	assert.Equal(t, SnapmakerCameraInput{}, ExtractSnapmakerCameraInput(data))
}
