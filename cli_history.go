// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/marcelocantos/spyder/internal/cliexit"
	"github.com/marcelocantos/spyder/internal/clitimeout"
)

// historyLink and historyEvent mirror device_history's JSON; the CLI
// talks to the daemon over REST and imports none of its packages.
type historyLink struct {
	Transport string `json:"transport"`
	Auth      string `json:"auth"`
	USBSpeed  string `json:"usb_speed"`
	USBPort   string `json:"usb_port"`
}

type historyEvent struct {
	TS       time.Time   `json:"ts"`
	DeviceID string      `json:"device_id"`
	Alias    string      `json:"alias"`
	Kind     string      `json:"kind"`
	Source   string      `json:"source"`
	Before   historyLink `json:"before"`
	After    historyLink `json:"after"`
	Detail   string      `json:"detail"`
}

type historyFlap struct {
	DeviceID     string    `json:"device_id"`
	Alias        string    `json:"alias"`
	Connects     int       `json:"connects"`
	Disconnects  int       `json:"disconnects"`
	USBDrops     int       `json:"usb_drops"`
	USBReturns   int       `json:"usb_returns"`
	Transport    int       `json:"transport_changes"`
	PortChanges  int       `json:"port_changes"`
	AuthChanges  int       `json:"auth_changes"`
	SpeedChanges int       `json:"speed_changes"`
	WorstBurst   int       `json:"worst_burst"`
	WorstBurstAt time.Time `json:"worst_burst_at"`
	Flaky        bool      `json:"flaky"`
}

type historyResult struct {
	Since  time.Time              `json:"since"`
	Until  time.Time              `json:"until"`
	Events []historyEvent         `json:"events"`
	Flaps  []historyFlap          `json:"flaps"`
	Now    map[string]historyLink `json:"now"`
}

func runDeviceHistory(args []string) {
	pf, ctx, cancel := setupCommand("device-history", args,
		[]string{"--since", "--until", "--device", "--kind", "--limit"},
		[]string{"--json", "--flaps"}, clitimeout.DefaultRead)
	defer cancel()
	a := map[string]any{}
	for flag, key := range map[string]string{"--since": "since", "--until": "until", "--device": "device", "--kind": "kind"} {
		if v := pf.flags[flag]; v != "" {
			a[key] = v
		}
	}
	if v := pf.flags["--limit"]; v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			fatalUsage("device-history", fmt.Errorf("--limit: %v", err))
		}
		a["limit"] = n
	}
	res, err := postTool(ctx, "device_history", a)
	if err != nil {
		cliexit.Errorf(daemonExitCode(err), "spyder device-history: %v", err)
	}
	if res.IsError {
		text := res.firstText()
		cliexit.Errorf(cliexit.MapDaemonError(0, "", text), "%s", text)
	}
	if pf.bools["--json"] {
		fmt.Println(res.firstText())
		return
	}
	var out historyResult
	if err := json.Unmarshal([]byte(res.firstText()), &out); err != nil {
		cliexit.Errorf(cliexit.ExitGeneric, "spyder device-history: parse: %v", err)
	}
	printHistory(out, pf.bools["--flaps"])
}

func printHistory(out historyResult, flapsOnly bool) {
	fmt.Printf("%s to %s\n\n", out.Since.Local().Format("2006-01-02 15:04:05"), out.Until.Local().Format("2006-01-02 15:04:05"))
	if len(out.Flaps) == 0 {
		fmt.Println("no connection changes recorded in this window")
		return
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "DEVICE\tCONNECTS\tDISCONNECTS\tUSB DROPS\tUSB RETURNS\tPORT\tAUTH\tSPEED\tWORST BURST (10m)\t")
	for _, f := range out.Flaps {
		burst := "-"
		if f.WorstBurst > 0 {
			burst = fmt.Sprintf("%d at %s", f.WorstBurst, f.WorstBurstAt.Local().Format("01-02 15:04:05"))
		}
		flag := ""
		if f.Flaky {
			flag = "FLAKY"
		}
		fmt.Fprintf(tw, "%s\t%d\t%d\t%d\t%d\t%d\t%d\t%d\t%s\t%s\n", historyName(f.Alias, f.DeviceID),
			f.Connects, f.Disconnects, f.USBDrops, f.USBReturns, f.PortChanges, f.AuthChanges, f.SpeedChanges, burst, flag)
	}
	_ = tw.Flush()
	if flapsOnly || len(out.Events) == 0 {
		return
	}
	fmt.Println()
	tw = tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "TIME\tDEVICE\tEVENT\tTRANSPORT\tAUTH\tUSB SPEED\tUSB PORT\tSOURCE\t")
	for _, e := range out.Events {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			e.TS.Local().Format("01-02 15:04:05"), historyName(e.Alias, e.DeviceID), e.Kind,
			change(e.Before.Transport, e.After.Transport), change(e.Before.Auth, e.After.Auth),
			change(e.Before.USBSpeed, e.After.USBSpeed), change(e.Before.USBPort, e.After.USBPort), e.Source)
	}
	_ = tw.Flush()
}

func historyName(alias, id string) string {
	if alias == "" {
		return id
	}
	return alias
}

// change renders before and after, or one value when they match, or "-"
// when neither exists.
func change(before, after string) string {
	switch {
	case before == after && before == "":
		return "-"
	case before == after:
		return after
	}
	show := func(s string) string {
		if s == "" {
			return "-"
		}
		return s
	}
	return show(before) + " -> " + show(after)
}

func runTelemetryQuery(args []string) {
	pf, ctx, cancel := setupCommand("telemetry-query", args,
		[]string{"--max-rows", "--timeout-s"}, []string{"--json"}, clitimeout.DefaultRead)
	defer cancel()
	requirePositional("telemetry-query", pf, 1)
	a := map[string]any{"sql": pf.positional[0]}
	for flag, key := range map[string]string{"--max-rows": "max_rows", "--timeout-s": "timeout_s"} {
		if v := pf.flags[flag]; v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				fatalUsage("telemetry-query", fmt.Errorf("%s: %v", flag, err))
			}
			a[key] = n
		}
	}
	res, err := postTool(ctx, "telemetry_query", a)
	if err != nil {
		cliexit.Errorf(daemonExitCode(err), "spyder telemetry-query: %v", err)
	}
	if res.IsError {
		text := res.firstText()
		cliexit.Errorf(cliexit.MapDaemonError(0, "", text), "%s", text)
	}
	if pf.bools["--json"] {
		fmt.Println(res.firstText())
		return
	}
	var out struct {
		Columns   []string `json:"columns"`
		Rows      [][]any  `json:"rows"`
		Truncated bool     `json:"truncated"`
	}
	if err := json.Unmarshal([]byte(res.firstText()), &out); err != nil {
		cliexit.Errorf(cliexit.ExitGeneric, "spyder telemetry-query: parse: %v", err)
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, strings.Join(out.Columns, "\t"))
	for _, row := range out.Rows {
		cells := make([]string, len(row))
		for i, c := range row {
			switch v := c.(type) {
			case nil:
				cells[i] = "NULL"
			case float64:
				cells[i] = strconv.FormatFloat(v, 'f', -1, 64)
			default:
				cells[i] = fmt.Sprint(v)
			}
		}
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	_ = tw.Flush()
	if out.Truncated {
		fmt.Fprintf(os.Stderr, "(more rows than the cap: %d shown; add LIMIT or --max-rows)\n", len(out.Rows))
	}
}
