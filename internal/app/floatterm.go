package app

import (
	"fmt"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"

	"ike/internal/host"
	"ike/internal/pane"
	"ike/internal/ui"
)

// floatterm.go — torn-out floating terminal panels (#1793). Dragging a tab
// out of the popup terminal (#1398) re-homes its live session into a panel of
// its own: a detached tab host with the popup's pane chrome, freely positioned
// and sized, z-ordered with the popup box (the #1237 layering rules: the
// topmost/focused surface owns the keyboard, every focus change — click or
// focus chord — raises the surface it lands on, panel or box (#1806), the
// toggle chord hides and shows the whole layer at once). A panel marked
// global (the ●/○ title button) belongs to the app instead of the project:
// it rides across project switches with its session — process, scrollback,
// CWD — intact, and only ends with an app quit or an explicit close.

// floatGlobalOn / floatGlobalOff render the global-toggle button at the start
// of a panel's title row (#1793): ● = app-owned (survives project switches),
// ○ = project-owned (parks with the workspace like the popup box, #1407).
const (
	floatGlobalOn  = "● "
	floatGlobalOff = "○ "
	floatMarkerW   = 2 // cells the button occupies in the title row
)

// floatTerm is one floating terminal panel: a detached tab host plus its
// outer screen rectangle. Panels are runtime state — their sessions never
// resurrect across app restarts (the #1398 rule), so the geometry is not
// persisted either; only the popup box's position/size deltas are (#774,
// #1714). global marks the panel app-owned (#1793): it is excluded from the
// per-project parking (#1407) and carried into the fresh model on a switch.
type floatTerm struct {
	inst   *pane.Instance // detached tab host, like the popup's sides
	x, y   int            // outer top-left screen cell
	w, h   int            // outer box size
	global bool           // app-owned: survives project switches (#1793)
	// restore holds the geometry a maximized panel (#2899) returns to; nil
	// while the panel is not maximized. Runtime-only like the rest.
	restore *floatRect
}

// floatMoveDrag tracks a live titlebar move drag (#1793): the popup box
// (target == nil, offset persisted via the winSizes stores) or one floating
// panel (position updated directly).
type floatMoveDrag struct {
	target       *floatTerm // nil: the popup box
	lastX, lastY int
	// armed marks a cmd+press inside a panel's content (#3035): the press
	// alone cannot tell a link click from a move, so the first real motion
	// engages the move and a release without motion opens the file
	// reference at linkX/linkY (content-local) instead. linkInst is the
	// pressed tab host — the panel's, or the popup box side's (#3039).
	armed        bool
	linkX, linkY int
	linkInst     *pane.Instance
}

// moveDragMods arm the anywhere-in-content move drag of a floating panel or
// the popup box (#3035). alt is the one that works (#3041): the SGR mouse
// protocol carries only shift/alt/ctrl, so cmd never reaches a mouse event
// from a real terminal and stays only for one that might report it.
const moveDragMods = tea.ModAlt | tea.ModSuper | tea.ModMeta

// floatTermSeq mints unique host keys for torn-out panels. Package-level like
// popupSessSeq: keys must stay unique across the models a session builds.
var floatTermSeq atomic.Int64

// popupLayerVisible reports whether the popup terminal layer — the popup box
// plus every floating panel (#1793) — is shown and has anything to show,
// focused or blurred (#2309). Rendering and mouse hit-testing key off this.
func (m Model) popupLayerVisible() bool {
	return m.popup.open && (m.popup.inst != nil || len(m.floatTerms) > 0)
}

// popupLayerFocused reports whether the visible layer also owns the keyboard
// (#2309): key routing, paste routing and context resolution key off this — a
// blurred layer stays on screen but leaves input to the panes below.
func (m Model) popupLayerFocused() bool {
	return m.popupLayerVisible() && !m.popup.blurred
}

// popupLayerInstances returns every live tab host of the popup layer: the
// popup box's sides (#1427) plus every floating panel (#1793). Callers that
// must touch every popup-layer shell (theme, quit, focus-clear) iterate this.
func (m Model) popupLayerInstances() []*pane.Instance {
	out := m.popup.instances()
	for _, f := range m.floatTerms {
		out = append(out, f.inst)
	}
	return out
}

// floatFocused resolves the keyboard-owning floating panel: the explicitly
// focused one, or the topmost panel when the popup box is gone — the layer
// then has no other keyboard owner. nil means the popup box owns the keys.
func (m Model) floatFocused() *floatTerm {
	if m.floatFocus != nil {
		return m.floatFocus
	}
	if m.popup.inst == nil && len(m.floatTerms) > 0 {
		return m.floatTerms[len(m.floatTerms)-1]
	}
	return nil
}

// setFloatFocus moves keyboard ownership within the popup layer: to panel f,
// or back to the popup box (f == nil, split-side state preserved). Either way
// the surface focused also rises to the top of the layer's z-order (#1806) —
// the panel here, the box in setPopupFocus — so the #1237 invariant "the
// topmost surface owns the keyboard" holds after every focus change (click,
// chord or programmatic) and the keyboard owner is never covered.
func (m *Model) setFloatFocus(f *floatTerm) {
	if f != nil {
		m.raiseFloatTerm(f)
	}
	m.floatFocus = f
	for _, ft := range m.floatTerms {
		ft.inst.SetFocused(ft == f)
	}
	if f == nil {
		m.setPopupFocus(m.popup.focusRight)
		return
	}
	if m.popup.inst != nil {
		m.popup.inst.SetFocused(false)
	}
	if m.popup.split != nil {
		m.popup.split.SetFocused(false)
	}
}

// raiseFloatTerm moves panel f to the top of the z-order (last in floatTerms,
// drawn last by the compositor) — above the popup box too, whose slot shifts
// down when f came from below it. A panel that is already topmost — or not in
// the list at all — stays put.
func (m *Model) raiseFloatTerm(f *floatTerm) {
	for i, ft := range m.floatTerms {
		if ft == f {
			z := m.popupBoxZ()
			if i < z {
				z--
			}
			m.floatTerms = append(append(m.floatTerms[:i], m.floatTerms[i+1:]...), f)
			m.popup.boxZ = z
			return
		}
	}
}

// raisePopupBox moves the popup box to the top of the layer's z-order (#1806),
// above every floating panel — the box's half of raiseFloatTerm.
func (m *Model) raisePopupBox() { m.popup.boxZ = len(m.floatTerms) }

// popupBoxZ is the box's z-slot: the number of floating panels drawn below it,
// clamped so a slot recorded for a different panel set (project parking,
// #1407) can never index out of the live list.
func (m Model) popupBoxZ() int {
	return min(max(m.popup.boxZ, 0), len(m.floatTerms))
}

// floatTermsSplit cuts the panel z-order at the popup box's slot: the panels
// drawn below the box and the ones drawn above it, each bottom-to-top.
// Compositing, hit testing and focus stepping all walk the layer through this.
func (m Model) floatTermsSplit() (below, above []*floatTerm) {
	z := m.popupBoxZ()
	return m.floatTerms[:z], m.floatTerms[z:]
}

// floatTermFor resolves a tab host back to its floating panel, nil when inst
// is not a panel host (a popup box side, or gone).
func (m Model) floatTermFor(inst *pane.Instance) *floatTerm {
	for _, f := range m.floatTerms {
		if f.inst == inst {
			return f
		}
	}
	return nil
}

// removeFloatTermEntry splices the panel out of the z-order and drops a stale
// focus pointer; callers settle where the keyboard goes next.
func (m *Model) removeFloatTermEntry(f *floatTerm) {
	for i, ft := range m.floatTerms {
		if ft == f {
			z := m.popupBoxZ()
			if i < z {
				z--
			}
			m.floatTerms = append(m.floatTerms[:i], m.floatTerms[i+1:]...)
			m.popup.boxZ = z
			break
		}
	}
	if m.floatFocus == f {
		m.floatFocus = nil
	}
}

// removeFloatTerm removes a closed panel and settles focus: the topmost
// remaining panel when the popup box is gone, the box otherwise. Closing the
// layer's last surface hides the layer — the next toggle spawns fresh,
// mirroring closePopupTab's last-tab arm.
func (m *Model) removeFloatTerm(f *floatTerm) {
	wasFocused := m.floatFocused() == f
	m.removeFloatTermEntry(f)
	switch {
	case m.popup.inst == nil && len(m.floatTerms) == 0:
		m.popup.open = false
	case wasFocused && m.popup.inst == nil:
		m.setFloatFocus(m.floatTerms[len(m.floatTerms)-1])
	case wasFocused:
		m.setFloatFocus(nil)
	}
	m.syncPopupZen()
}

// globalFloatTerms filters the app-owned panels (#1793) — the ones a project
// switch carries into the fresh model instead of parking.
func globalFloatTerms(fs []*floatTerm) []*floatTerm {
	var out []*floatTerm
	for _, f := range fs {
		if f.global {
			out = append(out, f)
		}
	}
	return out
}

// projectFloatTerms filters the project-owned panels — parked in wsExtras
// with the popup box (#1407) and torn down with the workspace.
func projectFloatTerms(fs []*floatTerm) []*floatTerm {
	var out []*floatTerm
	for _, f := range fs {
		if !f.global {
			out = append(out, f)
		}
	}
	return out
}

// toggleFloatTermGlobal flips a panel's owner (#1793). Global: the session
// leaves the project — switches keep it on screen, workspace teardown spares
// it, it ends with the app or an explicit close. Back to project-bound: the
// session belongs to the project active at toggle time and parks with it.
func (m *Model) toggleFloatTermGlobal(f *floatTerm) {
	f.global = !f.global
	if f.global {
		m.host.Notify(host.Info, "terminal pinned globally — it follows you across projects")
	} else {
		m.host.Notify(host.Info, "terminal bound to this project again")
	}
}

// clampFloatTerms re-clamps every panel into the terminal bounds; called on
// every size-affecting event via applyPopupSize, so a shrunken terminal can
// never strand a panel off screen.
func (m *Model) clampFloatTerms() {
	if m.width <= 0 || m.height <= 0 {
		return
	}
	for _, f := range m.floatTerms {
		if f.restore != nil {
			// A maximized panel (#2899) tracks the body rect.
			f.x, f.y, f.w, f.h = m.maximizedFloatRect()
			continue
		}
		f.w = min(f.w, m.width)
		f.h = min(f.h, m.height)
		f.x = ui.ClampDelta(f.x, 0, 0, m.width-f.w)
		f.y = ui.ClampDelta(f.y, 0, 0, m.height-f.h)
	}
}

// applyFloatTermSizes pushes each panel's box interior into its host (and
// every tab's PTY), the applyPopupSize step for the panel set.
func (m *Model) applyFloatTermSizes() {
	for _, f := range m.floatTerms {
		f.inst.SetSize(paneInterior(f.w, paneChromeW), paneInterior(f.h, paneChromeH))
	}
}

// resizeFloatTerm applies one resize step (chord #774 or border drag #933) to
// a panel, floored like the popup box and clamped to the terminal.
func (m *Model) resizeFloatTerm(f *floatTerm, ddw, ddh int) {
	if f.restore != nil {
		return // the zoomed panel has no size of its own (#2899)
	}
	f.w = ui.ClampDelta(f.w, ddw, popupTermMinW, max(m.width-f.x, popupTermMinW))
	f.h = ui.ClampDelta(f.h, ddh, popupTermMinH, max(m.height-f.y, popupTermMinH))
	m.applyPopupSize()
}

// applyFloatTermResize applies one border-drag motion step to a panel: a
// right/bottom edge tracks the pointer as size, a left/top edge as position
// plus size, so the grabbed edge stays under the pointer (unlike the centered
// popup box, whose resize grows both sides, #1243).
func (m *Model) applyFloatTermResize(d *floatResizeDrag, x, y int) {
	f := d.target
	dx, dy := x-d.lastX, y-d.lastY
	d.lastX, d.lastY = x, y
	switch d.sx {
	case 1:
		f.w = ui.ClampDelta(f.w, dx, popupTermMinW, max(m.width-f.x, popupTermMinW))
	case -1:
		right := f.x + f.w
		nx := ui.ClampDelta(f.x, dx, 0, max(right-popupTermMinW, 0))
		f.x, f.w = nx, right-nx
	}
	switch d.sy {
	case 1:
		f.h = ui.ClampDelta(f.h, dy, popupTermMinH, max(m.height-f.y, popupTermMinH))
	case -1:
		bottom := f.y + f.h
		ny := ui.ClampDelta(f.y, dy, 0, max(bottom-popupTermMinH, 0))
		f.y, f.h = ny, bottom-ny
	}
	m.applyPopupSize()
}

// popupBoxRectFor returns the outer rectangle of the popup-layer box hosting
// inst: a popup split side (#1427) or a floating panel.
func (m Model) popupBoxRectFor(inst *pane.Instance) (x, y, w, h int, ok bool) {
	if f := m.floatTermFor(inst); f != nil {
		return f.x, f.y, f.w, f.h, true
	}
	if inst == nil || m.popup.inst == nil {
		return 0, 0, 0, 0, false
	}
	px, py, pw, ph := m.popupTermRect()
	wl, wr := m.popupSplitWidths()
	switch inst {
	case m.popup.inst:
		if m.popup.split == nil {
			return px, py, pw, ph, true
		}
		return px, py, wl, ph, true
	case m.popup.split:
		return px + wl, py, wr, ph, true
	}
	return 0, 0, 0, 0, false
}

// popupBoxAt resolves the topmost popup-layer box under a screen cell, walking
// the z-order from the top down (#1806): the panels above the box first, then
// the box's split side, then the panels below it.
func (m Model) popupBoxAt(x, y int) *pane.Instance {
	below, above := m.floatTermsSplit()
	if inst := floatTermAt(above, x, y); inst != nil {
		return inst
	}
	if inst := m.popupBoxSideAt(x, y); inst != nil {
		return inst
	}
	return floatTermAt(below, x, y)
}

// floatTermAt returns the host of the topmost panel of fs covering the cell.
func floatTermAt(fs []*floatTerm, x, y int) *pane.Instance {
	for i := len(fs) - 1; i >= 0; i-- {
		if f := fs[i]; inRect(x, y, f.x, f.y, f.w, f.h) {
			return f.inst
		}
	}
	return nil
}

// popupBoxSideAt returns the popup box's split side under the cell, nil when
// the box is gone or the cell lies outside it.
func (m Model) popupBoxSideAt(x, y int) *pane.Instance {
	if m.popup.inst == nil {
		return nil
	}
	px, py, pw, ph := m.popupTermRect()
	if !inRect(x, y, px, py, pw, ph) {
		return nil
	}
	wl, _ := m.popupSplitWidths()
	if m.popup.split != nil && x >= px+wl {
		return m.popup.split
	}
	return m.popup.inst
}

// popupLayerHit reports whether a screen cell lies inside any popup-layer box.
func (m Model) popupLayerHit(x, y int) bool {
	return m.popupBoxAt(x, y) != nil
}

// collapsePopupSlot empties the layer slot that held src after its content
// moved elsewhere — the #1427 collapse semantics of closePopupTab, but
// without ending any session (the tabs live on in their new box).
func (m *Model) collapsePopupSlot(src *pane.Instance) {
	switch {
	case src == m.popup.split:
		m.popup.split = nil
		m.popup.broadcast = false
		m.popup.focusRight = false
	case src == m.popup.inst && m.popup.split != nil:
		m.popup.inst = m.popup.split
		m.popup.split = nil
		m.popup.broadcast = false
		m.popup.focusRight = false
	case src == m.popup.inst:
		m.popup.inst = nil
		m.popup.maximized = false
	default:
		if f := m.floatTermFor(src); f != nil {
			m.removeFloatTermEntry(f)
		}
	}
}

// commitPopupTabTear resolves an engaged popup-layer tab drag's release
// (#1793): inside the source box nothing commits (the press already
// activated the tab); onto another layer box the tab moves there — the
// reverse tear-out direction, session live; onto free space (any spot outside
// the layer boxes, including over layout panes — floating targets only, the
// documented design decision) the tab tears out into its own floating panel.
func (m *Model) commitPopupTabTear(d *dragState, x, y int) {
	src := d.srcInst
	if src == nil || m.floatTermFor(src) == nil && src != m.popup.inst && src != m.popup.split {
		return // the source box collapsed mid-drag (session exit)
	}
	if bx, by, bw, bh, ok := m.popupBoxRectFor(src); ok && inRect(x, y, bx, by, bw, bh) {
		return
	}
	if tgt := m.popupBoxAt(x, y); tgt != nil && tgt != src {
		m.movePopupTabTo(src, d.srcTab, tgt)
		return
	}
	if f := m.floatTermFor(src); f != nil && src.TabCount() == 1 {
		// A single-tab panel's only tab dropped on free space just moves the
		// panel itself.
		f.x = ui.ClampDelta(x-f.w/2, 0, 0, max(m.width-f.w, 0))
		f.y = ui.ClampDelta(y, 0, 0, max(m.height-f.h, 0))
		m.setFloatFocus(f)
		return
	}
	m.tearOutPopupTab(src, d.srcTab, x, y)
}

// tearOutPopupTab tears tab idx out of src into a fresh floating panel at the
// drop point (#1793): the session moves live (#708 pattern) — a multi-tab
// source detaches just that tab, a single-tab source re-homes its whole host
// and its layer slot collapses (#1427 semantics). The new panel spawns at the
// source box's size, title row under the pointer, and takes the keyboard.
func (m *Model) tearOutPopupTab(src *pane.Instance, idx, x, y int) {
	w, h := m.popupSize()
	if _, _, bw, bh, ok := m.popupBoxRectFor(src); ok {
		w, h = bw, bh
	}
	var hostInst *pane.Instance
	if src.TabCount() > 1 {
		term, ok := src.DetachTerminalTab(idx)
		if !ok {
			return
		}
		hostInst = pane.NewDetachedTerminalHost(fmt.Sprintf("float%d", floatTermSeq.Add(1)), term, m.host.Config(), m.pal())
	} else {
		hostInst = src
		m.collapsePopupSlot(src)
	}
	f := &floatTerm{inst: hostInst, w: min(w, m.width), h: min(h, m.height)}
	f.x = ui.ClampDelta(x-f.w/2, 0, 0, max(m.width-f.w, 0))
	f.y = ui.ClampDelta(y, 0, 0, max(m.height-f.h, 0))
	m.floatTerms = append(m.floatTerms, f)
	m.applyPopupSize()
	m.setFloatFocus(f)
}

// movePopupTabTo moves tab idx of src into another popup-layer box, session
// live: the reverse of the tear-out. A single-tab source moves all its tabs
// (AdoptTabsFrom — DetachTerminalTab refuses the last tab) and its slot
// collapses. The target box takes the keyboard with the landed tab active.
func (m *Model) movePopupTabTo(src *pane.Instance, idx int, tgt *pane.Instance) {
	if src.TabCount() > 1 {
		term, ok := src.DetachTerminalTab(idx)
		if !ok {
			return
		}
		tgt.AddTerminalTab(term)
	} else {
		if !tgt.AdoptTabsFrom(src) {
			return
		}
		m.collapsePopupSlot(src)
	}
	m.applyPopupSize()
	if f := m.floatTermFor(tgt); f != nil {
		m.setFloatFocus(f)
		return
	}
	m.setFloatFocus(nil)
	m.setPopupFocus(tgt == m.popup.split)
}

// renderFloatTerm renders one floating panel: the popup's pane chrome, the
// global-toggle button (●/○) leading the title row, the tab bar once several
// tabs exist, and the focus border on the keyboard-owning panel.
func (m Model) renderFloatTerm(f *floatTerm) string {
	marker := floatGlobalOff
	if f.global {
		marker = floatGlobalOn
	}
	title := "TERMINAL"
	if t := f.inst.Tab(f.inst.ActiveTab()); t != nil && t.IsTerminal() {
		title = "TERMINAL — " + t.Title() + termExitedTitle(t.Terminal())
	}
	if bar, ok := m.tabBar(f.inst, f.w-paneChromeW-floatMarkerW); ok {
		title = bar
	}
	border := m.pal().Border
	if m.floatFocused() == f {
		border = m.pal().BorderStandby
		if m.popupLayerFocused() {
			border = m.pal().BorderFocus
		}
	}
	return paneBox("", marker+title, f.inst.View(), f.w, f.h, border)
}

// popupLayerMouse routes a mouse event over the popup layer while no drag is
// active: the box the z-order puts on top under the pointer handles it
// (#1806), and anything over no box at all falls through to the popup box's
// handler. Presses outside every layer box never reach this — the funnel's
// layer branch blurs the layer and lets them fall through to the panes below
// (#2309), and wheel events outside every box never reach it either — they
// scroll the pane under the pointer while the layer keeps focus (#2343). done
// reports whether the event was consumed (always — over its boxes the layer
// owns the mouse like it owns the keyboard).
func (m Model) popupLayerMouse(msg mouseEvent) (tea.Model, tea.Cmd, bool) {
	if f := m.floatTermFor(m.popupBoxAt(msg.X, msg.Y)); f != nil {
		return m.floatTermMouse(f, msg)
	}
	if m.popup.inst != nil {
		return m.popupTermMouse(msg)
	}
	// Motion and stray releases over a panels-only layer stay with it.
	return m, nil, true
}

// floatTermMouse routes a mouse event inside one floating panel: a press
// focuses and raises it (#1237), the border ring starts a resize drag (#933),
// the title row hosts the global button, the tab bar (activate/close/tear
// again) and the move drag (#1793); body presses anchor selections or hit the
// scrollbar/links and the wheel pages the scrollback, exactly like a popup
// box side.
// floatPanelTabAt resolves a title-row hit on a floating panel's tab bar: the
// tab index and whether the press landed on its ✕ zone. Shared by the
// left-click (activate / close) and middle-click (close, #2259) paths. lx is
// content-local, so the global-toggle marker's width is subtracted here.
func (m Model) floatPanelTabAt(f *floatTerm, lx int) (idx int, closeHit, ok bool) {
	if f.inst.TabCount() <= 1 && !m.tabsAlwaysShow() {
		return 0, false, false
	}
	i, cl := tabHit(tabLabels(f.inst), f.inst.ActiveTab(), f.w-paneChromeW-floatMarkerW, lx-floatMarkerW)
	if i < 0 {
		return 0, false, false
	}
	return i, cl, true
}

func (m Model) floatTermMouse(f *floatTerm, msg mouseEvent) (tea.Model, tea.Cmd, bool) {
	term := f.inst.ActiveTerminal()
	lx, ly := msg.X-(f.x+paneContentX), msg.Y-(f.y+paneContentY)
	switch {
	case msg.action == mousePress && msg.Button == tea.MouseMiddle && msg.Y == f.y+1:
		// Middle click closes the tab under the pointer (#2259) — the editor
		// tab bar's gesture, on a floating panel's bar too. The active tab
		// goes through the busy guard, like its ✕ does; the press focuses and
		// raises the panel first, exactly as a left press does, so the guard
		// acts on the tab that was clicked.
		m.setFloatFocus(f)
		if idx, _, ok := m.floatPanelTabAt(f, lx); ok {
			if idx == f.inst.ActiveTab() {
				m.requestPopupTabClose()
			} else {
				m.closePopupTab(f.inst, idx)
			}
		}
		return m, nil, true
	case msg.action == mousePress && msg.Button == tea.MouseLeft:
		m.setFloatFocus(f)
		if zx, zy, ok := ui.ResizeZone(msg.X-f.x, msg.Y-f.y, f.w, f.h); ok && f.restore == nil {
			m.floatDrag = &floatResizeDrag{kind: "floatterm", target: f, sx: zx, sy: zy, lastX: msg.X, lastY: msg.Y}
			return m, nil, true
		}
		if msg.Y == f.y+1 {
			// The global-toggle button occupies the title row's first cells.
			if lx >= 0 && lx < floatMarkerW {
				m.toggleFloatTermGlobal(f)
				return m, nil, true
			}
			if idx, closeHit, ok := m.floatPanelTabAt(f, lx); ok {
				switch {
				case !closeHit:
					f.inst.ActivateTab(idx)
					// The press arms a tear-again drag (#1793): engaged,
					// the tab moves to another box or its own panel.
					m.drag = &dragState{kind: dragTab, srcPane: popupPaneKey, srcInst: f.inst, srcTab: idx,
						curX: msg.X, curY: msg.Y, startX: msg.X, startY: msg.Y}
				case idx == f.inst.ActiveTab():
					m.requestPopupTabClose()
				default:
					m.closePopupTab(f.inst, idx)
				}
				return m, nil, true
			}
			// The title row outside any tab segment starts the move drag.
			if f.restore == nil {
				m.floatMove = &floatMoveDrag{target: f, lastX: msg.X, lastY: msg.Y}
			}
			return m, nil, true
		}
		if term == nil {
			return m, nil, true
		}
		if term.ScrollbarHit(lx, ly) {
			if term.ScrollbarPress(ly) {
				m.drag = &dragState{kind: dragTermScroll, srcPane: popupPaneKey, curX: msg.X, curY: msg.Y}
			}
			return m, nil, true
		}
		if msg.Mod&moveDragMods != 0 {
			// alt/cmd+press anywhere in the content arms a move drag
			// (#3035, #3041); the release decides: no motion opens the link
			// under the press, motion moved the panel. A maximized panel
			// cannot move, so it keeps the immediate link open.
			if f.restore == nil {
				m.floatMove = &floatMoveDrag{target: f, lastX: msg.X, lastY: msg.Y, armed: true, linkX: lx, linkY: ly, linkInst: f.inst}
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
		lines := wheelLines * msg.ticks()
		switch msg.Button {
		case tea.MouseWheelUp:
			term.MouseWheel(lx, ly, lines)
		case tea.MouseWheelDown:
			term.MouseWheel(lx, ly, -lines)
		}
		return m, nil, true
	}
	return m, nil, true
}

// floatMoveLinkOpen finishes an armed cmd+press that saw no motion (#3035):
// the gesture was a cmd+click, so the file reference under the press opens
// exactly as before; without one the click stays inert.
func (m Model) floatMoveLinkOpen(d *floatMoveDrag) (tea.Model, tea.Cmd) {
	if d.linkInst == nil {
		return m, nil
	}
	term := d.linkInst.ActiveTerminal()
	if term == nil {
		return m, nil
	}
	if p, line, col, ok := term.LinkAt(d.linkX, d.linkY); ok {
		return m.openPathAt(p, line, col)
	}
	return m, nil
}

// floatCascadeDX / floatCascadeDY offset a new floating panel (#3076) from the
// surface it was opened from, so a stack of panels cascades instead of
// covering each other exactly.
const (
	floatCascadeDX = 2
	floatCascadeDY = 1
)

// newFloatTermPanel opens a fresh shell straight in a new floating panel
// (#3076, terminal.newFloatPanel — cmd+n inside the popup layer): the shell
// starts where a new popup tab's would (popupShellDir), the panel takes the
// default popup-box size a torn-out panel falls back to, and it cascades
// from the keyboard-owning surface (panel or box side) when the layer has
// the keys — at the popup box's own default spot otherwise (palette with no
// popup open). Ownership follows the tear-out default (project-owned, ○).
// The layer shows if hidden, and the new panel opens on top with the keys.
func (m *Model) newFloatTermPanel() {
	w, h := m.floatPanelDefaultSize()
	w, h = min(w, m.width), min(h, m.height)
	var x, y int
	cascaded := false
	if m.popupLayerFocused() {
		if bx, by, _, _, ok := m.popupBoxRectFor(m.popupFocused()); ok {
			x, y, cascaded = bx+floatCascadeDX, by+floatCascadeDY, true
		}
	}
	if !cascaded {
		dx, dy := m.popupTermPos()
		x, y = ui.FloatOrigin(m.width, m.height, w, h, dx, dy)
	}
	inst := pane.NewDetachedTerminalHost(fmt.Sprintf("float%d", floatTermSeq.Add(1)), m.newPopupShell(), m.host.Config(), m.pal())
	f := &floatTerm{inst: inst, w: w, h: h}
	f.x = ui.ClampDelta(x, 0, 0, max(m.width-w, 0))
	f.y = ui.ClampDelta(y, 0, 0, max(m.height-h, 0))
	m.floatTerms = append(m.floatTerms, f)
	if !m.popupLayerFocused() {
		m.popup.open = true
		m.popup.blurred = false
		m.popupUnseen = false
	}
	m.applyPopupSize()
	m.setFloatFocus(f)
}

// floatPanelDefaultSize is the popup box's free-floating size — what
// popupSize resolves with the box neither maximized (#2899) nor pinned
// (#2406), whose geometries are the screen's, not a panel's.
func (m Model) floatPanelDefaultSize() (w, h int) {
	m.popup.maximized, m.popup.pinned = false, false
	return m.popupSize()
}
