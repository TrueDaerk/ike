package theme

import (
	"image/color"
	"testing"
)

// TestBorderStandbyDistinct: in every built-in the standby border differs from
// the plain and focus borders and from every editor-mode colour, so a standby
// pane never reads as blurred, focused or typing.
func TestBorderStandbyDistinct(t *testing.T) {
	for _, th := range Builtins() {
		p := NewPalette(th)
		for _, other := range []struct {
			name string
			c    color.Color
		}{
			{"Border", p.Border}, {"BorderFocus", p.BorderFocus},
			{"Success", p.Success}, {"Warning", p.Warning}, {"Error", p.Error},
			{"Info", p.Info}, {"Accent", p.Accent},
		} {
			if sameColor(p.BorderStandby, other.c) {
				t.Errorf("%s: BorderStandby %s equals %s", th.Name, Hex(p.BorderStandby), other.name)
			}
		}
	}
}

// TestBorderStandbyFallback: a theme without the slot still gets a visible,
// non-grey standby colour.
func TestBorderStandbyFallback(t *testing.T) {
	p := NewPalette(Theme{Name: "sparse"})
	if p.BorderStandby == nil {
		t.Fatal("BorderStandby must fall back to a colour")
	}
	r, g, b, _ := p.BorderStandby.RGBA()
	if r == g && g == b {
		t.Fatalf("fallback BorderStandby %s must not be grey", Hex(p.BorderStandby))
	}
	if !sameColor(p.BorderStandby, Resolve(Default().UI.BorderStandby)) {
		t.Fatalf("fallback BorderStandby = %s, want the default theme's", Hex(p.BorderStandby))
	}
}

// TestApplyUIConfig: a `[theme.ui]` override replaces the slot; unknown keys
// are not consulted and empty values keep the theme's own colour.
func TestApplyUIConfig(t *testing.T) {
	p := NewPalette(Default())
	before := p.BorderStandby
	ApplyUIConfig(p, func(string) (string, bool) { return "", true })
	if !sameColor(p.BorderStandby, before) {
		t.Fatal("an empty override must keep the theme's colour")
	}
	ApplyUIConfig(p, func(key string) (string, bool) {
		if key == "theme.ui.border_standby" {
			return "#123456", true
		}
		return "", false
	})
	if got := Hex(p.BorderStandby); got != "#123456" {
		t.Fatalf("BorderStandby = %s, want #123456", got)
	}
	if !ValidUIOverride("border_standby") || ValidUIOverride("nope") {
		t.Fatal("ValidUIOverride must accept exactly the listed slots")
	}
	if c, ok := UIOverrideColor(p, "border_standby"); !ok || Hex(c) != "#123456" {
		t.Fatal("UIOverrideColor must read the palette slot")
	}
}
