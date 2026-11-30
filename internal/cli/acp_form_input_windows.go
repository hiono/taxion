//go:build windows

package cli

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	formKernel32          = windows.NewLazySystemDLL("kernel32.dll")
	formPeekNamedPipe     = formKernel32.NewProc("PeekNamedPipe")
	formCancelSynchronous = formKernel32.NewProc("CancelSynchronousIo")
)

func readPlannerFormLine(ctx context.Context, input *bufio.Reader, file *os.File) (value string, resultErr error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	handle := windows.Handle(file.Fd())
	kind, err := windows.GetFileType(handle)
	if err != nil {
		return "", err
	}
	var consoleMode uint32
	if kind == windows.FILE_TYPE_CHAR {
		if err := windows.GetConsoleMode(handle, &consoleMode); err != nil {
			return "", err
		}
		// A canceled cooked read must not leave the borrowed stdin handle affected.
		console, err := os.Open("CONIN$")
		if err != nil {
			return "", err
		}
		defer func() {
			if err := console.Close(); err != nil {
				resultErr = errors.Join(resultErr, err)
			}
		}()
		input = bufio.NewReader(console)
	}
	readLine := func() (string, error) {
		var line strings.Builder
		for {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if input.Buffered() == 0 {
				ready, err := plannerFormInputReady(handle, kind)
				if err != nil {
					return line.String(), err
				}
				if !ready {
					select {
					case <-ctx.Done():
						return "", ctx.Err()
					case <-time.After(100 * time.Millisecond):
						continue
					}
				}
			}
			b, err := input.ReadByte()
			if err != nil {
				return line.String(), err
			}
			if line.Len() >= 64*1024 {
				return "", errors.New("form answer is too long")
			}
			line.WriteByte(b)
			if b == '\n' {
				return line.String(), nil
			}
		}
	}
	if kind != windows.FILE_TYPE_CHAR {
		return readLine()
	}

	// ReadConsole owns editing/echo and may retain decoded bytes inside os.File.
	// Cancel this thread's cooked read, then await it before accepting later input.
	type lineResult struct {
		line string
		err  error
	}
	started := make(chan windows.Handle, 1)
	done := make(chan lineResult, 1)
	release := make(chan struct{})
	defer close(release)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		// Keep the thread owned until the caller has finished canceling/closing it.
		defer func() { <-release }()
		thread, err := windows.OpenThread(windows.THREAD_TERMINATE, false, windows.GetCurrentThreadId())
		started <- thread
		if err != nil {
			done <- lineResult{err: err}
			return
		}
		line, err := readLine()
		done <- lineResult{line: line, err: err}
	}()
	thread := <-started
	if thread == 0 {
		result := <-done
		return result.line, result.err
	}
	defer func() {
		if err := windows.CloseHandle(thread); err != nil {
			resultErr = errors.Join(resultErr, err)
		}
	}()
	select {
	case result := <-done:
		return result.line, result.err
	case <-ctx.Done():
	}
	var cancelErr error
	for {
		ok, _, err := formCancelSynchronous.Call(uintptr(thread))
		if ok != 0 {
			<-done
			return "", errors.Join(ctx.Err(), cancelErr)
		}
		if ok == 0 && !errors.Is(err, windows.ERROR_NOT_FOUND) {
			cancelErr = err
		}
		select {
		case <-done:
			return "", errors.Join(ctx.Err(), cancelErr)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func plannerFormInputReady(handle windows.Handle, kind uint32) (bool, error) {
	switch kind {
	case windows.FILE_TYPE_DISK, windows.FILE_TYPE_CHAR:
		return true, nil
	case windows.FILE_TYPE_PIPE:
		var available uint32
		ok, _, err := formPeekNamedPipe.Call(uintptr(handle), 0, 0, 0, uintptr(unsafe.Pointer(&available)), 0)
		if ok == 0 {
			if errors.Is(err, windows.ERROR_BROKEN_PIPE) {
				return false, io.EOF
			}
			return false, err
		}
		return available > 0, nil
	default:
		return false, errors.New("native form input is unavailable")
	}
}
