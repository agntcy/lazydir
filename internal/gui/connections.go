// Copyright AGNTCY Contributors (https://github.com/agntcy)
// SPDX-License-Identifier: Apache-2.0

package gui

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"strings"

	"github.com/agntcy/lazydir/internal/config"
	"github.com/agntcy/lazydir/internal/dirclient"
	"github.com/agntcy/lazydir/internal/oasf"
	"github.com/jesseduffield/gocui"
)

const authModeInsecure = "insecure"

// Rows of the Connections panel, indexed by connCursor.
const (
	connRowDirectory = iota
	connRowOASF
	connRowMode
)

// Items of the browse-mode selection popup, in browseMode order.
var modeMenuItems = []string{"node", "network"}

// ── Connections panel cursor ──────────────────────────────────────────────────

func (app *Gui) connCursorUp(g *gocui.Gui, v *gocui.View) error {
	if app.state.connCursor > 0 {
		app.state.connCursor--
		app.renderDirectory(g)
	}
	return nil
}

func (app *Gui) connCursorDown(g *gocui.Gui, v *gocui.View) error {
	if app.state.connCursor < connRowMode {
		app.state.connCursor++
		app.renderDirectory(g)
	}
	return nil
}

func (app *Gui) connToggleInfo(g *gocui.Gui, v *gocui.View) error {
	if app.state.infoPopupPanel == viewDirectory {
		_ = app.closeInfoPopup(g, v)
		return app.focusTo(g, viewDirectory)
	}
	app.openInfoPopup(g, viewDirectory)
	return nil
}

func (app *Gui) connDismissInfo(g *gocui.Gui, v *gocui.View) error {
	if app.state.infoPopupPanel == viewDirectory {
		_ = app.closeInfoPopup(g, v)
		return app.focusTo(g, viewDirectory)
	}
	return nil
}

// connInfoText builds the info popup content for the selected connection row.
func (app *Gui) connInfoText() (string, bool) {
	t := app.theme
	var sb strings.Builder
	hasError := false
	switch app.state.connCursor {
	case connRowMode:
		fmt.Fprintf(&sb, "%sMode:%s      %s", t.Color1, t.Reset, modeName(app.state.browse))
		if app.state.browse == browseNetwork {
			sb.WriteString("\n\nRouting search across the network, the same as\n`dirctl routing search`. Sync matches to this node.")
		} else {
			sb.WriteString("\n\nRecords stored on the connected Directory node.")
		}
	case connRowDirectory:
		fmt.Fprintf(&sb, "%sServer:%s    %s", t.Color1, t.Reset, app.state.serverAddr)
		if app.state.activeDir.OIDCIssuer != "" {
			fmt.Fprintf(&sb, "\n%sAuth:%s      oidc (%s)", t.Color4, t.Reset, app.state.activeDir.OIDCIssuer)
		} else if app.state.authMode != "" {
			fmt.Fprintf(&sb, "\n%sAuth:%s      %s", t.Color4, t.Reset, app.state.authMode)
		} else {
			fmt.Fprintf(&sb, "\n%sAuth:%s      insecure", t.Color4, t.Reset)
		}
		if !app.state.dirLastConnected.IsZero() {
			fmt.Fprintf(&sb, "\n%sConnected:%s %s", t.Color3, t.Reset, app.state.dirLastConnected.Format("15:04:05"))
		}
		if app.state.daemonStarting {
			fmt.Fprintf(&sb, "\n\nStarting local daemon (log: %s)", app.daemonLogPath())
		}
		if app.state.dirError != "" {
			fmt.Fprintf(&sb, "\n\n%sError:%s %s", t.Color6, t.Reset, app.state.dirError)
			hasError = true
			if app.state.localDaemonHint {
				sb.WriteString("\nStart one with: dirctl daemon start")
			}
		}
	default:
		fmt.Fprintf(&sb, "%sServer:%s    %s", t.Color1, t.Reset, app.state.oasfAddr)
		if !app.state.oasfLastConnected.IsZero() {
			fmt.Fprintf(&sb, "\n%sConnected:%s %s", t.Color3, t.Reset, app.state.oasfLastConnected.Format("15:04:05"))
		}
		if app.state.oasfError != "" {
			fmt.Fprintf(&sb, "\n\n%sError:%s %s", t.Color6, t.Reset, app.state.oasfError)
			hasError = true
		}
	}
	return sb.String(), hasError
}

// ── Server selection popup ───────────────────────────────────────────────────

func (app *Gui) openServerSelectPopup(g *gocui.Gui, v *gocui.View) error {
	var items []string
	title := " Select server "
	cursor := 0
	switch app.state.connCursor {
	case connRowMode:
		items = append(items, modeMenuItems...)
		title = " Select mode "
		cursor = int(app.state.browse)
	case connRowDirectory:
		for _, entry := range app.cfg.DirectoryServers {
			label := entry.Label()
			if entry.OIDCIssuer != "" && entry.ContextName == "" {
				label += " (oidc)"
			}
			items = append(items, label)
		}
	default:
		items = append(items, app.cfg.OASFServers...)
	}
	if app.state.connCursor != connRowMode {
		items = append(items, "Custom...")
	}

	app.state.serverMenuItems = items
	app.state.serverMenuCursor = cursor
	app.state.serverMenuVisible = true

	smv, err := g.View(viewServerMenu)
	if err == nil {
		smv.Title = title
		smv.Clear()
		for _, item := range items {
			fmt.Fprintln(smv, " "+item)
		}
		_ = smv.SetCursor(0, cursor)
	}
	app.showPopup(g, viewServerMenu)
	return nil
}

func (app *Gui) serverMenuUp(g *gocui.Gui, v *gocui.View) error {
	if app.state.serverMenuCursor > 0 {
		app.state.serverMenuCursor--
		_ = v.SetCursor(0, app.state.serverMenuCursor)
	}
	return nil
}

func (app *Gui) serverMenuDown(g *gocui.Gui, v *gocui.View) error {
	if app.state.serverMenuCursor < len(app.state.serverMenuItems)-1 {
		app.state.serverMenuCursor++
		_ = v.SetCursor(0, app.state.serverMenuCursor)
	}
	return nil
}

func (app *Gui) serverMenuClose(g *gocui.Gui, v *gocui.View) error {
	app.state.serverMenuVisible = false
	app.hidePopup(g, viewServerMenu)
	return nil
}

func (app *Gui) serverMenuSelect(g *gocui.Gui, v *gocui.View) error {
	idx := app.state.serverMenuCursor
	if idx < 0 || idx >= len(app.state.serverMenuItems) {
		return app.serverMenuClose(g, v)
	}

	selected := app.state.serverMenuItems[idx]

	app.state.serverMenuVisible = false
	app.hidePopup(g, viewServerMenu)

	if app.state.connCursor == connRowMode {
		if browseMode(idx) != app.state.browse {
			return app.toggleBrowseMode(g, v)
		}
		return nil
	}

	if selected == "Custom..." {
		if app.state.connCursor == 0 {
			return app.openConnectDialog(g, nil)
		}
		return app.openOASFDialog(g, nil)
	}

	if app.state.connCursor == 0 {
		if idx < len(app.cfg.DirectoryServers) {
			app.connectToDirectory(g, app.cfg.DirectoryServers[idx])
		}
	} else {
		if idx < len(app.cfg.OASFServers) {
			app.connectToOASF(g, app.cfg.OASFServers[idx])
		}
	}
	return nil
}

// ── Connection flows ─────────────────────────────────────────────────────────

func (app *Gui) connectToDirectory(g *gocui.Gui, entry config.DirectoryEntry) {
	app.state.dirGen++ // late results of record actions on the old server are dropped
	gen := app.state.dirGen
	app.dismissRecordTrust(g)
	app.stopReconnectLoop()
	// A device flow started for the old server must not stay on screen: its
	// result is dropped (see applyOIDCResult).
	app.closeAuthPopup(g)
	if app.state.cancelLoad != nil {
		app.state.cancelLoad()
		app.state.cancelLoad = nil
	}

	if app.state.publishCancel != nil {
		app.state.publishCancel()
		app.state.publishCancel = nil
	}
	app.state.publishEnriching = false
	app.state.publishOverrides = nil
	app.resetSelectionForServerSwitch()
	app.resetNetworkForServerSwitch()

	if app.state.filterValuesCancel != nil {
		app.state.filterValuesCancel()
		app.state.filterValuesCancel = nil
	}
	app.state.filterValuesLoading = false
	app.state.filterValuesLoaded = false
	app.state.filterValuesFailed = false
	app.state.filterValuesUnsupported = false

	// Cancel any in-flight sync pollers (runSync/pollSync/pollReconcile) so they
	// do not bleed into the new server, and reset the sync tracking fields. The
	// pollers' g.Update closures are ctx-guarded, so a late update after this
	// cancel becomes a no-op instead of writing stale CIDs or popping a stale
	// "Sync failed" / "Reconciliation timed out" popup on the new server.
	if app.state.syncCancelFunc != nil {
		app.state.syncCancelFunc()
	}
	app.clearSyncState()

	if app.state.client != nil {
		app.state.client.Close()
		app.state.client = nil
	}
	app.state.activeDir = entry
	app.state.serverAddr = entry.Address
	app.state.dirStatus = connTrying
	// A late start timeout must not pop up over the new server. The daemon
	// itself keeps running until quit.
	app.state.daemonStarting = false
	app.state.daemonReady = nil
	app.state.localDaemonHint = false
	app.state.daemonPopupAddr = ""
	app.state.recordCursor = 0
	app.state.page.reset()
	app.state.dirUnsupported = false
	app.state.filters = newFilterState()
	app.state.filterQuery = ""
	app.state.classEntries = nil
	app.state.classEntriesVers = nil

	app.state.syncStatus = nil
	app.state.publishedCIDs = nil
	app.state.recordDisplayRows = nil
	app.state.filterValues = newFilterValueAggregator()
	app.state.publishEnriched = false

	app.renderDirectory(g)
	app.renderRecordsView(g)
	app.renderFiltersView(g)
	app.renderStatus(g)

	if entry.OIDCIssuer != "" {
		go app.connectWithOIDC(entry, gen)
	} else {
		authMode := entry.AuthMode
		if authMode == "" {
			authMode = authModeInsecure
		}
		cfg := dirclient.Config{
			ServerAddress: entry.Address,
			AuthMode:      authMode,
			AuthToken:     entry.AuthToken,
			TLSSkipVerify: entry.TLSSkipVerify,
			TLSCAFile:     entry.TLSCAFile,
			TLSCertFile:   entry.TLSCertFile,
			TLSKeyFile:    entry.TLSKeyFile,
		}
		go app.connect(cfg, gen)
	}
}

// connectWithOIDC runs the device flow for entry and connects once it has a
// token. gen is the directory selection generation the flow started for: a
// result that lands after the user switched servers is dropped, so a failed
// flow cannot mark the new server failed or open its error popup.
func (app *Gui) connectWithOIDC(entry config.DirectoryEntry, gen uint64) {
	ctx := context.Background()

	writer := &oidcDeviceWriter{gui: app.g, app: app, gen: gen}

	token, err := dirclient.EnsureOIDCToken(ctx, entry.OIDCIssuer, entry.OIDCClientID, writer)
	if err != nil {
		app.g.Update(func(g *gocui.Gui) error {
			app.applyOIDCResult(g, gen, dirclient.Config{}, err)
			return nil
		})
		return
	}

	cfg := dirclient.Config{
		ServerAddress: entry.Address,
		AuthMode:      "oidc",
		TLSSkipVerify: app.cfg.Directory.TLSSkipVerify,
		TLSCAFile:     app.cfg.Directory.TLSCAFile,
		TLSCertFile:   app.cfg.Directory.TLSCertFile,
		TLSKeyFile:    app.cfg.Directory.TLSKeyFile,
		AuthToken:     token,
		OIDCIssuer:    entry.OIDCIssuer,
		OIDCClientID:  entry.OIDCClientID,
	}
	app.g.Update(func(g *gocui.Gui) error {
		app.applyOIDCResult(g, gen, cfg, nil)
		return nil
	})
}

// applyOIDCResult closes the auth popup and applies the outcome of a device
// flow started for selection gen: a failure marks the server failed and opens
// its popup, and a success starts connect. A result for a selection that has
// since changed is dropped. Must be called on the GUI goroutine.
func (app *Gui) applyOIDCResult(g *gocui.Gui, gen uint64, cfg dirclient.Config, err error) bool {
	if !app.dirGenCurrent(gen) {
		return false
	}
	app.closeAuthPopup(g)
	if err != nil {
		app.state.dirStatus = connFailed
		app.state.dirError = err.Error()
		app.renderDirectory(g)
		app.openInfoPopup(g, viewDirectory)
		return true
	}
	go app.connect(cfg, gen)
	return true
}

// oidcDeviceWriter intercepts device flow output, extracts the URL and code,
// copies the code to clipboard, opens the browser, and shows an auth popup.
type oidcDeviceWriter struct {
	gui  *gocui.Gui
	app  *Gui
	gen  uint64
	buf  string
	done bool
}

func (w *oidcDeviceWriter) Write(p []byte) (n int, err error) {
	w.buf += string(p)

	if w.done {
		return len(p), nil
	}

	url, code := parseDeviceFlowOutput(w.buf)
	if url == "" || code == "" {
		return len(p), nil
	}
	w.done = true

	_ = writeClipboard(code)
	openBrowser(url)

	w.gui.Update(func(g *gocui.Gui) error {
		if !w.app.dirGenCurrent(w.gen) {
			return nil // the user switched servers while the flow started
		}
		w.app.showAuthPopup(g, url, code)
		return nil
	})

	return len(p), nil
}

func parseDeviceFlowOutput(s string) (url, code string) {
	const prefix = "Enter this code at "
	idx := strings.Index(s, prefix)
	if idx < 0 {
		return "", ""
	}
	rest := s[idx+len(prefix):]

	colonNewline := strings.Index(rest, ":\n")
	if colonNewline < 0 {
		return "", ""
	}
	url = strings.TrimSpace(rest[:colonNewline])

	rest = rest[colonNewline+2:]
	waitIdx := strings.Index(rest, "Waiting for authorization")
	if waitIdx < 0 {
		return url, ""
	}
	code = strings.TrimSpace(rest[:waitIdx])
	return url, code
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

func (app *Gui) showAuthPopup(g *gocui.Gui, url, code string) {
	content := fmt.Sprintf(
		" Authenticate in your browser:\n\n   %s\n\n Code: %s  (copied to clipboard)\n\n Waiting for authorization...",
		url, code,
	)
	app.state.authPopupText = content

	v, err := g.View(viewAuthPopup)
	if err != nil {
		return
	}
	v.Clear()
	fmt.Fprint(v, content)
	app.showPopup(g, viewAuthPopup)
}

func (app *Gui) closeAuthPopup(g *gocui.Gui) {
	app.state.authPopupText = ""
	app.hidePopup(g, viewAuthPopup)
}

func (app *Gui) dismissAuthPopup(g *gocui.Gui, v *gocui.View) error {
	app.closeAuthPopup(g)
	return nil
}

func (app *Gui) connectToOASF(g *gocui.Gui, addr string) {
	app.stopOASFReconnectLoop()
	client, err := oasf.NewClient(oasf.Config{ServerAddress: addr})
	if err != nil {
		app.state.oasfStatus = connFailed
		app.state.oasfError = err.Error()
		app.state.oasfAddr = addr
		app.renderDirectory(g)
		return
	}
	app.state.oasfClient = client
	app.state.oasfAddr = addr
	app.state.oasfStatus = connTrying
	app.state.oasfError = ""
	app.state.classEntries = nil
	app.state.classEntriesVers = nil
	app.state.netVersions = nil
	app.state.netDefaultVersion = ""
	app.state.netVersionsLoading = false
	app.state.netTaxonomy = nil
	app.state.netTaxonomyVers = nil
	app.state.netTaxonomyFailed = false
	if app.state.browse == browseNetwork {
		app.startNetworkTaxonomyFetch()
		app.renderFiltersView(g)
	}
	app.renderDirectory(g)
	go app.pingOASF(client)
}

func (app *Gui) openConnectDialog(g *gocui.Gui, v *gocui.View) error {
	app.openInput("Connect to directory (enter addr)", app.state.serverAddr,
		func(addr string) {
			if addr == "" {
				return
			}
			app.connectToDirectory(g, config.DirectoryEntry{Address: addr})
		},
		nil, nil,
	)
	return nil
}

func (app *Gui) openOASFDialog(g *gocui.Gui, v *gocui.View) error {
	app.openInput("Connect to OASF server (enter URL)", app.state.oasfAddr,
		func(addr string) {
			if addr == "" {
				return
			}
			app.connectToOASF(g, addr)
		},
		nil, nil,
	)
	return nil
}
