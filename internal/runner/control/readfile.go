package control

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const readFileTimeout = 15 * time.Second

// readablePaths are the only files ReadFile prints; the command is built from these, never from caller text.
var readablePaths = map[string]bool{
	"/usr/local/lib/dojo/learner.pub": true,
}

// ReadFile returns the content of an allowlisted path on the machine, at most MaxFileSize bytes: a fixed
// command refuses a larger file, so the answer is an error, never a silent cut.
func (c *Client) ReadFile(ctx context.Context, addr, machineID, path string) ([]byte, error) {
	if !readablePaths[path] {
		return nil, fmt.Errorf("control: path %q is not readable", path)
	}
	res, err := c.tailRun(ctx, addr, machineID, fmt.Sprintf(`set -e; test "$(wc -c < %[2]s)" -le %[1]d; cat %[2]s`, MaxFileSize, path), nil, readFileTimeout)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, errors.New("control: read file failed (missing, unreadable or over the size limit)")
	}
	return res.Output, nil
}
