// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/marcelocantos/spyder/internal/cliexit"
	"github.com/marcelocantos/spyder/internal/localauth"
)

const localAuthUsage = `spyder local-auth — the credential that proves a caller is this Mac's owner

Verbs that run programs on this Mac, read or write files the caller names,
install apps, or write into an agent's thread ask for it. The spyder CLI
sends it by itself. An MCP or REST client sends it as the HTTP header
` + localauth.Header + `.

  spyder local-auth headers   print the header as JSON, for a client's header helper
  spyder local-auth path      print the credential file's path (mode 0600)
  spyder local-auth check     ask the daemon whether it accepts the credential

Client setup:

  Claude Code   claude mcp add-json --scope user spyder \
                  '{"type":"http","url":"http://localhost:3030/mcp","headersHelper":"spyder local-auth headers"}'
  Codex         in ~/.codex/config.toml (keep the file mode 0600):
                  [mcp_servers.spyder]
                  url = "http://localhost:3030/mcp"
                  http_headers = { "` + localauth.Header + `" = "<contents of the credential file>" }
  Other         any client that can set a request header: send
                  ` + localauth.Header + `: <contents of the credential file>
                Keep the credential out of files other accounts can read.
  curl          curl -H "` + localauth.Header + `: $(cat "$(spyder local-auth path)")" ...
`

// ownerProbeVerb is the owner-only verb `local-auth check` calls to see
// whether the daemon accepts the credential. It is a probe, not a front
// end for the verb, so the command takes none of the verb's parameters
// (and is not in cliVerbOf).
const ownerProbeVerb = "verify"

// runLocalAuth is `spyder local-auth [headers|path|check]`.
func runLocalAuth(args []string) {
	if len(args) != 1 {
		fmt.Print(localAuthUsage)
		if len(args) > 1 {
			os.Exit(cliexit.ExitUsage)
		}
		return
	}
	switch args[0] {
	case "path":
		fmt.Println(localauth.Path())
	case "headers":
		cred, err := localauth.Read(localauth.Path())
		if err != nil {
			cliexit.Errorf(cliexit.ExitGeneric, "spyder local-auth: %v (the daemon creates the credential when it starts)", err)
		}
		b, _ := json.Marshal(map[string]string{localauth.Header: cred})
		fmt.Println(string(b))
	case "check":
		if _, err := localAuthHeader(); err != nil {
			cliexit.Errorf(cliexit.ExitGeneric, "spyder local-auth: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// verify is an owner verb; validate_only parses and runs nothing.
		res, err := postTool(ctx, ownerProbeVerb, map[string]any{
			"workflow":      "name: local-auth-check\nsteps:\n  - id: noop\n    type: shell\n    argv: [\"/usr/bin/true\"]\n",
			"validate_only": true,
		})
		if err != nil {
			cliexit.Errorf(daemonExitCode(err), "spyder local-auth: %v", err)
		}
		if res.IsError {
			msg := "refused"
			if len(res.Content) > 0 {
				msg = res.Content[0].Text
			}
			cliexit.Errorf(cliexit.ExitGeneric, "spyder local-auth: the daemon at %s did not accept the credential: %s", daemonBaseURL(), msg)
		}
		fmt.Printf("the daemon at %s accepts the credential in %s\n", daemonBaseURL(), localauth.Path())
	default:
		fmt.Print(localAuthUsage)
		os.Exit(cliexit.ExitUsage)
	}
}
