// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// The daemon's HTTP routes are registered only through a routeTable, and a
// routeTable accepts a route only with its owner-gate class. That makes
// "a route the owner gate does not cover" something Build cannot do by
// accident: there is no bare mux to call HandleFunc on, so a new route
// either names the gate verb that guards it (owner), says that its handler
// applies the gate itself (selfGated), or gives the reason any process that
// can reach the port may call it (open). TestRoutesAreClassified fails when
// the set of routes, or the open list, differs from the one it names.

package daemon

import (
	"fmt"
	"net/http"
	"strings"

	spydermcp "github.com/marcelocantos/spyder/internal/mcp"
	"github.com/marcelocantos/spyder/internal/passkey"
	"github.com/marcelocantos/spyder/internal/rest"
)

// RouteClass says how a route meets the owner gate.
type RouteClass string

const (
	// RouteOwner: the table refuses a caller without the credential before
	// the handler runs, under the gate verb named in Route.Gate.
	RouteOwner RouteClass = "owner"
	// RouteSelfGated: the handler applies the gate itself, verb by verb or
	// method by method (MCP and REST dispatch, the commentary calls).
	RouteSelfGated RouteClass = "self-gated"
	// RouteOpen: any process that can reach the port may call it. Reason
	// says why that is acceptable.
	RouteOpen RouteClass = "open"
)

// Route is one registered route and how it meets the owner gate.
type Route struct {
	Listener string // "main" or "device"
	Pattern  string
	Class    RouteClass
	Gate     string // RouteOwner: the verbRules name
	Reason   string
}

// routeTable is the only way to add a route to a daemon listener.
type routeTable struct {
	listener string
	mux      *http.ServeMux
	routes   []Route
}

func newRouteTable(listener string) *routeTable {
	return &routeTable{listener: listener, mux: http.NewServeMux()}
}

func (t *routeTable) add(r Route, h http.Handler) {
	r.Listener = t.listener
	if strings.TrimSpace(r.Pattern) == "" || h == nil {
		panic("daemon routes: a route needs a pattern and a handler")
	}
	if r.Class != RouteOwner && strings.TrimSpace(r.Reason) == "" {
		panic(fmt.Sprintf("daemon routes: %s %s: a %s route gives its reason", t.listener, r.Pattern, r.Class))
	}
	for _, have := range t.routes {
		if have.Pattern == r.Pattern {
			panic(fmt.Sprintf("daemon routes: %s %s registered twice", t.listener, r.Pattern))
		}
	}
	t.routes = append(t.routes, r)
	t.mux.Handle(r.Pattern, h)
}

// owner registers a route only a caller with the credential reaches. gate
// is the name in the owner gate's table; it must be an owner entry.
func (t *routeTable) owner(pattern, gate string, h http.HandlerFunc) {
	if !spydermcp.IsOwnerRoute(gate) {
		panic(fmt.Sprintf("daemon routes: %s: %q is not an owner entry in the owner gate's table", pattern, gate))
	}
	t.add(Route{Pattern: pattern, Class: RouteOwner, Gate: gate}, rest.OwnerOnly(gate, h))
}

// selfGated registers a route whose handler checks the gate itself.
func (t *routeTable) selfGated(pattern, reason string, h http.Handler) {
	t.add(Route{Pattern: pattern, Class: RouteSelfGated, Reason: reason}, h)
}

// open registers a route any caller may use, with the reason.
func (t *routeTable) open(pattern, reason string, h http.Handler) {
	t.add(Route{Pattern: pattern, Class: RouteOpen, Reason: reason}, h)
}

func (t *routeTable) openFunc(pattern, reason string, h http.HandlerFunc) {
	t.open(pattern, reason, h)
}

// routedHandler is the daemon's outermost handler; Routes lists every route
// on its listeners.
type routedHandler struct {
	http.Handler
	routes []Route
	// passkeys is turned on by Run, once the daemon holds localhost.
	passkeys *passkey.Service
}

// Passkeys is the dashboard's unlocking service. It is off until the caller
// that holds the listeners says which port localhost is certainly this
// daemon's.
func (h routedHandler) Passkeys() *passkey.Service { return h.passkeys }

// Routes returns every route the daemon's listeners serve.
func (h routedHandler) Routes() []Route { return append([]Route(nil), h.routes...) }
