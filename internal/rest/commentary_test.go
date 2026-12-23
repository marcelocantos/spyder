// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package rest

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/marcelocantos/spyder/internal/appchannel"
)

// What a microphone heard is not served to a caller that has not proved it
// is the daemon's owner.
func TestCommentaryStreamNeedsLocalAuth(t *testing.T) {
	m := appchannel.NewManager()
	t.Cleanup(m.Close)
	h := &commentaryHandler{stream: m.Commentary()}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, CommentaryPath, nil))
	if w.Code != http.StatusForbidden {
		t.Fatalf("status %d without the credential, want 403", w.Code)
	}
}
