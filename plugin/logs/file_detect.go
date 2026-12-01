/* Copyright © INFINI LTD. All rights reserved.
 * Web: https://infinilabs.com
 * Email: hello#infini.ltd */

package logs

import (
	"context"
	"os"
	"path/filepath"

	"infini.sh/agent/lib/util"
	log "infini.sh/framework/core/log"
)

type Operation uint8

const (
	OpDone Operation = iota
	OpCreate
	OpWrite
	OpTruncate
)

type FSEvent struct {
	Pattern *Pattern // matched pattern
	Path    string
	Offset  int64
	Op      Operation
	Info    os.FileInfo
	State   FileState
}

type FileDetector struct {
	root     string
	patterns []*Pattern
	prev     map[string]os.FileInfo
	events   chan FSEvent

	// known tracks the files seen in the last walk; files that vanish
	// become stale candidates so a re-created path carrying the same
	// file identity (rename/move) can inherit their offset instead of
	// being re-read from the beginning.
	known map[string]bool
	stale map[string]FileState
}

func NewFileDetector(rootPath string, patterns []*Pattern) *FileDetector {
	return &FileDetector{
		root:     rootPath,
		patterns: patterns,
		events:   make(chan FSEvent),
		known:    map[string]bool{},
		stale:    map[string]FileState{},
	}
}

func (w *FileDetector) Detect(ctx context.Context) {
	defer func() {
		// the consumer stops draining as soon as the pipeline is
		// canceled; unguarded, this send would park the goroutine on the
		// unbuffered channel forever. Dropping the done event is safe:
		// the consumer leaves on ctx as well (see EventCtx)
		select {
		case <-ctx.Done():
		case w.events <- doneEvent():
		}
	}()

	if len(w.patterns) == 0 {
		return
	}
	walked := map[string]bool{}
	err := filepath.Walk(w.root, func(path string, info os.FileInfo, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			// Walk reports a root it cannot stat (typo in logs_path,
			// volume not mounted yet, permissions) as a nil-info
			// callback: stop and let Walk surface the real error instead
			// of a bare "missing file info"; an entry deeper in the tree
			// that vanished or cannot be read is skipped
			if path == w.root {
				return err
			}
			return nil
		}
		if info == nil {
			log.Warnf("missing file info for path [%s]", path)
			return nil
		}
		if info.IsDir() {
			return nil
		}
		for _, pattern := range w.patterns {
			if !pattern.patternRegex.MatchString(info.Name()) {
				continue
			}
			w.judgeEvent(ctx, path, info, pattern)
			walked[path] = true
			w.known[path] = true
			break
		}
		return nil
	})
	if err != nil && ctx.Err() == nil {
		// a canceled scan aborts the walk on purpose, not a failure
		log.Errorf("failed to walk logs under [%s], err: %v", w.root, err)
	}

	// refresh rename candidates: known files missing from this walk
	for path := range w.known {
		if !walked[path] {
			if state, err := GetFileState(path); err == nil && state != (FileState{}) {
				w.stale[path] = state
			}
			delete(w.known, path)
		}
	}
}

func (w *FileDetector) judgeEvent(ctx context.Context, path string, info os.FileInfo, pattern *Pattern) {
	if info.Mode()&os.ModeSymlink != 0 {
		realPath, err := util.ResolveSymlink(path)
		if err != nil {
			log.Error(err)
			return
		}
		info, err = os.Lstat(realPath)
		if err != nil {
			log.Error(err)
			return
		}
		path = realPath
	}
	preState, err := GetFileState(path)
	isSameFile := w.IsSameFile(preState, info, path)
	if err != nil || preState == (FileState{}) || !isSameFile {
		// rename/move: a vanished file with the same identity hands over
		// its offset so the content is not re-ingested
		for stalePath, staleState := range w.stale {
			if stalePath != path && w.IsSameFile(staleState, info, path) {
				preState = staleState
				delete(w.stale, stalePath)
				log.Debugf("file moved: %s -> %s, inheriting offset %d", stalePath, path, preState.Offset)
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case w.events <- createEvent(path, info, pattern, preState):
		}
		return
	}

	if preState.ModTime.UnixNano() != info.ModTime().UnixNano() {
		//mod time changed, if pre info has same size or bigger => truncate
		if preState.Size >= info.Size() {
			select {
			case <-ctx.Done():
				return
			case w.events <- truncateEvent(path, info, pattern, preState):
			}
		} else {
			select {
			case <-ctx.Done():
				return
			case w.events <- writeEvent(path, info, pattern, preState):
			}
		}
	}
}

func (w *FileDetector) Event() FSEvent {
	return <-w.events
}

// EventCtx blocks until the detector produces its next event, or until
// ctx is done -- in which case a done event is returned, so the caller's
// drain loop terminates instead of waiting for a detector that already
// stopped (it drops its own done event once its ctx is done).
func (w *FileDetector) EventCtx(ctx context.Context) FSEvent {
	select {
	case <-ctx.Done():
		return doneEvent()
	case ev := <-w.events:
		return ev
	}
}

func createEvent(path string, fi os.FileInfo, pattern *Pattern, state FileState) FSEvent {
	return FSEvent{pattern, path, -1, OpCreate, fi, state}
}

func writeEvent(path string, fi os.FileInfo, pattern *Pattern, state FileState) FSEvent {
	return FSEvent{pattern, path, -1, OpWrite, fi, state}
}

func truncateEvent(path string, fi os.FileInfo, pattern *Pattern, state FileState) FSEvent {
	return FSEvent{pattern, path, -1, OpTruncate, fi, state}
}

func doneEvent() FSEvent {
	return FSEvent{nil, "", -1, OpDone, nil, FileState{}}
}
