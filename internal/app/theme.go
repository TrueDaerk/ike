package app

import (
	tea "charm.land/bubbletea/v2"

	"ike/internal/config"
	"ike/internal/configcmd"
	"ike/internal/host"
	"ike/internal/pane"
	"ike/internal/plugin"
	"ike/internal/registry"
	"ike/internal/settings"
	"ike/internal/terminal"
	"ike/internal/theme"
	"ike/internal/workspace"
)

// SelectThemeMsg asks the root model to switch the active color scheme by
// name and persist it as a user setting (#667). Dispatched by the
// "themes.select.*" palette commands.
type SelectThemeMsg struct{ Name string }

// SyncThemeMsg asks the root model to re-query the terminal background
// (OSC 11) and re-evaluate the auto light/dark pair (#1480). Dispatched by
// the "themes.syncTerminal" palette command.
type SyncThemeMsg struct{}

// themeProvider is the compile-in plugin that contributes the built-in color
// schemes (Roadmap 0110) plus one palette command per scheme ("Theme:
// tokyo-night", …). Third-party plugins add more the same way, via
// Capabilities.Themes (and their own commands if they want palette entries).
type themeProvider struct{}

func (themeProvider) ID() string { return "themes" }

func (themeProvider) Capabilities() plugin.Capabilities {
	builtins := theme.Builtins()
	cmds := make([]plugin.Command, 0, len(builtins))
	for _, t := range builtins {
		name := t.Name
		cmds = append(cmds, plugin.Command{
			ID:    "themes.select." + name,
			Title: "Theme: " + name,
			Scope: plugin.GlobalScope(),
			Run: func(h host.API) tea.Cmd {
				return h.Dispatch(SelectThemeMsg{Name: name})
			},
		})
	}
	cmds = append(cmds, plugin.Command{
		ID:    "themes.syncTerminal",
		Title: "Theme: Sync with Terminal Background",
		Scope: plugin.GlobalScope(),
		Run: func(h host.API) tea.Cmd {
			return h.Dispatch(SyncThemeMsg{})
		},
	})
	return plugin.Capabilities{Themes: builtins, Commands: cmds}
}

func init() { registry.Register(themeProvider{}) }

// themeNames lists every registered theme name for the Appearance settings
// enum, sorted by the registry's deterministic theme order.
func themeNames(reg *registry.Registry) []string {
	themes := reg.Themes()
	names := make([]string, len(themes))
	for i, t := range themes {
		names[i] = t.Name
	}
	return names
}

// themeNamesByDark lists the registered themes whose Dark flag matches, for
// the auto-pair enums (#1480).
func themeNamesByDark(reg *registry.Registry, dark bool) []string {
	var names []string
	for _, t := range reg.Themes() {
		if t.Dark == dark {
			names = append(names, t.Name)
		}
	}
	return names
}

// resolveTheme resolves the active theme against the built-ins plus every
// plugin-registered theme and returns the ready-to-render palette. With
// [theme].auto on and a classified terminal background (#1480, OSC 11),
// [theme].light / [theme].dark name the scheme; otherwise — auto off, or the
// terminal never answered — [theme].name applies as before. An unknown name
// falls back to the default theme with a non-fatal status warning rather than
// crashing or blanking the IDE. termDark is nil while the background is
// unknown.
func resolveTheme(reg *registry.Registry, cfg host.Config, termDark *bool) (*theme.Palette, string) {
	get := func(key string) string {
		if cfg == nil {
			return ""
		}
		v, _ := cfg.Get(key)
		return v
	}
	name := get("theme.name")
	if get("theme.auto") == "true" && termDark != nil {
		if *termDark {
			name = get("theme.dark")
		} else {
			name = get("theme.light")
		}
	}
	sel, found := theme.Select(name, reg.Themes())
	warning := ""
	if !found {
		warning = "unknown theme " + strconvQuote(name) + ", using " + theme.DefaultName
	}
	return themePalette(sel, cfg), warning
}

// themePalette resolves a theme and layers the `[theme.terminal]` overrides (#1363)
// and the `[theme.ui]` chrome overrides on top, the palette counterparts of
// theme.captures.
func themePalette(t theme.Theme, cfg host.Config) *theme.Palette {
	p := theme.NewPalette(t)
	if cfg != nil {
		theme.ApplyTerminalConfig(p, cfg.Get)
		theme.ApplyUIConfig(p, cfg.Get)
	}
	return p
}

// strconvQuote is a tiny local quote so the warning reads well without pulling
// fmt into the hot path.
func strconvQuote(s string) string { return "\"" + s + "\"" }

// applyTheme threads a freshly resolved palette through the model: pane
// instances (editor highlight defaults, explorer file colors, chrome), the
// command palette overlay, and the root's own chrome. Used at startup and on
// live config reloads.
func (m *Model) applyTheme(p *theme.Palette) {
	m.themePal = p
	m.activeWS().Panes.SetPalette(p)
	for _, inst := range m.popupLayerInstances() {
		// The popup terminal's hosts are detached (#1398): no registry
		// threads the palette into them.
		inst.SetPalette(p)
	}
	m.palette.SetPalette(p)
	m.finder.SetPalette(p)
	m.allFind.SetPalette(p)
	m.allResults.SetPalette(p)
	m.keyDoctor.SetPalette(p)
	m.floats.SetPalette(p)
	m.help.SetPalette(p)
	m.menu.SetPalette(p)
	m.ctxMenu.SetPalette(p)
	m.settings.SetPalette(p)
}

// selectTheme switches the active color scheme by name: resolve against
// built-ins + plugin themes, apply immediately, and persist the choice as a
// USER setting (#667) — theme.name in ~/.ike/settings.toml, the same write
// the Settings → Appearance page performs. The returned command carries the
// write + reload; a theme is a user preference, so it follows the user across
// projects instead of living in the per-project session.
func (m *Model) selectTheme(name string) tea.Cmd {
	sel, found := theme.Select(name, m.reg.Themes())
	m.applyTheme(themePalette(sel, m.host.Config()))
	if !found {
		m.host.Notify(host.Warn, "unknown theme "+strconvQuote(name)+", using "+theme.DefaultName)
		return nil
	}
	m.host.Notify(host.Info, "theme: "+sel.Name)
	// An explicit selection wins over auto sync (#1480): picking a theme
	// while auto is on also turns auto off, so the choice sticks.
	if v, _ := m.host.Config().Get("theme.auto"); v == "true" {
		return configcmd.ApplyAndReload(m.cfgOpts, []config.Mutation{
			{Scope: config.UserScope, Key: "theme.name", Value: sel.Name},
			{Scope: config.UserScope, Key: "theme.auto", Value: false},
		})
	}
	return configcmd.WriteAndReload(m.cfgOpts, config.UserScope, "theme.name", sel.Name)
}

// autoThemeEnabled reports whether [theme].auto is on in the live config.
func (m *Model) autoThemeEnabled() bool {
	v, _ := m.host.Config().Get("theme.auto")
	return v == "true"
}

// reloadConfig applies a reloaded configuration (config.ConfigReloadedMsg):
// publishes it process-wide and re-resolves + re-threads the theme palette so
// a [theme].name change takes effect without a restart.
func (m *Model) reloadConfig(cfg *config.Config) {
	if cfg == nil {
		return
	}
	config.Set(cfg)
	// New sessions anywhere (panes, popup terminal, runs, debug pipes) pick up
	// the scrollback bound (#1545); Reconfigure below re-bounds live ones.
	terminal.SetDefaultScrollbackLines(cfg.Terminal.ScrollbackLines)
	// perf.watchdog_seconds edits apply live too (#2163): a new threshold or
	// the 0 opt-out takes effect on the monitor's next check.
	configureWatchdog(cfg)
	hcfg := host.FromConfig(cfg)
	m.host.SetConfig(hcfg)
	// Re-resolve plugin toggles (#133): the palette/menu/help read the
	// registry live, so SetEnabled plus the keymap rebuild below is the whole
	// re-resolution.
	applyPluginConfig(m.reg, hcfg)
	// Theme: config is the single source of truth (#667 dropped the runtime
	// override) — re-resolve and re-thread on every reload so a [theme].name
	// change lands without a restart.
	pal, warning := resolveTheme(m.reg, hcfg, m.termDark)
	m.applyTheme(pal)
	m.activeWS().Panes.Reconfigure(hcfg)
	// show_hidden is IDE-wide (#2663, replacing the session round trip of
	// #642): Reconfigure only reaches the active workspace's panes, so the
	// parked background workspaces (#777) get the value applied directly —
	// a `.` toggle (or a settings edit) in one project must not leave another
	// project's tree showing the opposite.
	applyShowHiddenToBackground(m.ws, hcfg)
	// [php] edits apply live too (#2667): the trait-index master switch
	// drops or rebuilds the PHP declaration index, the walk bounds rescan.
	m.reconfigurePHPIndex(cfg)
	// [complexity] edits too (0550, #2916): the master switch drops or
	// rebuilds the complexity index, a changed exclude list rewalks.
	m.reconfigureComplexityIndex(cfg)
	// A ranged Changes diff (#2961) ignores the working tree, so the
	// thresholds and excludes it measured with re-run it explicitly.
	m.rearmComplexityRange()
	// The Trend tab (#2962) measured under them too: drop its cache and
	// walk again.
	m.rearmComplexityTrend()
	// [backup] edits apply live too: interval changes re-arm, disabling purges
	// existing snapshots (Roadmap 0210, #167).
	m.reconfigureBackup(hcfg)
	// editor.auto_save edits too: an idle-interval change re-arms, leaving
	// idle mode drops pending marks (#731).
	m.reconfigureAutosaveIdle(hcfg)
	// [forge] edits apply live too (#2085): a new poll interval takes effect
	// on the next deadline, 0 stops the chain, and re-enabling it is picked
	// up by the arm call on Update's settled pass.
	m.reconfigureForgePoll(hcfg)
	// [network] edits apply live too (#2519): enabling starts the endpoint,
	// disabling stops it, a new port or bind address restarts it.
	m.reconfigureNetwork(cfg)
	// http.capture_hints (#3120) shows or clears the captured-value hints of
	// the open request files.
	m.refreshAllHTTPCaptureHints()
	// Rebuild the key resolver so keymap.bindings.* edits (the settings keymap
	// page, #93) re-resolve live, like every other config change.
	m.keys = buildKeymap(hcfg, m.bindings)
	// ui.popup_max_width (#932) applies live to the capped popups — including
	// the settings panel currently hosting the edit.
	m.floats.SetMaxWidth(popupMaxWidth())
	m.palette.SetMaxWidth(popupMaxWidth())
	if m.settings.IsOpen() {
		w, h := m.settingsSize()
		m.settings.SetSize(w, h)
	}
	// Re-plan the terminal toolchain activation (#98, #652): shims regenerate
	// or sweep and the overlay recomputes, so NEW terminals pick up an
	// interpreter change. Running sessions keep their environment (a PATH
	// prepend cannot retarget a live shell); only surviving shims — being
	// re-read per invocation — retarget live sessions too.
	terminalEnv()
	// Drop the cached toolchain labels (#101): an interpreter change must
	// re-resolve the status line's toolchain segment. Keys are deleted in
	// place — the map pointer is shared across value-model copies.
	for k := range m.toolchainSeg {
		delete(m.toolchainSeg, k)
	}
	if warning != "" {
		m.host.Notify(host.Warn, warning)
	}
}

// cancelSettingsPreview undoes a settings-panel live theme preview (#2181)
// synchronously. The panel hands rollbacks back as a PreviewMsg command; the
// close paths that swap the settings panel for a full-screen overlay have no
// command to return it through, so they resolve it here instead.
func (m *Model) cancelSettingsPreview() {
	cmd := m.settings.CancelPreview()
	if cmd == nil {
		return
	}
	if msg, ok := cmd().(settings.PreviewMsg); ok && msg.Key == "theme.name" {
		m.previewTheme(msg.Value)
	}
}

// applyShowHiddenToBackground threads the reloaded explorer.show_hidden value
// into every parked workspace's explorer (#2663). Background workspaces keep
// their own pane registries and are never Reconfigured while parked, so this
// is the only path the IDE-wide preference reaches them by before a switch.
func applyShowHiddenToBackground(ws *workspace.Manager, cfg host.Config) {
	if ws == nil || cfg == nil {
		return
	}
	v, ok := cfg.Get("explorer.show_hidden")
	if !ok {
		return
	}
	for _, root := range ws.Background() {
		bg := ws.Peek(root)
		if bg == nil || bg.Panes == nil {
			continue
		}
		inst := bg.Panes.Get(pane.ExplorerKey)
		if inst == nil {
			continue
		}
		if ex := inst.Explorer(); ex != nil {
			ex.ApplyShowHidden(v)
		}
	}
}
