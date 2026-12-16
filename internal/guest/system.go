package guest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// SystemInits are where init looks for the image's own init in system
// mode, in order: /sbin/init, which the kernel runs by default, then
// systemd's own path, for images that don't link it there.
var SystemInits = []string{"/sbin/init", "/usr/lib/systemd/systemd"}

// FindSystemInit returns the first of SystemInits that's an executable
// file in the filesystem at root. Symbolic links are followed from the
// real root, so an absolute one only resolves inside root when root is
// "/": init calls it once it has switched to the image.
func FindSystemInit(root string) (string, error) {
	for _, path := range SystemInits {
		fi, err := os.Stat(filepath.Join(root, path))
		if err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0111 != 0 {
			return path, nil
		}
	}
	return "", fmt.Errorf("the image has no init to boot in system mode: neither %s is an executable file", strings.Join(SystemInits, " nor "))
}
