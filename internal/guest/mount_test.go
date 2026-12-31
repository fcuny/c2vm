package guest

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestMakeMountPoint(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(t *testing.T, root string)
		target string
		want   string
	}{
		{"existing", func(t *testing.T, root string) {
			mkdir(t, root, "srv/data")
		}, "/srv/data", "srv/data"},
		{"missing", func(t *testing.T, root string) {}, "/srv/data", "srv/data"},
		{"relative link", func(t *testing.T, root string) {
			mkdir(t, root, "usr/sbin")
			symlink(t, root, "usr/sbin", "sbin")
		}, "/sbin/data", "usr/sbin/data"},
		{"absolute link", func(t *testing.T, root string) {
			mkdir(t, root, "var/data")
			symlink(t, root, "/var/data", "data")
		}, "/data/share", "var/data/share"},
		{"dangling relative link", func(t *testing.T, root string) {
			symlink(t, root, "var/mnt", "mnt")
		}, "/mnt/share", "var/mnt/share"},
		{"dangling absolute link", func(t *testing.T, root string) {
			symlink(t, root, "/var/mnt", "mnt")
		}, "/mnt/share", "var/mnt/share"},
		{"dangling link as the target", func(t *testing.T, root string) {
			symlink(t, root, "var/mnt", "mnt")
		}, "/mnt", "var/mnt"},
		{"dangling link to a dangling link", func(t *testing.T, root string) {
			symlink(t, root, "mnt", "media")
			symlink(t, root, "var/mnt", "mnt")
		}, "/media/share", "var/mnt/share"},
		{"dangling link to a parent", func(t *testing.T, root string) {
			mkdir(t, root, "usr")
			symlink(t, root, "../var/usrlocal", "usr/local")
		}, "/usr/local/share", "var/usrlocal/share"},
		{"dangling link above the root", func(t *testing.T, root string) {
			symlink(t, root, "../../var/mnt", "mnt")
		}, "/mnt/share", "var/mnt/share"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tc.setup(t, root)
			got, err := MakeMountPoint(root, tc.target)
			if err != nil {
				t.Fatal(err)
			}
			if want := filepath.Join(root, tc.want); got != want {
				t.Errorf("got %s, want %s", got, want)
			}
			// Lstat: the path has no link left to follow.
			if fi, err := os.Lstat(got); err != nil || !fi.IsDir() {
				t.Errorf("%s isn't a directory (%v)", got, err)
			}
		})
	}
}

func TestMakeMountPointFails(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(t *testing.T, root string)
		target string
		want   error
	}{
		{"looping links", func(t *testing.T, root string) {
			symlink(t, root, "b", "a")
			symlink(t, root, "a", "b")
		}, "/a/share", syscall.ELOOP},
		{"file", func(t *testing.T, root string) {
			writeFile(t, root, "file", 0644)
		}, "/file", syscall.ENOTDIR},
		{"under a file", func(t *testing.T, root string) {
			writeFile(t, root, "file", 0644)
		}, "/file/share", syscall.ENOTDIR},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tc.setup(t, root)
			if got, err := MakeMountPoint(root, tc.target); !errors.Is(err, tc.want) {
				t.Errorf("got %q, %v, want %v", got, err, tc.want)
			}
		})
	}
}
