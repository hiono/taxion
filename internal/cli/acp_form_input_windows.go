//go:build windows

package cli

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	formKernel32         = windows.NewLazySystemDLL("kernel32.dll")
	formPeekNamedPipe    = formKernel32.NewProc("PeekNamedPipe")
	formPeekConsoleInput = formKernel32.NewProc("PeekConsoleInputW")
)

// INPUT_RECORD's KEY_EVENT_RECORD union has this 20-byte layout.
type formConsoleRecord struct {
	eventType uint16
	padding   uint16
	keyDown   uint32
	repeat    uint16
	key       uint16
	scan      uint16
	character uint16
	control   uint32
}

func readPlannerFormLine(ctx context.Context, input *bufio.Reader, file *os.File) (string, error) {
	handle := windows.Handle(file.Fd())
	kind, err := windows.GetFileType(handle)
	if err != nil {
		return "", err
	}
	var consoleMode uint32
	var records []formConsoleRecord
	if kind == windows.FILE_TYPE_CHAR {
		if err := windows.GetConsoleMode(handle, &consoleMode); err != nil {
			return "", err
		}
		records = make([]formConsoleRecord, 64*1024+1)
	}
	var line strings.Builder
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if input.Buffered() == 0 {
			ready, err := plannerFormInputReady(handle, kind, consoleMode, records)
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

func plannerFormInputReady(handle windows.Handle, kind, consoleMode uint32, records []formConsoleRecord) (bool, error) {
	switch kind {
	case windows.FILE_TYPE_DISK:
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
	case windows.FILE_TYPE_CHAR:
		var count uint32
		ok, _, err := formPeekConsoleInput.Call(uintptr(handle), uintptr(unsafe.Pointer(&records[0])), uintptr(len(records)), uintptr(unsafe.Pointer(&count)))
		if ok == 0 {
			return false, err
		}
		for _, record := range records[:count] {
			if record.eventType != 1 || record.keyDown == 0 {
				continue
			}
			if consoleMode&windows.ENABLE_LINE_INPUT == 0 && record.character != 0 ||
				record.character == '\r' || record.character == '\n' {
				return true, nil
			}
		}
		if int(count) == len(records) {
			return false, errors.New("form input buffer is too large")
		}
		return false, nil
	default:
		return false, errors.New("native form input is unavailable")
	}
}
