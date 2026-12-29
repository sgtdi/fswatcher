//go:build darwin && !ios && cgo

package fswatcher

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestFSEventsWatchRootSpelling(t *testing.T) {
	for _, tc := range []struct{ name, onDisk, requested string }{
		{"case", "CaseRoot", "caseroot"},
		{"composed", "caf\u00e9", "cafe\u0301"},
		{"decomposed", "cafe\u0301", "caf\u00e9"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := canonicalTempDir(t)
			alias := filepath.Join(parent, tc.requested)
			require.NoError(t, os.Mkdir(filepath.Join(parent, tc.onDisk), 0700))
			if _, err := os.Stat(alias); os.IsNotExist(err) {
				t.Skip("volume distinguishes the two spellings")
			}
			entries, err := os.ReadDir(parent)
			require.NoError(t, err)
			require.Len(t, entries, 1)
			root := filepath.Join(parent, entries[0].Name())

			wi, err := New(WithPath(alias), WithSeverity(SeverityNone))
			require.NoError(t, err)
			w := wi.(*watcher)
			defer w.aggregator.close()
			path := filepath.Join(root, "entry.dat")
			require.NoError(t, os.WriteFile(path, []byte("data"), 0600))
			w.handleDarwinEvent(path, FSEventStreamEventFlagItemCreated|FSEventStreamEventFlagItemIsFile, 1, time.Now())
			w.aggregator.close()
			require.Len(t, w.events, 1)
			require.Equal(t, path, (<-w.Events()).Path)
			require.Equal(t, []string{root}, w.Paths())
			require.Equal(t, root, w.watchAliases[alias])
		})
	}
}

func TestFSEventsMetadataRefreshesHiddenCache(t *testing.T) {
	for _, flag := range []uint32{FSEventStreamEventFlagItemInodeMetaMod, FSEventStreamEventFlagItemFinderInfoMod, FSEventStreamEventFlagItemXattrMod} {
		t.Run(fmt.Sprintf("flags_%x", flag), func(t *testing.T) {
			root := canonicalTempDir(t)
			path := filepath.Join(root, "visible.dat")
			require.NoError(t, os.WriteFile(path, []byte("data"), 0600))
			wi, err := New(WithPath(root), WithSeverity(SeverityNone))
			require.NoError(t, err)
			w := wi.(*watcher)
			defer w.aggregator.close()
			require.False(t, w.isIgnored(path))
			require.NoError(t, unix.Chflags(path, unix.UF_HIDDEN))
			t.Cleanup(func() { require.NoError(t, unix.Chflags(path, 0)) })
			w.handleDarwinEvent(path, flag|FSEventStreamEventFlagItemIsFile, 1, time.Now())
			require.True(t, w.isIgnored(path))
			require.Empty(t, w.aggregator.events, "hidden metadata event must not be delivered")
			require.NoError(t, unix.Chflags(path, 0))
			w.handleDarwinEvent(path, flag|FSEventStreamEventFlagItemIsFile, 2, time.Now())
			require.False(t, w.isIgnored(path))
			w.aggregator.close()
			require.Equal(t, path, (<-w.Events()).Path)
		})
	}
}

func TestFSEventsDroppedFlagsEmitOverflow(t *testing.T) {
	for _, flag := range []uint32{FSEventStreamEventFlagMustScanSubDirs, FSEventStreamEventFlagUserDropped, FSEventStreamEventFlagKernelDropped} {
		wi, err := New(WithPath(t.TempDir(), WithEventMask(EventRemove)), WithSeverity(SeverityNone))
		require.NoError(t, err)
		w := wi.(*watcher)
		root := w.Paths()[0]
		w.handleDarwinEvent(root, flag, 1, time.Now())
		w.scanWorkers.Wait()
		w.aggregator.close()
		require.Len(t, w.events, 1)
		require.Contains(t, (<-w.Events()).Types, EventOverflow)
	}
}
