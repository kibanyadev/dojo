package control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// MaxFileSize bounds WriteFile data.
const MaxFileSize = 16 << 10

const writeFileTimeout = 15 * time.Second

// writablePaths are the only files WriteFile touches; the command is built from these and the mode, never
// from caller text.
var writablePaths = map[string]string{
	"/usr/local/lib/dojo/learner.pub": "/usr/local/lib/dojo",
}

var writableModes = map[os.FileMode]bool{0o644: true, 0o600: true}

// WriteFile replaces path on the machine with data, owned root:root with mode: the data goes on stdin to a
// fixed command that writes a temp file in the same directory and renames it over path (atomic).
func (c *Client) WriteFile(ctx context.Context, addr, machineID, path string, data []byte, mode os.FileMode) error {
	dir, ok := writablePaths[path]
	if !ok {
		return fmt.Errorf("control: path %q is not writable", path)
	}
	if !writableModes[mode] {
		return fmt.Errorf("control: mode %o is not allowed", mode)
	}
	if len(data) > MaxFileSize {
		return fmt.Errorf("control: file is %d bytes, max %d", len(data), MaxFileSize)
	}
	cmd := fmt.Sprintf(`set -e; umask 077; t=$(mktemp -p %[1]s .tmp.XXXXXX); trap 'rm -f "$t"' EXIT; `+
		`cat > "$t"; chown 0:0 "$t"; chmod %[2]o "$t"; mv -f "$t" %[3]s`, dir, mode, path)
	res, err := c.tailRun(ctx, addr, machineID, cmd, data, writeFileTimeout)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return errors.New("control: write file failed")
	}
	return nil
}
