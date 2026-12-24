// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package ship

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/spyder/internal/testhome"
)

const testPEM = "-----BEGIN PRIVATE KEY-----\nMIGHAgEAMBMGByqGSM49AgEGCCqGSM49AwEHBG0wawIBAQQgAbCdEfGhIjKlMnOp\nQrStUvWxYz0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQR\n-----END PRIVATE KEY-----\n"

func testEnvelope(t *testing.T) *Envelope {
	t.Helper()
	sa, err := json.Marshal(map[string]string{
		"type": "service_account", "private_key_id": "keyid-0a1b2c3d4e5f", "private_key": testPEM,
		"client_email": "ship@example.iam.gserviceaccount.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	return &Envelope{
		MatchPassword:      "correct horse battery",
		ASC:                &ASCCreds{IssuerID: "iss", KeyID: "KEY1", P8: strings.ReplaceAll(testPEM, "AbCdEf", "ZyXwVu")},
		PlayUpload:         &PlayUploadCreds{Keystore: []byte{1, 2, 3}, Password: "ks-Pa55-word", Alias: "upload"},
		PlayServiceAccount: sa,
	}
}

// The forms a tool prints credentials in that the two patterns missed: a
// key inside a JSON string, a keystore password as its own argument, a
// PEM that does not start its line. Every one is scrubbed by value.
func TestScrubValuesRemovesInjectedCredentials(t *testing.T) {
	env := testEnvelope(t)
	secrets := secretValues(env)
	keyBody := "MIGHAgEAMBMGByqGSM49AgEGCCqGSM49AwEHBG0wawIBAQQgAbCdEfGhIjKlMnOp"
	out := strings.Join([]string{
		`[10:00:01]: service account: ` + string(env.PlayServiceAccount),
		`[10:00:02]: $ jarsigner -storepass ks-Pa55-word -keystore /tmp/x app.aab upload`,
		`[10:00:03]: decrypting with correct horse battery`,
		`    | ` + strings.ReplaceAll(env.ASC.P8, "\n", "\n    | "),
		`[10:00:04]: key=` + keyBody + `QrStUvWxYz0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQR`,
		`[10:00:05]: uploaded build 42`,
	}, "\n")
	got := scrubValues(out, secrets)
	for _, leak := range []string{"ks-Pa55-word", "correct horse battery", keyBody, "ZyXwVu", "keyid-0a1b2c3d4e5f",
		"QrStUvWxYz0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQR"} {
		if strings.Contains(got, leak) {
			t.Errorf("scrubbed output still contains %q:\n%s", leak, got)
		}
	}
	for _, keep := range []string{"uploaded build 42", "jarsigner -storepass", "-keystore /tmp/x app.aab upload", "-----BEGIN PRIVATE KEY-----"} {
		if !strings.Contains(got, keep) {
			t.Errorf("scrubbing removed ordinary output %q:\n%s", keep, got)
		}
	}
	// A short value is not scrubbed by value: it would blank ordinary text.
	if s := secretValues(&Envelope{MatchPassword: "ab"}); len(s) != 0 {
		t.Errorf("a 2-character password became a scrub value: %v", s)
	}
}

// The terminal copy is scrubbed too, including a secret split across two
// writes, and a prompt with no newline still appears.
func TestScrubWriter(t *testing.T) {
	var out bytes.Buffer
	w := newScrubWriter(&out, []string{"ks-Pa55-word"})
	_, _ = w.Write([]byte("storepass ks-Pa"))
	_, _ = w.Write([]byte("55-word done\nnext line\n"))
	if got := out.String(); got != "storepass [REDACTED] done\nnext line\n" {
		t.Fatalf("got %q", got)
	}
	out.Reset()
	_, _ = w.Write([]byte("Enter the 6 digit code: "))
	if out.Len() != 0 {
		t.Fatalf("an unfinished line was written at once: %q", out.String())
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		w.mu.Lock()
		n := out.Len()
		w.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.mu.Lock()
	got := out.String()
	w.mu.Unlock()
	if got != "Enter the 6 digit code: " {
		t.Fatalf("the prompt did not appear after the pause: %q", got)
	}
}

// A real child prints the credentials it was given; neither the terminal
// copy nor the saved log holds them.
func TestExecuteFastlanePlanScrubsTerminalAndLog(t *testing.T) {
	testhome.Set(t, t.TempDir())
	env := testEnvelope(t)
	plan := &FastlanePlan{
		Studio: "squz", Class: ClassRead, Action: "sync_certs",
		Argv:     []string{"/bin/sh", "-c", `echo "pw=$ANDROID_KEYSTORE_PASSWORD"; echo "-storepass $ANDROID_KEYSTORE_PASSWORD" >&2; echo "match $MATCH_PASSWORD ok"`},
		ChildEnv: []string{"ANDROID_KEYSTORE_PASSWORD=" + env.PlayUpload.Password, "MATCH_PASSWORD=" + env.MatchPassword, "PATH=/usr/bin:/bin"},
		Secrets:  secretValues(env),
		Cwd:      t.TempDir(),
	}
	// Capture this process's stdout and stderr, which the child's output is copied to.
	read := func(f **os.File) func() string {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		orig := *f
		*f = w
		return func() string {
			*f = orig
			_ = w.Close()
			var b bytes.Buffer
			_, _ = b.ReadFrom(r)
			return b.String()
		}
	}
	stdout, stderr := read(&os.Stdout), read(&os.Stderr)
	code, err := executeFastlanePlan(plan, FastlaneOpts{})
	terminal := stdout() + stderr()
	if err != nil || code != 0 {
		t.Fatalf("run: code=%d err=%v", code, err)
	}
	logs, _ := filepath.Glob(filepath.Join(AuditRoot(), "runs", "*.log"))
	if len(logs) != 1 {
		t.Fatalf("want one run log, got %v", logs)
	}
	saved, _ := os.ReadFile(logs[0])
	for name, text := range map[string]string{"terminal": terminal, "log": string(saved)} {
		if strings.Contains(text, env.PlayUpload.Password) || strings.Contains(text, env.MatchPassword) {
			t.Errorf("%s holds a credential:\n%s", name, text)
		}
		if !strings.Contains(text, "-storepass [REDACTED]") || !strings.Contains(text, "ok") {
			t.Errorf("%s lost the output around the credential:\n%s", name, text)
		}
	}
}

// A credential directory whose run was killed is removed by the next run;
// a live run's directory and anything that is not ours stay.
func TestSweepStaleTemps(t *testing.T) {
	root := t.TempDir()
	mk := func(name, pid string, age time.Duration) string {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(filepath.Join(dir, "AuthKey_X.p8"), []byte("secret"), 0o600)
		if pid != "" {
			_ = os.WriteFile(filepath.Join(dir, pidFile), []byte(pid), 0o600)
		}
		when := time.Now().Add(-age)
		_ = os.Chtimes(dir, when, when)
		return dir
	}
	// A process that has exited: its pid is not alive.
	dead := exec.Command("/usr/bin/true")
	if err := dead.Run(); err != nil {
		t.Fatal(err)
	}
	killed := mk(shipTempPrefix+"killed", strconv.Itoa(dead.Process.Pid), time.Minute)
	live := mk(shipTempPrefix+"live", strconv.Itoa(os.Getpid()), 48*time.Hour)
	oldUnmarked := mk(shipTempPrefix+"old", "", 48*time.Hour)
	newUnmarked := mk(shipTempPrefix+"new", "", time.Minute)
	other := mk("something-else", "", 48*time.Hour)

	removed := sweepStaleTemps(root, time.Now())
	if len(removed) != 2 {
		t.Fatalf("removed %v, want the killed run's and the old unmarked directory", removed)
	}
	for _, gone := range []string{killed, oldUnmarked} {
		if _, err := os.Stat(gone); err == nil {
			t.Errorf("%s was left behind", gone)
		}
	}
	for _, kept := range []string{live, newUnmarked, other} {
		if _, err := os.Stat(kept); err != nil {
			t.Errorf("%s was removed: %v", kept, err)
		}
	}
	// A run's own directory carries its pid.
	dir, err := newShipTempDir()
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	if raw, _ := os.ReadFile(filepath.Join(dir, pidFile)); string(raw) != strconv.Itoa(os.Getpid()) {
		t.Errorf("pid marker = %q", raw)
	}
}
