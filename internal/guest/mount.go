package guest

import (
	"fmt"
	"os"

	securejoin "github.com/cyphar/filepath-securejoin"
)

// Mount is a directory of the host, shared with the VM with virtiofs,
// that init mounts before running the command.
type Mount struct {
	// Tag is the name the host gives the share, which virtiofs mounts
	// by.
	Tag string `json:"tag"`
	// Target is where to mount it, in the image.
	Target string `json:"target"`
	// ReadOnly mounts it read-only.
	ReadOnly bool `json:"read_only,omitempty"`
}

// MountTag is the tag of the i-th shared directory. Tags have to be
// unique, and Virtualization.framework limits them to 36 bytes.
func MountTag(i int) string {
	return fmt.Sprintf("c2vm%d", i)
}

// MakeMountPoint creates the directory target, in the filesystem at
// root, and returns its path with the symbolic links resolved, which is
// where to mount. os.MkdirAll alone fails on a link whose target doesn't
// exist, as on bootc images: /mnt is a link to var/mnt, which systemd
// only creates once it runs. Links resolve inside root.
func MakeMountPoint(root, target string) (string, error) {
	dir, err := securejoin.SecureJoin(root, target)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	return dir, nil
}
