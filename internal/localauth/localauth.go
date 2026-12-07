// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package localauth marks HTTP callers that proved they run as the user who
// owns the daemon (🎯T286). The daemon keeps a random credential in a 0600
// file under ~/.spyder; a caller that sends it in Header is "trusted", and
// verbs that must not be reachable by any process or page that can merely
// reach the port (pair_player auto_confirm) check Trusted.
//
// The credential stays the same across restarts, so a tree daemon on
// another port that shares ~/.spyder does not lock the supervised daemon's
// CLI callers out.
package localauth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/marcelocantos/spyder/internal/paths"
)

// Header carries the credential on a request.
const Header = "X-Spyder-Local-Auth"

// credentialBytes is the credential's entropy; the file holds it as hex.
const credentialBytes = 32

// fileMode is the only mode the credential file may have.
const fileMode fs.FileMode = 0o600

// Path is the credential file (~/.spyder/local-auth).
func Path() string {
	return filepath.Join(paths.Base(), "local-auth")
}

// Ensure returns the credential stored at path, creating it when the file
// is missing, malformed, or readable by anyone but its owner (a credential
// others could have read is replaced, not reused).
func Ensure(path string) (string, error) {
	if cred, err := Read(path); err == nil {
		return cred, nil
	}
	buf := make([]byte, credentialBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("local auth credential: %w", err)
	}
	cred := hex.EncodeToString(buf)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("local auth credential: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".local-auth-*")
	if err != nil {
		return "", fmt.Errorf("local auth credential: %w", err)
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	if err := tmp.Chmod(fileMode); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("local auth credential: %w", err)
	}
	if _, err := tmp.WriteString(cred + "\n"); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("local auth credential: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("local auth credential: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", fmt.Errorf("local auth credential: %w", err)
	}
	return cred, nil
}

// Read returns the credential at path. It refuses a file that is not a
// regular file with mode 0600 or does not hold a credential.
func Read(path string) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != fileMode {
		return "", fmt.Errorf("%s: want a regular file with mode %v, found %v", path, fileMode, fi.Mode())
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	cred := strings.TrimSpace(string(data))
	if raw, err := hex.DecodeString(cred); err != nil || len(raw) != credentialBytes {
		return "", errors.New(path + ": not a spyder local auth credential")
	}
	return cred, nil
}

type trustedKey struct{}

// WithTrusted marks ctx as coming from a trusted local caller.
func WithTrusted(ctx context.Context) context.Context {
	return context.WithValue(ctx, trustedKey{}, true)
}

// Trusted reports whether ctx comes from a trusted local caller.
func Trusted(ctx context.Context) bool {
	v, _ := ctx.Value(trustedKey{}).(bool)
	return v
}

// Middleware marks a request's context trusted when it carries cred in
// Header. An empty cred (the daemon could not create one) trusts nobody.
// The header is removed before next sees the request either way.
func Middleware(cred string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get(Header)
		if got != "" {
			r.Header.Del(Header)
			if cred != "" && subtle.ConstantTimeCompare([]byte(got), []byte(cred)) == 1 {
				r = r.WithContext(WithTrusted(r.Context()))
			}
		}
		next.ServeHTTP(w, r)
	})
}
