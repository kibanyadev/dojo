package drop

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestDropEveryThread builds a static helper (AllThreadsSyscall refuses a cgo or -race binary), runs it as
// root and asserts uid, gid, groups and capabilities on every thread after the drop.
func TestDropEveryThread(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root: run make test-dojo-check")
	}
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "dropper")
	build := exec.Command("go", "build", "-o", bin, "./testdata/dropper")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(tmp, "shadow")
	if err := os.WriteFile(secret, []byte("x"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(secret, 0, 42); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(bin, secret, tmp).Output()
	if err != nil {
		t.Fatalf("dropper: %v", err)
	}
	var r struct {
		Threads []map[string]string `json:"threads"`
		Read    string              `json:"read"`
		Write   string              `json:"write"`
		DropErr string              `json:"drop_err"`
		Spawned int                 `json:"spawned"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if r.DropErr != "" {
		t.Fatalf("drop: %s", r.DropErr)
	}
	if len(r.Threads) <= r.Spawned {
		t.Fatalf("saw %d threads, want more than the %d locked ones", len(r.Threads), r.Spawned)
	}
	want := map[string]string{
		"Uid": "65534\t65534\t65534\t65534", "Gid": "65534\t65534\t65534\t65534", "Groups": "",
		"CapEff": "0000000000000004", "CapPrm": "0000000000000004", "CapInh": "0000000000000000",
		"CapAmb": "0000000000000000", "NoNewPrivs": "1",
	}
	for i, th := range r.Threads {
		for k, v := range want {
			if th[k] != v {
				t.Errorf("thread %d (%s): %s = %q, want %q", i, th["Pid"], k, th[k], v)
			}
		}
	}
	if r.Read != "ok" {
		t.Errorf("read of a 0640 0:42 file = %s, want ok through DAC_READ_SEARCH", r.Read)
	}
	if r.Write == "ok" {
		t.Error("write into a root 0755 directory succeeded after the drop")
	}
}
