package monitor

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"codex-usage-monitor/internal/ipc"
)

func TestConnectionCancellationClosesAndJoinsIdleReader(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		var current View
		done <- FollowConnection(ctx, client, make(chan View), &current, func(Route) {})
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("idle connection did not release its reader")
	}
	if _, err := client.Write([]byte{0}); err == nil {
		t.Fatal("connection still open")
	}
}

func TestConnectionCancelsBlockedWrite(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		var current View
		done <- FollowConnection(ctx, client, make(chan View), &current, func(Route) {})
	}()
	var reader ipc.FrameReader
	if f, err := reader.Read(server); err != nil || f.Method != "initialize" {
		t.Fatalf("initialize request: %+v, %v", f, err)
	}
	if err := ipc.WriteFrame(server, map[string]any{"type": "response", "method": "initialize", "resultType": "success", "result": map[string]string{"clientId": "monitor"}}); err != nil {
		t.Fatal(err)
	}
	// The peer never reads the initialization broadcast.
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("blocked write survived cancellation")
	}
}

func TestFollowConnectionHandshakeTimeout(t *testing.T) {
	for _, stage := range []string{"initial write", "peer response", "acknowledgement"} {
		t.Run(stage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, peer := net.Pipe()
				defer peer.Close()
				done := make(chan error, 1)
				routes := make(chan Route, 4)
				go func() {
					var current View
					done <- FollowConnection(t.Context(), client, nil, &current, func(route Route) { routes <- route })
				}()
				if stage != "initial write" {
					var reader ipc.FrameReader
					initialize, err := reader.Read(peer)
					if err != nil || initialize.Method != "initialize" {
						t.Fatalf("initialize request: %+v, %v", initialize, err)
					}
					if stage == "acknowledgement" {
						if err := ipc.WriteFrame(peer, map[string]any{"type": "response", "method": "initialize", "requestId": initialize.RequestID, "resultType": "success", "result": map[string]string{"clientId": "monitor"}}); err != nil {
							t.Fatal(err)
						}
					}
				}
				select {
				case err := <-done:
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("handshake result = %v", err)
					}
				case <-time.After(ipcHandshakeTimeout + time.Second):
					t.Fatal("handshake outlived its deadline")
				}
				if len(routes) != 0 {
					t.Fatal("connection reported before initialization completed")
				}
			})
		})
	}
}

func TestFollowBacksOffAndReportsDistinctConnectionFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		routes := make(chan Route, 16)
		var attempts []time.Time
		Follow(ctx, nil, routes, func(context.Context) (io.ReadWriteCloser, error) {
			attempts = append(attempts, time.Now())
			switch len(attempts) {
			case 11:
				return nil, fs.ErrPermission
			case 12:
				cancel()
				return nil, fs.ErrPermission
			default:
				return nil, fs.ErrNotExist
			}
		})
		if len(attempts) != 12 || attempts[10].Sub(attempts[9]) != missingIPCRetry ||
			attempts[11].Sub(attempts[10]) != initialIPCRetry {
			t.Fatalf("unexpected retry schedule: %v", attempts)
		}
		if len(routes) != 2 {
			t.Fatalf("got %d status updates for two distinct failures", len(routes))
		}
		for _, want := range []ipc.ConnectionIssue{ipc.EndpointUnavailable, ipc.ConnectionFailed} {
			if route := <-routes; route.Connected || route.ConnectionIssue != want {
				t.Fatalf("connection status = %+v, want %s", route, want)
			}
		}
	})
}
