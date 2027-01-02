package app

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/voocel/agentcore"
	"github.com/voocel/litellm"
	"github.com/voocel/litellm/litellmtest"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/voocel/codebot/internal/agent/sandbox"
	"github.com/voocel/codebot/internal/infra/config"
	"github.com/voocel/codebot/internal/infra/provider"
	"github.com/voocel/codebot/internal/infra/telemetry"
	"github.com/voocel/codebot/internal/interact"
	"github.com/voocel/codebot/internal/session"
	"github.com/voocel/codebot/internal/testutil"
)

const timeout = 10 * time.Second

type call struct {
	system   []string
	msgs     []agentcore.Message
	tools    []string
	thinking *litellm.Thinking
	cache    []string // the TTL of each cache breakpoint, in order
}

// fakeModel is a provider answering each call with the next scripted reply,
// then "done".
type fakeModel struct {
	mu          sync.Mutex
	replies     []litellmtest.Reply
	calls       []call
	cannotDefer bool // the vendor takes no deferred tools
}

func script(replies ...litellmtest.Reply) *fakeModel { return &fakeModel{replies: replies} }

func (m *fakeModel) Name() string { return "fake" }

// Capabilities mimics Anthropic: deferred tools and reasoning efforts.
func (m *fakeModel) Capabilities() litellm.Capabilities {
	return litellm.Capabilities{DeferredTools: !m.cannotDefer, ThinkingEffort: true}
}

func (m *fakeModel) Chat(ctx context.Context, req *litellm.Request) (*litellm.Response, error) {
	return litellmtest.New(m.next(req)).Chat(ctx, req)
}

func (m *fakeModel) Stream(ctx context.Context, req *litellm.Request) (litellm.Stream, error) {
	return litellmtest.New(m.next(req)).Stream(ctx, req)
}

func (m *fakeModel) next(req *litellm.Request) litellmtest.Reply {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := call{thinking: req.Thinking}
	for _, msg := range req.Messages {
		for _, b := range msg.Blocks {
			switch b := b.(type) {
			case litellm.TextBlock:
				if b.Cache != nil {
					c.cache = append(c.cache, b.Cache.TTL)
				}
			case litellm.ToolResultBlock:
				if b.Cache != nil {
					c.cache = append(c.cache, b.Cache.TTL)
				}
			}
		}
		if msg.Role == litellm.RoleSystem {
			for _, b := range msg.Blocks {
				c.system = append(c.system, b.(litellm.TextBlock).Text)
			}
		} else {
			c.msgs = append(c.msgs, agentcore.Message{Role: msg.Role, Blocks: msg.Blocks})
		}
	}
	for _, t := range req.OfferedTools() {
		c.tools = append(c.tools, t.Name)
	}
	m.calls = append(m.calls, c)
	next := text("done")
	if len(m.replies) > 0 {
		next, m.replies = m.replies[0], m.replies[1:]
	}
	return next
}

func (m *fakeModel) call(i int) call {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[i]
}

func (m *fakeModel) last() call { return m.call(m.count() - 1) }

func (m *fakeModel) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

func usage() litellm.Usage { return litellm.Usage{InputTokens: 100, OutputTokens: 10} }

func text(s string) litellmtest.Reply {
	r := litellmtest.Text(s)
	r.Usage = usage()
	return r
}

func use(id, tool string, args any) litellmtest.Reply {
	raw, _ := json.Marshal(args)
	r := litellmtest.Respond(litellm.ToolUseBlock{ID: id, Name: tool, Arguments: string(raw)})
	r.Usage = usage()
	return r
}

// fakeUI answers approvals with choice and records them.
type fakeUI struct {
	mu        sync.Mutex
	choice    interact.Choice
	approvals []interact.Approval
}

func (u *fakeUI) Approve(_ context.Context, req interact.Approval) (interact.Verdict, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.approvals = append(u.approvals, req)
	return interact.Verdict{Choice: u.choice}, nil
}

func (u *fakeUI) Ask(context.Context, []interact.Question) (interact.Answers, error) {
	return interact.Answers{}, interact.ErrUnsupported
}

func (u *fakeUI) asked() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	var tools []string
	for _, a := range u.approvals {
		tools = append(tools, a.Tool)
	}
	return tools
}

type env struct {
	t      *testing.T
	cwd    string
	ui     *fakeUI
	app    *App
	models map[string]*fakeModel // by model name
	idle   chan struct{}
}

type setup struct {
	mode     interact.Mode
	model    string // default claude-sonnet-4-5
	settings map[string]any
	project  map[string]any // the project's settings
	git      bool
	cacheTTL string                  // the frontend's, see Options.CacheTTL
	plugins  []string                // given on the command line, see Options.PluginDirs
	traces   *tracetest.SpanRecorder // where the work is traced, nil for nowhere
}

// boot starts an App with a temporary home and workspace and scripted
// models.
func boot(t *testing.T, s setup, models map[string]*fakeModel) *env {
	t.Helper()
	home := t.TempDir()
	testutil.SetHome(t, home)
	cwd := t.TempDir()
	if s.git {
		gitInit(t, cwd)
	}
	if s.model == "" {
		s.model = "claude-sonnet-4-5"
	}
	if s.mode == "" {
		s.mode = interact.ModeBalanced
	}
	settings := map[string]any{
		"provider":  "anthropic",
		"model":     s.model,
		"snapshot":  false,
		"providers": map[string]any{"anthropic": map[string]any{"api_key": "test", "models": []string{"claude-sonnet-4-5", "claude-opus-4-5"}}},
	}
	for k, v := range s.settings {
		settings[k] = v
	}
	data, _ := json.Marshal(settings)
	if err := os.MkdirAll(filepath.Join(home, ".codebot"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".codebot", "settings.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	if s.project != nil {
		writeJSON(t, config.ProjectSettingsPath(cwd), s.project)
	}

	e := &env{t: t, cwd: cwd, ui: &fakeUI{choice: interact.AllowOnce}, models: models, idle: make(chan struct{}, 64)}
	var tracer *telemetry.Tracer
	if s.traces != nil {
		tracer = telemetry.New(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(s.traces)), "test")
	}
	a, err := Boot(Options{
		Cwd:        cwd,
		Mode:       s.mode,
		Frontend:   Frontend{Name: "test", UI: e.ui, Interactive: true},
		CacheTTL:   s.cacheTTL,
		PluginDirs: s.plugins,
		NewModel: func(spec provider.ModelSpec) (agentcore.Model, error) {
			var p litellm.Provider = script()
			if m, ok := models[spec.Model]; ok {
				p = m
			}
			client, err := litellm.New(p, litellm.WithObservers(tracer.Observer(nil)))
			if err != nil {
				return agentcore.Model{}, err
			}
			return agentcore.Model{Client: client, Request: litellm.Request{Model: spec.Model}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	a.tracer = tracer
	a.Subscribe(func(ev Event) {
		if ev.Kind == SessionEvent && ev.Session.Kind == session.Idle {
			e.idle <- struct{}{}
		}
	})
	e.app = a
	if _, err := a.Open(""); err != nil {
		t.Fatal(err)
	}
	return e
}

// reopen closes the current conversation and resumes its session.
func (e *env) reopen() *Conversation {
	e.t.Helper()
	c := e.app.Current()
	c.Close()
	resumed, err := e.app.Open(c.ID())
	if err != nil {
		e.t.Fatal(err)
	}
	return resumed
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	data, _ := json.Marshal(v)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func gitInit(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// submit waits for the conversation to go idle.
func (e *env) submit(text string) {
	e.t.Helper()
	c := e.app.Current()
	if err := c.Submit(context.Background(), []litellm.Block{litellm.Text(text)}); err != nil {
		e.t.Fatal(err)
	}
	select {
	case <-e.idle:
	case <-time.After(timeout):
		e.t.Fatal("conversation did not go idle")
	}
}

// texts renders the history as "user:hi", "assistant:done", "call:write",
// "tool:w1" ("tool:w1!" for an error), leaving out context messages; see
// told.
func texts(msgs []agentcore.Message) []string {
	var out []string
	for _, m := range msgs {
		if result, ok := m.ToolResult(); ok {
			id := result.ToolUseID
			if result.IsError {
				id += "!"
			}
			out = append(out, "tool:"+id)
			continue
		}
		switch {
		case strings.HasPrefix(m.Kind, kindContext):
		case m.Kind == agentcore.KindSummary:
			out = append(out, "summary")
		case len(m.ToolCalls()) > 0:
			out = append(out, "call:"+m.ToolCalls()[0].Name)
		default:
			out = append(out, string(m.Role)+":"+m.Text())
		}
	}
	return out
}

// told returns the keys of the context messages in msgs, in order.
func told(msgs []agentcore.Message) []string {
	var keys []string
	for _, m := range msgs {
		if key, ok := strings.CutPrefix(m.Kind, kindContext); ok {
			keys = append(keys, key)
		}
	}
	return keys
}

// extends reports whether cur starts with prev: the same system prompt,
// then prev's messages.
func extends(cur, prev call) bool {
	if !slices.Equal(cur.system, prev.system) || len(cur.msgs) < len(prev.msgs) {
		return false
	}
	for i, m := range prev.msgs {
		if cur.msgs[i].Role != m.Role || cur.msgs[i].Text() != m.Text() {
			return false
		}
	}
	return true
}

// Context is resent only when it changes, after the earlier messages, so
// every request extends the previous one.
func TestContextChangesAreAppended(t *testing.T) {
	model := script()
	e := boot(t, setup{git: true}, map[string]*fakeModel{"claude-sonnet-4-5": model})
	c := e.app.Current()

	e.submit("one")
	e.submit("two")
	if got, want := told(c.History()), []string{"environment", "skills", "memory", "git", "tools"}; !slices.Equal(got, want) {
		t.Fatalf("told %q, want %q", got, want)
	}

	if err := os.WriteFile(filepath.Join(e.cwd, "AGENTS.md"), []byte("project rule"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.app.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.submit("three")
	// The new file and the git status showing it.
	if got := told(c.History())[5:]; !slices.Equal(got, []string{"project", "git"}) {
		t.Fatalf("told after the reload %q", got)
	}
	for i := 1; i < model.count(); i++ {
		if !extends(model.call(i), model.call(i-1)) {
			t.Fatalf("call %d does not extend call %d", i, i-1)
		}
	}
}

// A resumed conversation keeps its earlier requests and is told what
// changed since.
func TestResumeTellsWhatChanged(t *testing.T) {
	model := script()
	e := boot(t, setup{}, map[string]*fakeModel{"claude-sonnet-4-5": model})
	e.submit("hi")
	if err := os.WriteFile(filepath.Join(e.cwd, "AGENTS.md"), []byte("project rule"), 0o644); err != nil {
		t.Fatal(err)
	}

	resumed := e.reopen()
	e.submit("again")

	if got, want := told(resumed.History()), []string{"environment", "skills", "memory", "tools", "project"}; !slices.Equal(got, want) {
		t.Fatalf("told %q, want %q", got, want)
	}
	if !extends(model.call(1), model.call(0)) {
		t.Fatal("the resumed conversation does not extend the request it made")
	}
}

// A side question uses the conversation's settings, thinking included, so it
// hits the prompt cache. It adds nothing to the history.
func TestSideCallsExtendTheConversation(t *testing.T) {
	model := script(text("hello"), text("an answer"), text("run the tests"))
	e := boot(t, setup{settings: map[string]any{"reasoning_effort": "high"}}, map[string]*fakeModel{"claude-sonnet-4-5": model})
	e.submit("hi")
	c := e.app.Current()
	n := len(c.History())

	if answer, err := c.Query(context.Background(), "what?"); err != nil || answer != "an answer" {
		t.Fatalf("query = %q, %v", answer, err)
	}
	if _, err := c.Suggest(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := len(c.History()); got != n {
		t.Fatalf("history has %d messages after the side calls, %d before", got, n)
	}
	main := model.call(0)
	if main.thinking == nil || main.thinking.Effort != "high" {
		t.Fatalf("the conversation thinks with %+v", main.thinking)
	}
	for i := 1; i <= 2; i++ {
		side := model.call(i)
		if !reflect.DeepEqual(side.thinking, main.thinking) || !extends(side, main) {
			t.Fatalf("side call %d does not extend the conversation: thinking %+v", i, side.thinking)
		}
	}
}

// Every cache breakpoint uses the frontend's TTL.
func TestCacheTTL(t *testing.T) {
	for _, ttl := range []string{"", "1h"} {
		model := script()
		e := boot(t, setup{cacheTTL: ttl}, map[string]*fakeModel{"claude-sonnet-4-5": model})
		e.submit("hi")
		// The system prompt's breakpoint, then the prompt's.
		if got := model.last().cache; !slices.Equal(got, []string{ttl, ttl}) {
			t.Errorf("frontend %q: breakpoints %q", ttl, got)
		}
	}
}

// The hook's context gets a message of its own.
func TestHookContextGoesAheadOfTheInput(t *testing.T) {
	hooks := map[string]any{"UserPromptSubmit": []map[string]any{{"type": "command", "command": `echo '{"additional_context":"be concise"}'`}}}
	e := boot(t, setup{settings: map[string]any{"hooks": hooks}}, map[string]*fakeModel{"claude-sonnet-4-5": script()})
	e.submit("hi")

	history := e.app.Current().History()
	i := slices.IndexFunc(history, func(m agentcore.Message) bool { return m.Kind == kindReminder })
	if i < 0 || !strings.Contains(history[i].Text(), "be concise") || history[i+1].Text() != "hi" {
		t.Fatalf("history = %q", texts(history))
	}
}

// A tool its MCP server stops offering stays in the conversation and fails
// when called.
func TestGrowTools(t *testing.T) {
	tool := func(name, version string) agentcore.Tool {
		return agentcore.Tool{Name: name, Description: version, Run: func(context.Context, json.RawMessage) (agentcore.Result, error) {
			return agentcore.TextResult(version), nil
		}}
	}
	tools := growTools(nil, []agentcore.Tool{tool("b", "1"), tool("c", "1")})
	tools = growTools(tools, []agentcore.Tool{tool("a", "2"), tool("c", "2")})

	var got []string
	for _, t := range tools {
		got = append(got, t.Name+t.Description)
	}
	if want := []string{"b1", "c2", "a2"}; !slices.Equal(got, want) {
		t.Fatalf("tools = %q, want %q", got, want)
	}
	if _, err := tools[0].Run(context.Background(), nil); err == nil {
		t.Fatal("a tool no longer offered ran")
	}
	if res, err := tools[1].Run(context.Background(), nil); err != nil || res.Text() != "2" {
		t.Fatalf("the tool offered again runs %v, %v", res, err)
	}
}

func TestOpenResumesASession(t *testing.T) {
	e := boot(t, setup{}, map[string]*fakeModel{"claude-sonnet-4-5": script(text("hello"))})
	e.submit("hi")
	first := e.app.Current()
	id := first.ID()

	fresh, err := e.app.Open("")
	if err != nil {
		t.Fatal(err)
	}
	if fresh.ID() == id || len(fresh.History()) != 0 {
		t.Fatalf("Open(\"\") did not start a new session")
	}
	resumed, err := e.app.Open(id)
	if err != nil {
		t.Fatal(err)
	}
	if got := texts(resumed.History()); !slices.Equal(got, []string{"user:hi", "assistant:hello"}) {
		t.Fatalf("resumed history = %q", got)
	}
	// The replaced conversation is closed, so its input goes nowhere.
	n := len(resumed.History())
	_ = first.Submit(context.Background(), []litellm.Block{litellm.Text("late")})
	if got := len(resumed.History()); got != n {
		t.Fatalf("closed conversation reached the open one: %d messages", got)
	}
}

func TestApprovalAsksTheUI(t *testing.T) {
	model := script(use("t1", "bash", map[string]string{"command": "touch made"}), text("ok"))
	e := boot(t, setup{}, map[string]*fakeModel{"claude-sonnet-4-5": model})
	e.ui.choice = interact.Deny

	e.submit("make a file")

	if got := e.ui.asked(); !slices.Equal(got, []string{"bash"}) {
		t.Fatalf("approvals = %q, want [bash]", got)
	}
	if _, err := os.Stat(filepath.Join(e.cwd, "made")); !os.IsNotExist(err) {
		t.Fatalf("denied command ran: %v", err)
	}
	if got := texts(e.app.Current().History()); !slices.Contains(got, "tool:t1!") {
		t.Fatalf("history = %q, want a failed bash result", got)
	}
}

// With the sandbox on, commands run in it without asking, so one writing
// outside the workspace fails; one that asks to leave it is asked about.
func TestSandboxedBash(t *testing.T) {
	s, err := sandbox.New(false)
	if err != nil {
		t.Skipf("no sandbox here: %v", err)
	}
	s.Close()
	// Not in the temp directory, which sandboxed commands may write to.
	outside, err := os.MkdirTemp(".", ".sandbox-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(outside) })
	if outside, err = filepath.Abs(outside); err != nil {
		t.Fatal(err)
	}
	model := script(
		use("t1", "bash", map[string]any{"command": "touch inside"}),
		use("t2", "bash", map[string]any{"command": "touch " + outside + "/escaped"}),
		use("t3", "bash", map[string]any{"command": "touch " + outside + "/approved", "unsandboxed": true}),
		text("ok"))
	e := boot(t, setup{settings: map[string]any{"sandbox": map[string]any{"enabled": true}}}, map[string]*fakeModel{"claude-sonnet-4-5": model})

	e.submit("make files")

	if _, err := os.Stat(filepath.Join(e.cwd, "inside")); err != nil {
		t.Errorf("the sandboxed command did not run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "escaped")); !os.IsNotExist(err) {
		t.Errorf("a sandboxed command wrote outside the workspace: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "approved")); err != nil {
		t.Errorf("the approved unsandboxed command did not run: %v", err)
	}
	if got := e.ui.approvals; len(got) != 1 || !got[0].Unsandboxed {
		t.Errorf("approvals %+v, want one, for the unsandboxed command", got)
	}
}

// A sandboxed command keeps off git's directory, codebot's settings and
// the hooks core.hooksPath names, while a worktree codebot keeps in
// .codebot stays writable.
func TestSandboxProtectsWhatRunsLater(t *testing.T) {
	s, err := sandbox.New(false)
	if err != nil {
		t.Skipf("no sandbox here: %v", err)
	}
	defer s.Close()
	// Not in the temp directory, which sandboxed commands may write to.
	repo, err := os.MkdirTemp(".", ".sandbox-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(repo) })
	if repo, err = filepath.Abs(repo); err != nil {
		t.Fatal(err)
	}
	gitInit(t, repo)
	wt := filepath.Join(repo, ".codebot", "worktrees", "wt")
	for _, args := range [][]string{{"config", "core.hooksPath", ".husky"}, {"worktree", "add", "-q", wt}} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	// What exists: on Linux the sandbox can cover nothing else.
	if err := os.Mkdir(filepath.Join(repo, ".husky"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeJSON(t, filepath.Join(repo, ".codebot", "settings.json"), map[string]any{})
	writable := []string{repo, wt}
	for _, c := range []struct {
		path string
		ok   bool
	}{
		{filepath.Join(repo, "main.go"), true},
		{filepath.Join(wt, "main.go"), true},
		{filepath.Join(repo, ".git", "commondir"), false},
		{filepath.Join(wt, ".git"), false},
		{filepath.Join(repo, ".codebot", "settings.json"), false},
		{filepath.Join(repo, ".husky", "pre-commit"), false},
	} {
		argv := s.Wrap([]string{"/bin/sh", "-c", "echo x > \"$0\"", c.path}, writable, persistentIn(writable))
		if out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput(); (err == nil) != c.ok {
			t.Errorf("%s: wrote = %v, want %v: %s", c.path, err == nil, c.ok, out)
		}
	}
}

// A turn is traced as the user's input and the answer, with the model calls
// and the sub-agent beneath it, beside the call that asked for it, and the
// sub-agent's tool calls beneath that, a refused call and its approval
// included; a side question and a suggestion are traces of their own. All of
// them are the conversation's.
func TestWorkIsTraced(t *testing.T) {
	model := script(
		use("s1", "subagent", map[string]string{"agent": "general-purpose", "task": "make a file"}),
		use("t1", "bash", map[string]string{"command": "touch made"}),
		text("could not"),
		text("ok"),
		text("an answer"),
		text("run the tests"),
	)
	traces := tracetest.NewSpanRecorder()
	e := boot(t, setup{traces: traces}, map[string]*fakeModel{"claude-sonnet-4-5": model})
	e.ui.choice = interact.Deny
	e.submit("delegate it")
	c := e.app.Current()
	if _, err := c.Query(context.Background(), "what?"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Suggest(context.Background()); err != nil {
		t.Fatal(err)
	}

	spans := map[string][]sdktrace.ReadOnlySpan{}
	for _, s := range traces.Ended() {
		spans[s.Name()] = append(spans[s.Name()], s)
		if got := attr(s, "langfuse.session.id"); got != c.ID() {
			t.Errorf("%s is of session %q", s.Name(), got)
		}
	}
	one := func(name string) sdktrace.ReadOnlySpan {
		t.Helper()
		if len(spans[name]) != 1 {
			t.Fatalf("%d spans %q among %v", len(spans[name]), name, slices.Collect(maps.Keys(spans)))
		}
		return spans[name][0]
	}
	under := func(child, parent sdktrace.ReadOnlySpan) {
		t.Helper()
		if child.Parent().SpanID() != parent.SpanContext().SpanID() {
			t.Errorf("%s is not under %s", child.Name(), parent.Name())
		}
	}
	turn := one("invoke_agent codebot")
	if attr(turn, "langfuse.trace.name") != "turn" || attr(turn, "langfuse.observation.input") != "delegate it" ||
		attr(turn, "langfuse.observation.output") != "ok" || attr(turn, "langfuse.trace.tags") != `["test"]` ||
		attr(turn, "langfuse.observation.metadata.model") != "anthropic/claude-sonnet-4-5" {
		t.Errorf("turn %v", turn.Attributes())
	}
	sub, bash, approval := one("invoke_agent general-purpose"), one("execute_tool bash"), one("approval")
	under(sub, turn)
	under(bash, sub)
	under(approval, bash)
	if attr(bash, "langfuse.observation.level") != "ERROR" || attr(approval, "langfuse.observation.output") != "deny" {
		t.Errorf("the refused call %v, its approval %v", bash.Attributes(), approval.Attributes())
	}
	calls := spans["chat"]
	if len(calls) != 6 {
		t.Fatalf("%d model calls", len(calls))
	}
	under(calls[0], turn)
	under(calls[1], sub)
	for name, input := range map[string]string{"btw": "what?", "suggestion": ""} {
		if s := one(name); s.Parent().IsValid() || attr(s, "langfuse.trace.name") != name || attr(s, "langfuse.observation.input") != input {
			t.Errorf("%s %v", name, s.Attributes())
		}
	}
}

func attr(s sdktrace.ReadOnlySpan, key string) string {
	for _, kv := range s.Attributes() {
		if string(kv.Key) == key {
			return kv.Value.Emit()
		}
	}
	return ""
}

// A sub-agent runs its own loop under the same permission mode.
func TestSubagentToolCallsAskTheUI(t *testing.T) {
	model := script(
		use("s1", "subagent", map[string]string{"agent": "general-purpose", "task": "make a file"}),
		use("t1", "bash", map[string]string{"command": "touch made"}),
		text("could not"),
		text("ok"),
	)
	e := boot(t, setup{}, map[string]*fakeModel{"claude-sonnet-4-5": model})
	e.ui.choice = interact.Deny

	e.submit("delegate it")

	if got := e.ui.asked(); !slices.Equal(got, []string{"bash"}) {
		t.Fatalf("approvals = %q, want [bash]", got)
	}
	if _, err := os.Stat(filepath.Join(e.cwd, "made")); !os.IsNotExist(err) {
		t.Fatalf("denied command ran: %v", err)
	}
}

// A skill's allowed tools run without asking for the rest of the run that
// invoked it, and ask again in the next run.
func TestSkillGrantsLastForTheRun(t *testing.T) {
	model := script(
		use("k1", "skill", map[string]string{"skill": "toucher"}),
		use("b1", "bash", map[string]string{"command": "touch made"}),
		text("ok"),
		use("b2", "bash", map[string]string{"command": "touch again"}),
		text("ok"),
	)
	e := boot(t, setup{}, map[string]*fakeModel{"claude-sonnet-4-5": model})
	e.ui.choice = interact.Deny
	writeSkill(t, filepath.Join(os.Getenv("HOME"), ".codebot", "skills"), "toucher", "---\ndescription: touches files\nallowed-tools: [\"Bash(touch *)\"]\n---\nTouch the file.\n")
	if _, err := e.app.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}

	e.submit("touch it")
	if _, err := os.Stat(filepath.Join(e.cwd, "made")); err != nil {
		t.Fatalf("the granted command did not run: %v", err)
	}
	if got := e.ui.asked(); len(got) != 0 {
		t.Fatalf("approvals during the skill's run = %q, want none", got)
	}

	e.submit("again")
	if got := e.ui.asked(); !slices.Equal(got, []string{"bash"}) {
		t.Fatalf("approvals in the next run = %q, want [bash]", got)
	}
	if _, err := os.Stat(filepath.Join(e.cwd, "again")); !os.IsNotExist(err) {
		t.Fatalf("the grant outlived its run: %v", err)
	}
}

// A vendor that supports deferred tools gets tool_search to load the rest,
// web_fetch among them; other vendors get every tool.
func TestDeferredToolsLoadThroughToolSearch(t *testing.T) {
	for _, cannotDefer := range []bool{false, true} {
		model := script()
		model.cannotDefer = cannotDefer
		e := boot(t, setup{}, map[string]*fakeModel{"claude-sonnet-4-5": model})

		e.submit("hi")

		tools := model.last().tools
		search, fetch := slices.Contains(tools, "tool_search"), slices.Contains(tools, "web_fetch")
		if search == cannotDefer || fetch != cannotDefer {
			t.Errorf("cannot defer %v: tools sent = %q", cannotDefer, tools)
		}
	}
}

func TestSetModelAppliesToTheNextRun(t *testing.T) {
	sonnet, opus := script(), script(text("from opus"))
	e := boot(t, setup{}, map[string]*fakeModel{"claude-sonnet-4-5": sonnet, "claude-opus-4-5": opus})
	c := e.app.Current()

	if err := c.SetModel("anthropic", "claude-opus-4-5", ""); err != nil {
		t.Fatal(err)
	}
	e.submit("hi")

	if sonnet.count() != 0 || opus.count() != 1 {
		t.Fatalf("calls: sonnet %d, opus %d", sonnet.count(), opus.count())
	}
	if st := c.Status(); st.Model != "claude-opus-4-5" {
		t.Fatalf("status model = %q", st.Model)
	}
	layers, err := config.Load(e.cwd)
	if err != nil {
		t.Fatal(err)
	}
	if m := layers.User.Model; m == nil || *m != "claude-opus-4-5" {
		t.Fatalf("the user's model = %v, want the new model remembered", m)
	}

	// The session records the model it ran on; resuming picks it up.
	resumed := e.reopen()
	if st := resumed.Status(); st.Model != "claude-opus-4-5" {
		t.Fatalf("resumed model = %q", st.Model)
	}

	// A new session starts on it too, as it would in a new process.
	fresh, err := e.app.Open("")
	if err != nil {
		t.Fatal(err)
	}
	if st := fresh.Status(); st.Model != "claude-opus-4-5" {
		t.Fatalf("new session model = %q, want the remembered model", st.Model)
	}
}

func TestPostStopValidationSendsTheAgentBackOnce(t *testing.T) {
	model := script(
		use("w1", "write", map[string]string{"file_path": "a.txt", "content": "x"}),
		text("done"),
		text("still done"),
	)
	hooks := map[string]any{"PostStopValidation": []map[string]any{{"type": "command", "command": "echo broken; exit 1"}}}
	e := boot(t, setup{mode: interact.ModeTrust, settings: map[string]any{"hooks": hooks}}, map[string]*fakeModel{"claude-sonnet-4-5": model})

	e.submit("write it")

	got := texts(e.app.Current().History())
	var reminders int
	for _, s := range got {
		if strings.HasPrefix(s, "user:<system-reminder>") && strings.Contains(s, "broken") {
			reminders++
		}
	}
	if reminders != 1 || got[len(got)-1] != "assistant:still done" {
		t.Fatalf("history = %q, want one validation reminder and the run to end", got)
	}
}

func shellPath(path string) string {
	return "'" + strings.ReplaceAll(filepath.ToSlash(path), "'", "'\\''") + "'"
}

// A sub-agent's edits also run the PostToolUse hooks and the validation
// after them.
func TestSubagentEditsAreValidated(t *testing.T) {
	model := script(
		use("s1", "subagent", map[string]string{"agent": "general-purpose", "task": "write a.txt"}),
		use("w1", "write", map[string]string{"file_path": "a.txt", "content": "x"}),
		text("written"),
		text("done"),
		text("still done"),
	)
	posted := filepath.Join(t.TempDir(), "posted")
	hooks := map[string]any{
		"PostToolUse":        []map[string]any{{"type": "command", "matcher": "write", "command": "touch " + shellPath(posted)}},
		"PostStopValidation": []map[string]any{{"type": "command", "command": "echo broken; exit 1"}},
	}
	e := boot(t, setup{mode: interact.ModeTrust, settings: map[string]any{"hooks": hooks}}, map[string]*fakeModel{"claude-sonnet-4-5": model})

	e.submit("delegate it")

	var reminders int
	for _, s := range texts(e.app.Current().History()) {
		if strings.HasPrefix(s, "user:<system-reminder>") && strings.Contains(s, "broken") {
			reminders++
		}
	}
	if reminders != 1 {
		t.Fatalf("validation reminders = %d, want 1", reminders)
	}
	deadline := time.Now().Add(timeout)
	for {
		if _, err := os.Stat(posted); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the PostToolUse hook did not run for the sub-agent's write")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestNotificationHookFiresWhenTheAgentIsDone(t *testing.T) {
	out := filepath.Join(t.TempDir(), "notified")
	hooks := map[string]any{"Notification": []map[string]any{{"type": "command", "command": "cat > " + shellPath(out)}}}
	e := boot(t, setup{settings: map[string]any{"hooks": hooks}}, map[string]*fakeModel{"claude-sonnet-4-5": script(text("hello"))})

	e.submit("hi")

	// The hook runs asynchronously.
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, _ := os.ReadFile(out)
		if strings.Contains(string(data), "agent response complete") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("Notification hook payload = %q", data)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestWorktreeMovesTheConversation(t *testing.T) {
	model := script()
	e := boot(t, setup{git: true}, map[string]*fakeModel{"claude-sonnet-4-5": model})
	c := e.app.Current()
	e.submit("hi")

	dir, err := c.EnterWorktree("try")
	if err != nil {
		t.Fatal(err)
	}
	if c.Cwd() != dir || c.Worktree() != dir {
		t.Fatalf("cwd = %q, worktree = %q, want %q", c.Cwd(), c.Worktree(), dir)
	}
	e.submit("again")
	// The move is told after the earlier context.
	history := c.History()
	if got := told(history)[5:]; !slices.Equal(got, []string{"environment", "git"}) {
		t.Fatalf("told after the move %q", got)
	}
	if moved := history[len(history)-4].Text(); !strings.Contains(moved, "Working directory: "+dir) {
		t.Fatalf("the environment does not state the worktree: %q", moved)
	}
	if !extends(model.call(1), model.call(0)) {
		t.Fatal("the move changed the requests made before it")
	}

	res, err := c.ExitWorktree(false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Kept || c.Cwd() != e.cwd || c.Worktree() != "" {
		t.Fatalf("exit = %+v, cwd = %q", res, c.Cwd())
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("clean worktree was not removed: %v", err)
	}
}

// A skill gated on paths follows the conversation into a worktree.
func TestWorktreeSkillsFollowTheWorkspace(t *testing.T) {
	e := boot(t, setup{git: true}, map[string]*fakeModel{"claude-sonnet-4-5": script()})
	writeSkill(t, filepath.Join(os.Getenv("HOME"), ".codebot", "skills"), "marked", "---\ndescription: only where marker.txt is\npaths: [marker.txt]\n---\nbody\n")
	// The marker is untracked, so a worktree doesn't have it.
	if err := os.WriteFile(filepath.Join(e.cwd, "marker.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	reload := func() {
		if _, err := e.app.Reload(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	reload()
	c := e.app.Current()
	active := func() bool {
		return slices.ContainsFunc(c.Skills(), func(s Skill) bool { return s.Name == "marked" })
	}
	if !active() {
		t.Fatal("skill is not active in the workspace holding its marker")
	}

	dir, err := c.EnterWorktree("try")
	if err != nil {
		t.Fatal(err)
	}
	if active() {
		t.Fatal("skill is active in a worktree without its marker")
	}

	// Active skills are recomputed on move and reload, like the context the
	// model sees.
	if err := os.WriteFile(filepath.Join(dir, "marker.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	reload()
	if !active() {
		t.Fatal("skill is not active in the worktree holding its marker")
	}
}

// "Don't ask again" is remembered for the project until forgotten.
func TestForgetARememberedApproval(t *testing.T) {
	model := script(
		use("b1", "bash", map[string]string{"command": "touch made.txt"}), text("made"),
		use("b2", "bash", map[string]string{"command": "touch again.txt"}), text("made again"),
	)
	e := boot(t, setup{}, map[string]*fakeModel{"claude-sonnet-4-5": model})
	e.ui.choice = interact.AllowAlways
	e.submit("make it")

	approvals := e.app.Approvals()
	if len(approvals) != 1 || approvals[0].Name != "touch" || !approvals[0].Command || approvals[0].Example != "touch made.txt" {
		t.Fatalf("approvals = %+v", approvals)
	}
	if err := e.app.Forget(approvals[0].Key); err != nil {
		t.Fatal(err)
	}
	if got := e.app.Approvals(); len(got) != 0 {
		t.Fatalf("approvals after forgetting = %+v", got)
	}
	e.ui.choice = interact.AllowOnce
	e.submit("make another")
	if got := e.ui.asked(); !slices.Equal(got, []string{"bash", "bash"}) {
		t.Fatalf("asked %v: the forgotten approval still holds", got)
	}
}

// Going back to before a run puts back the files and cuts the conversation
// back, as if the run never was.
func TestRewindGoesBackToBeforeARun(t *testing.T) {
	model := script(
		use("w1", "write", map[string]string{"file_path": "a.txt", "content": "x"}), text("wrote a"),
		use("w2", "write", map[string]string{"file_path": "b.txt", "content": "y"}), text("wrote b"),
	)
	e := boot(t, setup{git: true, mode: interact.ModeTrust, settings: map[string]any{"snapshot": true}}, map[string]*fakeModel{"claude-sonnet-4-5": model})
	e.submit("write a")
	e.submit("write b")

	c := e.app.Current()
	cps := c.Checkpoints()
	if len(cps) != 2 || cps[0].Prompt != "write a" || cps[1].Prompt != "write b" {
		t.Fatalf("checkpoints = %+v", cps)
	}
	if changed, err := c.Changed(cps[1]); err != nil || !slices.Equal(changed, []string{"b.txt"}) {
		t.Fatalf("changed = %q, %v", changed, err)
	}
	changed, err := c.Rewind(cps[1], true, true)
	if err != nil || !slices.Equal(changed, []string{"b.txt"}) {
		t.Fatalf("rewind: changed = %q, %v", changed, err)
	}
	if _, err := os.Stat(filepath.Join(e.cwd, "b.txt")); !os.IsNotExist(err) {
		t.Fatalf("b.txt survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.cwd, "a.txt")); err != nil {
		t.Fatalf("a.txt went too: %v", err)
	}
	if got := strings.Join(texts(c.History()), " "); got != "user:write a call:write tool:w1 assistant:wrote a" {
		t.Fatalf("history = %s", got)
	}
	if got := c.Checkpoints(); len(got) != 1 {
		t.Fatalf("checkpoints = %+v", got)
	}
}

// A request the conversation no longer holds, as after a compaction, can't
// be gone back to, and its files stay as they are.
func TestRewindToAGoneRequestChangesNothing(t *testing.T) {
	model := script(use("w1", "write", map[string]string{"file_path": "a.txt", "content": "x"}), text("wrote a"), text("summary"))
	e := boot(t, setup{git: true, mode: interact.ModeTrust, settings: map[string]any{"snapshot": true}}, map[string]*fakeModel{"claude-sonnet-4-5": model})
	e.submit("write a")
	c := e.app.Current()
	cp := c.Checkpoints()[0]
	if err := c.Compact(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Rewind(cp, true, true); err == nil {
		t.Fatal("went back to a request the conversation no longer holds")
	}
	if _, err := os.Stat(filepath.Join(e.cwd, "a.txt")); err != nil {
		t.Fatalf("the files went back anyway: %v", err)
	}
}

// Files put back under a conversation that stays are pointed out to the
// agent, which would otherwise go on from its changes.
func TestRewindingTheFilesAloneTellsTheAgent(t *testing.T) {
	model := script(use("w1", "write", map[string]string{"file_path": "a.txt", "content": "x"}), text("wrote a"))
	e := boot(t, setup{git: true, mode: interact.ModeTrust, settings: map[string]any{"snapshot": true}}, map[string]*fakeModel{"claude-sonnet-4-5": model})
	e.submit("write a")

	c := e.app.Current()
	if _, err := c.Rewind(c.Checkpoints()[0], true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(e.cwd, "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("a.txt survived: %v", err)
	}
	e.submit("go on")
	var note string
	for _, m := range model.last().msgs {
		if strings.Contains(m.Text(), "put the files back") {
			note = m.Text()
		}
	}
	if !strings.Contains(note, `"write a"`) || !strings.Contains(note, "a.txt") {
		t.Fatalf("the next run was not told; it got %q", texts(model.last().msgs))
	}
}

// A compaction or a rewind takes what the model read out of its history, so
// it reads a file again before it overwrites it.
func TestHistoryRewritesForgetReads(t *testing.T) {
	read := use("r1", "read", map[string]string{"file_path": "a.txt"})
	write := func(id string) litellmtest.Reply {
		return use(id, "write", map[string]string{"file_path": "a.txt", "content": "new"})
	}
	model := script(read, text("read it"), text("<summary>s</summary>"), write("w1"), text("refused"), read, text("read it"), write("w2"), text("refused"))
	e := boot(t, setup{mode: interact.ModeTrust}, map[string]*fakeModel{"claude-sonnet-4-5": model})
	path := filepath.Join(e.cwd, "a.txt")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := e.app.Current()
	e.submit("read a")
	if err := c.Compact(context.Background(), ""); err != nil {
		t.Fatal(err)
	}
	select { // the compaction's
	case <-e.idle:
	case <-time.After(timeout):
		t.Fatal("conversation did not go idle")
	}
	unchanged := func(after string) {
		t.Helper()
		if b, _ := os.ReadFile(path); string(b) != "old" {
			t.Fatalf("overwrote a file whose read %s took: %q", after, b)
		}
	}
	e.submit("overwrite a")
	unchanged("the compaction")
	e.submit("read a again")
	if _, err := c.Rewind(c.Checkpoints()[1], false, true); err != nil {
		t.Fatal(err)
	}
	e.submit("overwrite a")
	unchanged("the rewind")
}

// Without checkpoints of the files only the conversation goes back.
func TestRewindWithoutFileCheckpoints(t *testing.T) {
	e := boot(t, setup{}, map[string]*fakeModel{"claude-sonnet-4-5": script(text("hi"))})
	e.submit("hello")
	c := e.app.Current()
	cp := c.Checkpoints()[0]
	if _, err := c.Changed(cp); err == nil {
		t.Fatal("files can go back without checkpoints")
	}
	if _, err := c.Rewind(cp, true, true); err == nil {
		t.Fatal("rewound the files without checkpoints")
	}
	if _, err := c.Rewind(cp, false, true); err != nil || len(c.History()) != 0 {
		t.Fatalf("rewind: %v, history %q", err, texts(c.History()))
	}
}

// Prompt invokes a skill the user can invoke, "/name args", and submits
// anything else as it is; a skill that forks answers without a run.
func TestPromptInvokesSkillCommands(t *testing.T) {
	e := boot(t, setup{}, nil)
	skills := filepath.Join(os.Getenv("HOME"), ".codebot", "skills")
	writeSkill(t, skills, "hidden", "---\ndescription: the model's alone\nuser-invocable: false\n---\nDo it.\n")
	writeSkill(t, skills, "asker", "---\ndescription: asks a sub-agent\ncontext: fork\n---\nFind it.\n")
	if _, err := e.app.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := e.app.Current()
	prompt := func(blocks ...litellm.Block) (string, agentcore.Message) {
		t.Helper()
		answer, err := c.Prompt(context.Background(), blocks)
		if err != nil {
			t.Fatal(err)
		}
		if answer == "" {
			select {
			case <-e.idle:
			case <-time.After(timeout):
				t.Fatal("conversation did not go idle")
			}
		}
		history := c.History()
		return answer, history[len(history)-2] // the input, then "done"
	}

	if _, in := prompt(litellm.Text("/init  the tests ")); in.Kind != kindSkill || in.Blocks[0].(litellm.TextBlock).Text != "/init the tests" {
		t.Errorf("/init went in as %q %q, want the skill", in.Kind, in.Text())
	}
	// The skill as typed titles the session.
	if list, err := e.app.Sessions(); err != nil || len(list) != 1 || list[0].Title != "/init the tests" {
		t.Errorf("sessions = %+v, %v; want the one titled by the skill", list, err)
	}
	for _, typed := range []string{"/hidden now", "/usr/bin is gone"} {
		if _, in := prompt(litellm.Text(typed)); in.Kind != "" || in.Text() != typed {
			t.Errorf("%q went in as %q %q, want the text as it is", typed, in.Kind, in.Text())
		}
	}
	if _, in := prompt(litellm.Text("/init"), litellm.ImageBlock{Data: []byte("png"), MIME: "image/png"}); in.Kind != "" {
		t.Errorf("/init with an image went in as %q, want the input as it is", in.Kind)
	}

	before := len(c.History())
	if answer, err := c.Prompt(context.Background(), []litellm.Block{litellm.Text("/asker where")}); err != nil || answer != "done" {
		t.Errorf("/asker answered %q, %v; want the sub-agent's answer", answer, err)
	}
	if len(c.History()) != before {
		t.Error("a skill that forks added to the conversation")
	}
}

// Conversations open side by side, each in its own mode; a session opens
// once, and only in the project or another checkout of it.
func TestConversationsSideBySide(t *testing.T) {
	e := boot(t, setup{git: true}, nil)
	a, err := e.app.Start("", e.cwd, Frontend{UI: e.ui})
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.app.Start("", e.cwd, Frontend{UI: e.ui})
	if err != nil {
		t.Fatal(err)
	}
	a.SetMode(interact.ModeTrust)
	if b.Mode() != interact.ModeBalanced || e.app.Current().Mode() != interact.ModeBalanced {
		t.Fatalf("modes %v %v, want only the first one switched", b.Mode(), e.app.Current().Mode())
	}
	if _, err := e.app.Start(b.ID(), e.cwd, Frontend{}); err == nil {
		t.Fatal("an open session opened again")
	}
	if _, err := e.app.Start("", t.TempDir(), Frontend{}); err == nil {
		t.Fatal("a conversation opened outside the project")
	}
	wt := filepath.Join(t.TempDir(), "wt")
	if out, err := exec.Command("git", "-C", e.cwd, "worktree", "add", "-q", "-b", "wt", wt).CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, out)
	}
	c, err := e.app.Start("", wt, Frontend{})
	if err != nil || c.Cwd() != wt {
		t.Fatalf("a linked worktree's conversation: %v", err)
	}
	c.Close()
	if c, err := e.app.Open(c.ID()); err != nil || c.Cwd() != wt {
		t.Fatalf("the worktree's session opened again in %s: %v", c.Cwd(), err)
	}

	b.Close()
	if _, err := e.app.Start(b.ID(), e.cwd, Frontend{}); err != nil {
		t.Fatalf("a closed session did not open again: %v", err)
	}
}

// A frontend's MCP servers join the settings' own, which win a name both
// use.
func TestFrontendMCPServers(t *testing.T) {
	e := boot(t, setup{settings: map[string]any{"mcp_servers": map[string]any{"docs": map[string]any{"command": "ours"}}}}, nil)
	e.app.mu.Lock()
	e.app.offeredMCP = map[string]config.MCPServer{"docs": {Command: "theirs"}, "extra": {Command: "extra"}}
	e.app.mu.Unlock()
	got := e.app.mcpServers()
	if len(got) != 2 || got["docs"].Command != "ours" || got["extra"].Command != "extra" {
		t.Fatalf("servers %v", got)
	}
}
