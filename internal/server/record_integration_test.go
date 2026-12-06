//go:build integration

package server_test

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The track record routes (design 3.13, R63, R64, R69, PR 17).

type recordBody struct {
	Shared  bool    `json:"shared"`
	Name    *string `json:"name"`
	URL     string  `json:"url"`
	Entries []struct {
		Kind, Ref, Label string
		Shown            *bool
	} `json:"entries"`
}

func recordOf(t *testing.T, out string) recordBody {
	t.Helper()
	var r recordBody
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("record body %q: %v", out, err)
	}
	return r
}

func entryRefs(r recordBody) string {
	var s []string
	for _, e := range r.Entries {
		s = append(s, e.Kind+":"+e.Ref+":"+e.Label)
	}
	return strings.Join(s, ",")
}

func edgeGet(t *testing.T, path string) (*http.Response, string) {
	t.Helper()
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Get(edgeURL(t) + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func tokenOf(t *testing.T, url string) string {
	t.Helper()
	i := strings.LastIndex(url, "/r/")
	if i < 0 || len(url)-i-3 != 43 {
		t.Fatalf("share url %q", url)
	}
	return url[i+3:]
}

func recordFixtureRows(t *testing.T) map[string]labUser {
	t.Helper()
	us := examUsers(t, "ada", "bob")
	passTickets(t)
	setProgress(t, "foundations/a", "passed", "")
	setProgress(t, "foundations/b", "passed", "")
	publishedAttempt(t, "passed", "NULL")
	return us
}

func TestRecordSharingAndPublicViewIntegration(t *testing.T) {
	us := recordFixtureRows(t)
	ada, bob := us["ada"], us["bob"]

	code, out := ada.exam(http.MethodGet, "/v1/record", nil)
	r := recordOf(t, out)
	if code != 200 || r.Shared || r.Name != nil ||
		entryRefs(r) != "role:foundations:practice,role:support-l1:verified,item:foundations/b:practice,item:foundations/a:practice,item:support-l1/c:practice" {
		t.Fatalf("private record: %d %s", code, out)
	}
	for _, e := range r.Entries {
		if e.Kind == "item" && (e.Shown == nil || *e.Shown) {
			t.Fatalf("an item is shown by default: %s", out)
		}
	}

	code, out = ada.exam(http.MethodPut, "/v1/record/share", map[string]any{"shared": true})
	tok := tokenOf(t, recordOf(t, out).URL)
	if code != 200 {
		t.Fatalf("share: %d %s", code, out)
	}
	if got := dbq(t, "SELECT record_shared||'/'||(record_token_hash = sha256(convert_to('"+tok+"', 'UTF8')))||'/'||(record_name IS NULL) FROM learners WHERE github_id = 1001"); got != "true/true/true" {
		t.Fatalf("learner row: %s", got)
	}

	resp, body := edgeGet(t, "/v1/records/"+tok)
	pub := recordOf(t, body)
	if resp.StatusCode != 200 || pub.Name != nil || strings.Contains(body, `"name"`) || entryRefs(pub) != "role:foundations:practice,role:support-l1:verified" ||
		resp.Header.Get("X-Robots-Tag") != "noindex" || resp.Header.Get("Referrer-Policy") != "no-referrer" || strings.Contains(body, "shown") {
		t.Fatalf("public record: %d %s %v", resp.StatusCode, body, resp.Header)
	}

	resp, body = edgeGet(t, "/r/"+tok)
	if resp.StatusCode != 200 || !strings.Contains(body, `id="root"`) || resp.Header.Get("X-Robots-Tag") != "noindex" ||
		resp.Header.Get("Referrer-Policy") != "no-referrer" || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("/r/<token>: %d %v", resp.StatusCode, resp.Header)
	}

	// An item is shown only when the learner passed it; bob passed nothing.
	if code, out = ada.exam(http.MethodPut, "/v1/record/items/foundations/b", map[string]any{"shown": true}); code != 200 {
		t.Fatalf("show: %d %s", code, out)
	}
	if code, _ = ada.exam(http.MethodPut, "/v1/record/items/foundations/q", map[string]any{"shown": true}); code != 404 {
		t.Fatalf("a quiz: %d", code)
	}
	if code, _ = bob.exam(http.MethodPut, "/v1/record/items/foundations/b", map[string]any{"shown": true}); code != 404 {
		t.Fatalf("another learner's item: %d", code)
	}
	if n := dbq(t, "SELECT count(*) FROM record_items"); n != "1" {
		t.Fatalf("record_items rows: %s", n)
	}
	_, body = edgeGet(t, "/v1/records/"+tok)
	if got := entryRefs(recordOf(t, body)); got != "role:foundations:practice,role:support-l1:verified,item:foundations/b:practice" {
		t.Fatalf("shown item: %s", got)
	}

	// The name is opt-in: set, it shows; cleared, it is gone.
	if code, out = ada.exam(http.MethodPut, "/v1/record/name", map[string]any{"name": "  Ada Lovelace "}); code != 200 || !strings.Contains(out, `"Ada Lovelace"`) {
		t.Fatalf("name: %d %s", code, out)
	}
	if _, body = edgeGet(t, "/v1/records/"+tok); !strings.Contains(body, `"name":"Ada Lovelace"`) {
		t.Fatalf("public name: %s", body)
	}

	// Regenerate kills the old link; off kills the new one; the name stays stored but is not reachable.
	_, out = ada.exam(http.MethodPut, "/v1/record/share", map[string]any{"regenerate": true})
	tok2 := tokenOf(t, recordOf(t, out).URL)
	if resp, _ = edgeGet(t, "/v1/records/"+tok); resp.StatusCode != 404 {
		t.Fatalf("old token: %d", resp.StatusCode)
	}
	if resp, body = edgeGet(t, "/v1/records/"+tok2); resp.StatusCode != 200 || !strings.Contains(body, "Ada Lovelace") {
		t.Fatalf("new token: %d %s", resp.StatusCode, body)
	}
	if code, out = ada.exam(http.MethodPut, "/v1/record/share", map[string]any{"shared": false}); code != 200 || out != "{\"shared\":false}\n" {
		t.Fatalf("off: %d %s", code, out)
	}
	if resp, body = edgeGet(t, "/v1/records/"+tok2); resp.StatusCode != 404 || body != "{\"error\":\"not_found\"}\n" {
		t.Fatalf("after off: %d %s", resp.StatusCode, body)
	}
	if got := dbq(t, "SELECT record_shared||'/'||(record_token_hash IS NULL)||'/'||record_name FROM learners WHERE github_id = 1001"); got != "false/true/Ada Lovelace" {
		t.Fatalf("learner row after off: %s", got)
	}
}

func TestRecordNameRulesIntegration(t *testing.T) {
	ada := recordFixtureRows(t)["ada"]
	for name, v := range map[string]string{
		"41 characters": strings.Repeat("a", 41), "control": "a\u0000b", "bidi override": "a\u202eb", "bidi isolate": "a\u2066b", "line break": "a\nb", "line separator": "a\u2028b",
	} {
		code, out := ada.exam(http.MethodPut, "/v1/record/name", map[string]any{"name": v})
		if code != 400 || !strings.Contains(out, `"invalid_name"`) {
			t.Errorf("%s: %d %s", name, code, out)
		}
	}
	if got := dbq(t, "SELECT record_name IS NULL FROM learners WHERE github_id = 1001"); got != "t" {
		t.Fatalf("a refused name was stored: %s", got)
	}
	// The name is never filled from the login.
	if code, out := ada.exam(http.MethodGet, "/v1/record", nil); code != 200 || recordOf(t, out).Name != nil {
		t.Fatalf("default name: %d %s", code, out)
	}
	if code, out := ada.exam(http.MethodPut, "/v1/record/name", map[string]any{"name": strings.Repeat("é", 40)}); code != 200 {
		t.Fatalf("40 characters: %d %s", code, out)
	}
	if code, out := ada.exam(http.MethodPut, "/v1/record/name", map[string]any{"name": nil}); code != 200 || out != "{\"name\":null}\n" {
		t.Fatalf("clear: %d %s", code, out)
	}
	// The CHECK repeats the length, trim and control rules through SQL.
	rejects(t, "untrimmed", "UPDATE learners SET record_name = ' x' WHERE github_id = 1001", "learners_record_name_valid")
	rejects(t, "41 characters in SQL", "UPDATE learners SET record_name = repeat('a', 41) WHERE github_id = 1001", "learners_record_name_valid")
}

func TestMeExtraTimeAndExamOpenIntegration(t *testing.T) {
	ada := recordFixtureRows(t)["ada"]
	meOf := func() map[string]any {
		code, out := ada.exam(http.MethodGet, "/v1/me", nil)
		var m map[string]any
		if code != 200 || json.Unmarshal([]byte(out), &m) != nil {
			t.Fatalf("me: %d %s", code, out)
		}
		return m
	}
	if m := meOf(); m["extra_time"] != false || m["exam_open"] != false {
		t.Fatalf("defaults: %v", m)
	}
	if code, out := ada.exam(http.MethodPatch, "/v1/me", map[string]any{"extra_time": true}); code != 200 || !strings.Contains(out, `"extra_time":true`) {
		t.Fatalf("patch: %d %s", code, out)
	}
	asOwner(t, "DELETE FROM role_passes")
	asOwner(t, "DELETE FROM exam_attempts WHERE state = 'published'")
	preflightFor(t, ada)
	if m := meOf(); m["exam_open"] != false {
		t.Fatalf("a preflight attempt holds no machine: %v", m)
	}
	startExam(t, ada)
	if m := meOf(); m["exam_open"] != true || m["extra_time"] != true {
		t.Fatalf("preparing: %v", m)
	}
}

func TestPathPassedFromRolePassesIntegration(t *testing.T) {
	ada := recordFixtureRows(t)["ada"]
	code, out := ada.exam(http.MethodGet, "/v1/path", nil)
	var p struct {
		Roles []struct {
			Slug   string
			Passed bool
		}
	}
	if code != 200 || json.Unmarshal([]byte(out), &p) != nil {
		t.Fatalf("path: %d %s", code, out)
	}
	got := map[string]bool{}
	for _, r := range p.Roles {
		got[r.Slug] = r.Passed
	}
	if !got["foundations"] || !got["support-l1"] || got["systems-l2"] {
		t.Fatalf("passed: %v", got)
	}
	asOwner(t, "DELETE FROM role_passes")
	_, out = ada.exam(http.MethodGet, "/v1/path", nil)
	_ = json.Unmarshal([]byte(out), &p)
	for _, r := range p.Roles {
		if r.Slug == "support-l1" && r.Passed {
			t.Fatalf("tickets alone passed an exam role: %s", out)
		}
	}
}

func containerLogs(t *testing.T, service string) string {
	t.Helper()
	ids, err := exec.Command("docker", "ps", "-q", "--filter", "label=com.docker.compose.project="+composeProject(t),
		"--filter", "label=com.docker.compose.service="+service, "--filter", "label=com.docker.compose.container-number").Output()
	id := strings.TrimSpace(string(ids))
	if err != nil || id == "" {
		t.Fatalf("find %s container: %v %q", service, err, ids)
	}
	out, err := exec.Command("docker", "logs", id).CombinedOutput()
	if err != nil {
		t.Fatalf("docker logs %s: %v %s", service, err, out)
	}
	return string(out)
}

// R64: after a hit, a miss and a rate-limited request on both public paths, the token is in no log. It runs last in
// the file: it spends the per-IP budget of the public route.
func TestRecordTokenNeverReachesALogIntegration(t *testing.T) {
	ada := recordFixtureRows(t)["ada"]
	_, out := ada.exam(http.MethodPut, "/v1/record/share", map[string]any{"shared": true})
	tok := tokenOf(t, recordOf(t, out).URL)
	miss := strings.Repeat("m", 43)
	if resp, _ := edgeGet(t, "/r/"+tok); resp.StatusCode != 200 {
		t.Fatalf("page: %d", resp.StatusCode)
	}
	if resp, _ := edgeGet(t, "/v1/records/"+tok); resp.StatusCode != 200 {
		t.Fatalf("hit: %d", resp.StatusCode)
	}
	limited := false
	for i := 0; i < 70 && !limited; i++ {
		resp, _ := edgeGet(t, "/v1/records/"+miss)
		limited = resp.StatusCode == http.StatusTooManyRequests
	}
	if !limited {
		t.Fatal("the public route was never rate limited")
	}
	for _, svc := range []string{"api", "edge"} {
		logs := containerLogs(t, svc)
		if strings.Contains(logs, tok) || strings.Contains(logs, miss) {
			t.Fatalf("the %s log holds a token:\n%s", svc, logs)
		}
	}
}

// R64: while the API is unreachable the edge answers 502 and logs the failed proxy; that error log must not hold
// the token either. The API is not stopped (its published port would change for later tests): it leaves the edge's
// network and a stand-in with nothing listening takes the name `api`, so the proxy is refused at once.
func TestRecordTokenNeverReachesTheEdgeErrorLogIntegration(t *testing.T) {
	ada := recordFixtureRows(t)["ada"]
	_, out := ada.exam(http.MethodPut, "/v1/record/share", map[string]any{"shared": true})
	tok := tokenOf(t, recordOf(t, out).URL)
	id, network := apiContainerAndNetwork(t)
	image := edgeImage(t)
	docker := func(args ...string) string {
		t.Helper()
		o, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v %s", strings.Join(args, " "), err, o)
		}
		return strings.TrimSpace(string(o))
	}
	docker("network", "disconnect", network, id)
	standIn := ""
	t.Cleanup(func() {
		if standIn != "" {
			_ = exec.Command("docker", "rm", "-f", standIn).Run()
		}
		if o, err := exec.Command("docker", "network", "connect", "--alias", "api", network, id).CombinedOutput(); err != nil {
			t.Errorf("reconnect api: %v %s", err, o)
			return
		}
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if resp, _ := edgeGet(t, "/v1/health"); resp.StatusCode == 200 {
				return
			}
			time.Sleep(time.Second)
		}
		t.Error("api did not come back after reconnect")
	})
	standIn = docker("run", "-d", "--rm", "--label", "dojo.scope="+composeProject(t), "--network", network, "--network-alias", "api", "--label", "com.docker.compose.project=standin", "--entrypoint", "sleep", image, "120")
	for _, path := range []string{"/v1/records/" + tok, "/r/" + tok} {
		req, err := http.NewRequest(http.MethodGet, edgeURL(t)+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Referer", "http://example.test/r/"+tok)
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if path[1] == 'v' && resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("/v1/records/* with the API down: %d, want 502", resp.StatusCode)
		}
	}
	if lines := leakingLines(containerLogs(t, "edge"), tok); len(lines) > 0 {
		t.Fatalf("the edge log holds a token in: %s", strings.Join(lines, "; "))
	}
}

// leakingLines names (logger and message only, never the line) every JSON log line that holds a secret.
func leakingLines(logs string, secrets ...string) []string {
	var out []string
	for _, line := range strings.Split(logs, "\n") {
		for _, sec := range secrets {
			if !strings.Contains(line, sec) {
				continue
			}
			var l struct{ Logger, Msg string }
			_ = json.Unmarshal([]byte(line), &l)
			out = append(out, l.Logger+": "+l.Msg)
			break
		}
	}
	return out
}

func containerID(t *testing.T, service string) string {
	t.Helper()
	ids, err := exec.Command("docker", "ps", "-q", "--filter", "label=com.docker.compose.project="+composeProject(t),
		"--filter", "label=com.docker.compose.service="+service, "--filter", "label=com.docker.compose.container-number").Output()
	id := strings.TrimSpace(string(ids))
	if err != nil || id == "" {
		t.Fatalf("find %s container: %v %q", service, err, ids)
	}
	return id
}

func apiContainerAndNetwork(t *testing.T) (id, network string) {
	t.Helper()
	id = containerID(t, "api")
	network = composeProject(t) + "_default"
	nets, err := exec.Command("docker", "inspect", "-f", "{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}", id).Output()
	if err != nil || !strings.Contains(" "+string(nets), " "+network+" ") {
		t.Fatalf("api is not on %s: %v %q", network, err, nets)
	}
	return id, network
}

// R64: Caddy logs a failed proxy with the request URI and headers, from the error logger and from the reverse proxy's
// own logger, unless a handle_errors block takes the error. The AWS edge reuses this Caddyfile and may not keep that
// block, so the Caddyfile must hold on its own: a copy without it, behind an upstream that refuses and one that cuts
// a response short, still keeps the token out of every log line.
func TestRecordTokenNeverReachesTheEdgeLogWithoutErrorRoutesIntegration(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "caddy", "Caddyfile"))
	if err != nil {
		t.Fatal(err)
	}
	block := regexp.MustCompile(`(?s)\n\thandle_errors \{.*?\n\t\}\n`)
	if !block.Match(src) {
		t.Fatal("the Caddyfile has no handle_errors block to strip")
	}
	image := edgeImage(t)
	docker := func(args ...string) string {
		t.Helper()
		o, err := exec.Command("docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %s: %v %s", strings.Join(args, " "), err, o)
		}
		return strings.TrimSpace(string(o))
	}
	for _, mode := range []struct {
		name, line string
		debug      bool
	}{
		{"refused", `"logger":"http.log.error"`, false},
		{"aborted", `"msg":"aborting with incomplete response"`, false},
		{"debug", `"msg":"upstream roundtrip"`, true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "0.0.0.0:0")
			if err != nil {
				t.Fatal(err)
			}
			upstream := ln.Addr().(*net.TCPAddr).Port
			complete := mode.name == "debug"
			if mode.name == "refused" {
				ln.Close()
			} else {
				t.Cleanup(func() { ln.Close() })
				go func() {
					for {
						c, err := ln.Accept()
						if err != nil {
							return
						}
						go func() {
							defer c.Close()
							_ = c.SetDeadline(time.Now().Add(5 * time.Second))
							buf := make([]byte, 4096)
							_, _ = c.Read(buf)
							length := "1000"
							if complete {
								length = "3"
							}
							_, _ = c.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: " + length + "\r\nLocation: /r/" + strings.Repeat("l", 43) +
								"\r\nContent-Location: /v1/records/" + strings.Repeat("c", 43) + "\r\n\r\nabc"))
						}()
					}
				}()
			}
			conf := filepath.Join(t.TempDir(), "Caddyfile")
			body := strings.ReplaceAll(string(block.ReplaceAll(src, []byte("\n"))), "api:8080", "host.docker.internal:"+strconv.Itoa(upstream))
			if mode.debug {
				body = strings.Replace(body, "\tadmin off\n", "\tadmin off\n\tdebug\n", 1)
			}
			if err := os.WriteFile(conf, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			id := docker("create", "--rm", "--label", "dojo.scope="+composeProject(t), "--label", "com.docker.compose.project=throwaway", "-p", "127.0.0.1::8080", "--add-host", "host.docker.internal:host-gateway", image)
			t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", id).Run() })
			docker("cp", conf, id+":/etc/caddy/Caddyfile")
			docker("start", id)
			port := regexp.MustCompile(`:(\d+)\s*$`).FindStringSubmatch(docker("port", id, "8080/tcp"))
			if port == nil {
				t.Fatal("no published port")
			}
			tok, ref, loc, cloc := strings.Repeat("k", 43), strings.Repeat("f", 43), strings.Repeat("l", 43), strings.Repeat("c", 43)
			for _, path := range []string{"/v1/records/" + tok, "/r/" + tok} {
				deadline := time.Now().Add(20 * time.Second)
				for {
					req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:"+port[1]+path, nil)
					req.Header.Set("Referer", "http://example.test/r/"+ref)
					resp, err := http.DefaultClient.Do(req)
					if err == nil {
						_, _ = io.Copy(io.Discard, resp.Body)
						resp.Body.Close()
						break
					}
					if time.Now().After(deadline) {
						t.Fatal(err)
					}
					time.Sleep(200 * time.Millisecond)
				}
			}
			time.Sleep(500 * time.Millisecond)
			logs := docker("logs", id)
			if !strings.Contains(logs, mode.line) {
				t.Fatalf("no %s line, so this test proves nothing", mode.line)
			}
			if lines := leakingLines(logs, tok, ref, loc, cloc); len(lines) > 0 {
				t.Fatalf("the edge log holds a secret in: %s", strings.Join(lines, "; "))
			}
		})
	}
}

func edgeImage(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("docker", "inspect", "-f", "{{.Config.Image}}", containerID(t, "edge")).CombinedOutput()
	if err != nil {
		t.Fatalf("edge image: %v %s", err, out)
	}
	return strings.TrimSpace(string(out))
}
