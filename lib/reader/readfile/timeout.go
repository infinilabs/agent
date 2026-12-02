// Licensed to Elasticsearch B.V. under one or more contributor
// license agreements. See the NOTICE file distributed with
// this work for additional information regarding copyright
// ownership. Elasticsearch B.V. licenses this file to you under
// the Apache License, Version 2.0 (the "License"); you may
// not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.

package readfile

import (
	"errors"
	"io"
	"sync"
	"time"

	"infini.sh/agent/lib/reader"
)

var (
	errTimeout = errors.New("timeout")
)

// TimeoutReader will signal some configurable timeout error if no
// new line can be returned in time.
type TimeoutReader struct {
	reader    reader.Reader
	timeout   time.Duration
	signal    error
	interrupt func() error
	mu        sync.Mutex
	running   bool
	closed    bool
	workers   sync.WaitGroup
	closeOnce sync.Once
	closeErr  error
	ch        chan lineMessage
	done      chan struct{}
}

type lineMessage struct {
	line reader.Message
	err  error
}

// NewTimeoutReader wraps a line reader with a timeout and joined shutdown.
//
// interrupt must safely unblock input during Next without touching decoder state.
// With a nil interrupt, Close waits for the current read to return on its own.
func NewTimeoutReader(reader reader.Reader, signal error, t time.Duration, interrupt func() error) *TimeoutReader {
	if signal == nil {
		signal = errTimeout
	}

	return &TimeoutReader{
		reader:    reader,
		signal:    signal,
		timeout:   t,
		interrupt: interrupt,
		ch:        make(chan lineMessage, 1),
		done:      make(chan struct{}),
	}
}

// Next returns the next line. If no line was returned before timeout, the
// configured timeout error is returned.
// One consumer calls Next. Close can run concurrently with that consumer.
func (r *TimeoutReader) Next() (reader.Message, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return reader.Message{}, io.EOF
	}
	if !r.running {
		r.running = true
		r.workers.Add(1)
		go func() {
			defer r.workers.Done()
			for {
				// Read admission and shutdown share the same lock. Close joins
				// every admitted read before it releases the decoder.
				r.mu.Lock()
				if r.closed {
					r.mu.Unlock()
					return
				}
				r.mu.Unlock()
				message, err := r.reader.Next()
				select {
				case <-r.done:
					return
				case r.ch <- lineMessage{message, err}:
					if err != nil {
						return
					}
				}
			}
		}()
	}
	r.mu.Unlock()
	timer := time.NewTimer(r.timeout)
	defer timer.Stop()
	select {
	case msg := <-r.ch:
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.closed {
			return reader.Message{}, io.EOF
		}
		if msg.err != nil {
			r.running = false
		}
		return msg.line, msg.err
	case <-timer.C:
		return reader.Message{}, r.signal
	case <-r.done:
		return reader.Message{}, io.EOF
	}
}

// Close stops new reads, interrupts input, and joins workers before closing
// the decoder. Concurrent and repeated calls return the same result.
func (r *TimeoutReader) Close() error {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.closed = true
		close(r.done)
		r.mu.Unlock()
		var interruptErr error
		if r.interrupt != nil {
			interruptErr = r.interrupt()
		}
		r.workers.Wait()
		r.closeErr = errors.Join(interruptErr, r.reader.Close())
	})
	return r.closeErr
}
