//go:build !linux && !windows

package cli

import (
	"bufio"
	"context"
	"errors"
	"os"
)

func readPlannerFormLine(ctx context.Context, input *bufio.Reader, file *os.File) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", errors.New("native form input is unavailable on this operating system")
	}
	return input.ReadString('\n')
}
