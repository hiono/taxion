//go:build windows

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

func openWorkspaceRoot(directory string) (*os.File, error) {
	directory, err := filepath.Abs(directory)
	if err != nil {
		return nil, err
	}
	name, err := windows.UTF16PtrFromString(directory)
	if err != nil {
		return nil, err
	}
	// os.Root bounds file reads, but external Git/provider cwd needs a path.
	// Without delete sharing, that root cannot be replaced until Close.
	handle, err := windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	root := os.NewFile(uintptr(handle), directory)
	info, err := root.Stat()
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		root.Close()
		if err != nil {
			return nil, err
		}
		return nil, errors.New("workspace root must be a real directory")
	}
	return root, nil
}

func workspaceRootDirectory(root *os.File) string {
	return root.Name()
}

func readWorkspaceFile(ctx context.Context, root *os.File, path string, submodule, reviewSource bool) (workspaceFile, bool, error) {
	if !filepath.IsLocal(path) || strings.Contains(path, `\`) {
		return workspaceFile{}, false, errors.New("invalid workspace path")
	}
	parts := strings.Split(path, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return workspaceFile{}, false, errors.New("invalid workspace path")
		}
	}
	bounded, err := os.OpenRoot(root.Name())
	if err != nil {
		return workspaceFile{}, false, err
	}
	defer bounded.Close()
	for i := 1; i < len(parts); i++ {
		info, err := bounded.Lstat(strings.Join(parts[:i], "/"))
		if errors.Is(err, os.ErrNotExist) {
			return workspaceFile{}, false, nil
		}
		if err != nil {
			return workspaceFile{}, false, err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return workspaceFile{}, false, nil
		}
	}
	file, err := bounded.OpenFile(path, os.O_RDONLY|windows.O_FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if errors.Is(err, os.ErrNotExist) {
		return workspaceFile{}, false, nil
	}
	if err != nil {
		return workspaceFile{}, false, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return workspaceFile{}, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := bounded.Readlink(path)
		if err != nil {
			return workspaceFile{}, false, err
		}
		f, err := snapshotData(strings.NewReader(target), "120000")
		return f, true, err
	}
	if info.IsDir() && submodule {
		locked, err := openWorkspaceRoot(file.Name())
		if err != nil {
			return workspaceFile{}, false, err
		}
		defer locked.Close()
		lockedInfo, err := locked.Stat()
		if err != nil {
			return workspaceFile{}, false, err
		}
		if !os.SameFile(info, lockedInfo) {
			return workspaceFile{}, false, errors.New("submodule directory changed during inspection")
		}
		subRoot, err := os.OpenRoot(locked.Name())
		if err != nil {
			return workspaceFile{}, false, err
		}
		defer subRoot.Close()
		gitInfo, err := subRoot.Lstat(".git")
		if errors.Is(err, os.ErrNotExist) {
			f, err := snapshotData(strings.NewReader("uninitialized"), "160000")
			return f, true, err
		}
		if err != nil {
			return workspaceFile{}, false, err
		}
		if gitInfo.Mode()&os.ModeSymlink != 0 {
			return workspaceFile{}, false, errors.New("submodule .git is a symlink")
		}
		commit, err := workspaceGit(ctx, locked.Name(), false, "rev-parse", "--verify", "HEAD")
		if err != nil {
			return workspaceFile{}, false, fmt.Errorf("read submodule HEAD: %w", err)
		}
		f, err := snapshotData(strings.NewReader(strings.TrimSpace(commit)), "160000")
		return f, true, err
	}
	if !info.Mode().IsRegular() {
		return workspaceFile{}, false, fmt.Errorf("unsupported file type: %s", info.Mode())
	}
	if reviewSource {
		f, err := snapshotReviewData(file, "100644")
		return f, true, err
	}
	f, err := snapshotData(file, "100644")
	return f, true, err
}

func diffWorkspaceBytes(ctx context.Context, old, now []byte, _, _ bool) (result string, resultErr error) {
	directory, err := os.MkdirTemp("", "taxion-diff-")
	if err != nil {
		return "", err
	}
	defer func() { resultErr = errors.Join(resultErr, os.RemoveAll(directory)) }()
	a, b := filepath.Join(directory, "old"), filepath.Join(directory, "new")
	if err := os.WriteFile(a, old, 0600); err != nil {
		return "", err
	}
	if err := os.WriteFile(b, now, 0600); err != nil {
		return "", err
	}
	command := exec.CommandContext(ctx, "git", "-c", "core.attributesFile="+os.DevNull, "-c", "core.autocrlf=false",
		"diff", "--no-index", "--no-ext-diff", "--no-textconv", "--no-color", "--unified=0", "--inter-hunk-context=0", "--", a, b)
	command.Dir = directory
	command.Env = workspaceGitEnvironment()
	var output, stderr limitedGitOutput
	command.Stdout, command.Stderr = &output, &stderr
	err = command.Run()
	if output.exceeded || stderr.exceeded {
		return "", errors.New("Git output exceeds the input size limit")
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	var exit *exec.ExitError
	if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1 && stderr.buffer.Len() == 0) {
		return "", err
	}
	return output.buffer.String(), nil
}
