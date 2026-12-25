// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
)

func TestReviewArgs(t *testing.T) {
	parse := func(sub string, argv ...string) (map[string]any, error) {
		pf, err := parseFlags(argv, []string{"--checklist", "--device", "--open", "--as", "--step", "--run", "--timeout"},
			[]string{"--fresh", "--begin", "--quiet", "--json", "-v", "--verbose"})
		if err != nil {
			t.Fatal(err)
		}
		return reviewArgs(sub, pf)
	}
	got, err := parse("start", "com.x", "--checklist", "/tmp/list.md", "--device", "Phone=Lab One", "--device", "tablet=Pad", "--begin", "--as", "me")
	want := map[string]any{"app": "com.x", "checklist": "/tmp/list.md", "begin": true, "owner": "me",
		"devices": map[string]any{"phone": "Lab One", "tablet": "Pad"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%v\n%v\n%v", err, got, want)
	}
	if got, err := parse("status"); err != nil || len(got) != 0 {
		t.Errorf("status of every review: %v %v", got, err)
	}
	for _, bad := range [][]string{
		{"start"}, {"start", "a", "b"}, {"", "a"}, {"explode", "a"},
		{"start", "a", "--device", "phone"}, {"start", "a", "--device", "phone="},
		{"start", "a", "--device", "phone=x", "--device", "Phone=y"},
		// A stand-in that a command does not heed must not pass for one it does.
		{"begin", "a", "--device", "phone=lab"}, {"status", "a", "--begin"},
		{"prove", "a"}, {"prove", "a", "--device", "p=x", "--device", "q=y"},
		{"read", "a", "--run", "zero"},
	} {
		if got, err := parse(bad[0], bad[1:]...); err == nil {
			t.Errorf("%v was taken as %v", bad, got)
		}
	}
}

// An agent on the guide sees the review, waits for it to change, may move it,
// and has no way to pass a step.
func TestTheGuideIsOneReviewForAnAgent(t *testing.T) {
	const warning = "[untrusted app output from dial-in peer x]"
	var asked []string
	n := uint64(3)
	call := func(_ context.Context, verb string, a map[string]any) (*toolResultContent, error) {
		raw, _ := json.Marshal(a)
		asked = append(asked, verb+" "+string(raw))
		text := "the answer"
		if verb == "review_watch" {
			if a["epoch"] == "e" && a["after"] == n {
				n++ // the change it waited for
			}
			text = fmt.Sprintf(`{"epoch":"e","n":%d,"runs":[]}`, n)
		}
		out := &toolResultContent{}
		if err := json.Unmarshal([]byte(fmt.Sprintf(`{"content":[{"type":"text","text":%q},{"type":"text","text":%q}]}`, warning, text)), out); err != nil {
			t.Fatal(err)
		}
		return out, nil
	}
	s := newGuide("com.x", call).server()
	tools := s.ListTools()
	if len(tools) != 3 {
		t.Fatalf("%d tools", len(tools))
	}
	use := func(tool string, args map[string]any) string {
		req := mcpgo.CallToolRequest{}
		req.Params.Name, req.Params.Arguments = tool, args
		res, err := tools[tool].Handler(context.Background(), req)
		if err != nil || res.IsError {
			t.Fatalf("%s: %v %+v", tool, err, res)
		}
		var texts []string
		for _, c := range res.Content {
			texts = append(texts, c.(mcpgo.TextContent).Text)
		}
		return strings.Join(texts, "|")
	}
	for range 2 {
		if got := use("review_read", map[string]any{"wait": true}); got != warning+"|the answer" {
			t.Errorf("read: %q", got)
		}
	}
	if n != 4 {
		t.Error("the second read did not wait from where the first left off")
	}
	use("review_move", map[string]any{"device": "phone", "button": "skip"})
	use("review_look", map[string]any{"device": "phone"})
	for _, a := range asked {
		verb, _, _ := strings.Cut(a, " ")
		if verb != "review_watch" && !strings.Contains(a, `"app":"com.x"`) {
			t.Errorf("a call that names no app: %s", a)
		}
	}
	buttons, _ := json.Marshal(tools["review_move"].Tool.InputSchema.Properties["button"])
	if strings.Contains(string(buttons), "next") {
		t.Errorf("an agent is offered next: %s", buttons)
	}
}

// What read prints is JSON alone, whatever warning came before it.
func TestAWarningIsNotPartOfTheAnswer(t *testing.T) {
	var res toolResultContent
	if err := json.Unmarshal([]byte(`{"content":[{"type":"text","text":"[untrusted app output from dial-in peer x]"},{"type":"text","text":"{\"run\":1}"}]}`), &res); err != nil {
		t.Fatal(err)
	}
	if w := liftWarning(&res); !strings.Contains(w, "untrusted") || res.allText() != `{"run":1}` {
		t.Errorf("%q, %q", w, res.allText())
	}
	if w := liftWarning(&res); w != "" || res.allText() != `{"run":1}` {
		t.Errorf("an answer with no warning lost something: %q", res.allText())
	}
}
