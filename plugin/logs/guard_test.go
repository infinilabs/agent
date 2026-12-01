/* Copyright © INFINI Ltd. All rights reserved.
 * Web: https://infinilabs.com
 * Email: hello#infini.ltd */

package logs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"testing"
	"time"

	"infini.sh/framework/core/kv"
)

// memKV backs the file-state lookups without a framework environment.
type memKV struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (k *memKV) Open() error  { return nil }
func (k *memKV) Close() error { return nil }

func (k *memKV) GetValue(bucket string, key []byte) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if v, ok := k.m[string(key)]; ok {
		return v, nil
	}
	return nil, errors.New("key not found")
}

func (k *memKV) GetCompressedValue(bucket string, key []byte) ([]byte, error) {
	return k.GetValue(bucket, key)
}

func (k *memKV) AddValueCompress(bucket string, key []byte, value []byte) error {
	return k.AddValue(bucket, key, value)
}

func (k *memKV) AddValue(bucket string, key []byte, value []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.m[string(key)] = value
	return nil
}

func (k *memKV) ExistsKey(bucket string, key []byte) (bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	_, ok := k.m[string(key)]
	return ok, nil
}

func (k *memKV) DeleteKey(bucket string, key []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.m, string(key))
	return nil
}

var registerMemKVOnce sync.Once

func registerMemKV() {
	registerMemKVOnce.Do(func() {
		kv.Register("test-mem-kv", &memKV{m: map[string][]byte{}})
	})
}

// TestFileDetectorDetectStopsOnCanceledScan verifies a canceled scan
// does not park the detector goroutine on the unbuffered event channel:
// the Process loop stops draining as soon as the pipeline is canceled,
// so the terminal done event has to honor ctx as well.
func TestFileDetectorDetectStopsOnCanceledScan(t *testing.T) {
	registerMemKV()

	// several files, so the detector is still handing over events when
	// the scan is canceled below
	root := t.TempDir()
	for i := 0; i < 3; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("app-%d.log", i)), []byte("hello\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	pattern := &Pattern{Pattern: `.*\.log$`}
	pattern.patternRegex = regexp.MustCompile(pattern.Pattern)

	detector := NewFileDetector(root, []*Pattern{pattern})
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan struct{})
	go func() {
		detector.Detect(ctx)
		close(finished)
	}()

	// take the first event, then walk away like the Process loop does
	// once the pipeline is canceled
	if ev := detector.Event(); ev.Op != OpCreate {
		t.Fatalf("first event op = %v, want OpCreate", ev.Op)
	}
	cancel()

	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("detector goroutine still parked on the event channel after the scan was canceled")
	}
}

// TestFileDetectorEventCtxReturnsDoneWhenCanceled verifies the
// ctx-aware receive ends the drain loop instead of waiting for a done
// event the detector may have dropped because its ctx was done too.
func TestFileDetectorEventCtxReturnsDoneWhenCanceled(t *testing.T) {
	detector := NewFileDetector(t.TempDir(), nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if ev := detector.EventCtx(ctx); ev.Op != OpDone {
		t.Fatalf("event op after cancel = %v, want OpDone", ev.Op)
	}
}

// TestFileDetectorDetectMissingRootFinishes verifies a logs_path that
// cannot be stat'ed (typo, volume not mounted yet) still terminates the
// scan: Walk reports such a root with a nil info, which must neither
// panic nor swallow the terminal done event.
func TestFileDetectorDetectMissingRootFinishes(t *testing.T) {
	pattern := &Pattern{Pattern: `.*\.log$`}
	pattern.patternRegex = regexp.MustCompile(pattern.Pattern)
	detector := NewFileDetector(filepath.Join(t.TempDir(), "missing"), []*Pattern{pattern})

	finished := make(chan struct{})
	go func() {
		detector.Detect(context.Background())
		close(finished)
	}()

	if ev := detector.Event(); ev.Op != OpDone {
		t.Fatalf("event op = %v, want OpDone for a missing root", ev.Op)
	}
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("scan of a missing logs_path did not finish")
	}
}
