package docker

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

func goodChecker() CheckerSpec {
	return CheckerSpec{Name: "dojo-m-c", Image: "dojo-checker:local", Network: "dojo-m-c", Keys: "dojo-m-c-keys",
		Evidence: sevenVolumes("dojo-m-1"), Labels: map[string]string{"dojo.scope": "s"}}
}

// checkerGolden is R73's checker and nothing else: read-only root, the keys volume, tmpfs on /run,
// /run/sshd (mode 755, PR 4) and /tmp, CapDrop ALL plus five, no-new-privileges, 256 MiB with equal swap,
// 64 pids, 1 CPU, and the seven volumes read-only with NoCopy under /evidence.
const checkerGolden = `{"Image":"dojo-checker:local","Labels":{"dojo.scope":"s"},
"HostConfig":{"NetworkMode":"dojo-m-c","ReadonlyRootfs":true,"CapDrop":["ALL"],
"CapAdd":["SETUID","SETGID","SYS_CHROOT","NET_BIND_SERVICE","DAC_READ_SEARCH"],"SecurityOpt":["no-new-privileges"],
"Tmpfs":{"/run":"rw,nosuid,nodev,noexec","/run/sshd":"rw,nosuid,nodev,noexec,mode=755","/tmp":"rw,nosuid,nodev,noexec"},
"Mounts":[{"Type":"volume","Source":"dojo-m-c-keys","Target":"/usr/local/lib/dojo"},
{"Type":"volume","Source":"dojo-m-1-etc","Target":"/evidence/etc","ReadOnly":true,"VolumeOptions":{"NoCopy":true}},
{"Type":"volume","Source":"dojo-m-1-var","Target":"/evidence/var","ReadOnly":true,"VolumeOptions":{"NoCopy":true}},
{"Type":"volume","Source":"dojo-m-1-srv","Target":"/evidence/srv","ReadOnly":true,"VolumeOptions":{"NoCopy":true}},
{"Type":"volume","Source":"dojo-m-1-home","Target":"/evidence/home","ReadOnly":true,"VolumeOptions":{"NoCopy":true}},
{"Type":"volume","Source":"dojo-m-1-root","Target":"/evidence/root","ReadOnly":true,"VolumeOptions":{"NoCopy":true}},
{"Type":"volume","Source":"dojo-m-1-opt","Target":"/evidence/opt","ReadOnly":true,"VolumeOptions":{"NoCopy":true}},
{"Type":"volume","Source":"dojo-m-1-usr-local","Target":"/evidence/usr/local","ReadOnly":true,"VolumeOptions":{"NoCopy":true}}],
"PidsLimit":64,"Memory":268435456,"MemorySwap":268435456,"NanoCpus":1000000000}}`

func TestCheckerCreateIsR73(t *testing.T) {
	c, got := fake(t, 201, `{"Id":"c9"}`)
	id, err := c.CheckerCreate(context.Background(), goodChecker())
	if err != nil || id != "c9" {
		t.Fatalf("CheckerCreate = %q, %v", id, err)
	}
	if len(*got) != 1 || (*got)[0].method != "POST" || (*got)[0].uri != "/v1.44/containers/create?name=dojo-m-c" {
		t.Fatalf("requests = %+v", *got)
	}
	var a, b any
	if err := json.Unmarshal([]byte((*got)[0].body), &a); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(checkerGolden), &b); err != nil {
		t.Fatal(err)
	}
	aj, _ := json.Marshal(a)
	bj, _ := json.Marshal(b)
	if string(aj) != string(bj) {
		t.Fatalf("body = %s\nwant   %s", aj, bj)
	}
}

func TestCheckerCreateRefuses(t *testing.T) {
	c, got := fake(t, 201, `{"Id":"c9"}`)
	bad := map[string]func(*CheckerSpec){
		"name host":        func(s *CheckerSpec) { s.Name = "host" },
		"net bridge":       func(s *CheckerSpec) { s.Network = "bridge" },
		"net compose":      func(s *CheckerSpec) { s.Network = "dojo-it-api" },
		"image bad":        func(s *CheckerSpec) { s.Image = "a/../b" },
		"keys compose":     func(s *CheckerSpec) { s.Keys = "dojo-it-db-data" },
		"keys bind":        func(s *CheckerSpec) { s.Keys = "/var/run/docker.sock" },
		"evidence bind":    func(s *CheckerSpec) { s.Evidence[0].Name = "/etc" },
		"evidence compose": func(s *CheckerSpec) { s.Evidence[0].Name = "dojo-it-db-data" },
		"evidence keys":    func(s *CheckerSpec) { s.Evidence[0].Name = s.Keys },
		"path outside":     func(s *CheckerSpec) { s.Evidence[0].Path = "/proc" },
		"path twice":       func(s *CheckerSpec) { s.Evidence[1].Path = "/etc" },
		"six volumes":      func(s *CheckerSpec) { s.Evidence = s.Evidence[:6] },
		"no scope":         func(s *CheckerSpec) { delete(s.Labels, "dojo.scope") },
	}
	for name, mut := range bad {
		s := goodChecker()
		mut(&s)
		if _, err := c.CheckerCreate(context.Background(), s); !errors.Is(err, ErrInvalid) {
			t.Errorf("CheckerCreate(%s) = %v", name, err)
		}
	}
	if len(*got) != 0 {
		t.Errorf("%d requests reached the daemon", len(*got))
	}
}
