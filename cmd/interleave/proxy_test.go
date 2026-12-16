package main

import (
	"net"
	"os"
	"path/filepath"
	"testing"
)

// Starting the proxy a second time by mistake fails, because the port is in
// use. It must not wipe the recording of the proxy that is running.
func TestFailedStartKeepsTheRecording(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	busy := ln.Addr().String()
	for name, opts := range map[string]proxyOptions{
		"proxy port in use":   {listen: busy},
		"control port in use": {listen: "127.0.0.1:0", control: busy},
	} {
		events := filepath.Join(t.TempDir(), "events.jsonl")
		if err := os.WriteFile(events, []byte("recorded"), 0o600); err != nil {
			t.Fatal(err)
		}
		opts.events, opts.quiet = events, true
		if err := runProxy(t.Context(), opts); err == nil {
			t.Fatalf("%s: the proxy started", name)
		}
		if data, _ := os.ReadFile(events); string(data) != "recorded" {
			t.Errorf("%s: the recording is now %q", name, data)
		}
	}
}
