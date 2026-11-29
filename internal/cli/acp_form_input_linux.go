//go:build linux

package cli

import (
	"bufio"
	"context"
	"errors"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

func readPlannerFormLine(ctx context.Context, input *bufio.Reader, file *os.File) (string, error) {
	raw, err := file.SyscallConn()
	if err != nil {
		return "", err
	}
	var line strings.Builder
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if input.Buffered() == 0 {
			var ready int
			var pollErr error
			if err := raw.Control(func(fd uintptr) {
				fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
				ready, pollErr = unix.Poll(fds, 100)
				if fds[0].Revents&unix.POLLNVAL != 0 {
					pollErr = errors.New("form input is unavailable")
				}
			}); err != nil {
				return "", err
			}
			if pollErr == unix.EINTR {
				continue
			}
			if pollErr != nil {
				return "", pollErr
			}
			if ready == 0 {
				continue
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
