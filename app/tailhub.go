package main

import (
	"errors"
	"os"
	"sync"
	"time"
)

// ── Shared tail watchers ─────────────────────────────────────────────────────
//
// One watcher per file path polls the file and broadcasts raw chunks (with
// their byte offsets) to every SSE subscriber. Each subscriber still does its
// own line framing, resume IDs and SSE/event buffering.

const tailSubEvents = 256

var errTailChanged = errors.New("tail file changed")

type tailEvent struct {
	rotated bool
	reason  string // "rotated" or "truncated"
	size    int64  // new file size for truncation events
	off     int64
	data    []byte
}

type tailSub struct {
	ch chan tailEvent
}

type tailWatcher struct {
	rel  string
	root *os.Root
	f    *os.File
	buf  []byte
	fi   os.FileInfo
	pos  int64
	mu   sync.Mutex
	subs map[*tailSub]struct{}
	stop chan struct{}
	// guarded by mu
	stopped bool
}

type tailHub struct {
	mu       sync.Mutex
	watchers map[string]*tailWatcher
}

var tailStreams = &tailHub{watchers: map[string]*tailWatcher{}}

func (w *tailWatcher) run() {
	defer w.root.Close()
	defer func() { w.f.Close() }() // w.f changes on rotation
	ticker := time.NewTicker(tailPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-w.stop:
			return
		case <-ticker.C:
		}
		w.mu.Lock()
		if w.stopped {
			w.mu.Unlock()
			return
		}
		w.pollLocked()
		w.mu.Unlock()
	}
}

func (w *tailWatcher) broadcastLocked(ev tailEvent) {
	for sub := range w.subs {
		select {
		case sub.ch <- ev:
		default:
			delete(w.subs, sub)
			close(sub.ch)
		}
	}
}

// dropAllLocked ends every stream; the clients reconnect and resume.
func (w *tailWatcher) dropAllLocked() {
	for sub := range w.subs {
		delete(w.subs, sub)
		close(sub.ch)
	}
}

func (w *tailWatcher) drainLocked() {
	fi, err := w.f.Stat()
	if err != nil {
		return
	}
	size := fi.Size()
	if size-w.pos > 2*tailMaxResumeGap {
		// Too much to send, such as a file that was suddenly extended. Reading it
		// would block all tails; on reconnect, clients are told lines were skipped.
		w.dropAllLocked()
		w.pos = size
		return
	}
	for w.pos < size {
		n, err := w.f.ReadAt(w.buf[:min(int64(len(w.buf)), size-w.pos)], w.pos)
		if n > 0 {
			chunk := append([]byte(nil), w.buf[:n]...)
			w.broadcastLocked(tailEvent{off: w.pos, data: chunk})
			w.pos += int64(n)
		}
		if err != nil || n == 0 {
			return
		}
	}
}

func (w *tailWatcher) pollLocked() {
	w.drainLocked()

	cur, err := w.root.Stat(w.rel)
	if err != nil {
		return
	}
	if !os.SameFile(w.fi, cur) {
		nf, nfi, err := openChecked(w.root, w.rel)
		if errors.Is(err, errOutside) {
			// The path is now a symlink. End the streams; clients reconnect from
			// the start of the new file, and access is checked again.
			w.broadcastLocked(tailEvent{rotated: true, reason: "rotated"})
			w.dropAllLocked()
			return
		}
		if err != nil {
			return
		}
		if nfi.IsDir() {
			nf.Close()
			return
		}
		w.drainLocked() // written since the last look, before the rename
		w.f.Close()
		w.f, w.fi, w.pos = nf, nfi, 0
		w.broadcastLocked(tailEvent{rotated: true, reason: "rotated"})
		w.drainLocked()
		return
	}
	if cur.Size() < w.pos {
		w.pos = 0
		w.broadcastLocked(tailEvent{rotated: true, reason: "truncated", size: cur.Size()})
		w.drainLocked()
	}
}

// subscribe attaches a new subscriber to the file fi at path rel. The subscriber
// gets everything from the returned offset on.
func (h *tailHub) subscribe(rel string, fi os.FileInfo) (*tailWatcher, *tailSub, int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	w := h.watchers[rel]
	if w == nil {
		root, err := openLogsRoot()
		if err != nil {
			return nil, nil, 0, err
		}
		f, cur, err := openChecked(root, rel)
		if err != nil {
			root.Close()
			return nil, nil, 0, err
		}
		w = &tailWatcher{
			rel:  rel,
			root: root,
			f:    f,
			buf:  make([]byte, 64<<10),
			fi:   cur,
			pos:  cur.Size(),
			subs: map[*tailSub]struct{}{},
			stop: make(chan struct{}),
		}
		if !os.SameFile(cur, fi) {
			f.Close()
			root.Close()
			return nil, nil, 0, errTailChanged
		}
		h.watchers[rel] = w
		go w.run()
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.stopped && !os.SameFile(w.fi, fi) {
		// The path rotated after the handler opened its file. Let the watcher
		// process the rotation, then retry if it still doesn't match.
		w.pollLocked()
	}
	if w.stopped || !os.SameFile(w.fi, fi) {
		return nil, nil, 0, errTailChanged
	}
	sub := &tailSub{ch: make(chan tailEvent, tailSubEvents)}
	w.subs[sub] = struct{}{}
	return w, sub, w.pos, nil
}

func (h *tailHub) unsubscribe(w *tailWatcher, sub *tailSub) {
	h.mu.Lock()
	w.mu.Lock()
	delete(w.subs, sub)
	empty := len(w.subs) == 0
	if empty && !w.stopped {
		w.stopped = true
		close(w.stop)
	}
	if empty && h.watchers[w.rel] == w {
		delete(h.watchers, w.rel)
	}
	w.mu.Unlock()
	h.mu.Unlock()
}
