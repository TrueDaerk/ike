package theme

import (
	"fmt"
	"image/color"
)

// uiOverrides maps each `[theme.ui]` config key to the palette slot it
// overrides on top of the active theme.
var uiOverrides = []struct {
	name string
	slot func(p *Palette) *color.Color
}{
	{"border_standby", func(p *Palette) *color.Color { return &p.BorderStandby }},
}

// UIOverrideNames lists the `[theme.ui]` keys a config may set.
func UIOverrideNames() []string {
	out := make([]string, len(uiOverrides))
	for i, o := range uiOverrides {
		out[i] = o.name
	}
	return out
}

// ValidUIOverride reports whether name is a `[theme.ui]` key.
func ValidUIOverride(name string) bool {
	for _, o := range uiOverrides {
		if o.name == name {
			return true
		}
	}
	return false
}

// UIOverrideColor returns the palette's current colour for a `[theme.ui]` key.
func UIOverrideColor(p *Palette, name string) (color.Color, bool) {
	if p == nil {
		return nil, false
	}
	for _, o := range uiOverrides {
		if o.name == name {
			return *o.slot(p), true
		}
	}
	return nil, false
}

// ApplyUIConfig layers the `[theme.ui]` overrides onto p, reading each key
// through get.
func ApplyUIConfig(p *Palette, get func(key string) (string, bool)) {
	if p == nil || get == nil {
		return
	}
	for _, o := range uiOverrides {
		if v, ok := get("theme.ui." + o.name); ok && v != "" {
			*o.slot(p) = Resolve(v)
		}
	}
}

// Hex formats a colour as a #rrggbb token.
func Hex(c color.Color) string {
	if c == nil {
		return ""
	}
	r, g, b, _ := c.RGBA()
	return fmt.Sprintf("#%02x%02x%02x", r>>8, g>>8, b>>8)
}
