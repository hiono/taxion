//go:build windows

package cli

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func windowsTestACL(t *testing.T, path string) string {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	return sd.String()
}

func TestWindowsWorkspaceDiffIgnoresUserPatchFormatting(t *testing.T) {
	config := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(config, []byte("[color]\n\tui = always\n[diff]\n\tinterHunkContext = 10\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	diff, err := workspaceFileDiff(context.Background(), "source.txt",
		workspaceFile{data: []byte("old first\npre-run private line\nold last\n"), mode: "100644"},
		workspaceFile{data: []byte("new first\npre-run private line\nnew last\n"), mode: "100644"}, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(diff, "\x1b") || strings.Contains(diff, "pre-run private line") {
		t.Fatalf("user formatting leaked color or unchanged context: %q", diff)
	}
	if !strings.Contains(diff, "+new first") || !strings.Contains(diff, "+new last") {
		t.Fatalf("changed lines were omitted: %q", diff)
	}
}

func TestWindowsWorkspaceSnapshotsPreserveInheritedACL(t *testing.T) {
	dir := testGitWorkspace(t)
	before := windowsTestACL(t, dir)
	reference, err := os.MkdirTemp("", "taxion-snapshot-reference-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(reference)
	expected := windowsTestACL(t, reference)
	baseline, err := captureWorkspaceBaseline(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if actual := windowsTestACL(t, baseline.snapshot); actual != expected {
		t.Error("snapshot ACL differs from the OS-inherited ACL of a standard temporary directory")
	}
	if err := baseline.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(baseline.snapshot); !os.IsNotExist(err) {
		t.Fatalf("snapshot was not reclaimed by the current user: %v", err)
	}
	if after := windowsTestACL(t, dir); after != before {
		t.Error("workspace ACL was changed")
	}
}

func TestWindowsWorkspaceJunctionAndHardlinkBoundaries(t *testing.T) {
	dir := testGitWorkspace(t)
	outside := t.TempDir()
	before := map[string]string{}
	for _, path := range []string{dir, outside, filepath.Dir(dir), os.TempDir()} {
		before[path] = windowsTestACL(t, path)
	}
	target := filepath.Join(outside, "outside.txt")
	const content = "approved synthetic hardlink content\n"
	if err := os.WriteFile(target, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	junction := filepath.Join(dir, "junction")
	command := exec.Command("cmd.exe", "/c", "mklink", "/J", junction, outside)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("create owned directory junction: %v: %s", err, output)
	}
	alias := filepath.Join(dir, "hardlink.txt")
	if err := os.Link(target, alias); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	oid, err := workspaceGit(ctx, dir, false, "rev-parse", "HEAD:tracked.txt")
	if err != nil {
		t.Fatal(err)
	}
	testGit(t, dir, "update-index", "--add", "--cacheinfo", "100644,"+strings.TrimSpace(oid)+",junction/outside.txt")
	testGit(t, dir, "add", "hardlink.txt")
	root, err := openWorkspaceRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	f, exists, err := readWorkspaceFile(ctx, root, "junction/outside.txt", false, true)
	if err != nil || exists || len(f.data) != 0 {
		t.Fatalf("outside junction child was read: exists=%t err=%v", exists, err)
	}
	if err := validateLocalReviewSources(ctx, dir, []string{"junction/outside.txt"}); err == nil {
		t.Fatal("selected junction child was accepted")
	}
	f, exists, err = readWorkspaceFile(ctx, root, "junction", false, false)
	junctionInfo, statErr := os.Lstat(junction)
	if statErr != nil {
		t.Fatal(statErr)
	}
	if junctionInfo.Mode()&os.ModeSymlink != 0 {
		if err != nil || !exists || f.mode != "120000" || strings.Contains(string(f.data), content) {
			t.Fatalf("symlink-classified junction was not represented as a link: exists=%t mode=%s err=%v", exists, f.mode, err)
		}
	} else if junctionInfo.Mode()&os.ModeIrregular != 0 {
		if err == nil || !strings.Contains(err.Error(), "unsupported file type") || exists || len(f.data) != 0 {
			t.Fatalf("irregular junction leaf was not refused: exists=%t err=%v", exists, err)
		}
	} else {
		t.Fatalf("junction unexpectedly classified as an ordinary file: %s", junctionInfo.Mode())
	}
	t.Log("junction child/selected child refused; leaf follows standard Go type classification, never target contents")
	f, exists, err = readWorkspaceFile(ctx, root, "hardlink.txt", false, true)
	if err != nil || !exists || f.mode != "100644" || string(f.data) != content {
		t.Fatalf("approved regular hardlink read failed: exists=%t mode=%s err=%v", exists, f.mode, err)
	}
	if err := validateLocalReviewSources(ctx, dir, []string{"hardlink.txt"}); err != nil {
		t.Fatalf("explicitly selected regular hardlink was rejected: %v", err)
	}
	files, err := snapshotWorkspace(ctx, dir, map[string]bool{"junction/outside.txt": false, "hardlink.txt": false}, t.TempDir())
	if err != nil || files["junction/outside.txt"].mode != "" || files["hardlink.txt"].mode != "100644" {
		t.Fatalf("snapshot alias boundary failed: %v", err)
	}
	if err := os.Remove(junction); err != nil {
		t.Fatalf("ordinary-user junction removal: %v", err)
	}
	if err := os.Remove(alias); err != nil {
		t.Fatalf("ordinary-user hardlink removal: %v", err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != content {
		t.Fatalf("target changed during read/alias cleanup: %v", err)
	}
	for path, acl := range before {
		if after := windowsTestACL(t, path); after != acl {
			t.Error("fixture, target or parent ACL was changed")
		}
	}
	t.Log("approved regular hardlink read; target bytes/fixture-parent ACL unchanged; current-user alias removal succeeded")
}

func TestWindowsWorkspaceAncestorRenameWhileRootHeld(t *testing.T) {
	dir := testGitWorkspace(t)
	root, err := openWorkspaceRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	parent := filepath.Dir(dir)
	moved := parent + "-moved"
	if err := os.Rename(parent, moved); err == nil {
		if err := os.Rename(moved, parent); err != nil {
			t.Fatalf("restore owned ancestor: %v", err)
		}
		t.Fatal("ancestor rename succeeded while the path-based workspace handle was held")
	}
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(parent, moved); err != nil {
		t.Fatalf("ancestor remains locked after root Close: %v", err)
	}
	if err := os.Rename(moved, parent); err != nil {
		t.Fatalf("restore owned ancestor after ordinary-user rename: %v", err)
	}
	t.Log("held root prevented ancestor rename; Close released it for ordinary-user rename/restoration")
}
