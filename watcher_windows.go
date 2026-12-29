//go:build windows

package fswatcher

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modkernel32               = windows.NewLazySystemDLL("kernel32.dll")
	procReadDirectoryChangesW = modkernel32.NewProc("ReadDirectoryChangesW")
)

// readDirectoryChangesW wraps the ReadDirectoryChangesW syscall for IOCP
func readDirectoryChangesW(handle windows.Handle, buf []byte, watchSubtree bool, filter uint32, overlapped *windows.Overlapped) error {
	var bWatchSubtree uint32
	if watchSubtree {
		bWatchSubtree = 1
	}

	ret, _, err := procReadDirectoryChangesW.Call(
		uintptr(handle),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		uintptr(bWatchSubtree),
		uintptr(filter),
		0, // lpBytesReturned is NULL for async calls
		uintptr(unsafe.Pointer(overlapped)),
		0, // No completion routine
	)
	if ret == 0 {
		// An error is only returned if the request could not be queued; ERROR_IO_PENDING is not a true error
		if err != windows.ERROR_IO_PENDING {
			return err
		}
	}
	return nil
}

// fileNotifyInformation corresponds to the FILE_NOTIFY_INFORMATION structure in the Windows API
type fileNotifyInformation struct {
	NextEntryOffset uint32
	Action          uint32
	FileNameLength  uint32
	FileName        [1]uint16
}

// Windows system files used by DefaultIgnores
var osPrefixes = []string{"~", "$"}
var osSuffixes = []string{".tmp", ".bak", ".swp"}

// watchedPath holds the state for a single watched directory on Windows
type watchedPath struct {
	handle     windows.Handle
	path       string
	key        uintptr
	buffer     []byte // buffer must be aligned to a 64-bit boundary
	overlapped windows.Overlapped
	recursive  bool
}

// startPlatform initializes the Windows watcher backend
func (w *watcher) startPlatform(ctx context.Context) (<-chan struct{}, error) {
	iocp, err := windows.CreateIoCompletionPort(windows.InvalidHandle, 0, 0, 0)
	if err != nil {
		return nil, newError("createIoCp", "", err)
	}

	w.streams = make(map[string]any)
	w.streams["iocp"] = iocp
	w.streams["pathMap"] = make(map[uintptr]*watchedPath)
	w.streams["pathCounter"] = uintptr(1) // Start counter at 1
	queue := newReadQueue(maxQueuedReadBytes)
	w.streams["queue"] = queue
	done := make(chan struct{})

	filterDone := make(chan struct{})
	go func() {
		defer close(filterDone)
		w.filterReads(ctx, queue)
	}()
	go w.runWindowsLoop(ctx, iocp, queue, filterDone, done)

	return done, nil
}

// filterReads handles completed reads one after the other until the queue is
// closed. It runs apart from the completion loop, so that slow path filters do
// not delay the next read.
func (w *watcher) filterReads(ctx context.Context, queue *readQueue) {
	for {
		read, ok := queue.next()
		if !ok {
			return
		}
		w.handleCompletedRead(ctx, read)
	}
}

// runWindowsLoop is the main event processing loop for Windows. It reissues
// completed reads and leaves their events to filterReads.
func (w *watcher) runWindowsLoop(ctx context.Context, iocp windows.Handle, queue *readQueue, filterDone <-chan struct{}, done chan struct{}) {
	stopWake := startCancellationWakeup(ctx, func() {
		_ = windows.PostQueuedCompletionStatus(iocp, 0, 0, nil)
	})
	defer func() {
		stopWake()
		w.lockPlatformShutdown()
		defer w.opsMu.Unlock()
		w.logDebug("Windows platform shutting down")
		w.streamMu.Lock()
		if pathMap, ok := w.streams["pathMap"].(map[uintptr]*watchedPath); ok {
			for key, wp := range pathMap {
				_ = windows.CancelIoEx(wp.handle, &wp.overlapped)
				_ = windows.Close(wp.handle)
				delete(pathMap, key)
				delete(w.streams, wp.path)
			}
		}
		w.streamMu.Unlock()
		_ = windows.Close(iocp)
		queue.close()
		<-filterDone
		close(done)
	}()

	for {
		var bytesRead uint32
		var key uintptr
		var overlapped *windows.Overlapped

		err := windows.GetQueuedCompletionStatus(iocp, &bytesRead, &key, &overlapped, windows.INFINITE)

		// A completion packet with a null overlapped signal shutdown
		if overlapped == nil {
			return
		}

		if err == windows.ERROR_OPERATION_ABORTED {
			continue
		}
		w.streamMu.Lock()
		pathMap := w.streams["pathMap"].(map[uintptr]*watchedPath)
		wp, exists := pathMap[key]
		if !exists {
			w.streamMu.Unlock()
			continue
		}
		completionErr := w.handleWindowsCompletion(wp, bytesRead, err, w.readChanges)
		w.streamMu.Unlock()
		if completionErr != nil {
			w.logError("Windows watch failed", "path", wp.path, "error", completionErr)
			return
		}

	}
}

// handleWindowsCompletion reissues the read, then passes the completed one on.
// Windows keeps the changes between two reads in one buffer and drops the rest,
// so no path filter may run before the next read is issued. Deleted roots are
// retired. Other failures stop the backend rather than leave a permanently
// silent root. The caller must hold streamMu.
func (w *watcher) handleWindowsCompletion(wp *watchedPath, n uint32, completionErr error, rearm func(*watchedPath) error) error {
	if completionErr == windows.ERROR_OPERATION_ABORTED {
		return nil
	}
	if completionErr != nil && completionErr != windows.ERROR_NOTIFY_ENUM_DIR && completionErr != windows.ERROR_MORE_DATA {
		return w.handleWindowsReadError(wp, "readCompletion", completionErr)
	}
	read := completedRead{wp: wp}
	if completionErr == nil && n > 0 {
		read.data = copyAligned(wp.buffer[:n]) // The next read overwrites the buffer.
	}
	rearmErr := rearm(wp)
	if queue, ok := w.streams["queue"].(*readQueue); ok {
		queue.push(read)
	} else {
		w.handleCompletedRead(context.Background(), read) // No running backend.
	}
	if rearmErr != nil {
		return w.handleWindowsReadError(wp, "rearm", rearmErr)
	}
	return nil
}

// handleCompletedRead filters and delivers the changes of one read. A read
// without data means that Windows lost changes and could not say which.
func (w *watcher) handleCompletedRead(ctx context.Context, read completedRead) {
	if len(read.data) == 0 {
		w.logWarn("Windows watcher lost changes", "path", read.wp.path)
		w.handlePlatformEvent(WatchEvent{Path: read.wp.path, Types: []EventType{EventOverflow}, Time: time.Now()})
		return
	}
	w.handleWindowsEvents(ctx, read.wp.path, read.data)
}

// Windows can report a deleted directory as ERROR_ACCESS_DENIED both in an
// IOCP completion and when rearming its read. Confirm deletion so an actual
// permission failure on an existing directory is still returned to the caller.
func (w *watcher) handleWindowsReadError(wp *watchedPath, op string, err error) error {
	if !wp.wasRemoved(err) {
		return newError(op, wp.path, err)
	}
	if err := w.removeWindowsWatch(wp); err != nil {
		return newError("removeDeletedWatch", wp.path, err)
	}
	w.handlePlatformEvent(WatchEvent{Path: wp.path, Types: []EventType{EventRemove}, Time: time.Now()})
	return nil
}

func (wp *watchedPath) wasRemoved(err error) bool {
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_DELETE_PENDING) {
		return false
	}
	// FILE_STANDARD_INFO identifies the original handle even if a new directory
	// has already been created at the same path.
	var info struct {
		AllocationSize int64
		EndOfFile      int64
		NumberOfLinks  uint32
		DeletePending  byte
		Directory      byte
	}
	if windows.GetFileInformationByHandleEx(wp.handle, windows.FileStandardInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))) == nil && info.DeletePending != 0 {
		return true
	}
	// Some filesystems do not support the handle query.
	_, statErr := os.Stat(wp.path)
	return errors.Is(statErr, os.ErrNotExist) || errors.Is(statErr, windows.ERROR_DELETE_PENDING)
}

// handleWindowsEvents parses the buffer from ReadDirectoryChangesW
func (w *watcher) handleWindowsEvents(ctx context.Context, root string, data []byte) {
	now := time.Now()
	offset := uint32(0)

	for offset < uint32(len(data)) && ctx.Err() == nil {
		raw := (*fileNotifyInformation)(unsafe.Pointer(&data[offset]))

		utf16path := unsafe.Slice((*uint16)(unsafe.Pointer(&raw.FileName)), raw.FileNameLength/2)
		path := windows.UTF16ToString(utf16path)
		fullPath := filepath.Join(root, path)

		types := mapWindowsEvents(raw.Action)
		if len(types) > 0 {
			event := WatchEvent{
				Path:  fullPath,
				Types: types,
				Time:  now,
			}
			w.handlePlatformEvent(event)
		}

		if raw.NextEntryOffset == 0 {
			break
		}
		offset += raw.NextEntryOffset
	}
}

// addWatch starts watching a directory on Windows
func (w *watcher) addWatch(watchPath *WatchPath) error {
	w.streamMu.Lock()
	defer w.streamMu.Unlock()

	iocp := w.streams["iocp"].(windows.Handle)
	pathMap := w.streams["pathMap"].(map[uintptr]*watchedPath)
	key := w.streams["pathCounter"].(uintptr)
	w.streams["pathCounter"] = key + 1

	path := watchPath.Path
	if _, exists := w.streams[path]; exists {
		return fmt.Errorf("path %s is already being monitored", path)
	}

	utf16Path, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return newError("convertPath", path, err)
	}
	handle, err := windows.CreateFile(
		utf16Path,
		windows.FILE_LIST_DIRECTORY,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OVERLAPPED,
		0,
	)
	if err != nil {
		return newError("createHandle", path, err)
	}

	// Allocate a uint64 slice to ensure 8-byte alignment, then slice it as bytes
	readSize := w.readBufferSize
	if volume := filepath.VolumeName(path); len(volume) >= 2 && volume[:2] == `\\` && readSize > 64*1024 {
		readSize = 64 * 1024
	}
	alignedBuf := make([]uint64, (readSize+7)/8)
	wp := &watchedPath{
		handle:    handle,
		path:      path,
		key:       key,
		buffer:    unsafe.Slice((*byte)(unsafe.Pointer(&alignedBuf[0])), len(alignedBuf)*8),
		recursive: watchPath.Depth != WatchTopLevel,
	}

	if _, err := windows.CreateIoCompletionPort(handle, iocp, key, 0); err != nil {
		_ = windows.Close(handle)
		return newError("associateIoCp", path, err)
	}

	if err := w.readChanges(wp); err != nil {
		_ = windows.Close(handle)
		return newError("initialRead", path, err)
	}

	w.streams[path] = wp
	pathMap[key] = wp
	w.logInfo("Added watch", "path", path)
	return nil
}

// removeWatch stops watching a directory on Windows
func (w *watcher) removeWatch(path string) error {
	w.streamMu.Lock()
	defer w.streamMu.Unlock()

	wpAny, exists := w.streams[path]
	if !exists {
		// Windows can complete and release a directory handle after the
		// directory is removed. DropPath still needs to clear its public entry.
		return nil
	}
	wp := wpAny.(*watchedPath)
	return w.removeWindowsWatch(wp)
}

// removeWindowsWatch releases one native registration. The configured root is
// retained until DropPath, including when Windows first reports its deletion.
// The caller must hold streamMu.
func (w *watcher) removeWindowsWatch(wp *watchedPath) error {
	path := wp.path
	pathMap := w.streams["pathMap"].(map[uintptr]*watchedPath)

	// Try to cancel any pending I/O operations
	if err := windows.CancelIoEx(wp.handle, &wp.overlapped); err != nil && err != windows.ERROR_NOT_FOUND {
		w.logWarn("Failed to cancel I/O", "path", path, "error", err)
		// If we can't cancel the I/O, the state is uncertain abort
		return err
	}

	// Close the handle
	closeErr := windows.Close(wp.handle)
	if closeErr != nil {
		w.logWarn("Failed to close handle", "path", path, "error", closeErr)
	}

	// Clean up internal state
	delete(pathMap, wp.key)
	delete(w.streams, path)
	w.logInfo("Removed watch", "path", path)

	return closeErr
}

// readChanges issues an asynchronous ReadDirectoryChangesW call
func (w *watcher) readChanges(wp *watchedPath) error {
	return readDirectoryChangesW(
		wp.handle,
		wp.buffer,
		wp.recursive,
		windows.FILE_NOTIFY_CHANGE_FILE_NAME|
			windows.FILE_NOTIFY_CHANGE_DIR_NAME|
			windows.FILE_NOTIFY_CHANGE_ATTRIBUTES|
			windows.FILE_NOTIFY_CHANGE_SIZE|
			windows.FILE_NOTIFY_CHANGE_LAST_WRITE,
		&wp.overlapped,
	)
}

// mapWindowsEvents translates Windows event flags to cross-platform EventTypes
func mapWindowsEvents(action uint32) []EventType {
	var types []EventType
	switch action {
	case windows.FILE_ACTION_ADDED:
		types = append(types, EventCreate)
	case windows.FILE_ACTION_REMOVED:
		types = append(types, EventRemove)
	case windows.FILE_ACTION_MODIFIED:
		types = append(types, EventMod)
	case windows.FILE_ACTION_RENAMED_OLD_NAME:
		types = append(types, EventRename)
	case windows.FILE_ACTION_RENAMED_NEW_NAME:
		types = append(types, EventRename)
	}
	return types
}
