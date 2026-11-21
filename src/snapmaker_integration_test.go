//go:build snapmaker_integration

// Sends a real camera.start_monitor to the printer and checks monitor.jpg refreshes.
// Run: SNAPMAKER_HOST=192.168.11.254 go test -tags snapmaker_integration -run Snapmaker ./src/

package main

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSnapmakerStartMonitorLive(t *testing.T) {
	host := os.Getenv("SNAPMAKER_HOST")
	if host == "" {
		t.Skip("SNAPMAKER_HOST not set")
	}

	require.NoError(t, sendSnapmakerStartMonitor(context.Background(), host))

	time.Sleep(2 * time.Second)
	resp, err := http.Head("http://" + host + "/server/files/camera/monitor.jpg") //nolint:gosec // operator-supplied host
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	modified, err := http.ParseTime(resp.Header.Get("Last-Modified"))
	require.NoError(t, err)
	require.WithinDuration(t, time.Now(), modified, 5*time.Second, "monitor.jpg is not refreshing")
}
