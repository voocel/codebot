package storage

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/voocel/agentcore"
	"github.com/voocel/litellm"
	"github.com/voocel/litellm/catalog"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	s, err := create(dir, dir)
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func appendRaw(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func texts(msgs []agentcore.Message) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.Text()
	}
	return out
}

// Thinking must survive replay intact: truncating it would break its
// signature and the prompt cache of a resumed session.
func TestReplayAppliesEveryEntryKind(t *testing.T) {
	t.Parallel()
	s := newStore(t)

	thinking := litellm.ReasoningBlock{Text: strings.Repeat("x", 10_000), State: &litellm.ProviderState{Provider: "anthropic", Data: json.RawMessage(`{"signature":"s"}`)}}
	answer := agentcore.Message{
		Role:   litellm.RoleAssistant,
		Blocks: []litellm.Block{thinking, litellm.Text("a1")},
		Usage:  &agentcore.Usage{Usage: litellm.Usage{InputTokens: 10, OutputTokens: 2}, Cost: &catalog.Cost{Total: 0.5}},
	}
	summary := agentcore.SummaryMessage("checkpoint")
	steps := []func() error{
		func() error { return s.AppendModel(Model{Provider: "p", Model: "m1"}) },
		func() error { return s.AppendCheckpoint(Checkpoint{At: 0, Dir: "/w", Tree: "t0"}) }, // the compaction drops it
		func() error { return s.Append(agentcore.UserText("u1")) },
		func() error { return s.Append(answer) },
		func() error {
			return s.AppendCompaction(&agentcore.Compaction{Messages: []agentcore.Message{summary, answer}, Usage: &agentcore.Usage{Usage: litellm.Usage{InputTokens: 5}}}, 1)
		},
		func() error { return s.AppendCheckpoint(Checkpoint{At: 2, Dir: "/w", Tree: "t2"}) },
		func() error { return s.Append(agentcore.UserText("u2")) },
		func() error { return s.Append(answer) },
		func() error { return s.AppendCheckpoint(Checkpoint{At: 4, Dir: "/w", Tree: "t4"}) }, // the rewind drops it
		func() error { return s.Append(agentcore.UserText("u3")) },
		func() error { return s.AppendRewind(4) },
		func() error { return s.AppendModel(Model{Provider: "p", Model: "m2", Effort: "high"}) },
	}
	for _, step := range steps {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}

	state, err := Replay(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(texts(state.Messages[1:]), ","), "a1,u2,a1"; got != want {
		t.Fatalf("messages = %s, want %s", got, want)
	}
	if got := state.Messages[0]; got.Kind != agentcore.KindSummary || agentcore.SummaryText(got) != "checkpoint" {
		t.Fatalf("summary did not round-trip: %#v", got)
	}
	if got, ok := state.Messages[3].Blocks[0].(litellm.ReasoningBlock); !ok || got.Text != thinking.Text || got.State == nil || string(got.State.Data) != `{"signature":"s"}` {
		t.Fatal("thinking must be stored verbatim so a resumed request matches the live one")
	}
	if state.Compactions != 1 {
		t.Fatalf("compactions = %d", state.Compactions)
	}
	if want := []Checkpoint{{At: 2, Dir: "/w", Tree: "t2"}}; !slices.Equal(state.Checkpoints, want) {
		t.Fatalf("checkpoints = %+v, want %+v", state.Checkpoints, want)
	}
	if state.Model != (Model{Provider: "p", Model: "m2", Effort: "high"}) {
		t.Fatalf("model = %+v", state.Model)
	}
	// Usage includes the replaced response and the compaction.
	if state.Usage.InputTokens != 25 || state.Usage.Cost.Total != 1 {
		t.Fatalf("usage = %+v", state.Usage)
	}
}

func TestReplayReadsLinesLargerThanScannerLimit(t *testing.T) {
	t.Parallel()
	s := newStore(t)

	large := strings.Repeat("x", 2*1024*1024)
	for _, text := range []string{large, "after"} {
		if err := s.Append(agentcore.UserText(text)); err != nil {
			t.Fatal(err)
		}
	}
	state, err := Replay(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Messages) != 2 || state.Messages[0].Text() != large || state.Messages[1].Text() != "after" {
		t.Fatalf("unexpected messages: %d", len(state.Messages))
	}
}

func TestOpenCutsCrashTornFinalLine(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	if err := s.Append(agentcore.UserText("before crash")); err != nil {
		t.Fatal(err)
	}
	s.Close()
	appendRaw(t, s.Path(), `{"kind":"message","data":{"mess`)

	resumed, state, err := open(s.Path())
	if err != nil {
		t.Fatalf("open after torn tail: %v", err)
	}
	if got := texts(state.Messages); len(got) != 1 || got[0] != "before crash" {
		t.Fatalf("recovered messages = %q", got)
	}
	if err := resumed.Append(agentcore.UserText("after recovery")); err != nil {
		t.Fatal(err)
	}
	resumed.Close()

	state, err = Replay(s.Path())
	if err != nil {
		t.Fatalf("replay after recovery append: %v", err)
	}
	if got := texts(state.Messages); len(got) != 2 || got[1] != "after recovery" {
		t.Fatalf("messages after recovery = %q", got)
	}
}

func TestOpenTerminatesValidFinalLine(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	if err := s.Append(agentcore.UserText("complete without newline")); err != nil {
		t.Fatal(err)
	}
	s.Close()
	info, err := os.Stat(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(s.Path(), info.Size()-1); err != nil {
		t.Fatal(err)
	}

	resumed, _, err := open(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	if err := resumed.Append(agentcore.UserText("next")); err != nil {
		t.Fatal(err)
	}
	resumed.Close()

	state, err := Replay(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Messages) != 2 {
		t.Fatalf("messages = %d, want 2", len(state.Messages))
	}
}

func TestOpenRejectsCorruption(t *testing.T) {
	t.Parallel()
	for name, line := range map[string]string{
		"malformed line":          "not-json\n",
		"unknown kind":            `{"kind":"llm_call","data":{}}` + "\n",
		"second header":           `{"kind":"header","data":{}}` + "\n",
		"empty message":           `{"kind":"message","data":{}}` + "\n",
		"rewind past the end":     `{"kind":"rewind","data":{"keep":1}}` + "\n",
		"checkpoint past the end": `{"kind":"checkpoint","data":{"at":1}}` + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			s.Close()
			appendRaw(t, s.Path(), line)
			if _, _, err := open(s.Path()); err == nil {
				t.Fatal("expected corruption in durable history to be reported")
			}
		})
	}
}

func TestOpenRejectsOtherVersions(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/old.jsonl"
	if err := os.WriteFile(path, []byte(`{"kind":"header","id":"h0","data":{"version":3}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := open(path); err == nil || !strings.Contains(err.Error(), "version") {
		t.Fatalf("err = %v, want version error", err)
	}
}

func TestManagerListsSessions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	m := NewManager(dir)
	create := func(msgs ...agentcore.Message) *Store {
		t.Helper()
		s, err := m.Create("/work")
		if err != nil {
			t.Fatal(err)
		}
		for _, msg := range msgs {
			if err := s.Append(msg); err != nil {
				t.Fatal(err)
			}
		}
		s.Close()
		return s
	}

	reminder := agentcore.UserText("<system-reminder>x</system-reminder>")
	reminder.Kind = "reminder"
	older := create(reminder, agentcore.UserText("fix the bug"), agentcore.UserText("thanks"))
	// Listing stops at the user's first message, so what follows it is
	// never read.
	appendRaw(t, older.Path(), "not json\n")
	time.Sleep(10 * time.Millisecond)
	newer := create(agentcore.UserText("add a test"))
	create(reminder) // the user never wrote in it
	if err := os.WriteFile(dir+"/stale.jsonl", []byte(`{"kind":"header","data":{"version":3}}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	list, err := m.List(func(msg agentcore.Message) (string, bool) { return msg.Text(), msg.Kind == "" })
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].ID != newer.Header().SessionID || list[0].Title != "add a test" {
		t.Fatalf("list = %+v", list)
	}
	if got := list[1]; got.ID != older.Header().SessionID || got.Title != "fix the bug" || got.Cwd != "/work" || !got.Updated.Before(list[0].Updated) {
		t.Fatalf("info = %+v", got)
	}
}

// Two appending to one session would overwrite each other's lines, so one
// open session is all there is.
func TestSessionOpensOnce(t *testing.T) {
	t.Parallel()
	m := NewManager(t.TempDir())
	s, err := m.Create("/project")
	if err != nil {
		t.Fatal(err)
	}
	id := s.Header().SessionID
	if _, _, err := m.Open(id); err == nil || !strings.Contains(err.Error(), "open in another codebot") {
		t.Fatalf("opened a session already open: %v", err)
	}
	s.Close()
	again, _, err := m.Open(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Open(id); err == nil {
		t.Fatal("opened a session already open")
	}
	again.Close()
}
