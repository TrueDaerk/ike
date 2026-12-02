package app

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"ike/internal/keymap"
	"ike/internal/pane"
	"ike/internal/terminal"
	"ike/internal/ui"
)

// popupterm.go — the popup terminal (#1398): a quake-style floating terminal
// overlay toggled by one chord, independent of the pane layout. It hosts a
// detached pane.Instance tab host (the #983 tab machinery) that lives outside
// every registry and outside the split tree, so toggling it never touches the
// workspace layout and its sessions keep running while hidden (the same
// goroutine independence toolhide relies on). Sessions never resurrect across
// app restarts; only the resize delta persists (via ui.WinSizes).

// popupTermSizeKey is the WinSizes delta key for the popup box (#774 store).
const popupTermSizeKey = "popupterm"

// popupTermPosKey is the WinSizes key holding the popup box's position offset
// from center (#1793): a titlebar drag moves the box, and the offset persists
// through the same project-store/user-fallback cascade as the size delta
// (#1714) — offsets, not absolute cells, so the box re-clamps against the
// live terminal bounds.
const popupTermPosKey = "popupterm:pos"

// popupPaneKey is the sentinel pane key the drag machinery uses for gestures
// anchored inside the popup (termLocal and dragTerminal special-case it).
const popupPaneKey = "popup"

// Popup box geometry: fraction of the screen the box takes by default, and
// the floors a resize can never go below.
const (
	popupTermWFrac = 0.60
	popupTermHFrac = 0.55
	popupTermMinW  = 40
	popupTermMinH  = 10
)

// popupTerm is the popup terminal's state on the root model. The instance is
// created on first toggle and dropped when its last tab closes; open merely
// gates rendering and key routing. cmd+d splits the box into two side-by-side
// tab hosts (#1427): split holds the right side while it exists, focusRight
// tracks which side owns the keyboard, and broadcast (cmd+shift+i) mirrors
// typed input to both sides' active shells.
type popupTerm struct {
	inst       *pane.Instance // primary (left) detached tab host; nil until first use
	split      *pane.Instance // right split host (#1427); nil while unsplit
	focusRight bool           // keyboard owner: false = inst, true = split
	broadcast  bool           // cmd+shift+i (#1427): input mirrors to both sides
	open       bool
	// blurred marks the layer visible but without the keyboard (#2309): a
	// press outside every layer box blurs instead of hiding, so a copy round
	// trip (click into the editor, copy, toggle back, paste) keeps the popup
	// on screen. While blurred the panes below own keys and mouse; only
	// events over a layer box reach the layer, and a press there — or the
	// toggle chord — refocuses it. open == false implies the flag is
	// meaningless (hidden is hidden).
	blurred bool
	// pinned marks the popup a companion of the editor rather than a modal
	// overlay (#2406): it stays visible while the keyboard goes back to the
	// panes, anchored to the bottom edge across the full width at the
	// persisted height, and the toggle chord then only moves the keyboard
	// between the editor and the popup instead of hiding it. Unpinning hides
	// the layer again. The flag rides in wsExtras with the rest of the popup
	// state, so a project resumed after a switch comes back exactly as left.
	pinned bool
	// maximized zooms the box over the whole body rect (#2899, pane.maximize
	// with the box focused), pinned or not. Runtime-only: the stored size and
	// position deltas stay untouched, so restoring is just clearing the flag,
	// and hiding the layer drops it.
	maximized bool
	// boxZ is the box's slot in the layer's z-order (#1806): the number of
	// floating panels (#1793) drawn below it. 0 leaves the box at the bottom,
	// len(floatTerms) puts it on top — where focusing it moves it, so the box
	// is never covered while it owns the keyboard. Read through Model.popupBoxZ,
	// which clamps a slot recorded for another panel set (project parking,
	// #1407) back into range.
	boxZ int
}

// popupSessSeq mints "popup:term:N" session keys. Package-level, not
// per-model (#1793): a global floating terminal rides across the fresh model
// a project switch builds, so per-model counters would collide its session
// key with the new project's popup sessions — and session-key lookups
// (popupTabForSession, terminalModelForSession) must stay unambiguous. Atomic
// because models are also built concurrently, one per parallel test (#3135).
var popupSessSeq atomic.Int64

// instances returns the popup's live tab hosts, primary first — one entry
// while unsplit, two while split (#1427). Callers that must touch every popup
// shell (theme, quit, teardown, activity) iterate this instead of inst.
func (p popupTerm) instances() []*pane.Instance {
	out := make([]*pane.Instance, 0, 2)
	if p.inst != nil {
		out = append(out, p.inst)
	}
	if p.split != nil {
		out = append(out, p.split)
	}
	return out
}

// togglePopupTerminal shows or hides the popup terminal layer — the popup box
// plus every floating panel (#1793) — as one unit (terminal.popup). The first
// show with nothing retained spawns a shell; later shows reveal the retained
// boxes unchanged (a layer whose box was fully torn out reveals just its
// panels). Pane focus is never moved — while the layer is focused the key
// funnel routes to it before any pane, and hiding it falls back to the
// focused pane. A blurred layer (#2309 — visible without the keyboard, after
// an outside press) is refocused instead of hidden: the toggle chord is the
// way back into the copy-paste round trip, hiding stays a focused-layer act.
func (m *Model) togglePopupTerminal() {
	if m.popup.open && m.popup.pinned {
		// Pinned (#2406): the chord is a focus switch, never a hide — the
		// popup is a companion of the editor now, and the round trip
		// editor → popup → editor is the whole point of the mode.
		if m.popup.blurred {
			m.focusPopupLayer()
		} else {
			m.blurPopupLayer()
		}
		return
	}
	if m.popup.open && m.popup.blurred {
		m.focusPopupLayer()
		return
	}
	if m.popup.open {
		m.hidePopupLayer()
		return
	}
	if m.popup.inst == nil && len(m.floatTerms) == 0 {
		term := m.newPopupShell()
		m.popup.inst = pane.NewDetachedTerminalHost("popup", term, m.host.Config(), m.pal())
	}
	m.showPopupLayer()
}

// showPopupLayer reveals the layer and hands it the keyboard — the toggle's
// show half, shared with the auto-open after a project switch (#2362). It
// spawns nothing: the caller decides whether an absent box is created or the
// layer is revealed with its floating panels alone.
func (m *Model) showPopupLayer() {
	m.popup.open = true
	m.popup.blurred = false
	// Showing the layer is the "looked at it" moment for the statusbar
	// activity indicator (#2309): whatever output piled up while hidden is on
	// screen now.
	m.popupUnseen = false
	m.applyPopupSize()
	if f := m.floatFocused(); f != nil {
		m.setFloatFocus(f)
		return
	}
	m.setPopupFocus(m.popup.focusRight)
}

// hidePopupLayer hides the layer and drops every host's focus mark — the
// toggle's hide half, shared with the unpin (#2406). The instances and their
// running shells are retained: hiding is a rendering and key-routing act.
func (m *Model) hidePopupLayer() {
	m.popup.open = false
	m.restorePopupMaximize()
	for _, inst := range m.popupLayerInstances() {
		inst.SetFocused(false)
	}
}

// togglePopupPin flips the pinned mode (#2406, terminal.popup.pin). Pinning
// shows the layer — spawning the first shell like the plain toggle does — and
// re-anchors the box to the bottom edge; from there the toggle chord only
// moves the keyboard, so the popup stays on screen while you edit. Unpinning
// restores the centered-overlay geometry and hides the layer, the state the
// toggle chord takes it out of again.
func (m *Model) togglePopupPin() {
	m.popup.maximized = false
	if m.popup.pinned {
		m.popup.pinned = false
		m.hidePopupLayer()
		m.applyPopupSize()
		return
	}
	m.popup.pinned = true
	if m.popup.inst == nil && len(m.floatTerms) == 0 {
		term := m.newPopupShell()
		m.popup.inst = pane.NewDetachedTerminalHost("popup", term, m.host.Config(), m.pal())
	}
	m.showPopupLayer()
}

// popupScopeGlobal reports whether terminal.popup_scope asks for one popup
// terminal for the whole app (#2406) instead of one per project (#1407, the
// default): a global popup rides across project switches with its shells and
// scrollback rather than parking with the workspace.
func (m Model) popupScopeGlobal() bool {
	v, _ := m.host.Config().Get("terminal.popup_scope")
	return v == "global"
}

// cdPopupShellsTo types "cd <root>" into every popup shell sitting idle at its
// prompt — the follow-along half of the global scope (#2406). A shell with a
// foreground job (a build, vim, an ssh session) is left alone: its stdin
// belongs to that job, so the line would land in the wrong reader. Exited and
// command sessions (0350) are skipped for the same reason.
func (m *Model) cdPopupShellsTo(root string) {
	for _, inst := range m.popup.instances() {
		for i := 0; i < inst.TabCount(); i++ {
			t := inst.TabTerminal(i)
			if t == nil || t.Exited() || t.IsCommand() || t.Busy() {
				continue
			}
			t.SendLine("cd " + shellQuote(root))
		}
	}
}

// shellQuote wraps a path in single quotes for the cd line above, escaping
// embedded single quotes the POSIX way (close, escape, reopen).
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ensurePopupTerminalOpen opens the popup terminal unconditionally — the
// terminal.popup_on_switch = "always-open" hook the project switch runs
// (#2362). A parked instance the switch just resumed is reused with its tabs,
// scrollback and running shells; a project whose layer has no box yet gets a
// fresh shell, floating panels alone not counting as one (the setting is
// about the popup terminal itself). An already-visible layer is left as it
// is, except that a blurred one (#2309) takes the keyboard back, so the
// arrive-and-type flow the setting exists for works on every switch.
func (m *Model) ensurePopupTerminalOpen() {
	if m.popup.inst == nil {
		term := m.newPopupShell()
		m.popup.inst = pane.NewDetachedTerminalHost("popup", term, m.host.Config(), m.pal())
	}
	if m.popup.open && !m.popup.blurred {
		return
	}
	m.showPopupLayer()
}

// popupOnSwitchAlways reports whether terminal.popup_on_switch asks for the
// popup terminal to open after every project switch (#2362); "restore" — the
// default — leaves the incoming project's open/closed state as it was left.
func (m Model) popupOnSwitchAlways() bool {
	v, _ := m.host.Config().Get("terminal.popup_on_switch")
	return v == "always-open"
}

// blurPopupLayer keeps the layer visible but hands the keyboard back to the
// panes below (#2309): every layer host drops its focus mark (border and
// cursor), and the funnel's popup branches go dormant until a press on a
// layer box or the toggle chord refocuses the layer. The focused-surface
// state (floatFocus, focusRight) is untouched, so refocusing restores the
// exact keyboard owner the blur took it from.
func (m *Model) blurPopupLayer() {
	m.popup.blurred = true
	for _, inst := range m.popupLayerInstances() {
		inst.SetFocused(false)
	}
}

// focusPopupLayer gives a blurred layer (#2309) the keyboard back, restoring
// the surface that held it before the blur — content and scroll position were
// never touched.
func (m *Model) focusPopupLayer() {
	m.popup.blurred = false
	if f := m.floatFocused(); f != nil {
		m.setFloatFocus(f)
		return
	}
	m.setPopupFocus(m.popup.focusRight)
}

// popupFocused resolves the popup-layer host that owns the keyboard: the
// focused floating panel when one holds it (#1793), else the split side —
// the right host while it exists and holds focus, the primary otherwise
// (#1427).
func (m Model) popupFocused() *pane.Instance {
	if f := m.floatFocused(); f != nil {
		return f.inst
	}
	if m.popup.focusRight && m.popup.split != nil {
		return m.popup.split
	}
	return m.popup.inst
}

// setPopupFocus moves keyboard ownership to one split side (#1427); right is
// coerced to the primary while no split exists. Like focusing a panel, this
// also raises the box to the top of the layer's z-order (#1806), so the
// keyboard owner is never covered by a torn-out panel.
func (m *Model) setPopupFocus(right bool) {
	m.raisePopupBox()
	m.popup.focusRight = right && m.popup.split != nil
	if m.popup.inst != nil {
		m.popup.inst.SetFocused(!m.popup.focusRight)
	}
	if m.popup.split != nil {
		m.popup.split.SetFocused(m.popup.focusRight)
	}
}

// popupSurface names one keyboard-focusable surface of the popup layer: a
// floating panel (f != nil) or a side of the popup box (f == nil, right picks
// the split side).
type popupSurface struct {
	f     *floatTerm
	right bool
}

// popupSurfaces lists the layer's focusable surfaces bottom-to-top (#1806):
// the panels below the box, then the box's sides at its own z-slot, then the
// panels above it.
func (m Model) popupSurfaces() []popupSurface {
	below, above := m.floatTermsSplit()
	var out []popupSurface
	for _, f := range below {
		out = append(out, popupSurface{f: f})
	}
	if m.popup.inst != nil {
		out = append(out, popupSurface{})
		if m.popup.split != nil {
			out = append(out, popupSurface{right: true})
		}
	}
	for _, f := range above {
		out = append(out, popupSurface{f: f})
	}
	return out
}

// stepPopupFocus moves the keyboard one step (+1 up the stack, -1 down) through
// popupSurfaces, wrapping around, and reports whether it moved. Landing on a
// panel focuses *and raises* it (setFloatFocus), so the keyboard owner is the
// topmost panel after every keyboard switch, exactly as after a click — the
// #1237 invariant. Because the target panel becomes topmost, repeated steps
// alternate between the two frontmost surfaces, like an alt-tab. A layer with
// fewer than two surfaces leaves the key to the shell.
func (m *Model) stepPopupFocus(step int) bool {
	surfaces := m.popupSurfaces()
	if len(surfaces) < 2 {
		return false
	}
	cur := -1
	focused := m.floatFocused()
	for i, s := range surfaces {
		switch {
		case focused != nil:
			if s.f == focused {
				cur = i
			}
		case s.f == nil && s.right == m.popup.focusRight:
			cur = i
		}
	}
	if cur < 0 {
		return false
	}
	n := len(surfaces)
	next := surfaces[((cur+step)%n+n)%n]
	if next.f != nil {
		m.setFloatFocus(next.f)
		return true
	}
	m.setFloatFocus(nil)
	m.setPopupFocus(next.right)
	return true
}

// splitPopupTerminal splits the popup box into two side-by-side shells (#1427,
// reserved cmd+d inside the popup — the same chord that splits a terminal
// pane, #982). Only one split is supported; the fresh right side takes focus.
// Box-only: while a floating panel owns the keyboard the chord is a no-op.
func (m *Model) splitPopupTerminal() {
	if m.popup.inst == nil || m.popup.split != nil || m.floatFocused() != nil {
		return
	}
	term := m.newPopupShell()
	m.popup.split = pane.NewDetachedTerminalHost("popup2", term, m.host.Config(), m.pal())
	m.applyPopupSize()
	m.setPopupFocus(true)
}

// popupInputTerminals returns the shells typed input goes to: both box sides'
// active terminals under broadcast (#1427), otherwise the focused host's only
// — broadcast is a box affair, so a focused floating panel (#1793) always
// receives alone.
func (m Model) popupInputTerminals() []*terminal.Model {
	insts := []*pane.Instance{m.popupFocused()}
	if m.floatFocused() == nil && m.popup.broadcast && m.popup.split != nil {
		insts = m.popup.instances()
	}
	out := make([]*terminal.Model, 0, len(insts))
	for _, inst := range insts {
		if inst == nil {
			continue
		}
		if t := inst.ActiveTerminal(); t != nil {
			out = append(out, t)
		}
	}
	return out
}

// newPopupShell spawns a fresh shell session for the popup, mirroring the
// pane-terminal creation recipe (shell config, toolchain env, host injector).
// The start directory follows terminal.popup_cwd (#2316): "." is the project
// root (the process cwd), "file" resolves the focused file's directory.
func (m *Model) newPopupShell() terminal.Model {
	shell := ""
	if v, ok := m.host.Config().Get("terminal.shell"); ok {
		shell = v
	}
	key := fmt.Sprintf("popup:term:%d", popupSessSeq.Add(1))
	return terminal.New(key, terminal.Shell(shell), m.popupShellDir(), 80, 24, terminalEnv(), m.host.Send)
}

// popupShellDir resolves the directory a fresh popup shell starts in (#2316):
// the focused (else most recent) editor file's directory under
// terminal.popup_cwd = "file", the project root otherwise — including the
// "file" mode with no file open, so the mode degrades instead of erroring.
func (m *Model) popupShellDir() string {
	if v, _ := m.host.Config().Get("terminal.popup_cwd"); v == "file" {
		if p := m.activeFilePath(); p != "" {
			return filepath.Dir(p)
		}
	}
	return "."
}

// newPopupTerminalTab opens a sibling shell tab inside the popup (cmd+t
// there), on the focused split side (#1427).
func (m *Model) newPopupTerminalTab() {
	inst := m.popupFocused()
	if inst == nil {
		return
	}
	inst.AddTerminalTab(m.newPopupShell())
	m.applyPopupSize()
}

// popupTermDelta resolves the popup box's resize delta through the #1714
// cascade: the project's own delta wins, the user-scoped last-resize delta is
// the fallback for a project that was never resized, and no store at all means
// the plain default fractions. Deltas — not absolute sizes — travel between
// projects, so the box keeps re-clamping against the live terminal bounds.
func (m Model) popupTermDelta() (dw, dh int) {
	if m.winSizes.Has(popupTermSizeKey) {
		return m.winSizes.Get(popupTermSizeKey)
	}
	return m.winSizesAll.Get(popupTermSizeKey)
}

// popupSize computes the popup's outer box size: screen fractions capped by
// ui.popup_max_width, adjusted by the resolved resize delta, floored so the
// box never degenerates.
func (m Model) popupSize() (w, h int) {
	if m.popup.maximized {
		r := m.bodyRect()
		return r.W, r.H
	}
	w = int(float64(m.width) * popupTermWFrac)
	h = int(float64(m.height) * popupTermHFrac)
	if cap := popupMaxWidth(); cap > 0 && w > cap {
		w = cap
	}
	maxW, maxH := m.width-2, m.height-2
	dw, dh := m.popupTermDelta()
	w = ui.ClampDelta(w, dw, popupTermMinW, maxW)
	h = ui.ClampDelta(h, dh, popupTermMinH, maxH)
	if m.popup.pinned {
		// Pinned (#2406): a dock strip rather than a floating box — the full
		// terminal width, at the height the persisted delta resolved to. The
		// width delta is kept untouched, so unpinning restores the box the
		// user had sized. No floor here on purpose: the strip is the screen,
		// so a terminal narrower than popupTermMinW gets a narrow strip
		// rather than a box hanging off its right edge.
		w = m.width
	}
	return w, h
}

// popupTermSeed copies the user-scoped delta into the project store when the
// project carries none, so the first resize in a project that merely inherited
// the fallback continues from the size on screen instead of jumping back to
// the default (#1714).
func (m *Model) popupTermSeed() {
	if m.winSizes.Has(popupTermSizeKey) {
		return
	}
	dw, dh := m.winSizesAll.Get(popupTermSizeKey)
	m.winSizes.Set(popupTermSizeKey, dw, dh)
}

// popupTermResize applies one resize step to the popup box (chord #774 or
// mouse drag #933) and re-sizes the hosted PTYs. persist=false is the mid-drag
// step, where writing the stores per motion event would be waste — the drag's
// release calls popupTermPersist instead.
func (m *Model) popupTermResize(ddw, ddh int, persist bool) {
	if m.popup.maximized {
		return // the zoomed box has no size of its own (#2899)
	}
	m.popupTermSeed()
	m.winSizes.Nudge(popupTermSizeKey, ddw, ddh)
	if persist {
		m.popupTermPersist()
	}
	m.applyPopupSize()
}

// popupTermPersist writes the popup delta to the project store and mirrors it
// into the user-scoped store, so the size just chosen becomes the fallback for
// every project that has none of its own (#1714).
func (m *Model) popupTermPersist() {
	m.winSizes.Flush()
	dw, dh := m.winSizes.Get(popupTermSizeKey)
	m.winSizesAll.Set(popupTermSizeKey, dw, dh)
}

// popupTermPos resolves the popup box's position offset from center (#1793)
// through the same #1714 cascade as the size delta: the project's own offset
// wins, the user-scoped one is the fallback for a project never moved.
func (m Model) popupTermPos() (dx, dy int) {
	if m.winSizes.Has(popupTermPosKey) {
		return m.winSizes.Get(popupTermPosKey)
	}
	return m.winSizesAll.Get(popupTermPosKey)
}

// popupTermMoveBy applies one titlebar-drag move step to the popup box
// (#1793), seeding the project store from the user fallback first (the #1714
// continue-from-what-you-see rule). persist=false is the mid-drag step; the
// drag's release calls popupTermPersistPos.
func (m *Model) popupTermMoveBy(ddx, ddy int, persist bool) {
	if m.popup.maximized {
		return // the zoomed box has no position of its own (#2899)
	}
	if m.popup.pinned {
		// The pinned strip is anchored to the bottom edge (#2406): there is
		// no free position to drag it to, and the stored offset belongs to
		// the floating box it becomes again on unpin.
		return
	}
	if !m.winSizes.Has(popupTermPosKey) {
		dx, dy := m.winSizesAll.Get(popupTermPosKey)
		m.winSizes.Set(popupTermPosKey, dx, dy)
	}
	m.winSizes.Nudge(popupTermPosKey, ddx, ddy)
	if persist {
		m.popupTermPersistPos()
	}
}

// popupTermSetPos replaces the popup box's position offset in the project
// store un-persisted — the edge-anchored resize drag (#2896) rewrites it so
// the edge opposite the grabbed one stays put; the release persists it with
// popupTermPersistPos. The pinned strip (#2406) ignores the offset, so a drag
// there leaves the floating box's stored position alone.
func (m *Model) popupTermSetPos(dx, dy int) {
	if m.popup.pinned || m.popup.maximized {
		return
	}
	m.winSizes.Put(popupTermPosKey, dx, dy)
}

// popupTermPersistPos writes the popup position offset to the project store
// and mirrors it into the user-scoped store, like popupTermPersist does for
// the size delta (#1714).
func (m *Model) popupTermPersistPos() {
	m.winSizes.Flush()
	dx, dy := m.winSizes.Get(popupTermPosKey)
	m.winSizesAll.Set(popupTermPosKey, dx, dy)
}

// popupSplitWidths returns the outer widths of the left and right boxes: the
// full box width (and 0) while unsplit, halves while split (#1427) — the left
// side takes the floor so both sides sum to the box width exactly.
func (m Model) popupSplitWidths() (wl, wr int) {
	w, _ := m.popupSize()
	if m.popup.split == nil {
		return w, 0
	}
	wl = w / 2
	return wl, w - wl
}

// applyPopupSize pushes the current box interior into the instance (and every
// tab's PTY). The popup lives outside the layout tree, so layout() never sizes
// it — every size-affecting event calls this instead. While split (#1427) each
// side gets its half's interior; the floating panels (#1793) re-clamp and
// re-size in the same pass.
func (m *Model) applyPopupSize() {
	m.syncPopupZen()
	if m.popup.inst != nil {
		_, h := m.popupSize()
		wl, wr := m.popupSplitWidths()
		m.popup.inst.SetSize(paneInterior(wl, paneChromeW), paneInterior(h, paneChromeH))
		if m.popup.split != nil {
			m.popup.split.SetSize(paneInterior(wr, paneChromeW), paneInterior(h, paneChromeH))
		}
	}
	m.clampFloatTerms()
	m.applyFloatTermSizes()
}

// popupTermRect is the popup box's screen rectangle: centered geometry plus
// the persisted move offset (#1793), clamped so the box always stays fully on
// screen.
func (m Model) popupTermRect() (x, y, w, h int) {
	if m.popup.maximized {
		r := m.bodyRect()
		return r.X, r.Y, r.W, r.H
	}
	w, h = m.popupSize()
	if m.popup.pinned {
		// Pinned (#2406): anchored to the bottom edge, ignoring the move
		// offset — the strip has no free position, and the offset is kept for
		// the box it becomes again on unpin.
		return 0, max(m.height-h, 0), w, h
	}
	dx, dy := m.popupTermPos()
	x, y = ui.FloatOrigin(m.width, m.height, w, h, dx, dy)
	return x, y, w, h
}

// renderPopupTerm renders the popup box: pane-style chrome (rounded border,
// title row) whose title row is the tab bar once multiple tabs exist, exactly
// like an editor pane hosting terminal tabs. While split (#1427) the two side
// boxes join horizontally; only the focused side gets the focus border —
// except under broadcast (#1592), where both sides render it because both
// receive the typed input.
func (m Model) renderPopupTerm() string {
	_, h := m.popupSize()
	wl, wr := m.popupSplitWidths()
	// A focused floating panel (#1793) owns the keyboard, so no box side
	// renders the focus border then. A blurred layer (#2309) keeps its
	// keyboard owner in the standby colour while the panes below type.
	boxTarget := m.floatFocused() == nil
	state := popupBorderPlain
	if boxTarget {
		state = popupBorderStandby
		if !m.popup.blurred {
			state = popupBorderFocus
		}
	}
	if m.popup.split == nil {
		return m.renderPopupSide(m.popup.inst, wl, h, state)
	}
	left, right := state, state
	if !m.popup.broadcast {
		if m.popup.focusRight {
			left = popupBorderPlain
		} else {
			right = popupBorderPlain
		}
	}
	return lipgloss.JoinHorizontal(lipgloss.Top,
		m.renderPopupSide(m.popup.inst, wl, h, left),
		m.renderPopupSide(m.popup.split, wr, h, right))
}

// popupBorderState is the border a popup box side renders.
type popupBorderState int

const (
	popupBorderPlain   popupBorderState = iota // not the layer's keyboard target
	popupBorderStandby                         // keyboard target while the panes below hold the keys
	popupBorderFocus                           // holds the keyboard
)

// renderPopupSide renders one split side's pane box. Under broadcast (#1427)
// a ⇉ marker prefixes the title row of both sides so it is obvious that
// keystrokes go to every shell.
func (m Model) renderPopupSide(inst *pane.Instance, w, h int, state popupBorderState) string {
	marker := ""
	if m.popup.broadcast && m.popup.split != nil {
		marker = "⇉ "
	}
	title := "POPUP TERMINAL"
	if t := inst.Tab(inst.ActiveTab()); t != nil && t.IsTerminal() {
		title = "POPUP TERMINAL — " + t.Title() + termExitedTitle(t.Terminal())
	}
	if bar, ok := m.tabBar(inst, w-paneChromeW-lipgloss.Width(marker)); ok {
		title = bar
	}
	border := m.pal().Border
	switch state {
	case popupBorderFocus:
		border = m.pal().BorderFocus
	case popupBorderStandby:
		border = m.pal().BorderStandby
	}
	return paneBox("", marker+title, inst.View(), w, h, border)
}

// popupTabForSession resolves a session key to the popup-layer tab hosting
// it — either split side (#1427) or a floating panel (#1793); returns the
// hosting instance, the tab index and its terminal model, or (nil, -1, nil).
func (m Model) popupTabForSession(sess string) (*pane.Instance, int, *terminal.Model) {
	for _, inst := range m.popupLayerInstances() {
		for i := 0; i < inst.TabCount(); i++ {
			if t := inst.TabTerminal(i); t != nil && t.SessionKey() == sess {
				return inst, i, t
			}
		}
	}
	return nil, -1, nil
}

// dragTerminal resolves a drag's source pane key to the live terminal a
// selection or scrollbar gesture targets: the popup's active shell for the
// popup sentinel, the pane's active terminal otherwise.
func (m Model) dragTerminal(key string) *terminal.Model {
	if key == popupPaneKey {
		// The focused split side (#1427): a press focuses its side before the
		// drag starts, so the anchor and the drag resolve the same shell.
		if inst := m.popupFocused(); inst != nil {
			return inst.ActiveTerminal()
		}
		return nil
	}
	if inst := m.activeWS().Panes.Get(key); inst != nil {
		return inst.ActiveTerminal()
	}
	return nil
}

// popupTermMouse routes a mouse event over the popup box while the layer is
// open and no drag is active (presses outside every layer box and presses on
// floating panels are settled by popupLayerMouse first): border press starts
// a resize drag, the title row hosts the tab bar (activate/close/tear-out
// #1793) and the move drag, body presses anchor selections or hit the
// scrollbar/links, the wheel pages the scrollback. Motion and release with an
// active drag never reach this — the generic drag machinery owns them. done
// reports whether the event was consumed.
// popupBoxTabAt resolves a title-row hit on the popup box's tab bar: the tab
// index and whether the press landed on its ✕ zone. Shared by the left-click
// (activate / close) and middle-click (close, #2259) paths so the two can
// never drift apart. lx is title-row-local, sw the box side's width.
func (m Model) popupBoxTabAt(inst *pane.Instance, lx, sw int) (idx int, closeHit, ok bool) {
	if inst.TabCount() <= 1 && !m.tabsAlwaysShow() {
		return 0, false, false
	}
	// The broadcast marker (#1427) prefixes the title row, shifting the bar
	// right by its width — mirror that in the hit test.
	bx := lx
	if m.popup.broadcast && m.popup.split != nil {
		bx -= lipgloss.Width("⇉ ")
	}
	i, cl := tabHit(tabLabels(inst), inst.ActiveTab(), sw-paneChromeW, bx)
	if i < 0 {
		return 0, false, false
	}
	return i, cl, true
}

func (m Model) popupTermMouse(msg mouseEvent) (tea.Model, tea.Cmd, bool) {
	px, py, pw, ph := m.popupTermRect()
	// Resolve the split side under the pointer (#1427): the x offset picks the
	// box; unsplit, the primary spans the whole popup.
	wl, wr := m.popupSplitWidths()
	inst, sx, sw, right := m.popup.inst, px, wl, false
	if m.popup.split != nil && msg.X >= px+wl {
		inst, sx, sw, right = m.popup.split, px+wl, wr, true
	}
	term := inst.ActiveTerminal()
	lx, ly := msg.X-(sx+paneContentX), msg.Y-(py+paneContentY)
	switch {
	case msg.action == mousePress && msg.Button == tea.MouseMiddle && msg.Y == py+1:
		// Middle click closes the tab under the pointer (#2259) — the editor
		// tab bar's gesture, on the popup box's bar too. The active tab goes
		// through the busy guard, like its ✕ does; the press claims the
		// keyboard for its side first, exactly as a left press does, so the
		// guard acts on the tab that was clicked.
		m.setFloatFocus(nil)
		m.setPopupFocus(right)
		if idx, _, ok := m.popupBoxTabAt(inst, lx, sw); ok {
			if idx == inst.ActiveTab() {
				m.requestPopupTabClose()
			} else {
				m.closePopupTab(inst, idx)
			}
		}
		return m, nil, true
	case msg.action == mousePress && msg.Button == tea.MouseLeft:
		// The border ring starts a mouse resize (#933), centered geometry —
		// not on a maximized box (#2899), which has no size of its own.
		if zx, zy, ok := ui.ResizeZone(msg.X-px, msg.Y-py, pw, ph); ok && !m.popup.maximized {
			m.floatDrag = &floatResizeDrag{kind: "popupterm", sx: zx, sy: zy, lastX: msg.X, lastY: msg.Y}
			return m, nil, true
		}
		// A press on the box reclaims the keyboard from a floating panel
		// (#1793) and claims it for its split side (#1427), like pane focus
		// follows clicks — and raises the box over the panels (#1806), so the
		// keyboard owner is the surface on top either way.
		m.setFloatFocus(nil)
		m.setPopupFocus(right)
		// Title row: tab bar (#157/#1128) — a segment click activates and
		// arms the tear-out drag (#1793), its ✕ closes (the active tab
		// through the busy guard, others directly) — or, outside every
		// segment, the box move drag (#1793).
		if msg.Y == py+1 {
			if idx, closeHit, ok := m.popupBoxTabAt(inst, lx, sw); ok {
				switch {
				case !closeHit:
					inst.ActivateTab(idx)
					// Engaged, the drag tears the tab out of the box —
					// into another layer box or its own floating panel.
					m.drag = &dragState{kind: dragTab, srcPane: popupPaneKey, srcInst: inst, srcTab: idx,
						curX: msg.X, curY: msg.Y, startX: msg.X, startY: msg.Y}
				case idx == inst.ActiveTab():
					m.requestPopupTabClose()
				default:
					m.closePopupTab(inst, idx)
				}
				return m, nil, true
			}
			if !m.popup.maximized {
				m.floatMove = &floatMoveDrag{lastX: msg.X, lastY: msg.Y}
			}
			return m, nil, true
		}
		if term == nil {
			return m, nil, true
		}
		// Scrollback scrollbar (#1368) outranks links and selection.
		if term.ScrollbarHit(lx, ly) {
			if term.ScrollbarPress(ly) {
				m.drag = &dragState{kind: dragTermScroll, srcPane: popupPaneKey, curX: msg.X, curY: msg.Y}
			}
			return m, nil, true
		}
		// cmd+click opens a file:line reference (#1168); like a floating
		// panel (#3035), an alt/cmd+press on an unmaximized box arms a move
		// drag and the release decides between link open and move (#3039,
		// #3041).
		if msg.Mod&moveDragMods != 0 {
			if !m.popup.maximized {
				m.floatMove = &floatMoveDrag{lastX: msg.X, lastY: msg.Y, armed: true, linkX: lx, linkY: ly, linkInst: inst}
				return m, nil, true
			}
			if p, line, col, ok := term.LinkAt(lx, ly); ok {
				tm, cmd := m.openPathAt(p, line, col)
				return tm, cmd, true
			}
			return m, nil, true
		}
		term.MousePress(lx, ly)
		m.drag = &dragState{kind: dragTermSelect, srcPane: popupPaneKey, curX: msg.X, curY: msg.Y}
		return m, nil, true
	case msg.action == mouseWheel && term != nil:
		// Wheel like a terminal pane (#226): mouse-reporting children get the
		// event, a plain shell pages the scrollback.
		lines := wheelLines * msg.ticks()
		switch msg.Button {
		case tea.MouseWheelUp:
			term.MouseWheel(lx, ly, lines)
		case tea.MouseWheelDown:
			term.MouseWheel(lx, ly, -lines)
		}
		return m, nil, true
	}
	// Motion (hover) and stray releases stay with the popup — they must not
	// leak into the panes underneath.
	return m, nil, true
}

// popupChordCommand resolves a single-step chord against the live binding
// table under the terminal context, so rebinds move the reserved popup chords
// along (the same rule terminalGlobalChord follows).
func (m Model) popupChordCommand(keys string) string {
	table := m.bindings.Table()
	if table == nil {
		return ""
	}
	k, err := keymap.ParseKey(keys)
	if err != nil {
		return ""
	}
	if b, found := table.Lookup(keymap.Chord{Steps: []keymap.Key{k}}, keymap.Terminal); found {
		return b.Command
	}
	return ""
}

// popupReservedKey is the reserved chord set while the popup terminal owns the
// keyboard, mirroring terminalReservedKey: the toggle chord hides the popup
// from inside, cmd+t opens a sibling tab, tab-cycling and cmd+w act on the
// popup's tabs, and the floating-window resize chords (#774) adjust the box.
// Everything else belongs to the popup's shell.
func (m Model) popupReservedKey(keys string) (bool, tea.Model, tea.Cmd) {
	if k, err := keymap.ParseKey(keys); err == nil {
		keys = k.String()
	}
	if !terminalShellChords[keys] {
		switch m.popupChordCommand(keys) {
		case "terminal.popup":
			m.togglePopupTerminal()
			return true, m, nil
		case "terminal.popup.pin":
			// Pin/unpin from inside the popup (#2406), like the toggle chord
			// hides from inside: the mode is about this box, so the chord
			// must reach it while it owns the keyboard.
			m.togglePopupPin()
			return true, m, nil
		case "editor.tab.next":
			m.cyclePopupTab(1)
			return true, m, nil
		case "editor.tab.prev":
			m.cyclePopupTab(-1)
			return true, m, nil
		case "terminal.newTab":
			// The terminal-context ctrl+t (#1794) acts on the popup while it
			// owns the keyboard: a sibling popup tab, like the reserved cmd+t.
			m.newPopupTerminalTab()
			return true, m, nil
		case "terminal.newFloatPanel":
			// cmd+n (#3076): a new shell in a new floating panel, cascaded
			// from the focused box or panel.
			m.newFloatTermPanel()
			return true, m, nil
		}
	}
	switch keys {
	case "cmd+t":
		// iTerm-style sibling tab, like the pane-terminal reserved cmd+t.
		m.newPopupTerminalTab()
		return true, m, nil
	case "cmd+d":
		// iTerm-style split (#1427): two side-by-side shells, like the
		// pane-terminal reserved cmd+d (#982). A second cmd+d is a no-op.
		m.splitPopupTerminal()
		return true, m, nil
	case "cmd+shift+i":
		// Broadcast toggle (#1427): while on, typed input mirrors to both
		// split sides' active shells. Meaningless unsplit or while a floating
		// panel owns the keyboard (#1793) — ignored then.
		if m.popup.split != nil && m.floatFocused() == nil {
			m.popup.broadcast = !m.popup.broadcast
		}
		return true, m, nil
	case "ctrl+tab":
		m.cyclePopupTab(1)
		return true, m, nil
	case "cmd+w":
		m.requestPopupTabClose()
		return true, m, nil
	case "cmd+f":
		// cmd+f opens the scrollback search (#1504) on the focused split
		// side, like the pane-terminal reserved cmd+f. Under an alt-screen
		// or mouse-reporting child the chord stays with the child.
		if inst := m.popupFocused(); inst != nil {
			if term := inst.ActiveTerminal(); term != nil && term.StartSearch() {
				return true, m, nil
			}
		}
		return false, m, nil
	case "cmd+shift+l":
		// Link hint mode (#2254) on the focused split side, like the
		// pane-terminal reserved chord.
		if inst := m.popupFocused(); inst != nil {
			if term := inst.ActiveTerminal(); term != nil && term.StartLinkHints() {
				return true, m, nil
			}
		}
		return false, m, nil
	case "cmd+shift+c":
		// Copy mode (#2162) on the focused split side, like the
		// pane-terminal reserved chord.
		if inst := m.popupFocused(); inst != nil {
			if term := inst.ActiveTerminal(); term != nil && term.StartCopyMode() {
				return true, m, nil
			}
		}
		return false, m, nil
	}
	// The spatial focus keys (default ctrl+left/right, #228 overrides apply)
	// step the keyboard through the layer's surfaces: the box's split sides
	// (#1427) and every floating panel (#1793/#1806). With a single surface
	// they stay with the shell like every other unreserved key.
	if dir, ok := m.focusKeys[keys]; ok && (dir == DirLeft || dir == DirRight) {
		step := 1
		if dir == DirLeft {
			step = -1
		}
		if m.stepPopupFocus(step) {
			return true, m, nil
		}
	}
	// The resize chords (#774) act on the keyboard-owning surface: a focused
	// floating panel (#1793) resizes in place, the box otherwise.
	if ddw, ddh, ok := ui.ResizeDelta(keys); ok {
		if f := m.floatFocused(); f != nil {
			m.resizeFloatTerm(f, ddw, ddh)
		} else {
			m.popupTermResize(ddw, ddh, true)
		}
		return true, m, nil
	}
	return false, m, nil
}

// cyclePopupTab activates the next/previous tab on the focused split side,
// wrapping around.
func (m *Model) cyclePopupTab(step int) {
	inst := m.popupFocused()
	if inst == nil || inst.TabCount() < 2 {
		return
	}
	n := inst.TabCount()
	inst.ActivateTab(((inst.ActiveTab()+step)%n + n) % n)
}

// requestPopupTabClose handles the reserved cmd+w inside the popup (#986
// semantics): an idle shell gets an EOF — the exit path closes its tab — and
// a busy one raises the confirmation guard targeted at the popup. A finished
// session (#2192) is closed here and now.
func (m *Model) requestPopupTabClose() {
	inst := m.popupFocused()
	if inst == nil {
		return
	}
	term := inst.ActiveTerminal()
	if term == nil {
		return
	}
	if term.Exited() {
		// Nothing is left to send an EOF to (#2192): a failed spawn, or a
		// run/tool session whose process ended while its output stayed
		// parked in the layer. Without this arm the tab could only be closed
		// after docking it into a pane — close it outright instead, the same
		// way the exit path would have.
		m.closePopupTab(inst, inst.ActiveTab())
		return
	}
	if term.Busy() {
		m.termClosePopup = true
		m.termCloseSess = term.SessionKey()
		m.openTermClosePrompt()
		return
	}
	term.SendEOF()
}

// closePopupTab closes tab idx on the given popup-layer host (session ends).
// Closing a side's last tab collapses the split back to a single box (#1427);
// a floating panel's last tab closes the panel (#1793); closing the last tab
// of an unsplit popup drops the whole instance and hides the popup — the next
// toggle starts a fresh shell, mirroring terminal.toggle's create-on-demand
// arm.
func (m *Model) closePopupTab(inst *pane.Instance, idx int) {
	if inst == nil {
		return
	}
	if inst.TabCount() > 1 {
		inst.CloseTab(idx)
		return
	}
	if f := m.floatTermFor(inst); f != nil {
		inst.CloseTerminalTabs()
		m.removeFloatTerm(f)
		return
	}
	inst.CloseTerminalTabs()
	switch {
	case inst == m.popup.split:
		// The right side emptied: the primary spans the box again. A focused
		// floating panel keeps the keyboard (the exit may come from any
		// session, #1793); setFloatFocus settles either way.
		m.popup.split = nil
		m.popup.broadcast = false
		m.popup.focusRight = false
		m.setFloatFocus(m.floatFocus)
		m.applyPopupSize()
	case m.popup.split != nil:
		// The primary emptied while split: the right side is promoted.
		m.popup.inst = m.popup.split
		m.popup.split = nil
		m.popup.broadcast = false
		m.popup.focusRight = false
		m.setFloatFocus(m.floatFocus)
		m.applyPopupSize()
	default:
		m.popup.inst = nil
		m.popup.maximized = false
		if len(m.floatTerms) > 0 {
			// Floating panels remain (#1793): the layer stays open and the
			// topmost panel takes the keyboard.
			m.setFloatFocus(m.floatTerms[len(m.floatTerms)-1])
			m.syncPopupZen()
			return
		}
		m.popup.open = false
		m.syncPopupZen()
	}
}
