// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package review

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
)

// phones is what a fake spyder knows of its devices: every name, lower case,
// and the one phone it means. A name that is not there means none.
type phones map[string]Phone

func (n phones) Identify(_ context.Context, name string) (Phone, error) {
	if p, ok := n[strings.ToLower(name)]; ok {
		return p, nil
	}
	return Phone{}, fmt.Errorf("spyder knows no device %q: %w", name, ErrUnpinned)
}

var (
	ownPhone = Phone{"android", "SERIAL-1"}
	labPhone = Phone{"android", "LAB-1"}
	tablet   = Phone{"ios", "UDID-1"}

	// warm is a spyder that knows the phone by its alias, its serial, its
	// tailnet name and its model.
	warm = phones{"phone": ownPhone, "serial-1": ownPhone, "big phone 11": ownPhone, "tailnet:phone-node.t.ts.net": ownPhone,
		"labphone": labPhone, "lab-1": labPhone, "tablet": tablet, "udid-1": tablet}
)

// nobodys are phones that nobody uses as their own.
type nobodys struct{}

func (nobodys) Personal(Phone) bool                     { return false }
func (nobodys) Use(context.Context, Phone) (Use, error) { return Use{}, fmt.Errorf("not looked at") }

// webHost is a spyder that is an HTTP handler, as the fakes here are, seen as
// the daemon the conductor runs in.
type webHost struct {
	nobodys
	http.Handler
	known phones
}

func (h webHost) Known(ref string) (Phone, bool, error) {
	p, ok := h.known[strings.ToLower(ref)]
	return p, ok, nil
}

func (h webHost) Dispatch(ctx context.Context, verb string, args map[string]any) (Answer, error) {
	raw, err := json.Marshal(args)
	if err != nil {
		return Answer{}, err
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/"+verb, strings.NewReader(string(raw))))
	if w.Code != http.StatusOK {
		return Answer{}, fmt.Errorf("%d %s", w.Code, w.Body)
	}
	var out struct {
		Content []struct{ Text string }
		IsError bool
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		return Answer{}, err
	}
	a := Answer{IsError: out.IsError}
	for _, c := range out.Content {
		a.Texts = append(a.Texts, c.Text)
	}
	return a, nil
}

func linkTo(h http.Handler, known phones) *HostLink {
	return NewHostLink(webHost{Handler: h, known: known})
}
