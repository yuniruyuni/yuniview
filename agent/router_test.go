package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBackendOf(t *testing.T) {
	for line, want := range map[string]string{
		`127.0.0.1:1 [28/Nov/2026:20:46:16.021] web_in web_out/blue 0/0/0/3/3 200 843 - - ---- 1/1/0/0/0 0/0 "GET / HTTP/1.1"`:                           "web/blue",
		`127.0.0.1:1 [28/Nov/2026:20:46:16.021] web_in web_in/<NOSRV> -1/-1/-1/-1/0 503 217 - - SC-- 1/1/0/0/0 0/0 "GET / HTTP/1.1"`:                     "",
		`127.0.0.1:1 [28/Nov/2026:20:46:16.021] yunirun_metrics yunirun_metrics/<PROMEX> 0/0/0/1/3 200 1 - - LR-- 1/1/0/0/0 0/0 "GET /metrics HTTP/1.1"`: "",
		`[WARNING]  (1) : Former worker (1790) exited with code 0 (Exit)`:                                                                                "",
	} {
		service, slot, ok := backendOf(line)
		got := ""
		if ok {
			got = service + "/" + slot
		}
		if got != want {
			t.Errorf("backendOf(%q) = %q, want %q", line, got, want)
		}
	}
}

// Each request line goes to its service and slot with that slot's
// credential; other lines are left out, and a restart resumes after the
// last line read.
func TestRouterSendsEachLineWithItsSlotsCredential(t *testing.T) {
	dir := t.TempDir()
	creds := filepath.Join(dir, "credentials")
	for _, key := range []string{"web/blue", "web/green", "lom/blue"} {
		if err := os.MkdirAll(filepath.Join(creds, filepath.Dir(key)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(creds, key), []byte("token-"+strings.ReplaceAll(key, "/", "-")), 0600); err != nil {
			t.Fatal(err)
		}
	}
	entry := func(cursor, line string) string {
		b, _ := json.Marshal(map[string]string{"__CURSOR": cursor, "__REALTIME_TIMESTAMP": "1764288000000000", "MESSAGE": line})
		return string(b)
	}
	lines := []string{
		entry("c1", `127.0.0.1:1 [28/Nov/2026:00:00:00.000] web_in web_out/blue 0/0/0/3/3 200 843 - - ---- 1/1/0/0/0 0/0 "GET / HTTP/1.1"`),
		entry("c2", `[WARNING]  (1) : Proxy web_out stopped`),
		entry("c3", `127.0.0.1:1 [28/Nov/2026:00:00:00.000] web_in web_out/green 0/0/0/3/3 500 843 - - ---- 1/1/0/0/0 0/0 "POST /a HTTP/1.1"`),
		entry("c4", `127.0.0.1:1 [28/Nov/2026:00:00:00.000] tags_in tags_out/blue 0/0/0/3/3 200 843 - - ---- 1/1/0/0/0 0/0 "GET / HTTP/1.1"`),
	}
	body := filepath.Join(dir, "journal")
	if err := os.WriteFile(body, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	testctl := filepath.Join(dir, "journalctl")
	if err := os.WriteFile(testctl, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$CAPTURE_ARGS\"\ncat \"$JOURNAL\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("JOURNAL", body)
	args := filepath.Join(dir, "args")
	t.Setenv("CAPTURE_ARGS", args)

	var mu sync.Mutex
	got := map[string]string{}
	center := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var batch Batch
		_ = json.Unmarshal(b, &batch)
		var payload []journalLine
		_ = json.Unmarshal(batch.Payload, &payload)
		mu.Lock()
		for _, l := range payload {
			got[strings.Fields(l.Line)[3]] = r.Header.Get("Authorization") + " " + batch.Source.Service + "/" + batch.Source.Slot + " " + batch.Signal
		}
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer center.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- runRouter(ctx, routerConfig{
			container: "yunirun-haproxy", credentials: creds, state: filepath.Join(dir, "state"),
			endpoint: center.URL, limit: 64 << 20,
		})
	}()
	want := map[string]string{
		"web_out/blue":  "Bearer token-web-blue web/blue access",
		"web_out/green": "Bearer token-web-green web/green access",
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= len(want) || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: got %q, want %q", k, got[k], v)
		}
	}
	captured, _ := os.ReadFile(args)
	if !strings.Contains(string(captured), "CONTAINER_NAME=yunirun-haproxy") {
		t.Fatalf("journal not filtered by container: %s", captured)
	}
	if cursor, _ := os.ReadFile(filepath.Join(dir, "state", "cursor")); string(cursor) != "c4" {
		t.Fatalf("cursor %q, want c4", cursor)
	}
}
