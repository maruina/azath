package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func synologyTestDeps(mount mountShare) synologyDeps {
	return synologyDeps{
		mount:      mount,
		mountState: func() (map[string]struct{}, error) { return map[string]struct{}{}, nil },
		now:        time.Now,
		sleep:      sleepContext,
	}
}

func TestSynologyCommandOutcomes(t *testing.T) {
	t.Parallel()
	addr, closeServer := startFakeUnsealer(t, []byte("private-passphrase"), false)
	defer closeServer()
	blob := writeSealedBlob(t, bytes.Repeat([]byte{1}, 40))
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	f, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0) // #nosec G304 -- test-owned config
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(f, "shares:\n  - {name: homes, sealed_blob: %q}\n  - {name: media, sealed_blob: %q}\n  - {name: backup, sealed_blob: %q}\n", blob, blob, blob)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
	var mounted []string
	var output bytes.Buffer
	cmd := newSynologyCmdWithDeps(synologyTestDeps(func(_ context.Context, name string, secret []byte) error {
		mounted = append(mounted, name)
		if string(secret) != "private-passphrase" {
			t.Error("wrong secret")
		}
		if name == "media" {
			return errors.New("private-passphrase subprocess diagnostics")
		}
		return nil
	}))
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev"})
	if cmd.ExecuteContext(t.Context()) == nil {
		t.Fatal("partial failure returned success")
	}
	if strings.Join(mounted, ",") != "homes,media,backup" {
		t.Fatalf("mounts: %v", mounted)
	}
	if strings.Contains(output.String(), "private-passphrase") {
		t.Fatal("secret exposed")
	}
	for _, name := range mounted {
		if !strings.Contains(output.String(), name) {
			t.Errorf("missing result: %s", name)
		}
	}
}

func TestSynologyRejectsArgumentsAndCancellation(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"--config", "unused", "--", "sh"}, {"--config", "unused", "--executable", "sh"}} {
		cmd := newSynologyCmdWithDeps(synologyTestDeps(func(context.Context, string, []byte) error { t.Error("mounted"); return nil }))
		cmd.SetArgs(args)
		if cmd.ExecuteContext(t.Context()) == nil {
			t.Error("accepted arbitrary command")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cmd := newSynologyCmdWithDeps(synologyTestDeps(func(context.Context, string, []byte) error { t.Error("mounted after cancellation"); return nil }))
	cmd.SetArgs([]string{"--config", "unused"})
	if cmd.ExecuteContext(ctx) == nil {
		t.Fatal("cancellation succeeded")
	}
}

func TestSynologyCommandJSONOutput(t *testing.T) {
	t.Parallel()
	addr, closeServer := startFakeUnsealer(t, []byte("test-passphrase"), false)
	defer closeServer()
	blob := writeSealedBlob(t, bytes.Repeat([]byte{1}, 40))
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	f, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0) // #nosec G304
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(f, "shares:\n  - {name: homes, sealed_blob: %q}\n", blob)
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	cmd := newSynologyCmdWithDeps(synologyTestDeps(func(_ context.Context, name string, secret []byte) error {
		return nil
	}))
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev", "--json"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("execute failed: %v", err)
	}
	if !strings.Contains(output.String(), `"success":true`) || !strings.Contains(output.String(), `"name":"homes"`) {
		t.Errorf("unexpected json output: %s", output.String())
	}
}
