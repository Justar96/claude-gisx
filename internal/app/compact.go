package app

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// Claude Code (v2.1.336) measures the context against its auto-compact
// window, not the model's full context window:
//
//	window    = CLAUDE_CODE_AUTO_COMPACT_WINDOW, else the settings'
//	            autoCompactWindow (per model, then top level), else the
//	            window it tunes per model ("auto", e.g. 400k for a 1M Opus);
//	            at least 100k and never more than the model's context window
//	threshold = window − 20k (reserved for the reply) − 13k, or
//	            (window − 20k) × CLAUDE_AUTOCOMPACT_PCT_OVERRIDE% when lower
//
// The status line's context_window.used_percentage is tokens ÷ window, while
// context_window_size stays the model's full window. /context draws the same
// window, with the 33k above the threshold as its "Autocompact buffer".
type compactState struct {
	window int     // window set by env or settings; 0 when Claude Code picks it
	pct    float64 // CLAUDE_AUTOCOMPACT_PCT_OVERRIDE, 0 when unset
	off    bool    // DISABLE_COMPACT or DISABLE_AUTO_COMPACT is in effect
}

const (
	compactBuffer    = 13_000  // Claude Code compacts this far short of the usable window
	replyReserve     = 20_000  // and keeps this much of the window for the reply
	minCompactWindow = 100_000 // smallest window Claude Code accepts
)

func computeCompactState(ctxSize int, modelID, projectDir string) compactState {
	for _, k := range []string{"DISABLE_COMPACT", "DISABLE_AUTO_COMPACT"} {
		if v := os.Getenv(k); v != "" && !isDisableFalsy(v) {
			return compactState{off: true}
		}
	}
	window := 0
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv("CLAUDE_CODE_AUTO_COMPACT_WINDOW"))); err == nil && v > 0 {
		window = v
	} else {
		window = settingsCompactWindow(modelID, projectDir)
	}
	if window > 0 {
		window = clampi(window, minCompactWindow, ctxSize)
	}
	pct, _ := strconv.ParseFloat(strings.TrimSpace(os.Getenv("CLAUDE_AUTOCOMPACT_PCT_OVERRIDE")), 64)
	if pct <= 0 || pct > 100 {
		pct = 0
	}
	return compactState{window: window, pct: pct}
}

// threshold is the token count at which Claude Code compacts a window of
// this size; 0 when auto-compact is off.
func (cs compactState) threshold(window int) int {
	if cs.off || window <= 0 {
		return 0
	}
	usable := window - replyReserve
	t := usable - compactBuffer
	if cs.pct > 0 {
		t = mini(int(math.Floor(float64(usable)*cs.pct/100)), t)
	}
	return max(t, 0)
}

// ctxView is the context bar's reading: tokens in the window, the window
// they are measured against, and where auto-compact fires inside it.
type ctxView struct {
	tokens    int64 // 0 when the payload carries no usage
	window    int
	threshold int // 0 when auto-compact is off or unknown
	pct       int // tokens ÷ window, as Claude Code reports it
}

// resolveCtx works out the window the way Claude Code chose it: a window set
// in env or settings first, then the one the gisx mod read from /context,
// then the one implied by the payload's own tokens and percentage. The mod
// trails by a turn and a /model switch changes the window, so its figure is
// only taken while the live payload agrees with it.
func resolveCtx(cw *contextInfo, ctxSize int, cs compactState, cm *ctxBreakdown) ctxView {
	var tokens int64
	var pct float64
	hasPct := false
	if cw != nil {
		if u := cw.CurrentUsage; u != nil {
			tokens = u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens
		}
		if cw.UsedPercentage != nil {
			pct, hasPct = *cw.UsedPercentage, true
		}
	}
	fits := func(w int) bool {
		return w > 0 && w <= ctxSize && (tokens <= 0 || !hasPct || math.Abs(100*float64(tokens)/float64(w)-pct) <= 1)
	}
	window, modThreshold := 0, 0
	switch {
	case cs.window > 0:
		window = cs.window
	case cm != nil && fits(int(cm.MaxTokens)):
		window = int(cm.MaxTokens)
		if cm.AutoCompactThreshold != nil {
			modThreshold = int(*cm.AutoCompactThreshold)
		}
	case tokens > 0 && hasPct && pct >= 1:
		window = impliedWindow(tokens, pct, ctxSize)
	default:
		window = ctxSize
	}
	v := ctxView{tokens: tokens, window: window, threshold: cs.threshold(window)}
	if modThreshold > 0 && !cs.off {
		v.threshold = modThreshold
	}
	if tokens > 0 {
		v.pct = int(math.Round(100 * float64(tokens) / float64(window)))
	} else if hasPct {
		v.pct = int(math.Round(pct))
	}
	return v
}

// impliedWindow recovers the window from tokens and Claude Code's rounded
// percentage of it. The rounding leaves a range; the model's own window wins
// when it falls inside it, else the roundest size inside it does, since the
// windows Claude Code picks are round (400k, 500k, 1M).
func impliedWindow(tokens int64, pct float64, ctxSize int) int {
	lo := 100 * float64(tokens) / (pct + 0.5)
	hi := 100 * float64(tokens) / math.Max(pct-0.5, 0.01)
	if float64(ctxSize) >= lo && float64(ctxSize) <= hi {
		return ctxSize
	}
	mid := 100 * float64(tokens) / pct
	for _, step := range []float64{100_000, 50_000, 10_000, 1_000} {
		w := math.Round(mid/step) * step
		if w >= lo && w <= hi && w > 0 {
			return mini(int(w), ctxSize)
		}
	}
	return mini(int(mid), ctxSize)
}

// settingsCompactWindow reads autoCompactWindow the way Claude Code merges
// it: user, project, then local settings, each later file winning. Within a
// file, modelSettings.<model>.autoCompactWindow beats the top-level value,
// and a file that sets the top-level value replaces earlier per-model ones.
// "auto" means Claude Code's own tuned window, which isn't knowable here.
func settingsCompactWindow(modelID, projectDir string) int {
	files := []string{settingsPath()}
	if projectDir != "" {
		files = append(files,
			filepath.Join(projectDir, ".claude", "settings.json"),
			filepath.Join(projectDir, ".claude", "settings.local.json"))
	}
	model := canonicalModel(modelID)
	var def, byModel any
	seen := map[string]bool{}
	for _, f := range files {
		// Opening Claude Code in ~ makes the project file the user file.
		if abs, err := filepath.Abs(f); err == nil {
			if seen[abs] {
				continue
			}
			seen[abs] = true
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var s struct {
			AutoCompactWindow any `json:"autoCompactWindow"`
			ModelSettings     map[string]struct {
				AutoCompactWindow any `json:"autoCompactWindow"`
			} `json:"modelSettings"`
		}
		if json.Unmarshal(raw, &s) != nil {
			continue
		}
		var mine any
		for k, ms := range s.ModelSettings {
			if ms.AutoCompactWindow != nil && model != "" && canonicalModel(k) == model {
				mine = ms.AutoCompactWindow
			}
		}
		if s.AutoCompactWindow != nil {
			def, byModel = s.AutoCompactWindow, mine
		} else if mine != nil {
			byModel = mine
		}
	}
	v := def
	if byModel != nil {
		v = byModel
	}
	if n, ok := v.(float64); ok && n > 0 {
		return int(n)
	}
	return 0
}

var (
	modelVariantRe = regexp.MustCompile(`\[[^\]]*\]$`)
	modelDateRe    = regexp.MustCompile(`-\d{8}$`)
)

// canonicalModel maps the spellings Claude Code treats as one model —
// "claude-opus-5-5[1m]", a dated id, a Vertex "@date" id — onto one key.
func canonicalModel(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	id = modelVariantRe.ReplaceAllString(id, "")
	if i := strings.IndexByte(id, '@'); i >= 0 {
		id = id[:i]
	}
	return modelDateRe.ReplaceAllString(id, "")
}

func isDisableFalsy(s string) bool {
	switch strings.ToLower(s) {
	case "", "0", "false":
		return true
	}
	return false
}
