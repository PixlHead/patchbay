package worker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/PixlHead/patchbay/core/credentials"
	"github.com/PixlHead/patchbay/core/internal/text"
	"github.com/PixlHead/patchbay/sdk"
)

const (
	longestLine = 16 << 10 // bytes that are stored
	mostLines   = 10_000   // in one attempt
	mostWaiting = 16 << 20 // bytes in memory, when the node is faster than the database
	largeBatch  = 1 << 20  // bytes that are stored without waiting for the next batch

	// longestRaw is how much of a line the filter gets to see. It must see far more than is
	// stored, because it cannot find a value that is cut in two.
	longestRaw = 1 << 20
)

// stepLog collects what the node writes in one attempt, and stores it in batches. A write
// never fails and never waits for the database.
type stepLog struct {
	filter *credentials.Filter
	store  func(ctx context.Context, streams, lines []string) error
	large  chan struct{} // a batch is worth storing now

	storing sync.Mutex // held by flush, so that batches keep their order

	mu             sync.Mutex
	open           []*stream
	streams, lines []string // what waits, one entry each for a line
	size           int      // of lines
	count          int      // of lines so far, those that are stored included
	dropped        int
	closed         bool
}

func newStepLog(filter *credentials.Filter, store func(context.Context, []string, []string) error) *stepLog {
	return &stepLog{filter: filter, store: store, large: make(chan struct{}, 1)}
}

// writers gives the node its three streams.
func (l *stepLog) writers() *sdk.Log {
	stream := func(name string) io.Writer {
		s := &stream{log: l, name: name}
		l.open = append(l.open, s)
		return s
	}
	return &sdk.Log{Stdout: stream("stdout"), Stderr: stream("stderr"), Notes: stream("engine")}
}

// stream is one of the three, with the beginning of a line that has not ended yet.
type stream struct {
	log     *stepLog
	name    string
	line    []byte
	written bool // the line has begun, though it may be empty
	cut     bool // there was more of the line than fits in it
}

func (s *stream) Write(p []byte) (int, error) {
	l := s.log
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed { // an abandoned node
		return len(p), nil
	}
	for rest := p; len(rest) > 0; {
		part, after, ended := bytes.Cut(rest, []byte("\n"))
		s.written = true
		if room := longestRaw - len(s.line); len(part) > room {
			part, s.cut = part[:room], true
		}
		s.line = append(s.line, part...)
		if ended {
			s.end()
		}
		rest = after
	}
	return len(p), nil
}

// end adds the line to those that wait. The log is locked.
func (s *stream) end() {
	line := s.log.filter.Text(string(bytes.TrimSuffix(s.line, []byte("\r"))))
	if s.cut && len(line) < longestRaw/2 {
		// The filter took so much away that what is left could reach the place where the
		// line was cut, with the first half of a value there.
		line = "[a line of more than 1 MiB, nearly all of it secret]"
	}
	s.log.add(s.name, text.Storable(text.Cut(line, longestLine)))
	if cap(s.line) > longestLine { // most lines are short
		s.line = nil
	}
	s.line, s.written, s.cut = s.line[:0], false, false
}

func (l *stepLog) add(stream, line string) {
	if l.count == mostLines || l.size+len(line) > mostWaiting {
		l.dropped++
		return
	}
	l.count++
	l.append(stream, line)
}

func (l *stepLog) append(stream, line string) {
	l.streams, l.lines, l.size = append(l.streams, stream), append(l.lines, line), l.size+len(line)
	if l.size >= largeBatch {
		select {
		case l.large <- struct{}{}:
		default:
		}
	}
}

// note adds a remark of the engine, whatever the limits say.
func (l *stepLog) note(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.append("engine", line)
}

// close ends the lines that have no end yet. What is written later is lost.
func (l *stepLog) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.open {
		if s.written {
			s.end()
		}
	}
	l.closed = true
	if l.dropped > 0 {
		l.append("engine", fmt.Sprintf("%d more lines were dropped: a step may write %d lines in one attempt, and no faster than they can be stored", l.dropped, mostLines))
	}
}

// keep stores what waits, again and again until over ends. A batch that fails is part of
// the next one. One that is on its way then is not broken off, or its lines could be stored
// twice.
func (l *stepLog) keep(over, ctx context.Context, every time.Duration) {
	for {
		select {
		case <-over.Done():
			return
		case <-l.large:
		case <-time.After(every):
		}
		if l.flush(ctx) != nil && !sleep(over, every) {
			return
		}
	}
}

// flush stores everything that waits, as one batch.
func (l *stepLog) flush(ctx context.Context) error {
	l.storing.Lock()
	defer l.storing.Unlock()
	l.mu.Lock()
	streams, lines, size := l.streams, l.lines, l.size
	l.streams, l.lines, l.size = nil, nil, 0
	l.mu.Unlock()
	if len(lines) == 0 {
		return nil
	}
	err := l.store(ctx, streams, lines)
	if err != nil {
		l.mu.Lock()
		l.streams, l.lines, l.size = slices.Concat(streams, l.streams), slices.Concat(lines, l.lines), size+l.size
		l.mu.Unlock()
	}
	return err
}
