// Copyright AGNTCY Contributors (https://github.com/agntcy)
// SPDX-License-Identifier: Apache-2.0

package gui

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/agntcy/lazydir/internal/dirclient"
	"github.com/jesseduffield/gocui"
)

// networkSearchLimit caps a routing search; a full page means the list may be
// truncated.
const networkSearchLimit = 100

// Network-mode empty-state notices.
const (
	noticePickFilter       = "Pick a skill, domain or module to search the network"
	noticeNoPeers          = "No peers announced matching records"
	noticeSearchNotAllowed = "Network search not allowed on this server"
	noticePeerUnreachable  = "Couldn't reach the peer"
	noticeNoDirAddr        = "Peer published no directory address; can't preview or sync"
)

// peerPreviewTimeout bounds fetching a network record from its peer.
const peerPreviewTimeout = 4 * time.Second

// States shown at the bottom of a network row's info preview.
const (
	netStateFetching    = "Fetching from peer…"
	netStateUnreachable = noticePeerUnreachable + "\nS sync it into this node"
	netStateNoAddress   = noticeNoDirAddr
	netStateNotFetched  = "Trust details were not available when record info opened. Close and reopen it (i) to fetch them."
	// netStateNodeCopyGone and netStateAskPeer: a popup that fetched from this
	// node, whose copy is no longer marked synced.
	netStateNodeCopyGone = "These details came from this node when record info opened. The record is no longer marked synced."
	netStateAskPeer      = "Close and reopen it (i) to ask the announcing peer."
	// netStateReportedByPeer labels trust details fetched from the announcing
	// peer, formatted with its peer ID.
	netStateReportedByPeer = "(reported by peer %s, not verified here)"
)

// The sync status line at the top of a network trust popup. The details stay
// as fetched when the popup opened (D53), so peer details on a synced row say
// how to see this node's.
const (
	netStatusSyncing = "Syncing into this node…"
	netStatusSynced  = "Synced into this node."
	netStatusReopen  = "Close and reopen it (i) to see this node's details."
)

// browseMode selects which records the Filters, Records and Preview panels
// show: this node's directory or the network via routing search.
type browseMode int

const (
	browseLocal browseMode = iota
	browseNetwork
)

// netState is the network-mode state, kept separate from the This-node state
// so neither mode's code path writes the other's fields.
type netState struct {
	filters   netFilterState
	selection map[string]dirclient.NetworkResult // CID → result, multi-select

	// results of the last routing search, sorted by score. gen identifies the
	// current search; cancel stops it when a newer one supersedes it.
	results []dirclient.NetworkResult
	gen     uint64
	loading bool
	cancel  context.CancelFunc
	// notice replaces the rows when there is nothing to list.
	notice string
	cursor int
	// kept are synced rows that stay listed after they drop out of results.
	kept   map[string]dirclient.NetworkResult
	status map[string]netSyncEntry
	// syncCancel stops every running batch sync on a server switch.
	// Independent of the search cancel.
	syncCancel context.CancelFunc
	// localStale is set when synced records may be missing from This node's
	// list, so it reloads on return. Cleared by a reload that ran after they
	// were indexed.
	localStale bool

	// previewGen identifies the current peer preview; peers caches peer
	// connections by directory address.
	previewGen uint64
	peers      map[string]*dirclient.PeerClient
}

// netSyncStatus is the sync state of a network row.
type netSyncStatus int

const (
	netSyncing netSyncStatus = iota + 1
	netSynced
	netFailed
)

type netSyncEntry struct {
	status netSyncStatus
	err    string // why a failed sync failed
	// gen is the search generation at which a row became synced. A presence
	// check taken by an older search than gen can't clear the marker.
	gen uint64
}

// modeName is the display name of a browse mode.
func modeName(m browseMode) string {
	if m == browseNetwork {
		return modeMenuItems[browseNetwork]
	}
	return modeMenuItems[browseLocal]
}

// modeLine is the third line of the Connections panel: a green dot for this
// node, a yellow one for the network, then the mode name.
func (app *Gui) modeLine() string {
	color := app.theme.Color4
	if app.state.browse == browseNetwork {
		color = app.theme.Color1
	}
	return color + "●" + app.theme.Reset + " Mode:      " + modeName(app.state.browse)
}

// switchBrowseMode flips the browse mode and clears both multi-selects, since a
// selection made in one mode is meaningless in the other. Leaving network mode
// stops its search; running syncs carry on. State only; no rendering.
func (app *Gui) switchBrowseMode() {
	if app.state.browse == browseLocal {
		app.state.browse = browseNetwork
	} else {
		app.state.browse = browseLocal
		ns := &app.state.net
		ns.gen++
		if ns.cancel != nil {
			ns.cancel()
			ns.cancel = nil
		}
		ns.loading = false
	}
	app.state.selection = nil
	app.state.net.selection = nil
}

// toggleBrowseMode switches the browse mode; the Connections mode popup calls it.
func (app *Gui) toggleBrowseMode(g *gocui.Gui, v *gocui.View) error {
	app.dismissRecordTrust(g)
	app.switchBrowseMode()
	if app.state.browse == browseNetwork {
		app.startNetworkTaxonomyFetch()
		app.startNetworkSearch()
	} else if app.state.net.localStale && app.reloadLocalRecords(true) {
		app.state.net.localStale = false
	}
	app.renderFiltersView(g)
	app.renderRecordsView(g)
	app.previewForModeSwitch(g)
	app.renderDirectory(g)
	app.renderStatus(g)
	return nil
}

// reloadLocalRecords refetches This node's records and filter values, so
// records synced from the network show up, and reports whether it ran. Must be
// called on the GUI goroutine.
func (app *Gui) reloadLocalRecords(resetCursor bool) bool {
	if app.state.client == nil {
		return false
	}
	app.invalidatePublishEnrichment()
	app.startQuery(resetCursor)
	app.startFilterValuesFetch(true)
	return true
}

// clampMinScore clamps a minimum match score to 1..max(n,1), n being the
// number of queries.
func clampMinScore(s uint32, n int) uint32 {
	hi := uint32(max(n, 1))
	return min(max(s, 1), hi)
}

// startNetworkSearch runs the routing search for the network filters,
// superseding any search in flight, then checks which results this node holds.
// With no filters it clears the results and shows a hint instead. Must be
// called on the GUI goroutine.
func (app *Gui) startNetworkSearch() {
	ns := &app.state.net
	ns.gen++
	if ns.cancel != nil {
		ns.cancel()
		ns.cancel = nil
	}
	ns.results = nil
	ns.loading = false
	ns.notice = ""
	app.clearNetPreview()
	qs := app.networkQueries()
	client := app.state.client
	if len(qs) == 0 || client == nil {
		if len(qs) == 0 {
			ns.cursor = 0
			ns.notice = noticePickFilter
		}
		app.pruneNetSelection()
		app.renderNetRecords()
		return
	}
	gen := ns.gen
	minScore := clampMinScore(ns.filters.minScore, len(qs))
	ctx, cancel := context.WithCancel(context.Background())
	ns.cancel = cancel
	ns.loading = true
	app.renderNetRecords()

	go func() {
		res, err := client.SearchNetwork(ctx, qs, minScore, networkSearchLimit)
		var local map[string]bool
		if err == nil && len(res) > 0 {
			// Presence is best effort: without it rows just lack the marker.
			local, _ = client.LocalCIDs(ctx, qs)
		}
		app.g.Update(func(*gocui.Gui) error {
			app.applyNetworkResults(gen, qs, res, local, err)
			return nil
		})
	}()
}

// applyNetworkResults lands a routing search answering qs. Results of a
// superseded search are dropped. Must be called on the GUI goroutine.
func (app *Gui) applyNetworkResults(gen uint64, qs []dirclient.NetworkQuery, res []dirclient.NetworkResult, local map[string]bool, err error) {
	ns := &app.state.net
	if gen != ns.gen {
		return
	}
	ns.loading = false
	ns.cancel = nil
	ns.notice = ""
	ns.results = nil
	switch {
	case dirclient.IsPermissionDenied(err):
		ns.notice = noticeSearchNotAllowed
	case err != nil:
		if app.g != nil && app.state.browse == browseNetwork {
			app.showRecordsError(app.g, queryErrorText(err))
		}
	default:
		ns.results = res
		app.applyLocalPresence(gen, res, local)
		minScore := clampMinScore(ns.filters.minScore, len(qs))
		if len(networkRows(res, ns.kept, qs, minScore)) == 0 {
			ns.notice = noticeNoPeers
		}
	}
	app.pruneNetSelection()
	app.renderNetRecords()
	if app.g != nil && app.state.browse == browseNetwork {
		if _, ok := app.netCursorRow(); ok {
			app.autoPreviewRecord(app.g)
		}
	}
}

// applyLocalPresence marks the results this node holds as synced and, when
// the presence check of search gen succeeded (local is non-nil), clears the
// marker of results it no longer holds, as after a delete on This node. Rows
// still syncing, and rows synced while search gen ran, keep their state. Must
// be called on the GUI goroutine.
func (app *Gui) applyLocalPresence(gen uint64, res []dirclient.NetworkResult, local map[string]bool) {
	if local == nil {
		return
	}
	ns := &app.state.net
	if ns.status == nil {
		ns.status = map[string]netSyncEntry{}
	}
	for _, r := range res {
		st := ns.status[r.CID]
		if st.status == netSyncing {
			continue
		}
		if local[r.CID] {
			// A row on this node is synced, even if an earlier sync of it
			// failed.
			if st.status != netSynced {
				ns.status[r.CID] = netSyncEntry{status: netSynced, gen: gen}
			}
			continue
		}
		if st.status == netSynced && st.gen < gen {
			app.forgetNetSynced(r.CID)
		}
	}
}

// forgetNetSynced drops the synced marker and the kept row of cids, after
// they were deleted from this node. Must be called on the GUI goroutine.
func (app *Gui) forgetNetSynced(cids ...string) {
	ns := &app.state.net
	for _, cid := range cids {
		if ns.status[cid].status == netSynced {
			delete(ns.status, cid)
		}
		delete(ns.kept, cid)
	}
}

// clearNetPreview drops a network preview in flight and blanks the Preview,
// so a superseded search's record doesn't linger. Network mode only. Must be
// called on the GUI goroutine.
func (app *Gui) clearNetPreview() {
	if app.state.browse != browseNetwork {
		return
	}
	app.state.net.previewGen++
	app.renderPreviewText(app.g, "", "")
}

// pruneNetSelection drops selected rows that are no longer listed, so a sync
// never acts on rows the user can't see. Must be called on the GUI goroutine.
func (app *Gui) pruneNetSelection() {
	ns := &app.state.net
	if len(ns.selection) == 0 {
		return
	}
	listed := map[string]bool{}
	for _, r := range app.netRecordRows() {
		listed[r.CID] = true
	}
	for cid := range ns.selection {
		if !listed[cid] {
			delete(ns.selection, cid)
		}
	}
}

// networkRows lists results (already sorted by score), then the kept rows
// missing from them whose matched queries overlap qs at least minScore times,
// scored by that overlap and showing only those matches. Rows are
// deduplicated by CID.
func networkRows(results []dirclient.NetworkResult, kept map[string]dirclient.NetworkResult, qs []dirclient.NetworkQuery, minScore uint32) []dirclient.NetworkResult {
	seen := map[string]bool{}
	var rows []dirclient.NetworkResult
	for _, r := range results {
		if seen[r.CID] {
			continue
		}
		seen[r.CID] = true
		rows = append(rows, r)
	}
	want := map[dirclient.NetworkQuery]bool{}
	for _, q := range qs {
		want[q] = true
	}
	cids := make([]string, 0, len(kept))
	for cid := range kept {
		cids = append(cids, cid)
	}
	sort.Strings(cids)
	for _, cid := range cids {
		if seen[cid] {
			continue
		}
		r := kept[cid]
		// Show only the matches of the current search; kept keeps them all
		// for later searches.
		var matched []dirclient.NetworkQuery
		for _, m := range r.Matched {
			if want[m] {
				matched = append(matched, m)
			}
		}
		if score := uint32(len(matched)); score >= minScore {
			seen[cid] = true
			r.Score = score
			r.Matched = matched
			rows = append(rows, r)
		}
	}
	return rows
}

// netRecordRows returns the rows of the network Records panel for the current
// filters.
func (app *Gui) netRecordRows() []dirclient.NetworkResult {
	ns := &app.state.net
	qs := app.networkQueries()
	return networkRows(ns.results, ns.kept, qs, clampMinScore(ns.filters.minScore, len(qs)))
}

// shortID abbreviates a CID or peer ID to its first 8 and last 4 characters.
func shortID(s string) string {
	if len(s) <= 13 {
		return s
	}
	return s[:8] + "…" + s[len(s)-4:]
}

// networkRowLine formats one network Records row: short CID, short peer ID,
// match score out of total queries, and a sync or address marker.
func networkRowLine(r dirclient.NetworkResult, total int, st netSyncEntry, selected bool, viewW int) string {
	marker, color := "", ""
	switch {
	case st.status == netSynced:
		marker = "✓ synced"
	case st.status == netSyncing:
		marker, color = "⟳ syncing", ansiYellow
	case st.status == netFailed:
		marker, color = "✗ sync failed", ansiRed
	case r.DirAddr == "":
		marker = "no address"
	}
	return styledRow(color, selected, viewW, fitNetworkRow(shortID(r.CID), shortID(r.PeerID), fmt.Sprintf("%d/%d", r.Score, total), marker, viewW-rowGutterWidth))
}

// fitNetworkRow joins a network row's fields to fit width columns. The CID,
// score and marker always stay; the peer field shortens to the bare ID, then
// drops, when the row is too wide.
func fitNetworkRow(cid, peer, score, marker string, width int) string {
	join := func(parts ...string) string {
		var kept []string
		for _, p := range parts {
			if p != "" {
				kept = append(kept, p)
			}
		}
		return strings.Join(kept, "  ")
	}
	for _, p := range []string{"peer " + peer, peer} {
		if text := join(cid, p, score, marker); utf8.RuneCountInString(text) <= width {
			return text
		}
	}
	return join(cid, score, marker)
}

// networkTitle builds the network-mode Records panel title.
func (app *Gui) networkTitle() string {
	ns := &app.state.net
	title := fmt.Sprintf("%s · network (%d)", titleRecords, len(app.netRecordRows()))
	if n := len(app.networkQueries()); n > 0 {
		title += fmt.Sprintf(" min %d/%d", clampMinScore(ns.filters.minScore, n), n)
	}
	if n := len(ns.selection); n > 0 {
		title += fmt.Sprintf(" [%d selected]", n)
	}
	if len(ns.results) == networkSearchLimit {
		title += "  may be truncated"
	}
	if ns.loading {
		title += "  searching…"
	}
	return title
}

// renderNetRecords redraws the Records panel and the options bar, whose
// selected count follows the network selection, when the GUI is running.
// renderRecordsView finds an open trust popup's row again on every redraw
// (D53); without a GUI (unit tests) followNetTrustRow runs here instead.
func (app *Gui) renderNetRecords() {
	if app.g == nil {
		app.followNetTrustRow()
		return
	}
	app.renderRecordsView(app.g)
	app.renderStatus(app.g)
}

// writeNetRecords writes the network Records rows, or the notice dimmed as the
// only line when there are none, and returns the number of rows. The cursor is
// clamped to the rows.
func (app *Gui) writeNetRecords(w io.Writer, viewW int) int {
	ns := &app.state.net
	rows := app.netRecordRows()
	if len(rows) == 0 {
		ns.cursor = 0
		if ns.notice != "" {
			fmt.Fprintf(w, "%s%s%s%s\n", strings.Repeat(" ", rowGutterWidth), app.theme.Color10, ns.notice, app.theme.Reset)
		}
		return 0
	}
	ns.cursor = min(max(ns.cursor, 0), len(rows)-1)
	total := len(app.networkQueries())
	for _, r := range rows {
		_, selected := ns.selection[r.CID]
		fmt.Fprintln(w, networkRowLine(r, total, ns.status[r.CID], selected, viewW))
	}
	return len(rows)
}

// renderNetRecordsView draws the network-mode Records panel into v.
func (app *Gui) renderNetRecordsView(v *gocui.View) {
	v.Title = app.networkTitle()
	viewW, viewH := v.Size()
	app.writeNetRecords(v, viewW)
	cursor := app.state.net.cursor
	if cursor >= viewH {
		_ = v.SetOrigin(0, cursor-viewH+1)
		_ = v.SetCursor(0, viewH-1)
	} else {
		_ = v.SetOrigin(0, 0)
		_ = v.SetCursor(0, cursor)
	}
}

// followNetTrustRow puts the cursor back on an open trust popup's row after
// the network rows changed. renderRecordsView runs it on every redraw; a hand
// move closes the popup before it redraws, so the cursor stays where it went. A row missing for now (a search still loading)
// leaves the cursor where it is; dismissStaleRecordTrust judges it once the
// results land.
func (app *Gui) followNetTrustRow() {
	rt := app.state.recordTrust
	if rt == nil || rt.netKey == nil {
		return
	}
	for i, r := range app.netRecordRows() {
		if r.CID == rt.cid {
			app.state.net.cursor = i
			return
		}
	}
}

func (app *Gui) netRecordCursorUp(g *gocui.Gui) { app.moveNetRecordCursor(g, app.state.net.cursor-1) }

func (app *Gui) netRecordCursorDown(g *gocui.Gui) { app.moveNetRecordCursor(g, app.state.net.cursor+1) }

// moveNetRecordCursor moves the network cursor by hand. Moving off an open
// trust popup's row closes the popup (D53), also while a search reloads, when
// dismissStaleRecordTrust waits for the results.
func (app *Gui) moveNetRecordCursor(g *gocui.Gui, next int) {
	rows := app.netRecordRows()
	if next < 0 || next >= len(rows) || next == app.state.net.cursor {
		return
	}
	if rt := app.state.recordTrust; rt != nil && rt.netKey != nil && rows[next].CID != rt.cid {
		app.dismissRecordTrust(g)
	}
	app.state.net.cursor = next
	app.renderRecordsView(g)
	app.autoPreviewRecord(g)
}

// netCursorRow returns the network row under the cursor.
func (app *Gui) netCursorRow() (dirclient.NetworkResult, bool) {
	rows := app.netRecordRows()
	c := app.state.net.cursor
	if c < 0 || c >= len(rows) {
		return dirclient.NetworkResult{}, false
	}
	return rows[c], true
}

// networkInfoText describes a network row from its search result alone,
// ending with state: whether the record is being fetched, or why it can't be.
func networkInfoText(r dirclient.NetworkResult, t Theme, state string) string {
	var sb strings.Builder
	// Every value comes from the routing search, so from peers: plainText keeps
	// it from adding colors, escape sequences or rows to the view.
	field := func(label, value string) {
		fmt.Fprintf(&sb, "%s%-7s%s  %s\n", t.Color10, label, t.Reset, plainText(value))
	}
	field("CID", r.CID)
	field("Peer", r.PeerID)
	if r.DirAddr != "" {
		field("Address", r.DirAddr)
	}
	sb.WriteString("\nMatched\n")
	for _, m := range r.Matched {
		label, color := "skill", t.Color1
		switch m.Category {
		case dirclient.FilterDomain:
			label, color = "domain", t.Color2
		case dirclient.FilterModule:
			label, color = "module", t.Color3
		}
		fmt.Fprintf(&sb, "  %s%s%s  %s\n", color, label, t.Reset, plainText(m.Value))
	}
	sb.WriteString("\n" + state)
	return sb.String()
}

// previewNetworkResult previews a network row. A row synced into this node is
// pulled from it like a local row; otherwise the search info shows at once and
// the full record is fetched from the announcing peer in the background.
func (app *Gui) previewNetworkResult(g *gocui.Gui, r dirclient.NetworkResult) {
	ns := &app.state.net
	// Bumped for synced rows too, so a peer fetch still in flight can't
	// overwrite them.
	ns.previewGen++
	gen := ns.previewGen
	if ns.status[r.CID].status == netSynced {
		client := app.state.client
		if client == nil {
			return
		}
		go func() {
			jsonStr, err := client.PullJSON(context.Background(), r.CID)
			app.g.Update(func(*gocui.Gui) error {
				app.applyNodePreview(gen, r, jsonStr, err)
				return nil
			})
		}()
		return
	}
	if r.DirAddr == "" {
		app.renderPreviewText(g, shortID(r.CID), networkInfoText(r, app.theme, netStateNoAddress))
		return
	}
	app.renderPreviewText(g, shortID(r.CID), networkInfoText(r, app.theme, netStateFetching))
	// grpc.NewClient doesn't dial, so resolving the peer here doesn't block.
	peer, err := app.peerFor(r.DirAddr)
	if err != nil {
		app.applyPeerPreview(gen, r, "", err)
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), peerPreviewTimeout)
		defer cancel()
		jsonStr, err := peer.PullJSON(ctx, r.CID)
		app.g.Update(func(*gocui.Gui) error {
			app.applyPeerPreview(gen, r, jsonStr, err)
			return nil
		})
	}()
}

// applyPeerPreview lands a peer fetch for r, reporting whether it rendered.
// Results of a superseded preview, or landing after leaving network mode, are
// dropped. Must be called on the GUI goroutine.
func (app *Gui) applyPeerPreview(gen uint64, r dirclient.NetworkResult, jsonStr string, err error) bool {
	if gen != app.state.net.previewGen || app.state.browse != browseNetwork {
		return false
	}
	if err != nil {
		app.renderPreviewText(app.g, shortID(r.CID), networkInfoText(r, app.theme, netStateUnreachable))
		return true
	}
	app.renderPreviewJSON(app.g, shortID(r.CID)+" · from peer", jsonStr)
	return true
}

// applyNodePreview lands a pull of synced row r from this node, reporting
// whether it rendered. Results of a superseded preview, or landing after
// leaving network mode, are dropped. Must be called on the GUI goroutine.
func (app *Gui) applyNodePreview(gen uint64, r dirclient.NetworkResult, jsonStr string, err error) bool {
	if gen != app.state.net.previewGen || app.state.browse != browseNetwork {
		return false
	}
	if err != nil {
		app.renderPreviewError(app.g, err.Error())
		return true
	}
	app.renderPreviewJSON(app.g, shortID(r.CID), jsonStr)
	return true
}

// peerFor returns the cached connection to the peer at addr, connecting with
// the current connection's transport settings on first use. Must be called on
// the GUI goroutine.
func (app *Gui) peerFor(addr string) (*dirclient.PeerClient, error) {
	ns := &app.state.net
	if p, ok := ns.peers[addr]; ok {
		return p, nil
	}
	client := app.state.client
	if client == nil {
		return nil, fmt.Errorf("not connected")
	}
	p, err := dirclient.ConnectPeer(client.Config, addr)
	if err != nil {
		return nil, err
	}
	if ns.peers == nil {
		ns.peers = map[string]*dirclient.PeerClient{}
	}
	ns.peers[addr] = p
	return p, nil
}

// adjustMinScore moves the minimum match score by delta within 1..queries and
// reruns the search when it changed. Network mode only.
func (app *Gui) adjustMinScore(delta int) {
	if app.state.browse != browseNetwork {
		return
	}
	fs := &app.state.net.filters
	n := len(app.networkQueries())
	cur := clampMinScore(fs.minScore, n)
	next := cur
	switch {
	case delta > 0:
		next = clampMinScore(cur+1, n)
	case delta < 0 && cur > 1:
		next = cur - 1
	}
	if next == cur {
		return
	}
	fs.minScore = next
	app.startNetworkSearch()
}

func (app *Gui) minScoreUp(*gocui.Gui, *gocui.View) error {
	app.adjustMinScore(1)
	return nil
}

func (app *Gui) minScoreDown(*gocui.Gui, *gocui.View) error {
	app.adjustMinScore(-1)
	return nil
}

// netSyncPollInterval is how often a network batch sync's status is checked.
const netSyncPollInterval = time.Second

// A completed network batch sync waits for this node to index its records,
// checking every netIndexPollInterval for up to netIndexTimeout, like the
// paste flow's reconcile.
const (
	netIndexPollInterval = 3 * time.Second
	netIndexTimeout      = 60 * time.Second
)

// peerBatch is the network rows synced from one peer in a single CreateSync.
type peerBatch struct {
	addr, url string
	cids      []string
}

// peerURL is the remote directory URL of a peer address, using the scheme of
// the current connection's auth mode.
func peerURL(addr, authMode string) string {
	if strings.Contains(addr, "://") {
		return addr
	}
	switch authMode {
	case authModeInsecure, "none", "":
		return "http://" + addr
	}
	return "https://" + addr
}

// planNetworkSync groups rows into one batch per peer address, sorted by
// address with CIDs in row order. Rows already syncing or synced are skipped;
// rows whose peer announced no address can't be synced.
func planNetworkSync(rows []dirclient.NetworkResult, status map[string]netSyncEntry, authMode string) (batches []peerBatch, skipped, noAddr int) {
	byAddr := map[string]*peerBatch{}
	for _, r := range rows {
		switch status[r.CID].status {
		case netSyncing, netSynced:
			skipped++
			continue
		}
		if r.DirAddr == "" {
			noAddr++
			continue
		}
		b, ok := byAddr[r.DirAddr]
		if !ok {
			b = &peerBatch{addr: r.DirAddr, url: peerURL(r.DirAddr, authMode)}
			byAddr[r.DirAddr] = b
		}
		b.cids = append(b.cids, r.CID)
	}
	for _, b := range byAddr {
		batches = append(batches, *b)
	}
	sort.Slice(batches, func(i, j int) bool { return batches[i].addr < batches[j].addr })
	return batches, skipped, noAddr
}

// networkSyncConfirmBody is the confirmation text for a network sync: the
// count, the records per peer, and the rows left out.
func networkSyncConfirmBody(batches []peerBatch, skipped, noAddr int) string {
	n := 0
	for _, b := range batches {
		n += len(b.cids)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "Sync %d record(s) into this node?\n", n)
	for i, b := range batches {
		if i == batchConfirmListMax {
			fmt.Fprintf(&sb, "\n  … and %d more peers", len(batches)-batchConfirmListMax)
			break
		}
		fmt.Fprintf(&sb, "\n  %s: %d", b.addr, len(b.cids))
	}
	if left := netSyncLeftOut(skipped, noAddr); left != "" {
		sb.WriteString("\n\n" + left)
	}
	return sb.String()
}

// netSyncLeftOut lists the rows a network sync leaves out, one line per
// reason, or "" when none are.
func netSyncLeftOut(skipped, noAddr int) string {
	var lines []string
	if skipped > 0 {
		lines = append(lines, fmt.Sprintf("Skipped: %d (already synced or syncing)", skipped))
	}
	if noAddr > 0 {
		lines = append(lines, fmt.Sprintf("No address: %d", noAddr))
	}
	return strings.Join(lines, "\n")
}

// netSyncErr describes a failed batch sync; id is empty when the sync was
// never created.
func netSyncErr(addr, id, reason string) string {
	if id == "" {
		return fmt.Sprintf("peer %s: %s", addr, reason)
	}
	return fmt.Sprintf("peer %s, sync %s: %s", addr, id, reason)
}

// netSyncTargets returns the selected rows in row order, or the cursor row
// when nothing is selected.
func (app *Gui) netSyncTargets() []dirclient.NetworkResult {
	ns := &app.state.net
	if len(ns.selection) == 0 {
		if r, ok := app.netCursorRow(); ok {
			return []dirclient.NetworkResult{r}
		}
		return nil
	}
	var out []dirclient.NetworkResult
	for _, r := range app.netRecordRows() {
		if _, ok := ns.selection[r.CID]; ok {
			out = append(out, r)
		}
	}
	return out
}

// networkSync is the `S` handler: it confirms and syncs the selected network
// rows, or the cursor row, into this node.
func (app *Gui) networkSync(g *gocui.Gui, _ *gocui.View) error {
	if app.state.browse != browseNetwork || app.state.client == nil {
		return nil
	}
	rows := app.netSyncTargets()
	if len(rows) == 0 {
		return nil
	}
	batches, skipped, noAddr := planNetworkSync(rows, app.state.net.status, app.state.authMode)
	if len(batches) == 0 {
		app.openConfirmPopup(g, "Sync records", "Nothing to sync.\n\n"+netSyncLeftOut(skipped, noAddr), nil)
		return nil
	}
	app.openConfirmPopup(g, "Sync records", networkSyncConfirmBody(batches, skipped, noAddr), func() {
		app.startNetworkSync(batches, rows)
	})
	return nil
}

// startNetworkSync marks the batches' rows syncing and runs one CreateSync
// per peer in the background. Must be called on the GUI goroutine.
func (app *Gui) startNetworkSync(batches []peerBatch, rows []dirclient.NetworkResult) {
	client := app.state.client
	if client == nil {
		return
	}
	ns := &app.state.net
	// Chained onto syncCancel so a server switch stops this sync along with
	// the earlier ones still running.
	ctx, cancel := context.WithCancel(context.Background())
	if prev := ns.syncCancel; prev != nil {
		ns.syncCancel = func() { prev(); cancel() }
	} else {
		ns.syncCancel = cancel
	}
	byCID := make(map[string]dirclient.NetworkResult, len(rows))
	for _, r := range rows {
		byCID[r.CID] = r
	}
	if ns.status == nil {
		ns.status = map[string]netSyncEntry{}
	}
	for _, b := range batches {
		batchRows := make([]dirclient.NetworkResult, 0, len(b.cids))
		for _, cid := range b.cids {
			ns.status[cid] = netSyncEntry{status: netSyncing}
			batchRows = append(batchRows, byCID[cid])
		}
		go app.runNetworkSync(ctx, client, b, batchRows)
	}
	ns.selection = nil
	app.renderNetRecords()
}

// runNetworkSync syncs one peer batch into this node through client, which
// the caller captured on the GUI goroutine, waits for the synced records to be
// indexed, and lands the outcome. The rows stay syncing until then.
func (app *Gui) runNetworkSync(ctx context.Context, client *dirclient.Client, b peerBatch, rows []dirclient.NetworkResult) {
	errMsg := ""
	syncID, err := client.CreateSync(ctx, b.url, b.cids)
	if err == nil {
		var info *dirclient.SyncInfo
		info, err = waitForSync(ctx, client, syncID, netSyncPollInterval)
		if err == nil && info.Status == dirclient.SyncFailed {
			errMsg = netSyncErr(b.addr, syncID, "sync failed, last update "+info.LastUpdateTime)
		}
	}
	if err != nil {
		errMsg = netSyncErr(b.addr, syncID, err.Error())
	}
	present := func(ctx context.Context) (map[string]bool, error) {
		// A CID-only search asks whether the indexer has the records without
		// pulling them; batches share one read per poll.
		return app.netIndex.get(ctx, client, netIndexPollInterval, func(ctx context.Context) ([]string, error) {
			return client.MatchingCIDs(ctx, nil)
		})
	}
	if errMsg == "" && !waitForIndexed(ctx, present, b.cids, netIndexPollInterval, netIndexTimeout) && ctx.Err() == nil {
		errMsg = netSyncErr(b.addr, syncID, fmt.Sprintf("synced, but this node did not index the records within %s", netIndexTimeout))
	}
	app.g.Update(func(*gocui.Gui) error {
		app.applyNetworkSync(ctx, rows, errMsg)
		return nil
	})
}

// waitForIndexed polls present every interval until it holds all cids,
// reporting whether it did before timeout or ctx ended. Lookup errors are
// retried until then.
func waitForIndexed(ctx context.Context, present func(context.Context) (map[string]bool, error), cids []string, every, timeout time.Duration) bool {
	// The deadline is on the context so it also interrupts a stalled check.
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(every)
	defer ticker.Stop()

	for {
		if have, err := present(ctx); err == nil && containsAll(have, cids) {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

// containsAll reports whether have holds every one of want.
func containsAll(have map[string]bool, want []string) bool {
	for _, c := range want {
		if !have[c] {
			return false
		}
	}
	return true
}

// applyNetworkSync lands a batch sync of rows: synced rows, which this node
// has indexed, stay listed even when they drop out of the results; failed ones
// keep errMsg for `i`. Synced rows are reloaded into This node's list when it
// is showing; otherwise it reloads on the next visit. Results of syncs
// cancelled by a server switch are dropped. Must be called on the GUI
// goroutine.
func (app *Gui) applyNetworkSync(ctx context.Context, rows []dirclient.NetworkResult, errMsg string) {
	if ctx.Err() != nil {
		return
	}
	ns := &app.state.net
	if ns.status == nil {
		ns.status = map[string]netSyncEntry{}
	}
	for _, r := range rows {
		if errMsg != "" {
			ns.status[r.CID] = netSyncEntry{status: netFailed, err: errMsg}
			continue
		}
		ns.status[r.CID] = netSyncEntry{status: netSynced, gen: ns.gen}
		if ns.kept == nil {
			ns.kept = map[string]dirclient.NetworkResult{}
		}
		ns.kept[r.CID] = r
	}
	if errMsg == "" {
		ns.localStale = true
		if app.state.browse == browseLocal && app.reloadLocalRecords(false) {
			ns.localStale = false
		}
	}
	app.renderNetRecords()
}

// trustOrigin is where a network row's trust details come from.
type trustOrigin int

const (
	originNode   trustOrigin = iota // synced into this node: ask it
	originPeer                      // ask the announcing peer
	originNoAddr                    // the peer announced no address: nothing to ask
)

// netTrustOrigin picks where a network row's trust details come from.
func netTrustOrigin(r dirclient.NetworkResult, st netSyncEntry) trustOrigin {
	switch {
	case st.status == netSynced:
		return originNode
	case r.DirAddr == "":
		return originNoAddr
	default:
		return originPeer
	}
}

// netTrustKey holds the network row fields a trust popup's header shows: the
// origin, the sync status, the peer's address and ID, and the sync error. A
// change refreshes the header in place; the fetched sections stay as opened
// (D53).
type netTrustKey struct {
	origin          trustOrigin
	status          netSyncStatus
	addr, peer, err string
}

func netTrustKeyOf(r dirclient.NetworkResult, st netSyncEntry) netTrustKey {
	k := netTrustKey{origin: netTrustOrigin(r, st), status: st.status, addr: r.DirAddr, peer: r.PeerID}
	if st.status == netFailed {
		k.err = st.err
	}
	return k
}

// netRecordToggleInfo is `i` in network mode: it toggles the Records info
// popup with the row's trust details, from this node once synced and from
// the announcing peer otherwise. A failed row also shows its sync error.
func (app *Gui) netRecordToggleInfo(g *gocui.Gui, v *gocui.View) error {
	r, ok := app.netCursorRow()
	if !ok || r.CID == "" {
		return nil
	}
	if app.state.recordInfoCID == r.CID {
		_ = app.closeInfoPopup(g, v)
		return app.focusTo(g, viewRecords)
	}
	client := app.state.client
	if client == nil {
		return nil
	}
	st := app.state.net.status[r.CID]
	origin := netTrustOrigin(r, st)

	var peer *dirclient.PeerClient
	var peerErr error
	if origin == originPeer {
		peer, peerErr = app.peerFor(r.DirAddr)
	}
	rt := networkTrustFromRow(r, st, app.theme, peerErr)

	app.state.recordInfoCID = r.CID
	app.state.recordInfoText = ""
	app.state.recordInfoError = false
	app.state.recordInfoLoading = false
	app.openInfoPopup(g, viewRecords)
	app.state.recordTrust = rt

	switch {
	case origin == originNode:
		app.startTrustFetch(rt, client.TrustSource())
	case origin == originPeer && peerErr == nil:
		app.startTrustFetch(rt, peer.TrustSource())
	}
	app.renderInfoPopup(g)
	return nil
}

// networkTrustFromRow is the recordTrust netRecordToggleInfo opens for row r.
// peerErr is the peerFor result when the details come from the peer; it is
// ignored otherwise. It starts no fetch.
func networkTrustFromRow(r dirclient.NetworkResult, st netSyncEntry, t Theme, peerErr error) *recordTrust {
	origin := netTrustOrigin(r, st)
	rt := newRecordTrust(r.CID, nil)
	key := netTrustKeyOf(r, st)
	rt.netKey = &key
	rt.matched = r.Matched
	state := ""
	if origin == originNoAddr {
		state = netStateNoAddress
	}
	rt.header, rt.syncErr = netTrustHeader(r, st, t, state, origin == originPeer)
	switch origin {
	case originNoAddr:
		rt.noFetch = true
	case originPeer:
		// Always label peer-sourced details, even when the peer gave no ID.
		rt.peer = strings.TrimSpace(plainText(r.PeerID))
		if rt.peer == "" {
			rt.peer = "unknown"
		}
		if peerErr != nil {
			rt.sigs = section[*dirclient.SignatureStatus]{err: peerErr}
			rt.scans = section[dirclient.ScanResult]{err: peerErr}
			rt.ident = section[*dirclient.IdentityStatus]{err: peerErr}
			rt.info = section[*dirclient.RecordInfo]{err: peerErr}
		}
	}
	return rt
}

// netTrustHeader is a network trust popup's header for row r: the row's sync
// status, in red with its error when the sync failed, then the row info with
// the state line. fromPeer says the sections came from the peer, so a synced
// row adds how to see this node's. syncErr
// is the raw error, which only errorText reads, for the clipboard.
func netTrustHeader(r dirclient.NetworkResult, st netSyncEntry, t Theme, state string, fromPeer bool) (header, syncErr string) {
	header = networkInfoText(r, t, state)
	switch st.status {
	case netFailed:
		return t.Color6 + plainText(st.err) + t.Reset + "\n\n" + header, st.err
	case netSyncing:
		return t.Color10 + netStatusSyncing + t.Reset + "\n\n" + header, ""
	case netSynced:
		line := netStatusSynced
		if fromPeer {
			line += " " + netStatusReopen
		}
		return t.Color10 + line + t.Reset + "\n\n" + header, ""
	}
	return header, ""
}

// toggleNetSelected selects or unselects the network row under the cursor.
func (app *Gui) toggleNetSelected() {
	r, ok := app.netCursorRow()
	if !ok {
		return
	}
	ns := &app.state.net
	if _, sel := ns.selection[r.CID]; sel {
		delete(ns.selection, r.CID)
		return
	}
	if ns.selection == nil {
		ns.selection = map[string]dirclient.NetworkResult{}
	}
	ns.selection[r.CID] = r
}

// selectAllNetRows selects every listed network row, or clears the selection
// when all of them are selected already.
func (app *Gui) selectAllNetRows() {
	ns := &app.state.net
	rows := app.netRecordRows()
	all := len(rows) > 0
	for _, r := range rows {
		if _, ok := ns.selection[r.CID]; !ok {
			all = false
			break
		}
	}
	if all {
		ns.selection = nil
		return
	}
	if ns.selection == nil {
		ns.selection = map[string]dirclient.NetworkResult{}
	}
	for _, r := range rows {
		ns.selection[r.CID] = r
	}
}

// startNetworkSearchIfActive reruns the network search when network mode is
// showing, e.g. once a (re)connection lands. Must be called on the GUI
// goroutine.
func (app *Gui) startNetworkSearchIfActive() {
	if app.state.browse == browseNetwork {
		app.startNetworkSearch()
	}
}

// resetNetworkForServerSwitch drops all network state tied to the old server:
// it stops the search and every batch sync, closes peer connections, and
// supersedes pending searches and previews. Must be called on the GUI
// goroutine.
func (app *Gui) resetNetworkForServerSwitch() {
	ns := &app.state.net
	if ns.cancel != nil {
		ns.cancel()
		ns.cancel = nil
	}
	if ns.syncCancel != nil {
		ns.syncCancel()
		ns.syncCancel = nil
	}
	app.closePeers()
	ns.results = nil
	ns.selection = nil
	ns.status = nil
	ns.kept = nil
	ns.notice = ""
	ns.loading = false
	ns.cursor = 0
	ns.localStale = false
	ns.gen++
	ns.previewGen++
}

// closePeers closes every cached peer connection; the next peer preview
// reconnects. Called wherever this node's client is closed: server switch,
// reconnect and quit. Must be called on the GUI goroutine, or after the main
// loop has stopped.
func (app *Gui) closePeers() {
	ns := &app.state.net
	for _, p := range ns.peers {
		p.Close()
	}
	ns.peers = nil
}
