//go:build windows

package fswatcher

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/stretchr/testify/require"
)

const queueTestTimeout = 20 * time.Second

// startQueueWatcher runs a watcher until the test ends. The returned function
// cancels it and waits for Watch to return.
func startQueueWatcher(t *testing.T, options ...WatcherOpt) (*watcher, func()) {
	t.Helper()
	ready := make(chan struct{})
	wi, err := New(append(options, WithCooldown(0), WithReadyChannel(ready), WithSeverity(SeverityNone))...)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		_ = wi.Watch(ctx)
	}()
	stop := func() {
		cancel()
		<-stopped
	}
	t.Cleanup(stop)
	select {
	case <-ready:
	case <-stopped:
		t.Fatal("watcher stopped at startup")
	case <-time.After(queueTestTimeout):
		t.Fatal("watcher did not start")
	}
	return wi.(*watcher), stop
}

// waitQueued waits until a queued read names the file.
func waitQueued(t *testing.T, w *watcher, name string) {
	t.Helper()
	var want []byte
	for _, unit := range utf16.Encode([]rune(name)) {
		want = binary.LittleEndian.AppendUint16(want, unit)
	}
	w.streamMu.Lock()
	queue := w.streams["queue"].(*readQueue)
	w.streamMu.Unlock()
	require.Eventually(t, func() bool {
		queue.mu.Lock()
		defer queue.mu.Unlock()
		return slices.ContainsFunc(queue.reads, func(read completedRead) bool {
			return bytes.Contains(read.data, want)
		})
	}, queueTestTimeout, time.Millisecond, "no queued read names %s", name)
}

func writeQueueFile(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, nil, 0o600))
}

// gateFilter holds the first path it is asked about until release is called.
type gateFilter struct {
	once    sync.Once
	entered chan struct{}
	gate    chan struct{}
	release func()
}

func newGateFilter(t *testing.T) *gateFilter {
	f := &gateFilter{entered: make(chan struct{}), gate: make(chan struct{})}
	f.release = sync.OnceFunc(func() { close(f.gate) })
	t.Cleanup(f.release)
	return f
}

func (f *gateFilter) ShouldInclude(string) bool {
	f.once.Do(func() {
		close(f.entered)
		<-f.gate
	})
	return true
}

func waitGate(t *testing.T, filter *gateFilter) {
	t.Helper()
	select {
	case <-filter.entered:
	case <-time.After(queueTestTimeout):
		t.Fatal("the filter was never called")
	}
}

// While a filter is busy, the watcher must keep reading. Windows keeps only one
// buffer of changes between two reads, and these files fill several.
func TestWindowsReadsContinueWhileFilterIsBusy(t *testing.T) {
	root := canonicalTempDir(t)
	filter := newGateFilter(t)
	w, _ := startQueueWatcher(t, WithPath(root, WithPathFilter(filter)))
	t.Cleanup(filter.release) // Runs before the watcher is stopped.

	writeQueueFile(t, filepath.Join(root, "first.go"))
	waitGate(t, filter)

	// A batch stays below the read buffer, so nothing is lost as long as the
	// watcher reads it before the next one starts.
	const batches, perBatch = 10, 50
	want := make(map[string]bool, batches*perBatch)
	fileName := func(batch, i int) string {
		return fmt.Sprintf("%s-%02d-%02d.go", strings.Repeat("n", 100), batch, i)
	}
	for batch := range batches {
		for i := range perBatch {
			want[fileName(batch, i)] = true
			writeQueueFile(t, filepath.Join(root, fileName(batch, i)))
		}
		waitQueued(t, w, fileName(batch, perBatch-1))
	}
	removed := filepath.Join(root, fileName(0, 0))
	require.NoError(t, os.Remove(removed))
	filter.release()

	sawRemove := false
	timeout := time.After(queueTestTimeout)
	for len(want) > 0 || !sawRemove {
		select {
		case event := <-w.Events():
			require.NotContains(t, event.Types, EventOverflow, "changes were lost while the filter was busy")
			delete(want, filepath.Base(event.Path))
			sawRemove = sawRemove || (event.Path == removed && slices.Contains(event.Types, EventRemove))
		case <-timeout:
			t.Fatalf("%d files had no event, removal seen: %v", len(want), sawRemove)
		}
	}
}

// Reads that wait for the filter may belong to a path that is dropped meanwhile.
func TestWindowsDroppedPathDeliversNoQueuedReads(t *testing.T) {
	kept, dropped := canonicalTempDir(t), canonicalTempDir(t)
	filter := newGateFilter(t)
	w, _ := startQueueWatcher(t, WithPath(kept, WithPathFilter(filter)), WithPath(dropped))
	t.Cleanup(filter.release)

	writeQueueFile(t, filepath.Join(kept, "first.go"))
	waitGate(t, filter)
	writeQueueFile(t, filepath.Join(dropped, "stale.go"))
	waitQueued(t, w, "stale.go")
	require.NoError(t, w.DropPath(dropped))
	writeQueueFile(t, filepath.Join(kept, "last.go"))
	filter.release()

	timeout := time.After(queueTestTimeout)
	for {
		select {
		case event := <-w.Events():
			require.NotEqual(t, "stale.go", filepath.Base(event.Path), "a dropped path still delivered an event")
			if filepath.Base(event.Path) == "last.go" {
				return
			}
		case <-timeout:
			t.Fatal("no event for the kept path")
		}
	}
}

func TestWindowsStopDoesNotFilterQueuedReads(t *testing.T) {
	root := canonicalTempDir(t)
	filter := newGateFilter(t)
	w, stop := startQueueWatcher(t, WithPath(root, WithPathFilter(filter)))
	t.Cleanup(filter.release)

	writeQueueFile(t, filepath.Join(root, "first.go"))
	waitGate(t, filter)
	writeQueueFile(t, filepath.Join(root, "queued.go"))
	waitQueued(t, w, "queued.go")

	ctx := w.scanCtx
	go func() {
		<-ctx.Done()
		filter.release()
	}()
	stop()
	for event := range w.Events() {
		require.NotEqual(t, "queued.go", filepath.Base(event.Path), "a queued read was filtered after the stop")
	}
}

func TestReadQueueReportsOneLossAfterTheQueueDrained(t *testing.T) {
	a, b := &watchedPath{path: "a"}, &watchedPath{path: "b"}
	read := func(wp *watchedPath, id byte) completedRead {
		return completedRead{wp: wp, data: []byte{id}}
	}
	q := newReadQueue(2 * (queuedReadOverhead + 1))
	q.push(read(a, 1))
	q.push(read(a, 2))
	q.push(read(a, 3)) // Full: lost.
	q.push(read(b, 4))
	q.push(read(a, 5))

	next := func() string {
		got, ok := q.next()
		require.True(t, ok, "queue closed early")
		return fmt.Sprintf("%s%v", got.wp.path, got.data)
	}
	got := []string{next()}
	// There is room again, but the queue has not drained yet. The pending loss
	// covers this read too.
	q.push(read(a, 6))
	got = append(got, next(), next(), next())
	q.push(read(a, 7))
	got = append(got, next())
	require.Equal(t, []string{"a[1]", "a[2]", "a[]", "b[]", "a[7]"}, got)
	require.Zero(t, q.bytes)
}

func TestReadQueueCloseWakesAWaitingReader(t *testing.T) {
	q := newReadQueue(maxQueuedReadBytes)
	done := make(chan bool, 1)
	go func() {
		_, ok := q.next()
		done <- ok
	}()
	q.close()
	select {
	case ok := <-done:
		require.False(t, ok, "next returned a read from a closed queue")
	case <-time.After(queueTestTimeout):
		t.Fatal("next did not return after close")
	}
	q.push(completedRead{wp: &watchedPath{}})
	require.Empty(t, q.reads, "a closed queue accepted a read")
}
