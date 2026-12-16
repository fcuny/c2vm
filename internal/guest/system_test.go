package guest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFindSystemInit(t *testing.T) {
	// Laid out like Fedora: /sbin and /usr/sbin/init are relative links.
	fedora := func(t *testing.T, root string) {
		mkdir(t, root, "usr/lib/systemd")
		mkdir(t, root, "usr/sbin")
		writeFile(t, root, "usr/lib/systemd/systemd", 0755)
		symlink(t, root, "../lib/systemd/systemd", "usr/sbin/init")
		symlink(t, root, "usr/sbin", "sbin")
	}
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, root string)
		want  string
	}{
		{"sbin/init", func(t *testing.T, root string) {
			mkdir(t, root, "sbin")
			writeFile(t, root, "sbin/init", 0755)
		}, "/sbin/init"},
		{"linked like fedora", fedora, "/sbin/init"},
		{"systemd only", func(t *testing.T, root string) {
			mkdir(t, root, "usr/lib/systemd")
			writeFile(t, root, "usr/lib/systemd/systemd", 0755)
		}, "/usr/lib/systemd/systemd"},
		{"sbin/init not executable", func(t *testing.T, root string) {
			mkdir(t, root, "sbin")
			writeFile(t, root, "sbin/init", 0644)
			mkdir(t, root, "usr/lib/systemd")
			writeFile(t, root, "usr/lib/systemd/systemd", 0755)
		}, "/usr/lib/systemd/systemd"},
		{"sbin/init a directory", func(t *testing.T, root string) {
			mkdir(t, root, "sbin/init")
			mkdir(t, root, "usr/lib/systemd")
			writeFile(t, root, "usr/lib/systemd/systemd", 0755)
		}, "/usr/lib/systemd/systemd"},
		{"sbin/init a dangling link", func(t *testing.T, root string) {
			mkdir(t, root, "sbin")
			symlink(t, root, "nowhere", "sbin/init")
			mkdir(t, root, "usr/lib/systemd")
			writeFile(t, root, "usr/lib/systemd/systemd", 0755)
		}, "/usr/lib/systemd/systemd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			tc.setup(t, root)
			got, err := FindSystemInit(root)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestFindSystemInitNone(t *testing.T) {
	root := t.TempDir()
	mkdir(t, root, "bin")
	writeFile(t, root, "bin/sh", 0755)
	_, err := FindSystemInit(root)
	if err == nil {
		t.Fatal("expected an error for an image without an init")
	}
	// The message names every path it tried.
	for _, path := range SystemInits {
		if !strings.Contains(err.Error(), path) {
			t.Errorf("%q doesn't name %s", err, path)
		}
	}
}

func mkdir(t *testing.T, root, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, root, name string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.WriteFile(path, nil, mode); err != nil {
		t.Fatal(err)
	}
	// Past the umask.
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func symlink(t *testing.T, root, target, name string) {
	t.Helper()
	if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
		t.Fatal(err)
	}
}
