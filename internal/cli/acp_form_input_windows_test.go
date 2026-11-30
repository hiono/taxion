//go:build windows

package cli

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestWindowsConsoleFormInput(t *testing.T) {
	if os.Getenv("TAXION_TEST_OWN_CONSOLE") != "1" {
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, executable, "-test.run=^TestWindowsConsoleFormInput$", "-test.v")
		command.Env = append(os.Environ(), "TAXION_TEST_OWN_CONSOLE=1")
		// Never inject input into the caller's terminal.
		command.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_CONSOLE, HideWindow: true}
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("owned-console tests: %v (context: %v)\n%s", err, ctx.Err(), output)
		}
		t.Logf("%s", output)
		return
	}

	input, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := os.OpenFile("CONOUT$", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	reader := bufio.NewReader(input)
	var mode uint32
	if err := windows.GetConsoleMode(windows.Handle(input.Fd()), &mode); err != nil {
		t.Fatal(err)
	}
	if mode&windows.ENABLE_LINE_INPUT == 0 || mode&windows.ENABLE_ECHO_INPUT == 0 {
		t.Fatalf("new console is not in its default cooked/echo mode: %#x", mode)
	}

	// INPUT_RECORD and its KEY_EVENT_RECORD union have this 20-byte layout.
	type keyRecord struct {
		event, padding        uint16
		down                  uint32
		repeat, key, scan, ch uint16
		control               uint32
	}
	writeInput := func(text string) {
		t.Helper()
		var records []keyRecord
		for _, ch := range utf16.Encode([]rune(text)) {
			record := keyRecord{event: 1, down: 1, repeat: 1, ch: ch}
			if ch == '\r' {
				record.key = windows.VK_RETURN
			}
			records = append(records, record)
			record.down = 0
			records = append(records, record)
		}
		var count uint32
		ok, _, err := formKernel32.NewProc("WriteConsoleInputW").Call(
			input.Fd(), uintptr(unsafe.Pointer(&records[0])), uintptr(len(records)), uintptr(unsafe.Pointer(&count)))
		if ok == 0 || count != uint32(len(records)) {
			t.Fatalf("write owned console input: count=%d, err=%v", count, err)
		}
	}
	type result struct {
		line string
		err  error
	}
	startRead := func(ctx context.Context) <-chan result {
		done := make(chan result, 1)
		go func() {
			line, err := readPlannerFormLine(ctx, reader, input)
			done <- result{line, err}
		}()
		return done
	}
	position := func(t *testing.T) uint32 {
		t.Helper()
		var info windows.ConsoleScreenBufferInfo
		if err := windows.GetConsoleScreenBufferInfo(windows.Handle(output.Fd()), &info); err != nil {
			t.Fatal(err)
		}
		return uint32(uint16(info.CursorPosition.X)) | uint32(uint16(info.CursorPosition.Y))<<16
	}
	waitEcho := func(t *testing.T, expected string, position uint32) {
		t.Helper()
		until := time.Now().Add(2 * time.Second)
		for {
			var text [64]uint16
			var count uint32
			ok, _, err := formKernel32.NewProc("ReadConsoleOutputCharacterW").Call(
				output.Fd(), uintptr(unsafe.Pointer(&text[0])), uintptr(len(text)), uintptr(position), uintptr(unsafe.Pointer(&count)))
			if ok == 0 {
				t.Fatal(err)
			}
			if strings.Contains(string(utf16.Decode(text[:count])), expected) {
				return
			}
			if time.Now().After(until) {
				t.Fatal("typed characters were not echoed before Enter")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	t.Run("echo-before-enter", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		position := position(t)
		done := startRead(ctx)
		writeInput("abc")
		waitEcho(t, "abc", position)
		writeInput("\r")
		got := <-done
		if got.err != nil || strings.TrimRight(got.line, "\r\n") != "abc" {
			t.Fatalf("cooked answer: %q, %v", got.line, got.err)
		}
	})
	if t.Failed() {
		return
	}
	t.Run("decoded-buffer", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done := startRead(ctx)
		text := strings.Repeat("あ", 1500)
		writeInput(text + "\r")
		got := <-done
		if got.err != nil || strings.TrimRight(got.line, "\r\n") != text {
			t.Fatalf("UTF-8 answer: bytes=%d, err=%v", len(got.line), got.err)
		}
	})
	if t.Failed() {
		return
	}
	t.Run("cancel-then-later-answer", func(t *testing.T) {
		canceled, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		position := position(t)
		done := startRead(canceled)
		writeInput("cancel marker")
		waitEcho(t, "cancel marker", position)
		start := time.Now()
		stop()
		got := <-done
		t.Logf("canceled read completed after %s", time.Since(start))
		if !errors.Is(got.err, context.Canceled) {
			t.Fatalf("cancel cooked read: %v", got.err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done = startRead(ctx)
		writeInput("later\r")
		got = <-done
		if got.err != nil || strings.TrimRight(got.line, "\r\n") != "later" {
			t.Fatalf("later answer: %q, %v", got.line, got.err)
		}
	})
	if t.Failed() {
		return
	}
	t.Run("eof-identity", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		done := startRead(ctx)
		writeInput(":cancel\x1a\r")
		got := <-done
		if got.line != ":cancel" || got.err != io.EOF {
			t.Fatalf("partial cancel answer must retain EOF identity: %q, %v", got.line, got.err)
		}
	})
	var after uint32
	if err := windows.GetConsoleMode(windows.Handle(input.Fd()), &after); err != nil || after != mode {
		t.Fatalf("borrowed console handle/mode changed: %#x -> %#x, %v", mode, after, err)
	}
}
