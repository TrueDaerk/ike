package app

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"ike/internal/editor"
	"ike/internal/registry"
)

// standbyborder_test.go — the standby focus border: the focus target of the
// layer that does not hold the keyboard (the main pane while the popup layer
// types, the popup layer's keyboard owner while the main IDE types) is drawn
// in BorderStandby, so exactly one surface shows BorderFocus.

// borderHas reports whether a rendered box carries the foreground escape sgr.
func borderHas(box, sgr string) bool { return strings.Contains(box, sgr) }

// standbyModel is a sized model with its startup editor focused, the popup
// opened on top; returns the model and the editor pane key.
func standbyModel(t *testing.T) (Model, string) {
	t.Helper()
	m := sizedWith(t, registry.Global(), 120, 40)
	m, key, _ := focusedEditorPane(t, m)
	return openTestPopupWith(t, m), key
}

func TestStandbyBorderMainPaneWhilePopupFocused(t *testing.T) {
	t.Parallel()
	m, key := standbyModel(t)
	focus, standby := fgSGR(m.pal().BorderFocus), fgSGR(m.pal().BorderStandby)
	if !m.popupLayerFocused() {
		t.Fatal("setup: the popup layer must hold the keyboard")
	}
	box := m.renderPane(key, m.lay.Panes[key])
	if borderHas(box, focus) || !borderHas(box, standby) {
		t.Fatal("the main pane must show the standby colour while the popup layer types")
	}
	popup := m.renderPopupTerm()
	if !borderHas(popup, focus) || borderHas(popup, standby) {
		t.Fatal("the popup box holding the keyboard must show the focus colour")
	}

	m.blurPopupLayer()
	box = m.renderPane(key, m.lay.Panes[key])
	if !borderHas(box, focus) || borderHas(box, standby) {
		t.Fatal("the main pane must take the focus colour back once the layer blurs")
	}
	popup = m.renderPopupTerm()
	if borderHas(popup, focus) || !borderHas(popup, standby) {
		t.Fatal("the blurred popup box must show the standby colour")
	}
}

func TestStandbyBorderFloatingPanels(t *testing.T) {
	t.Parallel()
	m, key := standbyModel(t)
	m.newFloatTermPanel()
	m.newFloatTermPanel()
	closeFloats(t, m)
	if len(m.floatTerms) != 2 {
		t.Fatalf("setup: want two floating panels, got %d", len(m.floatTerms))
	}
	older, newer := m.floatTerms[0], m.floatTerms[1]
	if m.floatFocused() != newer {
		t.Fatal("setup: the newest panel must hold the keyboard")
	}
	focus, standby, plain := fgSGR(m.pal().BorderFocus), fgSGR(m.pal().BorderStandby), fgSGR(m.pal().Border)

	// The floating panel types: only it shows the focus colour.
	if box := m.renderPane(key, m.lay.Panes[key]); borderHas(box, focus) || !borderHas(box, standby) {
		t.Fatal("the main pane must show the standby colour while a floating panel types")
	}
	if f := m.renderFloatTerm(newer); !borderHas(f, focus) || borderHas(f, standby) {
		t.Fatal("the keyboard-owning panel must show the focus colour")
	}
	if f := m.renderFloatTerm(older); borderHas(f, focus) || borderHas(f, standby) || !borderHas(f, plain) {
		t.Fatal("another floating panel must keep the plain border")
	}
	if p := m.renderPopupTerm(); borderHas(p, focus) || borderHas(p, standby) {
		t.Fatal("the popup box must keep the plain border while a panel types")
	}

	// The main IDE types: the panel that gets the keys back is on standby.
	m.blurPopupLayer()
	if box := m.renderPane(key, m.lay.Panes[key]); !borderHas(box, focus) || borderHas(box, standby) {
		t.Fatal("the main pane must show the focus colour once the layer blurs")
	}
	if f := m.renderFloatTerm(newer); borderHas(f, focus) || !borderHas(f, standby) {
		t.Fatal("the last-focused panel must show the standby colour")
	}
	if f := m.renderFloatTerm(older); borderHas(f, focus) || borderHas(f, standby) {
		t.Fatal("another floating panel must keep the plain border")
	}
	if p := m.renderPopupTerm(); borderHas(p, focus) || borderHas(p, standby) {
		t.Fatal("the popup box must keep the plain border while a panel is the target")
	}
}

func TestStandbyBorderIgnoresEditorMode(t *testing.T) {
	t.Parallel()
	m := sizedWith(t, registry.Global(), 120, 40)
	m, key, _ := focusedEditorPane(t, m)
	m = drainKey(m, tea.KeyPressMsg{Code: 'i', Text: "i"})
	if md := m.activeWS().Panes.FocusedInstance().Editor().ModeName(); md != editor.Insert {
		t.Fatalf("setup: editor mode = %v, want Insert", md)
	}
	insert := fgSGR(editor.ModeColor(editor.Insert, m.pal()))
	if box := m.renderPane(key, m.lay.Panes[key]); !borderHas(box, insert) {
		t.Fatal("setup: the typing editor must show the insert colour")
	}
	m = openTestPopupWith(t, m)
	box := m.renderPane(key, m.lay.Panes[key])
	if borderHas(box, insert) || !borderHas(box, fgSGR(m.pal().BorderStandby)) {
		t.Fatal("a standby pane must show the standby colour, not its editor's mode colour")
	}
	m.blurPopupLayer()
	if box := m.renderPane(key, m.lay.Panes[key]); !borderHas(box, insert) {
		t.Fatal("the mode colour must return once the main pane holds the keyboard")
	}
}

func TestStandbyBorderAbsentWithoutPopupLayer(t *testing.T) {
	t.Parallel()
	m := sizedWith(t, registry.Global(), 120, 40)
	m, _, box := focusedEditorPane(t, m)
	if !borderHas(box, fgSGR(m.pal().BorderFocus)) || borderHas(box, fgSGR(m.pal().BorderStandby)) {
		t.Fatal("with no popup layer open the focused pane keeps the focus colour")
	}
}
