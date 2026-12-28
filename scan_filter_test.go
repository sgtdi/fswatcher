package fswatcher

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// treeFilter excludes one directory with everything below it and records what
// it is asked about.
type treeFilter struct {
	excluded   string
	includeDir bool // Deliver the event of the excluded directory itself.
	asked      []string
}

func (f *treeFilter) ShouldInclude(path string) bool {
	f.asked = append(f.asked, path)
	return (f.includeDir && path == f.excluded) || (path != f.excluded && !isSubpath(f.excluded, path))
}

func (f *treeFilter) ShouldSkipDir(path string) bool {
	f.asked = append(f.asked, path)
	return path == f.excluded || isSubpath(f.excluded, path)
}

func newScanWatcher(t *testing.T, options ...WatcherOpt) *watcher {
	t.Helper()
	wi, err := New(append(options, WithCooldown(MaxCooldownDuration), WithSeverity(SeverityNone))...)
	require.NoError(t, err)
	w := wi.(*watcher)
	t.Cleanup(w.aggregator.close)
	return w
}

func writeTreeFile(t *testing.T, path string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, nil, 0o600))
}

// deliveredPaths flushes the pending events and returns their paths, sorted.
func deliveredPaths(w *watcher) []string {
	w.aggregator.close()
	paths := []string{}
	for len(w.events) > 0 {
		paths = append(paths, (<-w.events).Path)
	}
	slices.Sort(paths)
	return paths
}

func TestManualScanSkipsExcludedDirectories(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		global, scanExcluded, dirOnly bool
	}{
		{name: "path filter"},
		{name: "global filter", global: true},
		{name: "scan starts at the excluded directory", scanExcluded: true},
		{name: "event of the excluded directory is delivered", dirOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := canonicalTempDir(t)
			excluded := filepath.Join(root, "ignored")
			for i := range 20 {
				writeTreeFile(t, filepath.Join(excluded, fmt.Sprintf("%02d.go", i)))
			}
			kept := filepath.Join(root, "src", "keep.go")
			writeTreeFile(t, kept)
			filter := &treeFilter{excluded: excluded, includeDir: tc.dirOnly}
			w := newScanWatcher(t, WithPath(root, WithPathFilter(filter)))
			if tc.global {
				w.filter = filter
				w.watchedPaths[root].filter = nil
			}
			start, want := root, []string{filepath.Dir(kept), kept}
			if tc.scanExcluded {
				start, want = excluded, []string{}
			}
			if tc.dirOnly {
				want = append([]string{excluded}, want...)
			}

			w.scanDirectory(start)

			for _, path := range filter.asked {
				require.False(t, isSubpath(excluded, path), "the scan entered the excluded directory: %s", path)
			}
			require.Equal(t, want, deliveredPaths(w))
		})
	}
}

func TestManualScanReachesNestedWatchBelowExcludedDirectory(t *testing.T) {
	root := canonicalTempDir(t)
	excluded := filepath.Join(root, "ignored")
	nested := filepath.Join(excluded, "deep", "repo")
	kept := filepath.Join(nested, "src", "keep.go")
	writeTreeFile(t, kept)
	other := filepath.Join(excluded, "other")
	writeTreeFile(t, filepath.Join(other, "drop.go"))
	filter := &treeFilter{excluded: excluded}
	w := newScanWatcher(t, WithPath(root, WithPathFilter(filter)), WithPath(nested))

	w.scanDirectory(root)
	w.scanDirectory(excluded)

	for _, path := range filter.asked {
		require.False(t, isSubpath(other, path), "the scan entered an excluded sibling: %s", path)
	}
	require.Equal(t, []string{nested, filepath.Dir(kept), kept}, deliveredPaths(w))
}

// A regex filter may reject a directory's name and still accept its files.
func TestManualScanEntersDirectoriesOfRegexFilters(t *testing.T) {
	for name, options := range map[string]func(root string) []WatcherOpt{
		"path filter": func(root string) []WatcherOpt {
			return []WatcherOpt{WithPath(root, WithPathIncRegex(`\.go$`), WithPathExcRegex(`\.log$`))}
		},
		"global filter": func(root string) []WatcherOpt {
			return []WatcherOpt{WithPath(root), WithIncRegex(`\.go$`), WithExcRegex(`\.log$`)}
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := canonicalTempDir(t)
			file := filepath.Join(root, "x.log", "keep.go")
			writeTreeFile(t, file)
			w := newScanWatcher(t, options(root)...)

			w.scanDirectory(root)

			require.Equal(t, []string{file}, deliveredPaths(w))
		})
	}
}
