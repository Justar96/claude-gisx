package app

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsDisableFalsy(t *testing.T) {
	for _, s := range []string{"", "0", "false", "FALSE", "False"} {
		if !isDisableFalsy(s) {
			t.Errorf("isDisableFalsy(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"1", "true", "yes", "on"} {
		if isDisableFalsy(s) {
			t.Errorf("isDisableFalsy(%q) = true, want false", s)
		}
	}
}

func TestComputeCompactState(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		ctx  int
		want compactState
	}{
		{"nothing set → Claude Code picks", nil, 200_000, compactState{}},
		{"DISABLE_COMPACT=1 → off", map[string]string{"DISABLE_COMPACT": "1"}, 200_000, compactState{off: true}},
		{"DISABLE_AUTO_COMPACT=1 → off", map[string]string{"DISABLE_AUTO_COMPACT": "1"}, 200_000, compactState{off: true}},
		{"DISABLE_COMPACT=0 → ignored", map[string]string{"DISABLE_COMPACT": "0"}, 200_000, compactState{}},
		{"window", map[string]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "360000"}, 1_000_000, compactState{window: 360_000}},
		{"window capped at the model", map[string]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "500000"}, 200_000, compactState{window: 200_000}},
		{"window floored at 100k", map[string]string{"CLAUDE_CODE_AUTO_COMPACT_WINDOW": "50000"}, 1_000_000, compactState{window: 100_000}},
		{"pct", map[string]string{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE": "80"}, 200_000, compactState{pct: 80}},
		{"pct out of range ignored", map[string]string{"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE": "120"}, 200_000, compactState{}},
		{"DISABLE wins over everything", map[string]string{"DISABLE_COMPACT": "1", "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE": "80"}, 200_000, compactState{off: true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clearCompactEnv(t)
			t.Setenv("HOME", t.TempDir())
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			if got := computeCompactState(c.ctx, "claude-opus-5-5", ""); got != c.want {
				t.Errorf("got %+v, want %+v", got, c.want)
			}
		})
	}
}

// Claude Code keeps 20k of the window for the reply and compacts 13k short
// of the rest; a percentage applies to the rest.
func TestCompactThreshold(t *testing.T) {
	cases := []struct {
		name   string
		cs     compactState
		window int
		want   int
	}{
		{"400k auto window", compactState{}, 400_000, 367_000},
		{"1M window", compactState{}, 1_000_000, 967_000},
		{"200k window", compactState{}, 200_000, 167_000},
		{"pct below the buffer", compactState{pct: 50}, 400_000, 190_000},
		{"pct never past the buffer", compactState{pct: 100}, 200_000, 167_000},
		{"off", compactState{off: true}, 400_000, 0},
	}
	for _, c := range cases {
		if got := c.cs.threshold(c.window); got != c.want {
			t.Errorf("%s: threshold(%d) = %d, want %d", c.name, c.window, got, c.want)
		}
	}
}

func TestResolveCtx(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	i := func(v int64) *int64 { return &v }
	usage := func(n int64) *currentUsage {
		return &currentUsage{InputTokens: 8, CacheCreationInputTokens: 900, CacheReadInputTokens: n - 908}
	}
	// What Claude Code 2.1.336 sends for Opus 5.5 [1m] on "auto": the
	// percentage is of the 400k auto-compact window, the size is the model's.
	live := &contextInfo{UsedPercentage: f(62), ContextWindowSize: 1_000_000, CurrentUsage: usage(246_908)}
	mod := &ctxBreakdown{MaxTokens: 400_000, AutoCompactThreshold: i(367_000)}

	cases := []struct {
		name string
		cw   *contextInfo
		cs   compactState
		cm   *ctxBreakdown
		want ctxView
	}{
		{"mod names the auto window", live, compactState{}, mod, ctxView{246_908, 400_000, 367_000, 62}},
		{"no mod: implied from the payload", live, compactState{}, nil, ctxView{246_908, 400_000, 367_000, 62}},
		{"settings window wins", live, compactState{window: 500_000}, mod, ctxView{246_908, 500_000, 467_000, 49}},
		{"stale mod from another window is ignored", live, compactState{}, &ctxBreakdown{MaxTokens: 200_000, AutoCompactThreshold: i(167_000)}, ctxView{246_908, 400_000, 367_000, 62}},
		{"full window when the percentage is of it", &contextInfo{UsedPercentage: f(25), ContextWindowSize: 1_000_000, CurrentUsage: usage(246_908)}, compactState{}, nil, ctxView{246_908, 1_000_000, 967_000, 25}},
		{"off: no threshold", live, compactState{off: true}, mod, ctxView{246_908, 400_000, 0, 62}},
		{"no usage yet", &contextInfo{ContextWindowSize: 1_000_000}, compactState{}, nil, ctxView{0, 1_000_000, 967_000, 0}},
		{"percentage alone", &contextInfo{UsedPercentage: f(40), ContextWindowSize: 200_000}, compactState{}, nil, ctxView{0, 200_000, 167_000, 40}},
	}
	for _, c := range cases {
		if got := resolveCtx(c.cw, c.cw.ContextWindowSize, c.cs, c.cm); got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestImpliedWindow(t *testing.T) {
	cases := []struct {
		tokens int64
		pct    float64
		ctx    int
		want   int
	}{
		{246_908, 62, 1_000_000, 400_000},
		{20_000, 5, 1_000_000, 400_000}, // 5% leaves 364k–444k: 400k is the roundest in it
		{120_000, 24, 500_000, 500_000}, // the model's own window when it fits
		{450_000, 90, 500_000, 500_000},
		{180_000, 50, 1_000_000, 360_000}, // a window set by hand
	}
	for _, c := range cases {
		if got := impliedWindow(c.tokens, c.pct, c.ctx); got != c.want {
			t.Errorf("impliedWindow(%d, %v, %d) = %d, want %d", c.tokens, c.pct, c.ctx, got, c.want)
		}
	}
}

// /autocompact writes the window into settings rather than the environment.
func TestCompactWindowFromSettings(t *testing.T) {
	clearCompactEnv(t)
	home, project := t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(home, ".claude", "settings.json"),
		`{"autoCompactWindow": 400000, "modelSettings": {"claude-opus-5-5": {"autoCompactWindow": 300000}}}`)

	if got := computeCompactState(1_000_000, "claude-opus-5-5[1m]", project); got.window != 300_000 {
		t.Errorf("per-model window: got %+v, want 300000", got)
	}
	if got := computeCompactState(1_000_000, "claude-sonnet-5-5", project); got.window != 400_000 {
		t.Errorf("top-level window: got %+v, want 400000", got)
	}
	// A later file's top-level value replaces the earlier per-model one.
	write(filepath.Join(project, ".claude", "settings.local.json"), `{"autoCompactWindow": 500000}`)
	if got := computeCompactState(1_000_000, "claude-opus-5-5", project); got.window != 500_000 {
		t.Errorf("local override: got %+v, want 500000", got)
	}
	// "auto" hands it back to Claude Code's tuned window.
	write(filepath.Join(project, ".claude", "settings.local.json"), `{"autoCompactWindow": "auto"}`)
	if got := computeCompactState(1_000_000, "claude-opus-5-5", project); got.window != 0 {
		t.Errorf("auto: got %+v, want 0", got)
	}
	// The environment beats settings.
	t.Setenv("CLAUDE_CODE_AUTO_COMPACT_WINDOW", "360000")
	if got := computeCompactState(1_000_000, "claude-opus-5-5", project); got.window != 360_000 {
		t.Errorf("env over settings: got %+v, want 360000", got)
	}
}

func TestCanonicalModel(t *testing.T) {
	for in, want := range map[string]string{
		"claude-opus-5-5":          "claude-opus-5-5",
		"claude-opus-5-5[1m]":      "claude-opus-5-5",
		"Claude-Opus-5-5-20261001": "claude-opus-5-5",
		"claude-opus-5-5@20261001": "claude-opus-5-5",
	} {
		if got := canonicalModel(in); got != want {
			t.Errorf("canonicalModel(%q) = %q, want %q", in, got, want)
		}
	}
}

func clearCompactEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"DISABLE_COMPACT", "DISABLE_AUTO_COMPACT",
		"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE", "CLAUDE_CODE_AUTO_COMPACT_WINDOW"} {
		t.Setenv(k, "")
	}
}
