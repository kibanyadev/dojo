package accounts

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestParsePasswd(t *testing.T) {
	got, err := ParsePasswd([]byte("# comment\n\nroot:x:0:0:root:/root:/bin/bash\nbob:x:1000:1000:Bob,,,:/home/bob:/bin/sh\nbob:x:5:5::/tmp:/bin/false\nnobody:x:65534:65534::/:/usr/sbin/nologin"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]User{
		"root":   {UID: 0, GID: 0, Home: "/root", Shell: "/bin/bash"},
		"bob":    {UID: 1000, GID: 1000, Home: "/home/bob", Shell: "/bin/sh"},
		"nobody": {UID: 65534, GID: 65534, Home: "/", Shell: "/usr/sbin/nologin"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestParseGroup(t *testing.T) {
	got, err := ParseGroup([]byte("lp:x:7:\nfinance:x:1001:bob,,amy\nfinance:x:9:eve\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Group{"lp": {GID: 7}, "finance": {GID: 1001, Members: []string{"bob", "amy"}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestParseShadow(t *testing.T) {
	in := "root:*:19000:0:99999:7:::\nbob:$6$HASHMARK$abc:19000:0:99999:7:::\namy:!$6$HASHMARK:19000::::::\neve::19000::::::\nbob:!:1::::::\n"
	got, err := ParseShadow([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"root": true, "bob": false, "amy": true, "eve": false}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestMalformed(t *testing.T) {
	long := "bob:x:1:1::/home/bob:" + strings.Repeat("a", MaxLineBytes)
	many := strings.Repeat("a:x:1:1::/:/bin/sh\n", MaxLines+1)
	for _, tc := range []struct {
		name, in string
		parse    func([]byte) error
	}{
		{"passwd few fields", "bob:x:1:1::/home/bob\n", passwd},
		{"passwd many fields", "bob:x:1:1::/home/bob:/bin/sh:extra\n", passwd},
		{"passwd empty name", ":x:1:1::/:/bin/sh\n", passwd},
		{"passwd space name", " bob:x:1:1::/:/bin/sh\n", passwd},
		{"passwd indented comment", " # x\n", passwd},
		{"passwd nis line", "+::::::\n", passwd},
		{"passwd NUL", "bob:x:1:1::/:/bin/sh\x00\n", passwd},
		{"passwd uid -1", "bob:x:4294967295:1::/:/bin/sh\n", passwd},
		{"passwd uid huge", "bob:x:99999999999:1::/:/bin/sh\n", passwd},
		{"passwd uid sign", "bob:x:+1:1::/:/bin/sh\n", passwd},
		{"passwd uid empty", "bob:x::1::/:/bin/sh\n", passwd},
		{"passwd gid hex", "bob:x:1:0x10::/:/bin/sh\n", passwd},
		{"passwd long line", long, passwd},
		{"passwd many lines", many, passwd},
		{"group few fields", "lp:x:7\n", group},
		{"group gid", "lp:x:-7:\n", group},
		{"group NUL", "lp:x:7:bo\x00b\n", group},
		{"shadow few fields", "bob:!:1\n", shadow},
		{"shadow ctl name", "b\x01ob:!:1::::::\n", shadow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.parse([]byte(tc.in)); !errors.Is(err, ErrMalformed) {
				t.Fatalf("err %v, want ErrMalformed", err)
			}
		})
	}
}

func TestLimitsAccepted(t *testing.T) {
	line := "bob:x:4294967294:0::/:" + strings.Repeat("a", MaxLineBytes-len("bob:x:4294967294:0::/:"))
	if err := passwd([]byte(line + "\n" + strings.Repeat("\n", MaxLines-1))); err != nil {
		t.Fatalf("a file at the limits: %v", err)
	}
}

func TestShadowErrorCarriesNoField(t *testing.T) {
	_, err := ParseShadow([]byte("bob:$6$HASHMARK:1\n"))
	if err == nil || strings.Contains(err.Error(), "HASHMARK") || strings.Contains(err.Error(), "bob") {
		t.Fatalf("err %v", err)
	}
}

func passwd(b []byte) error { _, err := ParsePasswd(b); return err }
func group(b []byte) error  { _, err := ParseGroup(b); return err }
func shadow(b []byte) error { _, err := ParseShadow(b); return err }

func FuzzParse(f *testing.F) {
	for _, s := range []string{
		"root:x:0:0:root:/root:/bin/bash\n",
		"lp:x:7:a,b\n",
		"bob:!$6$x:1::::::\n",
		"#\n\n:::\n",
		"a:b:4294967295:c\x00\n",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		in := bytes.Clone(b)
		pw, err := ParsePasswd(b)
		check(t, err, len(pw))
		for name := range pw {
			if !validName(name) {
				t.Fatalf("passwd name %q", name)
			}
		}
		gr, err := ParseGroup(b)
		check(t, err, len(gr))
		for name, g := range gr {
			if !validName(name) {
				t.Fatalf("group name %q", name)
			}
			for _, m := range g.Members {
				if m == "" {
					t.Fatal("empty member")
				}
			}
		}
		sh, err := ParseShadow(b)
		check(t, err, len(sh))
		if !bytes.Equal(b, in) {
			t.Fatal("a parser changed its input")
		}
	})
}

func check(t *testing.T, err error, n int) {
	t.Helper()
	if err != nil && (!errors.Is(err, ErrMalformed) || n != 0) {
		t.Fatalf("err %v with %d entries", err, n)
	}
}
