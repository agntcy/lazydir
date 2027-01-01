// Copyright AGNTCY Contributors (https://github.com/agntcy)
// SPDX-License-Identifier: Apache-2.0

package gui

import (
	"errors"
	"strings"
	"testing"

	"github.com/agntcy/lazydir/internal/dirclient"
	"github.com/jesseduffield/gocui"
)

// oidcPopupGui returns a headless GUI with the views the auth popup and the
// directory status render into. gocui keeps one global screen, so tests using
// it run serially, one GUI each.
func oidcPopupGui(t *testing.T) (*Gui, *gocui.Gui) {
	t.Helper()
	g, err := gocui.NewGui(gocui.NewGuiOpts{OutputMode: gocui.OutputTrue, Headless: true, Width: 80, Height: 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	for _, name := range []string{viewRecords, viewFilters, viewHelp, viewDirectory, viewOptions, viewAuthPopup, viewInfoPopup} {
		if _, err := g.SetView(name, 0, 0, 79, 19, 0); err != nil && !gocui.IsUnknownView(err) {
			t.Fatal(err)
		}
	}
	app := &Gui{g: g, theme: defaultTheme}
	app.state.infoPopupPanel = viewDirectory
	return app, g
}

// TestApplyOIDCResult_DropsResultAfterServerSwitch checks a device flow that
// finishes for an old selection neither marks the new server failed nor clears
// its popup, while a current result applies.
func TestApplyOIDCResult_DropsResultAfterServerSwitch(t *testing.T) {
	const (
		flowErr  = "device flow failed"
		oldPopup = "code for the old server"
	)
	app, g := oidcPopupGui(t)
	app.state.dirGen = 2
	app.state.dirStatus = connOK
	app.state.dirError = ""
	app.state.authPopupText = oldPopup
	authPopup, _ := g.View(viewAuthPopup)
	authPopup.Visible = true

	if app.applyOIDCResult(g, 1, dirclient.Config{}, errors.New(flowErr)) {
		t.Fatal("a device flow result from before the server switch still applied")
	}
	if app.state.dirStatus != connOK || app.state.dirError != "" || app.state.authPopupText != oldPopup || !authPopup.Visible {
		t.Errorf("stale result touched the new selection: status %v error %q popup %q visible %v",
			app.state.dirStatus, app.state.dirError, app.state.authPopupText, authPopup.Visible)
	}

	// The same failure for the current selection marks the server failed,
	// closes the auth popup and opens its error popup.
	if !app.applyOIDCResult(g, 2, dirclient.Config{}, errors.New(flowErr)) {
		t.Fatal("current device flow result not applied")
	}
	if app.state.dirStatus != connFailed || app.state.dirError != flowErr {
		t.Errorf("status %v error %q, want failed with %q", app.state.dirStatus, app.state.dirError, flowErr)
	}
	if app.state.authPopupText != "" || authPopup.Visible {
		t.Error("auth popup still open after the flow ended")
	}
	infoPopup, _ := g.View(viewInfoPopup)
	if !infoPopup.Visible || !strings.Contains(infoPopup.Buffer(), flowErr) {
		t.Errorf("error popup not shown for the failed flow: %q", infoPopup.Buffer())
	}
}

// TestApplyConnectError_DropsFailureAfterServerSwitch checks connect's failure
// path ignores a failure from an old selection: it must not record the old
// config, mark the new server failed, or start its reconnect loop.
func TestApplyConnectError_DropsFailureAfterServerSwitch(t *testing.T) {
	const dialErr = "dial failed"
	app, g := oidcPopupGui(t)
	app.state.dirGen = 2
	app.state.dirStatus = connOK
	app.state.dirError = ""
	app.state.dirLastCfg = nil
	app.state.dirReconnStop = nil

	cfg := dirclient.Config{ServerAddress: "old.example:443"}
	if app.applyConnectError(g, 1, cfg, errors.New(dialErr)) {
		t.Fatal("a connect failure from before the server switch still applied")
	}
	if app.state.dirStatus != connOK || app.state.dirError != "" || app.state.dirLastCfg != nil || app.state.dirReconnStop != nil {
		t.Errorf("stale connect failure touched the new selection: status %v error %q cfg %v loop %v",
			app.state.dirStatus, app.state.dirError, app.state.dirLastCfg, app.state.dirReconnStop)
	}
	if app.state.popupPrevView != "" {
		t.Errorf("popup return target = %q, want untouched", app.state.popupPrevView)
	}

	// A failure for the current selection is recorded and starts the loop.
	if !app.applyConnectError(g, 2, cfg, errors.New(dialErr)) {
		t.Fatal("current connect failure not applied")
	}
	if app.state.dirStatus != connFailed || app.state.dirError != dialErr || app.state.dirLastCfg == nil {
		t.Errorf("status %v error %q cfg %v, want failed with %q", app.state.dirStatus, app.state.dirError, app.state.dirLastCfg, dialErr)
	}
	if app.state.dirReconnStop == nil {
		t.Error("reconnect loop not started for the current selection")
	}
	app.stopReconnectLoop()
}
