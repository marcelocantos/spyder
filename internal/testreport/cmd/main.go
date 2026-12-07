// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Command testreport reads go test -json on stdin and prints the
// attestation status for one suite as a JSON object.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/marcelocantos/spyder/internal/testreport"
)

func main() {
	kind := flag.String("kind", "", "live-lan, network-dom, or test")
	name := flag.String("name", "", "test name when -kind=test")
	flag.Parse()
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "testreport: %v\n", err)
		os.Exit(1)
	}
	var result testreport.Result
	switch *kind {
	case "live-lan":
		result = testreport.ClassifyLiveLAN(raw)
	case "network-dom":
		result = testreport.ClassifyNetworkDOM(raw)
	case "test":
		result = testreport.ClassifyTest(raw, *name)
	default:
		fmt.Fprintf(os.Stderr, "testreport: unknown kind %q\n", *kind)
		os.Exit(2)
	}
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		fmt.Fprintf(os.Stderr, "testreport: %v\n", err)
		os.Exit(1)
	}
}
