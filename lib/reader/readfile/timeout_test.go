/* Copyright © INFINI LTD. All rights reserved.
 * Web: https://infinilabs.com
 * Email: hello#infini.ltd */

package readfile

import (
	"errors"
	"io"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"infini.sh/agent/lib/reader"
)

// controlledReader exposes read and close boundaries to shutdown tests.
type controlledReader struct {
	next  func() (reader.Message, error)
	close func() error
}

func (r *controlledReader) Next() (reader.Message, error) { return r.next() }
func (r *controlledReader) Close() error                  { return r.close() }

// Closing rejects new reads and waits for an admitted read before closing its decoder.
func TestTimeoutReaderCloseWaitsForWorker(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	interrupted := make(chan struct{})
	var releaseOnce sync.Once
	var active atomic.Bool
	var reads, closes atomic.Int32
	input := &controlledReader{
		next: func() (reader.Message, error) {
			reads.Add(1)
			active.Store(true)
			close(entered)
			<-release
			active.Store(false)
			return reader.Message{Content: []byte("pending")}, nil
		},
		close: func() error {
			closes.Add(1)
			if active.Load() {
				return errors.New("decoder closed during a read")
			}
			return nil
		},
	}
	r := NewTimeoutReader(input, nil, time.Minute, func() error {
		close(interrupted)
		return nil
	})
	nextDone := make(chan error, 1)
	go func() { _, err := r.Next(); nextDone <- err }()
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not enter the read")
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- r.Close() }()
	select {
	case <-interrupted:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown did not interrupt input")
	}
	if _, err := r.Next(); err != io.EOF {
		t.Fatalf("new read during shutdown: %v", err)
	}
	if closes.Load() != 0 {
		t.Fatal("decoder closed before the active read exited")
	}
	select {
	case err := <-closeDone:
		t.Fatalf("Close returned before the active read exited: %v", err)
	default:
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not join the worker")
	}
	select {
	case err := <-nextDone:
		if err != io.EOF {
			t.Fatalf("pending read returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("pending Next did not finish")
	}
	if reads.Load() != 1 || closes.Load() != 1 {
		t.Fatalf("reads=%d closes=%d", reads.Load(), closes.Load())
	}
}

// Concurrent closing before first use releases resources once and preserves both errors.
func TestTimeoutReaderCloseBeforeRead(t *testing.T) {
	interruptErr := errors.New("input interruption failed")
	decoderErr := errors.New("decoder close failed")
	var reads, interrupts, closes atomic.Int32
	r := NewTimeoutReader(&controlledReader{
		next: func() (reader.Message, error) {
			reads.Add(1)
			return reader.Message{}, io.EOF
		},
		close: func() error { closes.Add(1); return decoderErr },
	}, nil, time.Minute, func() error { interrupts.Add(1); return interruptErr })
	var callers sync.WaitGroup
	for i := 0; i < 8; i++ {
		callers.Add(1)
		go func() {
			defer callers.Done()
			if err := r.Close(); !errors.Is(err, interruptErr) || !errors.Is(err, decoderErr) {
				t.Errorf("close lost an error: %v", err)
			}
		}()
	}
	callers.Wait()
	if _, err := r.Next(); err != io.EOF {
		t.Fatalf("read after Close: %v", err)
	}
	if reads.Load() != 0 || interrupts.Load() != 1 || closes.Load() != 1 {
		t.Fatalf("reads=%d interrupts=%d closes=%d", reads.Load(), interrupts.Load(), closes.Load())
	}
}

// Starting the first read concurrently with Close cannot outlive decoder cleanup.
func TestTimeoutReaderCloseRacesWithFirstRead(t *testing.T) {
	for i := 0; i < 100; i++ {
		var active atomic.Bool
		r := NewTimeoutReader(&controlledReader{
			next: func() (reader.Message, error) {
				active.Store(true)
				runtime.Gosched()
				active.Store(false)
				return reader.Message{}, io.EOF
			},
			close: func() error {
				if active.Load() {
					return errors.New("decoder closed during first read")
				}
				return nil
			},
		}, nil, time.Minute, nil)
		var next sync.WaitGroup
		next.Add(1)
		go func() { defer next.Done(); _, _ = r.Next() }()
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		next.Wait()
	}
}

// A terminal read error still permits a later read to retry the input.
func TestTimeoutReaderRetryAfterError(t *testing.T) {
	for _, readErr := range []error{io.EOF, errors.New("temporary read failure")} {
		t.Run(readErr.Error(), func(t *testing.T) {
			var calls atomic.Int32
			r := NewTimeoutReader(&controlledReader{
				next: func() (reader.Message, error) {
					if calls.Add(1) == 2 {
						return reader.Message{Content: []byte("new line")}, nil
					}
					return reader.Message{}, readErr
				},
				close: func() error { return nil },
			}, nil, time.Minute, nil)
			t.Cleanup(func() {
				if err := r.Close(); err != nil {
					t.Error(err)
				}
			})
			if _, err := r.Next(); err != readErr {
				t.Fatalf("first read: %v", err)
			}
			if msg, err := r.Next(); err != nil || string(msg.Content) != "new line" {
				t.Fatalf("retry: %q %v", msg.Content, err)
			}
		})
	}
}

// A full result channel cannot prevent Close from joining the producer.
func TestTimeoutReaderCloseWithFullChannel(t *testing.T) {
	full := make(chan struct{})
	var reads atomic.Int32
	r := NewTimeoutReader(&controlledReader{
		next: func() (reader.Message, error) {
			if reads.Add(1) == 3 {
				close(full)
			}
			return reader.Message{Content: []byte("line")}, nil
		},
		close: func() error { return nil },
	}, nil, time.Minute, nil)
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := r.Next(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-full:
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not fill the channel")
	}
	done := make(chan error, 1)
	go func() { done <- r.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker remained blocked on the result channel")
	}
	if reads.Load() != 3 {
		t.Fatalf("unexpected new read during shutdown: %d", reads.Load())
	}
}

// A timed-out read remains active until input interruption lets shutdown join it.
func TestTimeoutReaderCloseInterruptsTimedOutRead(t *testing.T) {
	stop := make(chan struct{})
	var active atomic.Bool
	r := NewTimeoutReader(&controlledReader{
		next: func() (reader.Message, error) {
			active.Store(true)
			<-stop
			active.Store(false)
			return reader.Message{}, io.EOF
		},
		close: func() error {
			if active.Load() {
				return errors.New("decoder closed before interrupted read exited")
			}
			return nil
		},
	}, nil, time.Millisecond, func() error { close(stop); return nil })
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	if _, err := r.Next(); err != errTimeout {
		t.Fatalf("timeout: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
}
