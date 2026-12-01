package main

import (
	"flag"
	"fmt"
	"io"
	"path/filepath"

	"github.com/kibanyadev/dojo/internal/runnerapi"
)

// certs is the one-off runner-certs job (technical design 3.11): it needs root to chown. The
// volumes mount at <dir>/api (runner-tls-api) and <dir>/runner (runner-secrets).
func certs(args []string, out io.Writer, chown func(string, int, int) error) error {
	fs := flag.NewFlagSet("certs", flag.ContinueOnError)
	dir := fs.String("dir", "", "directory holding the api/ and runner/ volumes")
	apiUID := fs.Int("api-uid", 65532, "uid that owns the API's files")
	runnerUID := fs.Int("runner-uid", 0, "uid that owns the runner's files")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dir == "" || fs.NArg() != 0 {
		return fmt.Errorf("usage: dojo-runner certs -dir DIR [-api-uid N] [-runner-uid N]")
	}
	res, err := runnerapi.Generate(runnerapi.CertOptions{
		APIDir: filepath.Join(*dir, "api"), RunnerDir: filepath.Join(*dir, "runner"),
		APIUID: *apiUID, RunnerUID: *runnerUID, Chown: chown,
	})
	if err != nil {
		return err
	}
	if res.SecretsReset {
		_, _ = fmt.Fprintln(out, "WARNING: the control key or host seed was regenerated: recreate running machines")
	}
	switch {
	case res.Renewed:
		_, _ = fmt.Fprintln(out, "Runner certificates renewed: run docker compose restart api runner")
	case res.Wrote:
		_, _ = fmt.Fprintln(out, "Runner certificates created")
	default:
		_, _ = fmt.Fprintln(out, "Runner certificates are valid; nothing to do")
	}
	return nil
}
