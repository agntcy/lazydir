// Copyright AGNTCY Contributors (https://github.com/agntcy)
// SPDX-License-Identifier: Apache-2.0

package gui

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"slices"
	"strings"

	"github.com/agntcy/lazydir/internal/dirclient"
	"github.com/jesseduffield/gocui"
)

// ── Popup helpers (shared open/close logic) ──────────────────────────────────

// showPopup makes a popup view visible, brings it to the top, tracks the
// previous view for restoring focus later, and sets it as the current view.
func (app *Gui) showPopup(g *gocui.Gui, name string) {
	v, err := g.View(name)
	if err != nil {
		return
	}
	if cv := g.CurrentView(); cv != nil && cv.Name() != name {
		app.state.popupPrevView = cv.Name()
	}
	v.Visible = true
	_, _ = g.SetViewOnTop(name)
	_, _ = g.SetCurrentView(name)
	app.setFocusColors(g, name)
	app.syncHighlight(g, name)
	app.renderStatus(g)
}

// setFocusColors sets the focus frame and title colors for the view that
// just took focus: the info popup's own colors, which show whether it holds
// an error, else the theme's active border color.
func (app *Gui) setFocusColors(g *gocui.Gui, target string) {
	g.SelFrameColor = app.theme.ActiveBorderColor
	g.SelFgColor = app.theme.ActiveBorderColor
	if target != viewInfoPopup {
		return
	}
	if v, err := g.View(viewInfoPopup); err == nil && v.Visible {
		g.SelFrameColor = v.FrameColor
		g.SelFgColor = v.TitleColor
	}
}

// hidePopup hides a popup view and restores focus to the previously active view.
func (app *Gui) hidePopup(g *gocui.Gui, name string) {
	v, err := g.View(name)
	if err != nil {
		return
	}
	v.Visible = false
	target := app.state.popupPrevView
	if target == "" {
		target = viewRecords
	}
	_, _ = g.SetCurrentView(target)
	app.setFocusColors(g, target)
	if target == viewInfoPopup {
		// Back on the info popup: closing it must not return focus to itself.
		app.state.popupPrevView = app.state.infoPopupPanel
	}
	app.syncHighlight(g, target)
	app.renderStatus(g)
}

// ── Generic option menu ───────────────────────────────────────────────────────

// openMenu populates the shared menu state, renders options into the named
// view, and shows it as a popup with the cursor on the first row.
func (app *Gui) openMenu(g *gocui.Gui, viewName, title string, options []menuOption) {
	v, err := g.View(viewName)
	if err != nil {
		return
	}
	app.state.menu = menuState{
		cursor:  0,
		options: options,
		view:    viewName,
	}
	v.Title = " " + title + " "
	app.renderMenu(g)
	app.showPopup(g, viewName)
}

// renderMenu redraws the option labels and positions the gocui cursor.
func (app *Gui) renderMenu(g *gocui.Gui) {
	ms := &app.state.menu
	v, err := g.View(ms.view)
	if err != nil {
		return
	}
	v.Clear()
	for _, opt := range ms.options {
		fmt.Fprintf(v, " %s\n", opt.label)
	}
	_ = v.SetCursor(0, ms.cursor)
}

func (app *Gui) menuCursorUp(g *gocui.Gui, v *gocui.View) error {
	ms := &app.state.menu
	if ms.cursor > 0 {
		ms.cursor--
		app.renderMenu(g)
	}
	return nil
}

func (app *Gui) menuCursorDown(g *gocui.Gui, v *gocui.View) error {
	ms := &app.state.menu
	if ms.cursor < len(ms.options)-1 {
		ms.cursor++
		app.renderMenu(g)
	}
	return nil
}

func (app *Gui) menuSelect(g *gocui.Gui, v *gocui.View) error {
	ms := &app.state.menu
	if ms.cursor >= len(ms.options) {
		return nil
	}
	action := ms.options[ms.cursor].action
	app.hidePopup(g, ms.view)
	app.state.menu = menuState{}
	if action != nil {
		action()
	}
	return nil
}

func (app *Gui) menuClose(g *gocui.Gui, v *gocui.View) error {
	ms := &app.state.menu
	app.hidePopup(g, ms.view)
	app.state.menu = menuState{}
	return nil
}

// ── Info popup ────────────────────────────────────────────────────────────────

func (app *Gui) infoPopupClose(g *gocui.Gui, v *gocui.View) error {
	target := app.state.popupPrevView
	if target == "" || target == viewInfoPopup {
		target = app.state.infoPopupPanel
	}
	if target == "" || target == viewInfoPopup {
		target = viewRecords
	}
	_ = app.closeInfoPopup(g, v)
	return app.focusTo(g, target)
}

func (app *Gui) hideInfoPopupIfVisible(g *gocui.Gui) {
	ipv, err := g.View(viewInfoPopup)
	if err != nil || !ipv.Visible {
		return
	}
	ipv.Visible = false
	ipv.FrameColor = gocui.ColorDefault
	ipv.TitleColor = gocui.ColorDefault
	g.SelFrameColor = app.theme.ActiveBorderColor
	g.SelFgColor = app.theme.ActiveBorderColor
	app.clearRecordInlineDesc()
	app.clearInlineDesc()
	app.state.popupPrevView = ""
	app.state.infoPopupPanel = ""
}

func (app *Gui) openInfoPopup(g *gocui.Gui, sourcePanel string) {
	ipv, err := g.View(viewInfoPopup)
	if err != nil {
		return
	}
	if cv := g.CurrentView(); cv != nil && cv.Name() != viewInfoPopup {
		app.state.popupPrevView = cv.Name()
	}
	// Another panel's popup replaces this one: drop the other panel's popup
	// state, so its i toggle does not take the new popup for its own. The
	// panel opening the popup has already filled in its own state.
	if sourcePanel != viewRecords {
		app.clearRecordInlineDesc()
	} else {
		app.state.recordTrust.stop()
		app.state.recordTrust = nil // only the record info toggle sets it
	}
	if sourcePanel != viewFilters {
		app.clearInlineDesc()
	}
	app.state.infoPopupPanel = sourcePanel
	ipv.Clear()
	_ = ipv.SetOrigin(0, 0)
	ipv.Visible = true
	_, _ = g.SetViewOnTop(viewInfoPopup)
	_, _ = g.SetCurrentView(viewInfoPopup)
	app.renderInfoPopup(g)
}

func (app *Gui) closeInfoPopup(g *gocui.Gui, v *gocui.View) error {
	ipv, err := g.View(viewInfoPopup)
	if err != nil {
		return nil
	}
	ipv.Visible = false
	ipv.FrameColor = gocui.ColorDefault
	ipv.TitleColor = gocui.ColorDefault
	g.SelFrameColor = app.theme.ActiveBorderColor
	g.SelFgColor = app.theme.ActiveBorderColor
	app.clearRecordInlineDesc()
	app.clearInlineDesc()
	app.state.popupPrevView = ""
	app.state.infoPopupPanel = ""
	app.clearFailedSyncRecords(g)
	return nil
}

// clearFailedSyncRecords drops StatusFailed entries from the sync-status overlay
// when the error popup is dismissed.
func (app *Gui) clearFailedSyncRecords(g *gocui.Gui) {
	hasFailed := false
	for _, e := range app.state.syncStatus {
		if e.status == dirclient.StatusFailed {
			hasFailed = true
			break
		}
	}
	if !hasFailed {
		return
	}
	app.removeRecordsByStatus(dirclient.StatusFailed)
	app.renderRecordsView(g)
	app.renderStatus(g)
}

func (app *Gui) renderInfoPopup(g *gocui.Gui) {
	ipv, err := g.View(viewInfoPopup)
	if err != nil || !ipv.Visible {
		return
	}
	ipv.Clear()
	_ = ipv.SetOrigin(0, 0)

	hasError := false

	switch app.state.infoPopupPanel {
	case viewDirectory:
		text, isErr := app.connInfoText()
		fmt.Fprint(ipv, text)
		hasError = isErr
	case viewFilters:
		if app.state.filters.inlineDescLoading {
			fmt.Fprintf(ipv, "%sloading…%s", app.theme.Color4, app.theme.Reset)
		} else if app.state.filters.inlineDescText != "" {
			fmt.Fprint(ipv, app.state.filters.inlineDescText)
			hasError = app.state.filters.inlineDescError
		}
	case viewRecords:
		text, isErr := app.recordInfoBody(app.theme.Color4 + "loading…" + app.theme.Reset)
		fmt.Fprint(ipv, text)
		app.state.infoPopupWrapW = app.infoPopupMaxWidth()
		hasError = isErr
	}

	if hasError {
		fmt.Fprintf(ipv, "\n\n  %sy%s  copy error   %si / esc%s  close",
			app.theme.Color2, app.theme.Reset,
			app.theme.Color2, app.theme.Reset)
		ipv.FrameColor = gocui.ColorRed
		ipv.TitleColor = gocui.ColorRed
	} else {
		ipv.FrameColor = gocui.ColorGreen
		ipv.TitleColor = gocui.ColorGreen
	}
	// The focus colors belong to the focused view: a section landing while
	// another view has focus must not recolor it.
	if cv := g.CurrentView(); cv != nil && cv.Name() == viewInfoPopup {
		g.SelFrameColor = ipv.FrameColor
		g.SelFgColor = ipv.TitleColor
	}
}

// recordInfoBody is the Records info popup's text: the open record's trust
// details, else loading (while a fetch runs) or recordInfoText. It reports
// whether the text holds an error.
func (app *Gui) recordInfoBody(loading string) (string, bool) {
	if rt := app.state.recordTrust; rt != nil && rt.cid == app.state.recordInfoCID {
		return hangWrap(rt.rendered(app.theme), app.infoPopupMaxWidth()), rt.errorText() != ""
	}
	if app.state.recordInfoLoading {
		return loading, false
	}
	return app.state.recordInfoText, app.state.recordInfoError
}

// rewrapInfoPopup writes the Records info popup again, keeping its scroll
// position, when its text was wrapped for another width than maxW: after a
// resize the old line breaks would no longer match the popup's size.
func (app *Gui) rewrapInfoPopup(g *gocui.Gui, maxW int) {
	if app.state.infoPopupPanel == viewRecords && app.state.infoPopupWrapW != maxW {
		app.refreshTrustPopup(g)
	}
}

// infoPopupMaxWidth is the widest the info popup's text can be, the same
// bound layout sizes the popup with; 0 before the GUI exists.
func (app *Gui) infoPopupMaxWidth() int {
	if app.g == nil {
		return 0
	}
	maxX, _ := app.g.Size()
	return infoPopupMaxWidth(maxX, app.leftColumnWidth(maxX))
}

// infoPopupMaxWidth is the info popup's widest text: the right column,
// less the popup's frame.
func infoPopupMaxWidth(maxX, rightX0 int) int {
	return maxX - 1 - rightX0 - 2
}

// infoPopupCopyError copies the current error message to the system clipboard.
func (app *Gui) infoPopupCopyError(g *gocui.Gui, v *gocui.View) error {
	ipv, _ := g.View(viewInfoPopup)
	if ipv == nil || !ipv.Visible {
		return nil
	}
	var errText string
	switch app.state.infoPopupPanel {
	case viewDirectory:
		switch app.state.connCursor {
		case connRowDirectory:
			errText = app.state.dirError
		case connRowOASF:
			errText = app.state.oasfError
		}
	case viewFilters:
		if app.state.filters.inlineDescError {
			errText = app.state.filters.inlineDescText
		}
	case viewRecords:
		if rt := app.state.recordTrust; rt != nil && rt.cid == app.state.recordInfoCID {
			errText = rt.errorText()
		} else if app.state.recordInfoError {
			errText = app.state.recordInfoText
		}
	}
	if errText == "" {
		return nil
	}
	if err := writeClipboard(stripANSI(errText)); err != nil {
		ipv.Clear()
		fmt.Fprintf(ipv, "%sFailed to copy:%s %v", app.theme.Color6, app.theme.Reset, err)
		return nil
	}
	return app.infoPopupClose(g, v)
}

// ── Help popup ────────────────────────────────────────────────────────────────

func (app *Gui) openHelp(g *gocui.Gui, v *gocui.View) error {
	hv, err := g.View(viewHelp)
	if err != nil {
		return nil
	}
	if cv := g.CurrentView(); cv != nil && cv.Name() != viewHelp {
		app.state.popupPrevView = cv.Name()
	}
	hv.Clear()
	_ = hv.SetOrigin(0, 0)
	for _, line := range helpPopupLines(app.state.popupPrevView, app.state.browse == browseNetwork) {
		fmt.Fprintln(hv, line)
	}
	hv.Visible = true
	_, _ = g.SetCurrentView(viewHelp)
	app.setFocusColors(g, viewHelp)
	_, _ = g.SetViewOnTop(viewHelp)
	return nil
}

func (app *Gui) closeHelp(g *gocui.Gui, v *gocui.View) error {
	app.hidePopup(g, viewHelp)
	return nil
}

// ── Copy menu popup ───────────────────────────────────────────────────────────

func (app *Gui) openCopyMenu(g *gocui.Gui, v *gocui.View) error {
	if app.cursorRecord() == nil {
		return nil
	}
	app.openMenu(g, viewCopyMenu, "Copy options", []menuOption{
		{label: "copy CID", action: app.doCopyCID},
		{label: "copy record JSON", action: app.doCopyRecordJSON},
	})
	return nil
}

func (app *Gui) doCopyCID() {
	r := app.cursorRecord()
	if r == nil || r.CID == "" {
		return
	}
	if err := writeClipboard(r.CID); err != nil {
		app.state.recordInfoCID = r.CID
		app.state.recordInfoText = "Failed to copy: " + err.Error()
		app.state.recordInfoError = true
		app.state.recordInfoLoading = false
		app.openInfoPopup(app.g, viewRecords)
	}
}

func (app *Gui) doCopyRecordJSON() {
	r := app.cursorRecord()
	if r == nil || r.CID == "" {
		return
	}
	if call, ok := app.newDirCall(); ok {
		go app.fetchAndCopyJSON(call, r.CID)
	}
}

// fetchAndCopyJSON pulls cid's JSON from the server selected when y was
// pressed and copies it. A failure that lands after a server switch is
// dropped.
func (app *Gui) fetchAndCopyJSON(dc dirCall, cid string) {
	ctx := context.Background()
	jsonStr, err := dc.client.PullJSON(ctx, cid)
	if err != nil {
		app.g.Update(func(g *gocui.Gui) error {
			if !app.dirCallCurrent(dc) {
				return nil
			}
			app.state.recordInfoCID = cid
			app.state.recordInfoText = "Failed to fetch record: " + err.Error()
			app.state.recordInfoError = true
			app.state.recordInfoLoading = false
			app.openInfoPopup(g, viewRecords)
			return nil
		})
		return
	}
	if err := writeClipboard(jsonStr); err != nil {
		app.g.Update(func(g *gocui.Gui) error {
			if !app.dirCallCurrent(dc) {
				return nil
			}
			app.state.recordInfoCID = cid
			app.state.recordInfoText = "Failed to copy: " + err.Error()
			app.state.recordInfoError = true
			app.state.recordInfoLoading = false
			app.openInfoPopup(g, viewRecords)
			return nil
		})
	}
}

// ── Confirmation popup ────────────────────────────────────────────────────────

// openConfirmPopup shows a confirmation dialog with body text and navigable
// "confirm" / "cancel" option rows (or just "dismiss" when onConfirm is nil).
func (app *Gui) openConfirmPopup(g *gocui.Gui, title, body string, onConfirm func()) {
	app.state.confirmPopupText = body
	app.state.daemonPopupAddr = "" // any new confirm popup replaces the offer

	var options []menuOption
	if onConfirm != nil {
		options = []menuOption{
			{label: "confirm", action: onConfirm},
			{label: "cancel", action: nil},
		}
	} else {
		options = []menuOption{
			{label: "dismiss", action: nil},
		}
	}

	app.state.menu = menuState{
		cursor:  0,
		options: options,
		view:    viewConfirmPopup,
	}

	cv, err := g.View(viewConfirmPopup)
	if err != nil {
		return
	}
	cv.Title = " " + title + " "
	app.renderConfirmPopup(g)
	app.showPopup(g, viewConfirmPopup)
}

// renderConfirmPopup redraws the confirm popup body text and appended menu
// options, highlighting the selected option with the shared selected-row
// background. The highlight is applied with SetHighlight on the option's buffer
// line (index = bodyLines + cursor), which is independent of how the body wraps
// or when the view is sized — unlike a cursor offset over the wrapped body.
func (app *Gui) renderConfirmPopup(g *gocui.Gui) {
	ms := &app.state.menu
	cv, err := g.View(ms.view)
	if err != nil {
		return
	}
	cv.Clear()
	body := strings.TrimRight(app.state.confirmPopupText, "\n")

	if body != "" {
		fmt.Fprint(cv, body)
		fmt.Fprint(cv, "\n")
	}

	// Pad every option row to a common width so the highlighted row reads as a
	// full selection bar, like the list panels. Cap at the view width so a very
	// long body can't push a padded option past the edge and wrap (which would
	// only skew the bar's width — the highlighted line index is buffer-based and
	// always correct).
	width := confirmContentWidth(body, ms.options)
	if vw, _ := cv.Size(); vw > 0 && width > vw {
		width = vw
	}
	for _, opt := range ms.options {
		fmt.Fprintf(cv, " %-*s\n", width-1, opt.label)
	}

	_ = cv.SetHighlight(confirmSelectedLine(body, ms.cursor), true)
}

// confirmSelectedLine returns the buffer-line index of the option at cursor.
// Options are written immediately after the body's buffer lines, one per line,
// so the selected option is at bodyLines + cursor. Empty body contributes zero
// lines.
func confirmSelectedLine(body string, cursor int) int {
	bodyLines := 0
	if body != "" {
		bodyLines = strings.Count(body, "\n") + 1
	}
	return bodyLines + cursor
}

// confirmContentWidth returns the width the option rows are padded to: the
// widest of the body lines and the option labels (each option label carries a
// one-space indent). This keeps the highlighted row spanning the popup.
func confirmContentWidth(body string, options []menuOption) int {
	w := 0
	for _, line := range strings.Split(body, "\n") {
		if l := len([]rune(line)); l > w {
			w = l
		}
	}
	for _, opt := range options {
		if l := len([]rune(opt.label)) + 1; l > w {
			w = l
		}
	}
	return w
}

func (app *Gui) confirmMenuUp(g *gocui.Gui, v *gocui.View) error {
	ms := &app.state.menu
	if ms.cursor > 0 {
		ms.cursor--
		app.renderConfirmPopup(g)
	}
	return nil
}

func (app *Gui) confirmMenuDown(g *gocui.Gui, v *gocui.View) error {
	ms := &app.state.menu
	if ms.cursor < len(ms.options)-1 {
		ms.cursor++
		app.renderConfirmPopup(g)
	}
	return nil
}

func (app *Gui) confirmMenuSelect(g *gocui.Gui, v *gocui.View) error {
	ms := &app.state.menu
	if ms.cursor >= len(ms.options) {
		return nil
	}
	action := ms.options[ms.cursor].action
	app.state.confirmPopupText = ""
	app.state.daemonPopupAddr = ""
	app.hidePopup(g, viewConfirmPopup)
	app.state.menu = menuState{}
	if action != nil {
		action()
	}
	return nil
}

func (app *Gui) confirmMenuClose(g *gocui.Gui, v *gocui.View) error {
	onClose := app.state.menu.onClose
	app.state.confirmPopupText = ""
	app.state.daemonPopupAddr = ""
	app.hidePopup(g, viewConfirmPopup)
	app.state.menu = menuState{}
	if onClose != nil {
		onClose()
	}
	return nil
}

func writeClipboard(text string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("pbcopy")
	case "windows":
		cmd = exec.Command("clip")
	default:
		cmd = exec.Command("xclip", "-selection", "clipboard")
	}
	cmd.Stdin = strings.NewReader(text)
	return cmd.Run()
}

// cursorRecordCID is the CID of the highlighted Records row, "" when none.
func (app *Gui) cursorRecordCID() string {
	if app.state.browse == browseNetwork {
		r, _ := app.netCursorRow()
		return r.CID
	}
	rows := app.state.recordDisplayRows
	if c := app.state.recordCursor; c >= 0 && c < len(rows) && rows[c].record != nil {
		return rows[c].record.CID
	}
	return ""
}

// dismissStaleRecordTrust closes the trust popup when the highlighted row is
// no longer its record: the cursor moved, or the row went away.
func (app *Gui) dismissStaleRecordTrust(g *gocui.Gui) {
	rt := app.state.recordTrust
	if rt == nil {
		return
	}
	if app.cursorRecordCID() != rt.cid {
		// A reload may not have brought the record back yet: wait for it. A
		// row still on screen refreshes below even while a reload runs.
		if rt.netKey != nil && app.state.net.loading {
			return // the search reloads: judge the row once its results land
		}
		if rt.netKey == nil && app.state.page.loading && len(app.state.recordDisplayRows) == 0 {
			return // the list reloads: rebuildRecordRows finds the record when the page lands
		}
		app.dismissRecordTrust(g)
		return
	}
	// The record is still listed: refresh only the listing's marks, in memory.
	// The sections stay as fetched when i was pressed (D39, D53).
	switch {
	case rt.netKey != nil:
		r, _ := app.netCursorRow()
		if rt.peer != "" && (r.PeerID != rt.netKey.peer || r.DirAddr != rt.netKey.addr) {
			// The search now lists this CID from another peer: the sections
			// describe the first peer's copy, so they no longer belong to
			// this row. Refreshing only the header would mix the two.
			app.dismissRecordTrust(g)
			return
		}
		st := app.state.net.status[r.CID]
		if netTrustKeyOf(r, st) != *rt.netKey || !slices.Equal(rt.matched, r.Matched) {
			// A sync finished or failed, or the search matched otherwise:
			// update the header; the sections and the peer label stay as
			// fetched. The state line describes what the popup holds: a
			// popup that fetched nothing says why, and one that fetched
			// never claims the row has no address to fetch from.
			state := ""
			key := netTrustKeyOf(r, st)
			switch {
			case rt.noFetch:
				state = netStateNotFetched
				if key.origin == originNoAddr {
					state = netStateNoAddress
				}
			case rt.peer == "" && key.origin != originNode:
				// The details came from this node's copy, which is gone.
				state = netStateNodeCopyGone
				if key.origin == originPeer {
					state += " " + netStateAskPeer
				}
			}
			rt.header, rt.syncErr = netTrustHeader(r, st, app.theme, state, rt.peer != "")
			rt.netKey, rt.matched = &key, r.Matched
			rt.body = ""
			app.refreshTrustPopup(g)
		}
	case rt.summary != nil && app.state.browse == browseLocal:
		// A refreshed listing can change the marks of the same record.
		if cur := app.cursorRecord(); cur != nil && summaryFromRecord(cur) != summaryFromRecord(rt.summary) {
			rt.summary = cur
			rt.body = ""
			app.refreshTrustPopup(g)
		}
	}
}

// trustPopupFollowsLocalRecord reports whether a local record's trust popup
// is open, so a reload of the list keeps the cursor on that record.
func (app *Gui) trustPopupFollowsLocalRecord() bool {
	rt := app.state.recordTrust
	return rt != nil && rt.netKey == nil && app.state.browse == browseLocal
}

// dismissRecordTrust drops the open Records trust popup, so a server switch,
// token refresh, reconnect or browse-mode switch cannot keep the previous
// source's verdicts up or let in-flight fetches land: a nil recordTrust makes
// applySection drop them. Focus returns without focusTo, which would start a
// preview against the client about to close. Must run on the GUI goroutine.
func (app *Gui) dismissRecordTrust(g *gocui.Gui) {
	if app.state.recordTrust == nil {
		return
	}
	var ipv *gocui.View
	if g != nil {
		ipv, _ = g.View(viewInfoPopup)
	}
	if ipv == nil || !ipv.Visible || app.state.infoPopupPanel != viewRecords {
		app.clearRecordInlineDesc()
		return
	}
	focused := false
	if cv := g.CurrentView(); cv != nil && cv.Name() == viewInfoPopup {
		focused = true
	}
	target := app.state.popupPrevView
	if target == "" || target == viewInfoPopup {
		target = viewRecords
	}
	ipv.Visible = false
	ipv.FrameColor = gocui.ColorDefault
	ipv.TitleColor = gocui.ColorDefault
	g.SelFrameColor = app.theme.ActiveBorderColor
	g.SelFgColor = app.theme.ActiveBorderColor
	app.clearRecordInlineDesc()
	app.clearInlineDesc()
	app.state.infoPopupPanel = ""
	if !focused {
		// Do not leave another popup restoring focus to the view just hidden.
		if app.state.popupPrevView == viewInfoPopup {
			app.state.popupPrevView = target
		}
		return
	}
	app.state.popupPrevView = ""
	_, _ = g.SetCurrentView(target)
	app.syncHighlight(g, target)
	app.renderStatus(g)
}
