package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"time"

	"github.com/gorilla/websocket"
)

// Statestream topics for the Snapmaker U1. The integration's camera entity points at the
// stock firmware's dead /webcam/ paths, but its snapshot_url attribute still carries the
// printer's address, so powerctl reads the host from it rather than hardcoding one.
const (
	TopicSnapmakerPrintState  = "homeassistant/sensor/snapmaker_u1_print_state/state"
	TopicSnapmakerSnapshotURL = "homeassistant/camera/snapmaker_u1_webcam/snapshot_url"
)

const (
	snapmakerPrinting = "printing"

	// Stock firmware stops capturing 6 minutes after the last start_monitor; a minute
	// keeps it comfortably awake without the 10s hammering the Snapmaker app does.
	snapmakerKeepaliveInterval = time.Minute
	snapmakerRequestTimeout    = 5 * time.Second
)

// SnapmakerCameraTopics returns the statestream topics the Snapmaker camera worker needs.
func SnapmakerCameraTopics() []string {
	return []string{
		TopicSnapmakerPrintState,
		TopicSnapmakerSnapshotURL,
	}
}

// SnapmakerCameraInput holds the inputs for one keepalive evaluation.
type SnapmakerCameraInput struct {
	Printing bool
	Host     string // host[:port] of the printer's Moonraker; empty when unknown
}

// ExtractSnapmakerCameraInput reads keepalive inputs from DisplayData.
func ExtractSnapmakerCameraInput(data DisplayData) SnapmakerCameraInput {
	in := SnapmakerCameraInput{
		Printing: data.GetString(TopicSnapmakerPrintState) == snapmakerPrinting,
	}
	if u, err := url.Parse(data.GetString(TopicSnapmakerSnapshotURL)); err == nil {
		in.Host = u.Host
	}
	return in
}

// SnapmakerCameraState holds keepalive state between evaluations.
type SnapmakerCameraState struct {
	lastSent time.Time // zero while not printing, so a new print wakes the camera at once
}

// EvaluateSnapmakerKeepalive reports whether to send camera.start_monitor now.
func EvaluateSnapmakerKeepalive(
	state *SnapmakerCameraState,
	in SnapmakerCameraInput,
	now time.Time,
) bool {
	if !in.Printing || in.Host == "" {
		state.lastSent = time.Time{}
		return false
	}
	if now.Sub(state.lastSent) < snapmakerKeepaliveInterval {
		return false
	}
	state.lastSent = now
	return true
}

// sendSnapmakerStartMonitor asks the printer to keep capturing to
// /server/files/camera/monitor.jpg. Moonraker only accepts this method over its
// websocket, not its HTTP JSON-RPC endpoint.
func sendSnapmakerStartMonitor(ctx context.Context, host string) error {
	ctx, cancel := context.WithTimeout(ctx, snapmakerRequestTimeout)
	defer cancel()

	conn, resp, err := websocket.DefaultDialer.DialContext(ctx, "ws://"+host+"/websocket", nil)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	deadline, _ := ctx.Deadline()
	_ = conn.SetReadDeadline(deadline)
	_ = conn.SetWriteDeadline(deadline)

	err = conn.WriteJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "camera.start_monitor",
		"params":  map[string]any{"domain": "lan", "interval": 0},
	})
	if err != nil {
		return err
	}

	// Moonraker may push notifications before the reply; skip until our id comes back.
	for {
		var reply struct {
			ID    int             `json:"id"`
			Error json.RawMessage `json:"error"`
		}
		if err := conn.ReadJSON(&reply); err != nil {
			return err
		}
		if reply.ID != 1 {
			continue
		}
		if len(reply.Error) > 0 {
			return fmt.Errorf("start_monitor rejected: %s", reply.Error)
		}
		return nil
	}
}

// snapmakerCameraWorker keeps the Snapmaker U1's camera capturing while a print runs.
// Stock firmware only captures after a camera.start_monitor call and stops 6 minutes
// after the last one, so it is renewed every minute until the print state leaves
// printing.
func snapmakerCameraWorker(ctx context.Context, dataChan <-chan DisplayData) {
	log.Println("Snapmaker camera worker started")

	state := &SnapmakerCameraState{}
	wasActive := false

	for {
		select {
		case data := <-dataChan:
			in := ExtractSnapmakerCameraInput(data)
			active := in.Printing && in.Host != ""
			if active != wasActive {
				log.Printf("Snapmaker camera: keepalive %s (host %q)\n", map[bool]string{true: "started", false: "stopped"}[active], in.Host)
				wasActive = active
			}

			if EvaluateSnapmakerKeepalive(state, in, time.Now()) {
				if err := sendSnapmakerStartMonitor(ctx, in.Host); err != nil {
					log.Printf("Snapmaker camera: start_monitor to %s failed: %v\n", in.Host, err)
				}
			}

		case <-ctx.Done():
			log.Println("Snapmaker camera worker stopped")
			return
		}
	}
}
