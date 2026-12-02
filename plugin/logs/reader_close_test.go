/* Copyright © INFINI LTD. All rights reserved.
 * Web: https://infinilabs.com
 * Email: hello#infini.ltd */

package logs

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"infini.sh/framework/core/pipeline"
	"infini.sh/framework/core/shipper"
)

// hookShipper lets a test decide what one delivery does: succeed, fail,
// or cancel the pipeline while the file is still being read.
type hookShipper struct {
	onShip func() error
}

func (s *hookShipper) Ship(batch [][]byte) error { return s.onShip() }
func (s *hookShipper) Close() error              { return nil }

var (
	registerHookShipperOnce sync.Once
	currentHook             shipper.Shipper
)

// countTimeoutReaderGoroutines reports how many live goroutines are
// parked inside the multiline timeout reader's worker. Every file reader
// chain owns exactly one, and only Close() ever ends it.
func countTimeoutReaderGoroutines() int {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	return strings.Count(string(buf[:n]), "TimeoutReader).Next.func1")
}

// waitTimeoutReaderGoroutines polls until at most want worker
// goroutines remain; it reports the last count seen when the deadline
// passes (the workers never exit when the reader was leaked).
func waitTimeoutReaderGoroutines(want int, within time.Duration) int {
	deadline := time.Now().Add(within)
	for {
		got := countTimeoutReaderGoroutines()
		if got <= want || time.Now().After(deadline) {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestReadLogsReleaseReaderOnAbnormalExit verifies every read path
// releases its reader chain -- the multiline timeout worker goroutine
// and the open file behind it -- when the read loop stops before EOF,
// whether on delivery failure or on pipeline cancellation. Reaching EOF
// used to be the only exit that ended the worker, so a flaky shipper or
// a pipeline restart leaked one goroutine and one file descriptor per
// file read, forever.
func TestReadLogsReleaseReaderOnAbnormalExit(t *testing.T) {
	registerMemKV()
	registerHookShipperOnce.Do(func() {
		shipper.Register("hook_ship_test", func(cfg map[string]interface{}) (shipper.Shipper, error) {
			return currentHook, nil
		})
	})

	pattern := &Pattern{Pattern: `.*\.log$`, Type: FileTypeText}
	pattern.patternRegex = regexp.MustCompile(pattern.Pattern)

	// each case reads a different file type, so every Read*Logs variant
	// is covered; the abnormal exits leave plenty of lines unread when
	// the loop is cut short after the first delivered event
	const lines = 500
	cases := []struct {
		name          string
		read          func(p *LogsProcessor, event FSEvent, c *pipeline.Context)
		line          []byte
		ship          func(cancel context.CancelFunc) func() error
		wantCommitted int64 // offset reached when the whole file was read
	}{
		{
			name: "text/read to EOF",
			read: (*LogsProcessor).ReadPlainTextLogs,
			line: []byte("2026-01-01 plain line\n"),
			ship: func(context.CancelFunc) func() error {
				return func() error { return nil }
			},
			wantCommitted: int64(len("2026-01-01 plain line\n") * lines),
		},
		{
			name: "text/delivery failure",
			read: (*LogsProcessor).ReadPlainTextLogs,
			line: []byte("2026-01-01 plain line\n"),
			ship: func(context.CancelFunc) func() error {
				return func() error { return errors.New("gateway unreachable") }
			},
		},
		{
			name: "json/delivery failure",
			read: (*LogsProcessor).ReadJsonLogs,
			line: []byte("{\"message\":\"line\"}\n"),
			ship: func(context.CancelFunc) func() error {
				return func() error { return errors.New("gateway unreachable") }
			},
		},
		{
			name: "multiline/cancel mid-read",
			read: (*LogsProcessor).ReadMultilineLogs,
			line: []byte("2026-01-01 line\n"),
			// the delivery itself succeeds, but the pipeline is stopped
			// while the file is still open
			ship: func(cancel context.CancelFunc) func() error {
				return func() error {
					cancel()
					return nil
				}
			},
		},
	}

	base := countTimeoutReaderGoroutines()

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "app.log")
			if err := os.WriteFile(path, bytes.Repeat(tc.line, lines), 0644); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			currentHook = &hookShipper{onShip: tc.ship(cancel)}

			// batch of one: the very first event is a delivery, so the
			// loop is cut short right after it
			e, err := newEmitter(Config{QueueName: "logs", ShipDirect: true, Shipper: "hook_ship_test", ShipBatchSize: 1})
			if err != nil {
				t.Fatalf("newEmitter: %v", err)
			}
			p := &LogsProcessor{emit: e}

			tc.read(p, FSEvent{Pattern: pattern, Path: path, Info: info}, &pipeline.Context{Context: ctx})
			cancel()

			if tc.wantCommitted > 0 && p.emit.committed != tc.wantCommitted {
				t.Fatalf("committed offset = %d, want %d (whole file delivered)", p.emit.committed, tc.wantCommitted)
			}

			// the worker exits asynchronously once Close() signals it
			if got := waitTimeoutReaderGoroutines(base, 2*time.Second); got != base {
				t.Fatalf("reader leaked: %d multiline timeout worker goroutines still alive (want %d)", got-base, base)
			}
		})
	}
}

// Gzip read-ahead must exit before failed delivery or cancellation closes the decoder.
func TestReadGzipLogsReleaseActiveReader(t *testing.T) {
	registerMemKV()
	var content bytes.Buffer
	compressed := gzip.NewWriter(&content)
	if _, err := compressed.Write([]byte("one\ntwo\nthree\n")); err != nil {
		t.Fatal(err)
	}
	if err := compressed.Flush(); err != nil {
		t.Fatal(err)
	}
	// The short records reach the shipper while the worker reads the long
	// next record, which spans many decompressor input blocks.
	if _, err := compressed.Write(bytes.Repeat([]byte("abcdefg"), 500000)); err != nil {
		t.Fatal(err)
	}
	if _, err := compressed.Write([]byte("\nlast\n")); err != nil {
		t.Fatal(err)
	}
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "app.log.gz")
	if err := os.WriteFile(path, content.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"delivery failure", "cancellation"} {
		t.Run(mode, func(t *testing.T) {
			for i := 0; i < 20; i++ {
				ctx, cancel := context.WithCancel(context.Background())
				deliveries := 0
				p := &LogsProcessor{emit: &emitter{
					shipMode:  true,
					batchSize: 1,
					shipper: &hookShipper{onShip: func() error {
						deliveries++
						runtime.Gosched()
						if mode == "cancellation" {
							cancel()
							return nil
						}
						return errors.New("gateway unreachable")
					}},
				}}
				workers := countTimeoutReaderGoroutines()
				p.ReadPlainTextLogs(FSEvent{Pattern: &Pattern{Type: FileTypeText}, Path: path, Info: info}, &pipeline.Context{Context: ctx})
				cancel()
				if deliveries == 0 {
					t.Fatal("read stopped before reaching the shipper")
				}
				if got := waitTimeoutReaderGoroutines(workers, 2*time.Second); got != workers {
					t.Fatalf("read returned with a live worker: before=%d after=%d", workers, got)
				}
			}
		})
	}
}
