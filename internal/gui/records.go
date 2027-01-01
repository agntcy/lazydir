// Copyright AGNTCY Contributors (https://github.com/agntcy)
// SPDX-License-Identifier: Apache-2.0

package gui

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/agntcy/lazydir/internal/dirclient"
	"github.com/jesseduffield/gocui"
)

// ── Records panel handlers ────────────────────────────────────────────────────

// recordStatus returns the effective transient status of a record by CID from
// the sync-status overlay. Records fetched via Page always carry StatusLocal,
// so the overlay is the sole source of in-flight status; absent an entry the
// record is treated as local.
func (app *Gui) recordStatus(cid string) (dirclient.RecordStatus, string) {
	if e, ok := app.state.syncStatus[cid]; ok {
		return e.status, e.err
	}
	return dirclient.StatusLocal, ""
}

// cursorRecord returns the record under the current cursor position, or nil
// if the cursor is on a group header, sync-pending row, or out of range.
func (app *Gui) cursorRecord() *dirclient.RecordSummary {
	rows := app.state.recordDisplayRows
	if app.state.recordCursor >= len(rows) {
		return nil
	}
	return rows[app.state.recordCursor].record
}

func (app *Gui) recordMouseClick(g *gocui.Gui, v *gocui.View) error {
	app.hideInfoPopupIfVisible(g)
	if err := app.focusTo(g, viewRecords); err != nil {
		return err
	}
	_, cy := v.Cursor()
	_, oy := v.Origin()
	if app.state.browse == browseNetwork {
		idx := oy + cy
		if idx >= 0 && idx < len(app.netRecordRows()) {
			app.state.net.cursor = idx
			app.renderRecordsView(g)
			app.autoPreviewRecord(g)
		}
		return nil
	}
	idx := (oy + cy) / max(app.state.recordRowHeight, 1)
	rows := app.state.recordDisplayRows
	if idx >= 0 && idx < len(rows) {
		app.state.recordCursor = idx
		app.renderRecordsView(g)
		app.autoPreviewRecord(g)
	}
	return nil
}

func (app *Gui) recordCursorUp(g *gocui.Gui, v *gocui.View) error {
	if app.state.browse == browseNetwork {
		app.netRecordCursorUp(g)
		return nil
	}
	if app.state.recordCursor > 0 {
		app.state.recordCursor--
		app.renderRecordsView(g)
		app.autoPreviewRecord(g)
	}
	return nil
}

func (app *Gui) recordCursorDown(g *gocui.Gui, v *gocui.View) error {
	if app.state.browse == browseNetwork {
		app.netRecordCursorDown(g)
		return nil
	}
	rows := app.state.recordDisplayRows
	if app.state.recordCursor < len(rows)-1 {
		app.state.recordCursor++
		app.renderRecordsView(g)
		app.autoPreviewRecord(g)
	}
	// Prefetch the next page as the cursor nears the end of the loaded rows.
	const prefetchThreshold = 5
	if !app.state.page.exhausted && !app.state.page.loading &&
		app.state.recordCursor >= len(app.state.recordDisplayRows)-prefetchThreshold {
		app.loadNextPage()
	}
	return nil
}

func (app *Gui) recordSelect(g *gocui.Gui, v *gocui.View) error {
	if app.state.browse == browseNetwork {
		r, ok := app.netCursorRow()
		if !ok {
			return nil
		}
		app.previewNetworkResult(g, r)
		return app.focusTo(g, viewPreview)
	}
	rows := app.state.recordDisplayRows
	if app.state.recordCursor >= len(rows) {
		return nil
	}
	row := rows[app.state.recordCursor]
	rec := row.record
	if rec == nil || rec.CID == "" {
		return nil
	}
	subtitle := rec.Name
	if subtitle == "" {
		subtitle = rec.CID
	}
	if rec.Version != "" {
		subtitle += " " + rec.Version
	}
	if dc, ok := app.newDirCall(); ok {
		go app.pullRecord(dc, app.state.browse, subtitle, rec.CID)
	}
	return app.focusTo(g, viewPreview)
}

// clearNetSelection empties the network selection and reports whether there
// was one to clear.
func (app *Gui) clearNetSelection() bool {
	if len(app.state.net.selection) == 0 {
		return false
	}
	app.state.net.selection = nil
	return true
}

// localOnly wraps a Records handler that only applies to This-node records, so
// the key does nothing in network mode.
func (app *Gui) localOnly(h func(*gocui.Gui, *gocui.View) error) func(*gocui.Gui, *gocui.View) error {
	return func(g *gocui.Gui, v *gocui.View) error {
		if app.state.browse == browseNetwork {
			return nil
		}
		return h(g, v)
	}
}

func (app *Gui) openFilterDialog(g *gocui.Gui, v *gocui.View) error {
	prevQuery := app.state.filterQuery
	app.openInput("Filter records (/)", app.state.filterQuery,
		func(value string) {
			app.g.Update(func(g *gocui.Gui) error {
				app.state.filterQuery = value
				app.startQuery(true)
				return nil
			})
		},
		func() {
			app.g.Update(func(g *gocui.Gui) error {
				app.state.filterQuery = prevQuery
				app.startQuery(true)
				return nil
			})
		},
		func(value string) {
			app.state.filterQuery = value
			app.startQuery(true)
		},
	)
	return nil
}

func (app *Gui) clearFilter(g *gocui.Gui, v *gocui.View) error {
	if app.state.browse == browseNetwork {
		if app.clearNetSelection() {
			app.renderRecordsView(g)
			app.renderStatus(g)
		}
		return nil
	}
	if app.state.filterQuery != "" {
		app.state.filterQuery = ""
		app.startQuery(true)
		return nil
	}
	if len(app.state.selection) > 0 {
		app.clearSelection(g)
		return nil
	}
	if len(app.state.clipboard) > 0 {
		return app.clipboardClear(g, v)
	}
	return nil
}

// recordToggleInfo opens/closes the info popup for the currently highlighted
// record, fetching its trust details and metadata from the directory.
func (app *Gui) recordToggleInfo(g *gocui.Gui, v *gocui.View) error {
	if app.state.browse == browseNetwork {
		return app.netRecordToggleInfo(g, v)
	}
	r := app.cursorRecord()
	if r == nil {
		return nil
	}
	cid := r.CID
	if cid == "" {
		return nil
	}

	if app.state.recordInfoCID == cid {
		_ = app.closeInfoPopup(g, v)
		return app.focusTo(g, viewRecords)
	}

	client := app.state.client
	if client == nil {
		return nil
	}
	app.state.recordInfoCID = cid
	app.state.recordInfoText = ""
	app.state.recordInfoError = false
	app.state.recordInfoLoading = false
	app.openInfoPopup(g, viewRecords)
	// The listing's trust status shows right away; the details fill in
	// section by section.
	rt := newRecordTrust(cid, r)
	app.state.recordTrust = rt
	app.renderInfoPopup(g)
	app.startTrustFetch(rt, client.TrustSource())
	return nil
}

// formatRecordInfo renders a RecordInfo as colored, human-readable lines.
func formatRecordInfo(info *dirclient.RecordInfo, t Theme) string {
	var sb strings.Builder
	first := true

	if len(info.Annotations) > 0 {
		fmt.Fprintf(&sb, "%sAnnotations:%s", t.Color1, t.Reset)
		first = false
		keys := make([]string, 0, len(info.Annotations))
		for k := range info.Annotations {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&sb, "\n%s%s%s:%s %s", indent1, t.Color1, plainText(k), t.Reset, plainText(info.Annotations[k]))
		}
	}

	if info.SchemaVersion != "" {
		if !first {
			sb.WriteString("\n")
		}
		fmt.Fprintf(&sb, "%sSchema version:%s %s", t.Color4, t.Reset, plainText(info.SchemaVersion))
		first = false
	}
	if info.CreatedAt != "" {
		if !first {
			sb.WriteString("\n")
		}
		fmt.Fprintf(&sb, "%sCreated at:%s %s", t.Color3, t.Reset, plainText(info.CreatedAt))
	}

	return sb.String()
}

// recordDelete opens a confirmation popup for the currently selected record.
// On confirmation, it issues a Delete RPC and removes the record from local
// caches so the UI updates immediately without a full refresh.
func (app *Gui) recordDelete(g *gocui.Gui, v *gocui.View) error {
	if app.startBatch(g, batchDelete) {
		return nil
	}
	r := app.cursorRecord()
	if r == nil || r.CID == "" {
		return nil
	}
	if app.state.client == nil {
		return nil
	}

	if status, _ := app.recordStatus(r.CID); status != dirclient.StatusLocal {
		return app.recordDeleteSync(g)
	}

	name := r.Name
	if name == "" {
		name = r.CID
	}
	version := ""
	if r.Version != "" {
		version = " " + r.Version
	}

	body := fmt.Sprintf("Delete %s%s?", name, version)

	cid := r.CID
	app.openConfirmPopup(g, "Delete record", body, func() {
		if call, ok := app.newDirCall(); ok {
			go app.deleteRecord(call, cid)
		}
	})
	return nil
}

// recordDeleteSync handles deletion when the cursor is on a non-local record.
// It shows a confirmation to cancel the entire sync operation.
func (app *Gui) recordDeleteSync(g *gocui.Gui) error {
	syncing, reconciling := app.syncCounts()
	total := syncing + reconciling
	body := fmt.Sprintf("Cancel sync? This will cancel all %d record(s) currently being synced.", total)

	app.openConfirmPopup(g, "Cancel sync", body, app.cancelSync)
	return nil
}

// recordCancelSync cancels the running sync from anywhere in the Records
// panel. Records pasted from another server have no rows until they are
// reconciled, so cancelling cannot depend on selecting one of them.
func (app *Gui) recordCancelSync(g *gocui.Gui, _ *gocui.View) error {
	if !app.hasSyncingRecords() {
		return nil
	}
	return app.recordDeleteSync(g)
}

// cancelSync stops the running sync: it drops the sync overlay and tracking
// state, cancels the pollers, and deletes the sync on the server in the
// background. Must be called on the GUI goroutine, so the sync state is read
// before it is cleared.
func (app *Gui) cancelSync() {
	cancelFn := app.state.syncCancelFunc
	syncID := app.state.syncID
	client := app.state.client

	app.removeRecordsByStatus(dirclient.StatusSyncing)
	app.removeRecordsByStatus(dirclient.StatusReconciling)
	app.clearSyncState()
	app.renderRecordsView(app.g)
	app.renderStatus(app.g)

	if cancelFn != nil {
		cancelFn()
	}
	if syncID != "" && client != nil {
		go func() { _ = client.DeleteSync(context.Background(), syncID) }()
	}
}

// deleteRecord deletes cid on the server selected when the user confirmed.
// A result that lands after a server switch is dropped, so it cannot change
// the new server's rows or popup.
func (app *Gui) deleteRecord(dc dirCall, cid string) {
	err := dc.client.Delete(context.Background(), cid)
	app.g.Update(func(g *gocui.Gui) error {
		if !app.dirCallCurrent(dc) {
			return nil
		}
		if err != nil {
			app.state.recordInfoCID = cid
			app.state.recordInfoText = err.Error()
			app.state.recordInfoError = true
			app.state.recordInfoLoading = false
			app.openInfoPopup(g, viewRecords)
			return nil
		}
		restart := app.state.page.deleteRestartsFetch()
		app.removeRecordFromState(cid)
		app.forgetNetSynced(cid)
		if restart {
			app.startQuery(false)
		}
		// The deleted record may have carried the last instance of some
		// filter values; refetch so they drop out of the pick-lists.
		app.startFilterValuesFetch(true)
		app.renderRecordsView(g)
		app.renderFiltersView(g)
		app.autoPreviewRecord(g)
		return nil
	})
}

// setRecordPublished flips the Published flag of the current-page record with
// the given CID and records the change as an optimistic override so a concurrent
// enrichment with a stale snapshot cannot clobber it (see applyPublishOverrides).
// Must be called on the GUI goroutine.
func (app *Gui) setRecordPublished(cid string, published bool) {
	for _, r := range app.state.page.records {
		if r.CID == cid {
			r.Published = published
			break
		}
	}
	if app.state.publishOverrides == nil {
		app.state.publishOverrides = map[string]bool{}
	}
	app.state.publishOverrides[cid] = published
}

// applyPublishOverrides re-applies optimistic publish/unpublish results on top
// of a freshly enriched publish set, so a record the user just toggled is not
// clobbered by a ListPublished snapshot taken before the change reached the
// server's routing index. An override is dropped once the server set agrees
// with it, so enrichment becomes authoritative again (self-healing). Must be
// called on the GUI goroutine, right after markPublished.
func (app *Gui) applyPublishOverrides(set map[string]bool) {
	for cid, want := range app.state.publishOverrides {
		if set[cid] == want {
			delete(app.state.publishOverrides, cid)
			continue
		}
		for _, r := range app.state.page.records {
			if r.CID == cid {
				r.Published = want
				break
			}
		}
	}
}

// recordPublish opens a confirmation popup for publishing the selected record.
// It only acts on a local, not-yet-published record; on group headers and
// already-published records it is a no-op.
func (app *Gui) recordPublish(g *gocui.Gui, v *gocui.View) error {
	if app.startBatch(g, batchPublish) {
		return nil
	}
	r := app.cursorRecord()
	if r == nil || r.CID == "" || app.state.client == nil {
		return nil
	}
	if status, _ := app.recordStatus(r.CID); status != dirclient.StatusLocal || r.Published {
		return nil
	}

	name := r.Name
	if name == "" {
		name = r.CID
	}
	version := ""
	if r.Version != "" {
		version = " " + r.Version
	}
	body := fmt.Sprintf("Publish %s%s?", name, version)

	cid := r.CID
	app.openConfirmPopup(g, "Publish record", body, func() {
		if call, ok := app.newDirCall(); ok {
			go app.publishRecord(call, cid)
		}
	})
	return nil
}

// recordUnpublish opens a confirmation popup for unpublishing the selected
// record. It only acts on a published record; otherwise it is a no-op.
func (app *Gui) recordUnpublish(g *gocui.Gui, v *gocui.View) error {
	if app.startBatch(g, batchUnpublish) {
		return nil
	}
	r := app.cursorRecord()
	if r == nil || r.CID == "" || app.state.client == nil {
		return nil
	}
	if !r.Published {
		return nil
	}

	name := r.Name
	if name == "" {
		name = r.CID
	}
	version := ""
	if r.Version != "" {
		version = " " + r.Version
	}
	body := fmt.Sprintf("Unpublish %s%s?", name, version)

	cid := r.CID
	app.openConfirmPopup(g, "Unpublish record", body, func() {
		if call, ok := app.newDirCall(); ok {
			go app.unpublishRecord(call, cid)
		}
	})
	return nil
}

// publishRecord calls the Publish RPC in the background and flips the record's
// Published flag on success. On failure it shows the error in the info popup.
// A result that lands after a server switch is dropped.
func (app *Gui) publishRecord(dc dirCall, cid string) {
	err := dc.client.Publish(context.Background(), []string{cid})
	app.g.Update(func(g *gocui.Gui) error {
		if !app.dirCallCurrent(dc) {
			return nil
		}
		if err != nil {
			app.state.recordInfoCID = cid
			app.state.recordInfoText = err.Error()
			app.state.recordInfoError = true
			app.state.recordInfoLoading = false
			app.openInfoPopup(g, viewRecords)
			return nil
		}
		app.setRecordPublished(cid, true)
		app.renderRecordsView(g)
		return nil
	})
}

// unpublishRecord calls the Unpublish RPC in the background and clears the
// record's Published flag on success. On failure it shows the error in the
// info popup. A result that lands after a server switch is dropped.
func (app *Gui) unpublishRecord(dc dirCall, cid string) {
	err := dc.client.Unpublish(context.Background(), []string{cid})
	app.g.Update(func(g *gocui.Gui) error {
		if !app.dirCallCurrent(dc) {
			return nil
		}
		if err != nil {
			app.state.recordInfoCID = cid
			app.state.recordInfoText = err.Error()
			app.state.recordInfoError = true
			app.state.recordInfoLoading = false
			app.openInfoPopup(g, viewRecords)
			return nil
		}
		app.setRecordPublished(cid, false)
		app.renderRecordsView(g)
		return nil
	})
}

// removeRecordFromState purges a record by CID from the current page and any
// stale sync-status overlay entry, then rebuilds the flat display rows so the
// deleted record disappears immediately without a refetch.
func (app *Gui) removeRecordFromState(cid string) {
	// A deleted record's trust popup closes now, before a reload would go
	// looking for the record (D53).
	if rt := app.state.recordTrust; rt != nil && rt.netKey == nil && rt.cid == cid {
		app.dismissRecordTrust(app.g)
	}
	app.state.page.removeRecord(cid)
	delete(app.state.syncStatus, cid)
	if app.state.page.loading && len(app.state.page.records) == 0 {
		// A reload cleared the pages but keeps the rows on screen until it
		// lands: drop the row in place instead of rebuilding from no pages,
		// so the list, the cursor and Preview stay on the remaining rows.
		app.removeDisplayRow(cid)
		return
	}
	app.rebuildRecordRows()
}

// removeDisplayRow drops cid's row from the rows on screen, keeping the
// cursor on the row it was on, or on the row that moved into its place.
func (app *Gui) removeDisplayRow(cid string) {
	rows := app.state.recordDisplayRows
	for i, row := range rows {
		if row.record == nil || row.record.CID != cid {
			continue
		}
		app.state.recordDisplayRows = slices.Delete(rows, i, i+1)
		if app.state.recordCursor > i {
			app.state.recordCursor--
		}
		break
	}
	app.state.recordCursor = min(app.state.recordCursor, max(len(app.state.recordDisplayRows)-1, 0))
}

func removeRecordByCID(records []*dirclient.RecordSummary, cid string) []*dirclient.RecordSummary {
	out := make([]*dirclient.RecordSummary, 0, len(records))
	for _, r := range records {
		if r.CID != cid {
			out = append(out, r)
		}
	}
	return out
}

func (app *Gui) clearRecordInlineDesc() {
	app.state.recordInfoCID = ""
	app.state.recordInfoText = ""
	app.state.recordInfoError = false
	app.state.recordInfoLoading = false
	app.state.recordTrust.stop()
	app.state.recordTrust = nil
}

// ── Clipboard (copy-paste between nodes) ─────────────────────────────────────

// clipboardToggle adds or removes the current record from the clipboard.
// The full RecordSummary is stored so paste has name/version/skills/etc.
func (app *Gui) clipboardToggle(g *gocui.Gui, v *gocui.View) error {
	r := app.cursorRecord()
	if r == nil || r.CID == "" {
		return nil
	}
	if app.state.client == nil {
		return nil
	}

	if app.state.clipboard == nil {
		app.state.clipboard = map[string]*dirclient.RecordSummary{}
	}

	cid := r.CID
	if _, ok := app.state.clipboard[cid]; ok {
		delete(app.state.clipboard, cid)
		if len(app.state.clipboard) == 0 {
			app.clearClipboard()
		}
	} else {
		snap := *r
		app.state.clipboard[cid] = &snap
		app.state.clipboardSource = app.state.serverAddr
		app.state.clipboardSourceURL = app.sourceURL()
	}
	app.renderRecordsView(g)
	app.renderStatus(g)
	return nil
}

// sourceURL constructs the URL of the currently connected directory server
// suitable for use as the remoteDirectoryUrl in CreateSync.
func (app *Gui) sourceURL() string {
	addr := app.state.serverAddr
	if addr == "" {
		return ""
	}
	if strings.Contains(addr, "://") {
		return addr
	}
	if app.state.authMode == authModeInsecure {
		return "http://" + addr
	}
	return "https://" + addr
}

// clipboardPaste syncs all clipboard records to the current node via CreateSync.
func (app *Gui) clipboardPaste(g *gocui.Gui, v *gocui.View) error {
	if len(app.state.clipboard) == 0 {
		return nil
	}
	if app.state.client == nil {
		return nil
	}
	if app.hasSyncingRecords() {
		return nil
	}

	if app.state.clipboardSource == app.state.serverAddr {
		app.openConfirmPopup(g, "Paste records",
			fmt.Sprintf("Cannot paste: source and target are the same server\n(%s)", app.state.serverAddr),
			nil,
		)
		return nil
	}

	count := len(app.state.clipboard)

	entries := make([]*dirclient.RecordSummary, 0, count)
	for _, r := range app.state.clipboard {
		entries = append(entries, r)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Name != entries[j].Name {
			return entries[i].Name < entries[j].Name
		}
		return entries[i].Version < entries[j].Version
	})

	var body strings.Builder
	fmt.Fprintf(&body, "Sync %d record(s) from %s?\n\n", count, app.state.clipboardSource)
	for i, r := range entries {
		if i >= 5 {
			fmt.Fprintf(&body, "  … and %d more\n", count-5)
			break
		}
		label := r.Name
		if r.Version != "" {
			label += "@" + r.Version
		}
		fmt.Fprintf(&body, "  • %s\n", label)
	}
	app.openConfirmPopup(g, "Sync records", body.String(), func() {
		app.startSync(g)
	})
	return nil
}

// startSync marks the clipboard CIDs as syncing in the transient overlay,
// clears the clipboard, and kicks off the sync operation in the background.
// Records being pasted from another server are not on this server yet, so they
// do not appear as rows until reconcile + refetch — the sync-progress popup
// provides feedback in the meantime.
func (app *Gui) startSync(g *gocui.Gui) {
	sourceURL := app.state.clipboardSourceURL
	dc, ok := app.newDirCall()

	cids := make([]string, 0, len(app.state.clipboard))
	for cid := range app.state.clipboard {
		cids = append(cids, cid)
	}

	app.setRecordStatus(cids, dirclient.StatusSyncing, "")
	app.state.syncCIDs = cids
	app.clearClipboard()

	ctx, cancel := context.WithCancel(context.Background())
	app.state.syncCancelFunc = cancel

	app.renderRecordsView(g)
	app.renderStatus(g)

	if !ok {
		app.syncFailed(ctx, "Not connected to target server")
		return
	}
	go app.runSync(ctx, dc, sourceURL, app.sourceURL(), cids)
}

// runSync calls CreateSync and polls until completion or failure. dc binds the
// sync to the directory selection it started on: the client is captured on the
// GUI goroutine (so the goroutine never reads app.state.client), and a result
// that lands after a server switch is dropped.
func (app *Gui) runSync(ctx context.Context, dc dirCall, sourceURL, targetURL string, cids []string) {
	syncID, err := dc.client.CreateSync(ctx, sourceURL, cids)
	if err != nil {
		app.syncFailed(ctx, "Sync failed: "+err.Error())
		return
	}

	app.g.Update(func(g *gocui.Gui) error {
		if ctx.Err() != nil || !app.dirCallCurrent(dc) {
			return nil
		}
		app.state.syncID = syncID
		return nil
	})

	app.pollSync(ctx, dc, targetURL, syncID)
}

// waitForSync polls the sync operation every interval until it completes or
// fails and returns its last info. It returns ctx's error once ctx is done.
func waitForSync(ctx context.Context, client *dirclient.Client, syncID string, every time.Duration) (*dirclient.SyncInfo, error) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}

		info, err := client.GetSyncInfo(ctx, syncID)
		if err != nil {
			return nil, err
		}
		switch info.Status {
		case dirclient.SyncCompleted, dirclient.SyncFailed:
			return info, nil
		}
	}
}

// pollSync polls the sync operation until it completes or fails.
func (app *Gui) pollSync(ctx context.Context, dc dirCall, targetURL, syncID string) {
	info, err := waitForSync(ctx, dc.client, syncID, 500*time.Millisecond)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		app.syncFailed(ctx, "Sync status check failed: "+err.Error())
		return
	}

	if info.Status == dirclient.SyncCompleted {
		app.g.Update(func(g *gocui.Gui) error {
			if ctx.Err() != nil || !app.dirCallCurrent(dc) {
				return nil
			}
			app.setRecordStatus(app.state.syncCIDs, dirclient.StatusReconciling, "")
			app.renderRecordsView(g)
			app.renderStatus(g)
			return nil
		})
		go app.pollReconcile(ctx, dc.client)
		return
	}
	msg := fmt.Sprintf("Sync failed\n\n"+
		"  id:     %s\n"+
		"  source: %s\n"+
		"  target: %s\n"+
		"  last:   %s\n\n"+
		"Ensure you are authenticated (dirctl auth login).",
		syncID, info.RemoteDirectoryURL,
		targetURL, info.LastUpdateTime)
	app.syncFailed(ctx, msg)
}

// setRecordStatus sets the transient sync-status overlay entry for each of the
// given CIDs (overwriting any existing entry). Must be called on the GUI
// goroutine.
func (app *Gui) setRecordStatus(cids []string, status dirclient.RecordStatus, errMsg string) {
	if app.state.syncStatus == nil {
		app.state.syncStatus = map[string]syncStatusEntry{}
	}
	for _, c := range cids {
		app.state.syncStatus[c] = syncStatusEntry{status: status, err: errMsg}
	}
}

// markPublished sets Published on each record according to whether its CID
// appears in the set. Records absent from the set are marked false, so
// re-running enrichment reflects the latest server state.
func markPublished(records []*dirclient.RecordSummary, set map[string]bool) {
	for _, r := range records {
		r.Published = set[r.CID]
	}
}

// invalidatePublishEnrichment cancels any in-flight resolution and marks the
// published set stale, so the next query response re-resolves it. Used by the
// explicit refresh and after a sync reconcile, where publish state may have
// changed on the server; plain filter changes keep the cached set. The cached
// publishedCIDs stay in place until the fresh set lands. Must be called on the
// GUI goroutine.
func (app *Gui) invalidatePublishEnrichment() {
	if app.state.publishCancel != nil {
		app.state.publishCancel()
		app.state.publishCancel = nil
	}
	app.state.publishEnriched = false
	app.state.publishEnriching = false
}

// startPublishEnrichment resolves the published-CID set from the server in the
// background and stamps the matching current-page records. No-op if already
// enriched, already running, or no client. Failures (e.g. a server without
// routing support) leave publishEnriched false and show no error — publish
// coloring simply does not appear. Must be called on the GUI goroutine.
func (app *Gui) startPublishEnrichment() {
	if app.state.publishEnriched || app.state.publishEnriching || app.state.client == nil {
		return
	}
	app.state.publishEnriching = true
	client := app.state.client
	ctx, cancel := context.WithCancel(context.Background())
	app.state.publishCancel = cancel

	go func() {
		set, err := client.ListPublished(ctx)

		app.g.Update(func(g *gocui.Gui) error {
			if ctx.Err() != nil {
				return nil
			}
			app.state.publishEnriching = false
			if err != nil {
				// Leave publishEnriched false; older servers without routing
				// degrade silently.
				return nil
			}
			app.state.publishedCIDs = set
			markPublished(app.state.page.records, set)
			app.applyPublishOverrides(set)
			app.state.publishEnriched = true
			app.renderRecordsView(g)
			app.renderFiltersView(g)
			return nil
		})
	}()
}

// syncFailed transitions the still-pending synced records to failed state and
// shows an error popup. It fails only the CIDs still present in the overlay as
// syncing/reconciling — not the full original syncCIDs — so a timeout after a
// partial reconcile does not re-mark records that already landed as failed. The
// ctx guard makes a late call from a cancelled poller (e.g. after a server
// switch) a no-op instead of popping a stale popup on the new server.
func (app *Gui) syncFailed(ctx context.Context, msg string) {
	app.g.Update(func(g *gocui.Gui) error {
		if ctx.Err() != nil {
			return nil
		}
		pending := make([]string, 0, len(app.state.syncCIDs))
		for _, cid := range app.state.syncCIDs {
			switch app.state.syncStatus[cid].status {
			case dirclient.StatusSyncing, dirclient.StatusReconciling:
				pending = append(pending, cid)
			}
		}
		app.setRecordStatus(pending, dirclient.StatusFailed, msg)
		app.state.recordInfoCID = ""
		app.state.recordInfoText = msg
		app.state.recordInfoError = true
		app.state.recordInfoLoading = false
		app.openInfoPopup(g, viewRecords)
		_, _ = g.SetCurrentView(viewInfoPopup)
		app.renderInfoPopup(g)
		app.renderRecordsView(g)
		app.renderStatus(g)
		return nil
	})
}

// pollReconcile waits for the just-synced records to appear in the server's
// index, then clears their transient sync-status overlay and refetches the
// current page so they render as normal server rows. It runs on a background
// goroutine; every state read/write goes through app.g.Update to stay on the
// GUI goroutine. Cancellation (user cancel / server switch) arrives via ctx.
// client is captured on the GUI goroutine (by pollSync) and passed in, so this
// goroutine never reads app.state.client (which the GUI goroutine may rewrite
// on a server switch) — avoiding a data race.
func (app *Gui) pollReconcile(ctx context.Context, client *dirclient.Client) {
	if client == nil {
		return
	}

	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	timeout := time.After(60 * time.Second)

	for {
		select {
		case <-ctx.Done():
			return
		case <-timeout:
			app.syncFailed(ctx, "Reconciliation timed out — records were synced but the indexer has not picked them up yet. They may appear after a manual refresh (r).")
			return
		case <-ticker.C:
		}

		// A CID-only search is a cheap way to ask "has the indexer picked these
		// up yet?" without pulling full records.
		cids, err := client.MatchingCIDs(ctx, nil)
		if err != nil {
			continue // transient; retry on the next tick until the timeout fires
		}
		present := make(map[string]bool, len(cids))
		for _, c := range cids {
			present[c] = true
		}

		reconciled := make(chan bool, 1)
		app.g.Update(func(g *gocui.Gui) error {
			if ctx.Err() != nil {
				reconciled <- false
				return nil
			}
			// Drop overlay entries whose CID now exists on the server.
			for cid, e := range app.state.syncStatus {
				switch e.status {
				case dirclient.StatusSyncing, dirclient.StatusReconciling:
					if present[cid] {
						delete(app.state.syncStatus, cid)
					}
				}
			}
			reconciled <- !app.hasSyncingRecords()
			return nil
		})

		if <-reconciled {
			app.g.Update(func(g *gocui.Gui) error {
				if ctx.Err() != nil {
					return nil
				}
				app.clearSyncState()
				// Refetch the current page so the synced records land as regular
				// server rows (with fresh publish data); filter options are refreshed by the
				// forced ListFilterValues fetch below.
				app.invalidatePublishEnrichment()
				app.startQuery(false)
				app.startFilterValuesFetch(true)
				app.renderStatus(g)
				return nil
			})
			return
		}
	}
}

// removeRecordsByStatus deletes all sync-status overlay entries with the given
// status. Must be called on the GUI goroutine.
func (app *Gui) removeRecordsByStatus(status dirclient.RecordStatus) {
	for cid, e := range app.state.syncStatus {
		if e.status == status {
			delete(app.state.syncStatus, cid)
		}
	}
}

// clipboardClear removes all records from the clipboard.
func (app *Gui) clipboardClear(g *gocui.Gui, v *gocui.View) error {
	if len(app.state.clipboard) == 0 {
		return nil
	}
	app.clearClipboard()
	app.renderRecordsView(g)
	app.renderStatus(g)
	return nil
}
