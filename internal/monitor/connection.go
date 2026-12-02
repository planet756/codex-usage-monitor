// Package monitor owns the shared Desktop connection and accounting lifecycle.
package monitor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"time"

	"codex-usage-monitor/internal/ipc"
	"codex-usage-monitor/internal/live"
)

type Route struct {
	ID, Host        string
	Connected       bool
	ConnectionIssue ipc.ConnectionIssue
	Live            live.View
	epoch           uint64
}

const (
	initialIPCRetry     = 250 * time.Millisecond
	maxIPCRetry         = 5 * time.Second
	missingIPCRetry     = 30 * time.Second
	ipcHandshakeTimeout = 5 * time.Second
)

func Follow(ctx context.Context, views <-chan View, out chan<- Route, dial func(context.Context) (io.ReadWriteCloser, error)) {
	publish := func(r Route) {
		select {
		case out <- r:
		case <-ctx.Done():
		}
	}
	delay := initialIPCRetry
	var lastIssue ipc.ConnectionIssue
	var currentView View
	for ctx.Err() == nil {
		f, err := dial(ctx)
		issue := ipc.ConnectionFailed
		limit := maxIPCRetry
		var connectedAt time.Time
		if err == nil {
			select {
			case currentView = <-views:
			default:
			}
			_ = FollowConnection(ctx, f, views, &currentView, func(r Route) {
				if connectedAt.IsZero() {
					connectedAt = time.Now()
				}
				publish(r)
			})
			if ctx.Err() != nil {
				return
			}
			if !connectedAt.IsZero() && time.Since(connectedAt) >= maxIPCRetry {
				delay = initialIPCRetry
			}
		} else if errors.Is(err, fs.ErrNotExist) {
			issue = ipc.EndpointUnavailable
			limit = missingIPCRetry
		}
		if issue != lastIssue {
			delay = initialIPCRetry
		}
		if issue != lastIssue || !connectedAt.IsZero() {
			publish(Route{ConnectionIssue: issue})
		}
		lastIssue = issue
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, limit)
	}
}

// FollowConnection owns the transport through initialization, following and shutdown.
func FollowConnection(parent context.Context, f io.ReadWriteCloser, views <-chan View, current *View, publish func(Route)) (err error) {
	ctx, cancel := context.WithCancel(parent)
	closed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { defer close(closed); f.Close() })
	readerDone := make(chan struct{})
	defer func() {
		stopped := stop()
		cancel()
		f.Close()
		<-readerDone
		if !stopped {
			<-closed
		}
		if ctxErr := parent.Err(); ctxErr != nil {
			err = ctxErr
		}
	}()

	// One deadline covers the initial write, peer reply and acknowledgement.
	expired := make(chan struct{})
	timer := time.AfterFunc(ipcHandshakeTimeout, func() { f.Close(); close(expired) })
	defer func() {
		if timer != nil && !timer.Stop() {
			<-expired
			err = context.DeadlineExceeded
		}
	}()
	type incoming struct {
		frame *ipc.Frame
		err   error
	}
	frames := make(chan incoming, 1)
	go func() {
		defer close(readerDone)
		var reader ipc.FrameReader
		for {
			b, err := reader.Read(f)
			select {
			case frames <- incoming{b, err}:
			case <-ctx.Done():
				return
			}
			if err != nil && !errors.Is(err, ipc.ErrFrameSkipped) {
				return
			}
		}
	}()
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	initialize := map[string]any{"type": "request", "requestId": hex.EncodeToString(nonce[:]), "sourceClientId": "initializing-client", "version": 0, "method": "initialize", "params": map[string]string{"clientType": "codex-usage-monitor"}}
	if err := ipc.WriteFrame(f, initialize); err != nil {
		return err
	}
	var session ipc.Session
	session.SetView(current.ID, current.Host)
	var stream live.Stream
	recovery := live.NewRecovery()
	defer recovery.Close()
	update := func(out []any, changed bool) error {
		for _, message := range out {
			if err := ipc.WriteFrame(f, message); err != nil {
				return err
			}
		}
		if changed {
			stream.Reset(session.Active.ID, session.Active.Host, session.Self)
			recovery.Update(false)
			recovery.Update(stream.NeedsResync())
		}
		return nil
	}
	emit := func() {
		if session.Self != "" {
			publish(Route{ID: session.Active.ID, Host: session.Active.Host, Connected: true, Live: stream.View(), epoch: current.epoch})
		}
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-recovery.C():
			if stream.NeedsResync() {
				message := stream.Discover()
				if message == nil && stream.Owner() != "" {
					message = session.ResyncTo(stream.Owner())
				}
				if message != nil {
					if err := ipc.WriteFrame(f, message); err != nil {
						return err
					}
					recovery.Attempted()
				} else {
					recovery.Update(false)
				}
			}
			recovery.Update(stream.NeedsResync())
		case view := <-views:
			changedView := view.epoch != current.epoch
			*current = view
			out, changed := session.SetView(view.ID, view.Host)
			if err := update(out, changed || changedView); err != nil {
				return err
			}
			emit()
		case frame := <-frames:
			if errors.Is(frame.err, ipc.ErrFrameSkipped) {
				if errors.Is(frame.err, ipc.ErrFrameOversized) {
					stream.SkipOversized()
				} else {
					stream.Skip()
				}
				recovery.Update(stream.NeedsResync())
				emit()
				continue
			}
			if frame.err != nil {
				return frame.err
			}
			wasInitialized := session.Self != ""
			out, selectionChanged := session.Handle(frame.frame)
			if err := update(out, selectionChanged); err != nil {
				return err
			}
			becameInitialized := !wasInitialized && session.Self != ""
			if becameInitialized {
				if !timer.Stop() {
					return context.DeadlineExceeded
				}
				timer = nil
			}
			changed, snapshot := stream.Apply(frame.frame)
			if snapshot {
				if err := ipc.WriteFrame(f, session.ResyncTo(stream.Owner())); err != nil {
					return err
				}
			}
			recovery.Update(stream.NeedsResync())
			if changed || selectionChanged || becameInitialized {
				emit()
			}
		}
	}
}
