package mcp

import (
	"strings"
	"testing"
	"unicode/utf8"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Claude Code cuts what is longer than this.
const claudeCutsAt = 2048

func TestNoDescriptionAndNoInstructionsAreLongEnoughToBeCut(t *testing.T) {
	t.Parallel()
	d := newDeps(t, &accountsFake{})
	d.Ordering = true
	srv := newServer(d, sdk.NewSchemaCache(), groups(d.Ordering, registerOrder))
	ct, st := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "t", Version: "1"}, nil).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close(); _ = ss.Wait() })
	list, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Every tool the server offers: a group left out above would go unmeasured.
	if len(list.Tools) != 15 {
		t.Errorf("%d tools", len(list.Tools))
	}
	for _, tool := range list.Tools {
		if n := utf8.RuneCountInString(tool.Description); n > claudeCutsAt {
			t.Errorf("%s: %d characters", tool.Name, n)
		}
	}
	if n := utf8.RuneCountInString(cs.InitializeResult().Instructions); n > claudeCutsAt {
		t.Errorf("instructions: %d characters", n)
	}
}

func TestClaudeIsToldHowToOrderOnlyWhereTheServerAllowsIt(t *testing.T) {
	t.Parallel()
	for _, ordering := range []bool{false, true} {
		d := newDeps(t, &accountsFake{})
		d.Ordering = ordering
		srv := newServer(d, sdk.NewSchemaCache(), nil)
		ct, st := sdk.NewInMemoryTransports()
		ss, err := srv.Connect(t.Context(), st, nil)
		if err != nil {
			t.Fatal(err)
		}
		cs, err := sdk.NewClient(&sdk.Implementation{Name: "t", Version: "1"}, nil).Connect(t.Context(), ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		told := cs.InitializeResult().Instructions
		for _, want := range []string{"place_order", "turns ordering on", "not to open Yandex Eats' checkout meanwhile"} {
			if strings.Contains(told, want) != ordering {
				t.Errorf("ordering %v: %q told = %v", ordering, want, !ordering)
			}
		}
		if !strings.Contains(told, "only one option") {
			t.Errorf("ordering %v: nothing on a choice that is none", ordering)
		}
		if !strings.Contains(told, "ONE chat message") {
			t.Errorf("ordering %v: nothing on choices", ordering)
		}
		_ = cs.Close()
		_ = ss.Wait()
	}
}
