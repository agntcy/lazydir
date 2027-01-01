// Copyright AGNTCY Contributors (https://github.com/agntcy)
// SPDX-License-Identifier: Apache-2.0

package gui

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/agntcy/lazydir/internal/config"
	"github.com/agntcy/lazydir/internal/dirclient"
	"github.com/agntcy/lazydir/internal/oasf"
	"github.com/jesseduffield/gocui"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// connStatus describes the connectivity state of a remote service (Directory
// or OASF). A single field per connection replaces the previous boolean
// combinations (connected/connectFailed/pinging).
type connStatus int

const (
	connIdle   connStatus = iota // not yet attempted (gray ○)
	connTrying                   // check in progress (gray ○ + ↻)
	connOK                       // confirmed working (green ●)
	connFailed                   // confirmed broken (red ●)
)

// menuOption describes one selectable row in a popup option menu.
type menuOption struct {
	label  string
	action func()
}

// menuState tracks the cursor and options for a navigable popup menu.
type menuState struct {
	cursor  int
	options []menuOption
	view    string // the gocui view name this menu is rendered in
	// onClose runs when the menu is dismissed with esc instead of an option.
	onClose func()
}

// syncStatusEntry is a single transient sync-status overlay record: the
// in-flight status of a synced CID plus an optional error message.
type syncStatusEntry struct {
	status dirclient.RecordStatus
	err    string
}

// appState holds all mutable application state. Fields are only mutated on
// the GUI goroutine (inside g.Update callbacks or key handlers).
type appState struct {
	// Publish enrichment. RecordSummary.Published is filled in the background
	// from RoutingService.List after the first page lands. publishEnriched is
	// true once resolution completed for the current server; publishEnriching
	// guards against concurrent resolutions; publishCancel stops an in-flight
	// resolution.
	publishEnriched  bool
	publishEnriching bool
	publishCancel    context.CancelFunc
	// publishOverrides holds optimistic publish/unpublish results (CID → desired
	// Published state) that must survive an enrichment whose ListPublished
	// snapshot predates the change. Each entry is dropped once the server set
	// agrees with it (self-healing). Cleared on server switch.
	publishOverrides map[string]bool
	// publishedCIDs is the last-known published set from enrichment, retained so
	// pages appended later by loadNextPage (or a rebuild) can be colored without
	// re-querying the routing service. Cleared on server switch.
	publishedCIDs map[string]bool

	// Connections panel cursor (0 = Directory, 1 = OASF)
	connCursor int

	// browse selects between This node and Network discovery mode. net holds
	// the network-mode state, kept separate from the This-node state.
	browse browseMode
	net    netState

	// Directory connection
	activeDir        config.DirectoryEntry
	serverAddr       string
	authMode         string
	dirStatus        connStatus
	dirLastConnected time.Time
	dirError         string
	dirLastCfg       *dirclient.Config
	client           *dirclient.Client
	dirGen           uint64 // counts directory selections; see dirCall
	dirReconnStop    chan struct{}

	// Local daemon. daemonStarting is set while a daemon lazydir started is
	// coming up (display only: dirStatus stays connFailed so the health loop
	// keeps pinging); daemonReady is closed when records first load.
	// localDaemonHint adds a "dirctl daemon start" hint to the error popup
	// when dirctl could not be found. daemonPopupAddr is the server address
	// while the "No local directory" offer or the "Local daemon failed" popup
	// is the open confirm popup, so it can be closed once that server answers.
	daemonStarting  bool
	daemonReady     chan struct{}
	localDaemonHint bool
	daemonPopupAddr string

	// OASF connection
	oasfAddr          string
	oasfClient        *oasf.Client
	oasfStatus        connStatus
	oasfLastConnected time.Time
	oasfError         string
	oasfReconnStop    chan struct{}

	// Server selection popup state
	serverMenuVisible bool
	serverMenuItems   []string
	serverMenuCursor  int

	// Auth popup content (for dynamic sizing via popupContentSize)
	authPopupText string

	// syncStatus is a transient per-CID overlay of in-flight sync state, keyed by
	// record CID. It decorates matching rows in the current page; it is NOT a
	// record store. Cleared when a reconcile refetch lands or on server switch.
	syncStatus map[string]syncStatusEntry

	recordCursor int

	// recordDisplayRows are the flat display rows for the records panel: one
	// row per record in the current page (no version grouping).
	recordDisplayRows []recordDisplayRow
	// recordRowHeight is how many lines each Records row takes: 2 when the
	// panel is too narrow and the trust badges wrap, else 1.
	recordRowHeight int
	// recordsViewW and recordsViewH are the Records panel size the rows were
	// last laid out for; layout redraws the rows when it changes.
	recordsViewW, recordsViewH int

	// page holds the server-side pagination state for the records panel
	// (accumulated pages, offset, total, exhausted/loading flags).
	page pageState

	// queryGen is a monotonic query generation; loadNextPage drops results
	// from a superseded query.
	queryGen uint64

	// dirUnsupported is set, per connection, when the server answered
	// ListRecordSummaries with Unimplemented (dir < v1.8.0). The server stays
	// marked failed even though it answers pings, so the health loop does not
	// flap it back to connected and re-run the failing query.
	dirUnsupported bool
	// cancelLoad cancels the current query's fetches: the startQuery page plus
	// any next-page fetches loadNextPage chained onto it.
	cancelLoad context.CancelFunc

	// inline record info toggle (records panel)
	recordInfoCID     string       // CID of the record whose info is expanded, "" if none
	recordInfoText    string       // cached description text
	recordInfoError   bool         // true when recordInfoText is an error message
	recordInfoLoading bool         // fetch in progress
	infoPopupWrapW    int          // the width the info popup's text was wrapped at when written
	recordTrust       *recordTrust // trust details of the record whose info is open, nil if none

	// distinct values usable as filter options for each category, as returned
	// by the server's ListFilterValues RPC (complete and present-only). Empty
	// until the first successful fetch, or when the server does not support it.
	filterValues *filterValueAggregator

	// ListFilterValues fetch state, reset per connection. filterValuesLoaded is
	// true once a fetch succeeded; filterValuesLoading guards against duplicate
	// fetches; filterValuesFailed records that the last fetch failed so
	// non-forced triggers do not retry it on every query (an older server
	// returns Unimplemented forever) and the Filters panel title can show a
	// notice ("unavailable" if nothing was ever loaded, "stale" if earlier
	// values are kept). filterValuesCancel stops an in-flight fetch.
	filterValuesLoaded  bool
	filterValuesLoading bool
	filterValuesFailed  bool
	// filterValuesUnsupported is the sticky subset of failure: the server
	// returned Unimplemented, so non-forced triggers stop retrying.
	filterValuesUnsupported bool
	filterValuesCancel      context.CancelFunc

	// classEntries caches enriched display info (ID, caption) for OASF
	// taxonomy classes. Records may span multiple OASF schema versions, so
	// entries are merged from every version seen in loaded pages or returned by
	// ListFilterValues; classEntriesVers tracks which versions have already
	// been fetched (or are in flight).
	classEntries     map[oasf.ClassType]map[string]oasf.ClassEntry
	classEntriesVers map[string]bool

	// Network-mode taxonomy, reset when the OASF client changes. netVersions
	// is nil until the server's version list has loaded; netTaxonomy holds the
	// trees by version and class type; netTaxonomyVers tracks versions fetched
	// or in flight; netTaxonomyFailed records that the last fetch failed.
	netVersions        []string
	netDefaultVersion  string
	netVersionsLoading bool
	netTaxonomy        map[string]map[oasf.ClassType][]oasf.TreeNode
	netTaxonomyVers    map[string]bool
	netTaxonomyFailed  bool

	// [2] Filters panel state
	filters filterState

	// name filter (active query; empty means no filter)
	filterQuery string

	// input prompt state
	inputVisible   bool
	inputTitle     string
	prevView       string       // view to return focus to on dismiss
	onInputConfirm func(string) // called with TextArea content on enter
	onInputCancel  func()       // called on esc
	onInputChange  func(string) // called live (debounced) as the user types; nil disables
	inputDebounce  *time.Timer  // debounce timer for live onChange

	// popup state (only one right-column popup is active at a time)
	popupPrevView  string // view to restore focus to when any popup closes
	infoPopupPanel string // which panel opened the info popup (viewDirectory/viewFilters/viewRecords)

	// generic option menu state (used by copy menu, confirm popup, etc.)
	menu menuState

	// confirmation popup state
	confirmPopupText string // rendered text shown inside the confirm popup

	// clipboard for copy-paste between nodes (issue #20)
	clipboard          map[string]*dirclient.RecordSummary // CID → full summary snapshot
	clipboardSource    string                              // display address of source server
	clipboardSourceURL string                              // full URL of source (used in CreateSync)

	// records multi-select for batch actions (issue #34)
	selection     map[string]*dirclient.RecordSummary // CID → summary snapshot
	selectionKey  string                              // queryKey the selection was made under
	batchProgress string                              // e.g. "deleting 3/5" while a batch runs
	batchSeq      uint64                              // ID of the last batch started
	batchRunning  uint64                              // ID of the running batch, 0 when idle

	// active sync operation state (for cancellation)
	syncID         string             // active sync operation ID
	syncCancelFunc context.CancelFunc // cancels pollSync/pollReconcile goroutines
	syncCIDs       []string           // CIDs involved in the active sync

	// preview dimming: stored content so we can toggle dim without refetching
	previewSubtitle string
	previewContent  string    // rendered (ANSI-colored) content
	previewDimmed   bool      // true when the preview is currently showing dimmed
	previewTree     *jsonTree // collapsible JSON tree for the preview panel
	previewCursor   int       // cursor line in the preview panel (for expand/collapse)
}

// Config bundles everything needed to start the GUI.
type Config struct {
	Directory          dirclient.Config
	OASF               oasf.Config
	DirectoryServers   []config.DirectoryEntry
	OASFServers        []string
	Theme              config.ThemeConfig
	ScrollStep         int
	SplitRatio         float64
	InputDebounceDelay int
	DimLevel           float64
	PageSize           int
	LocalDaemon        config.LocalDaemonConfig
}

// Gui is the top-level lazydir GUI object.
type Gui struct {
	g     *gocui.Gui
	state appState
	cfg   Config
	theme Theme
	// daemon manages a local dirctl daemon; nil when disabled or dirctl is
	// missing. Set once in New, read-only afterwards.
	daemon localDaemon
	// netIndex is shared by the network syncs' background goroutines, so it
	// lives outside the GUI-goroutine state.
	netIndex indexSnapshot
}

// New creates and starts the lazydir GUI.
func New(cfg Config) error {
	oasfClient, err := oasf.NewClient(cfg.OASF)
	if err != nil {
		return fmt.Errorf("configuring OASF client: %w", err)
	}

	initialDir := config.DirectoryEntry{Address: cfg.Directory.ServerAddress}
	if len(cfg.DirectoryServers) > 0 {
		initialDir = cfg.DirectoryServers[0]
	}

	app := &Gui{
		cfg:   cfg,
		theme: newTheme(cfg.Theme, cfg.DimLevel),
		state: appState{
			activeDir:    initialDir,
			serverAddr:   cfg.Directory.ServerAddress,
			authMode:     cfg.Directory.AuthMode,
			oasfAddr:     cfg.OASF.ServerAddress,
			oasfClient:   oasfClient,
			filters:      newFilterState(),
			filterValues: newFilterValueAggregator(),
			net:          netState{filters: newNetFilterState()},
		},
		daemon: newLocalDaemon(cfg.LocalDaemon),
	}

	g, err := gocui.NewGui(gocui.NewGuiOpts{
		OutputMode:      gocui.OutputTrue,
		SupportOverlaps: false,
	})
	if err != nil {
		return fmt.Errorf("creating gui: %w", err)
	}
	defer g.Close()

	app.g = g
	g.Highlight = true
	g.SelFgColor = app.theme.ActiveBorderColor
	g.SelFrameColor = app.theme.ActiveBorderColor
	g.Mouse = true

	g.SetManagerFunc(app.layout)

	if err := app.bindKeys(g); err != nil {
		return fmt.Errorf("binding keys: %w", err)
	}

	// Kick off the initial connections in the background.
	app.state.dirStatus = connTrying
	if initialDir.OIDCIssuer != "" {
		go app.connectWithOIDC(initialDir, app.state.dirGen)
	} else {
		dirCfg := cfg.Directory
		if dirCfg.AuthMode == "" {
			dirCfg.AuthMode = authModeInsecure
		}
		go app.connect(dirCfg, app.state.dirGen)
	}
	app.state.oasfStatus = connTrying
	go app.pingOASF(oasfClient)

	// Turn termination signals into a clean quit so an owned daemon is stopped.
	// sigStop ends the watcher once the main loop exits.
	sigStop := make(chan struct{})
	defer close(sigStop)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGHUP, os.Interrupt)
	defer signal.Stop(sigCh)
	go func() {
		select {
		case <-sigCh:
			g.Update(func(*gocui.Gui) error { return gocui.ErrQuit })
		case <-sigStop:
		}
	}()

	err = g.MainLoop()
	app.closePeers()
	app.stopOwnedDaemon()
	if !gocui.IsQuit(err) {
		return fmt.Errorf("main loop: %w", err)
	}

	return nil
}

// applyConnectError records a failed connect started for selection gen. A
// failure that lands after the user switched servers is dropped: it must not
// mark the new server failed, open its error popup, or start a reconnect loop
// for the old one. Must be called on the GUI goroutine.
func (app *Gui) applyConnectError(g *gocui.Gui, gen uint64, cfg dirclient.Config, err error) bool {
	if !app.dirGenCurrent(gen) {
		return false
	}
	app.state.dirStatus = connFailed
	app.state.dirError = err.Error()
	app.state.dirLastCfg = &cfg
	app.renderDirectory(g)
	app.renderStatus(g)
	app.openInfoPopup(g, viewDirectory)
	app.startReconnectLoop()
	return true
}

// connect dials the directory server and loads records. gen is the directory
// selection generation the connect started for (captured on the GUI goroutine):
// a result that lands after the user switched servers is dropped, so it cannot
// mark the new server failed or install the old server's client.
func (app *Gui) connect(cfg dirclient.Config, gen uint64) {
	ctx := context.Background()
	c, err := dirclient.Connect(ctx, cfg)
	if err != nil {
		app.g.Update(func(g *gocui.Gui) error {
			app.applyConnectError(g, gen, cfg, err)
			return nil
		})
		return
	}

	// A local server may simply not be running yet: ping it now (dialing is
	// lazy) so a missing daemon can be offered instead of a bare error.
	mode := app.cfg.LocalDaemon.EffectiveMode()
	daemonAddr := app.cfg.LocalDaemon.EffectiveAddress()
	eligible := localDaemonEligible(mode, cfg.ServerAddress, cfg.AuthMode, daemonAddr)
	var pingErr error
	var running, owned bool
	if eligible {
		pingCtx, cancel := context.WithTimeout(ctx, pingTimeout)
		pingErr = c.Ping(pingCtx)
		cancel()
		if pingErr != nil && app.daemon != nil {
			owned = app.daemon.Owned()
			runCtx, runCancel := context.WithTimeout(ctx, pingTimeout)
			running, _ = app.daemon.Running(runCtx)
			runCancel()
		}
	}
	action := decideLocalDaemon(daemonDecision{
		Mode: mode, Addr: cfg.ServerAddress, AuthMode: cfg.AuthMode, DaemonAddr: daemonAddr,
		PingErr: pingErr, HaveDirctl: app.daemon != nil, Running: running, Owned: owned,
	})

	if connectNormally(action, pingErr) {
		app.g.Update(func(g *gocui.Gui) error {
			if !app.dirGenCurrent(gen) {
				c.Close() // the user switched servers during the ping
				return nil
			}
			app.dismissRecordTrust(g)
			app.stopReconnectLoop()
			if app.state.client != nil {
				app.state.client.Close()
			}
			app.state.client = c
			app.state.serverAddr = cfg.ServerAddress
			app.state.authMode = cfg.AuthMode
			app.state.dirLastCfg = &cfg
			app.state.dirStatus = connTrying
			app.renderDirectory(g)
			app.renderStatus(g)
			app.startQuery(true)
			app.startNetworkSearchIfActive()
			return nil
		})
		return
	}

	app.g.Update(func(g *gocui.Gui) error {
		if !app.dirGenCurrent(gen) {
			c.Close() // the user switched servers meanwhile
			return nil
		}
		app.dismissRecordTrust(g)
		app.stopReconnectLoop()
		if app.state.client != nil {
			app.state.client.Close()
			app.closePeers()
		}
		app.state.client = c
		app.state.serverAddr = cfg.ServerAddress
		app.state.authMode = cfg.AuthMode
		app.state.dirLastCfg = &cfg
		// connFailed (not connTrying) keeps the health loop pinging; once the
		// server answers it runs startQuery itself, as no records are loaded.
		app.state.dirStatus = connFailed
		app.state.dirError = queryErrorText(pingErr)
		app.startReconnectLoop()

		switch action {
		case daemonAsk:
			app.offerLocalDaemon(g, cfg.ServerAddress)
		case daemonAuto:
			app.startLocalDaemon(g)
		case daemonWaitOwned:
			app.armDaemonStart(app.daemon)
		case daemonNone:
			app.state.localDaemonHint = eligible && app.daemon == nil
			app.openInfoPopup(g, viewDirectory)
		}
		app.renderDirectory(g)
		app.renderStatus(g)
		return nil
	})
}

// ── Connection health loops ──────────────────────────────────────────────────
//
// Both Directory and OASF ping periodically (5s when healthy, 1s when
// failed) and update the connection indicator. They never flush cached
// records, filters, or OASF class data — that only happens when the user
// explicitly changes an address. If the Directory has no client yet
// (initial connect failed), the loop silently retries establishing one.

const (
	retryInterval  = 1 * time.Second
	healthInterval = 5 * time.Second
	pingTimeout    = 3 * time.Second
)

// startReconnectLoop starts the Directory health/reconnect loop.
func (app *Gui) startReconnectLoop() {
	if app.state.dirReconnStop != nil {
		return
	}
	stop := make(chan struct{})
	app.state.dirReconnStop = stop
	go app.dirHealthLoop(stop)
}

func (app *Gui) stopReconnectLoop() {
	if app.state.dirReconnStop != nil {
		close(app.state.dirReconnStop)
		app.state.dirReconnStop = nil
	}
}

// dirHealthCurrent reports whether a health loop's result still belongs on
// screen: the loop was not stopped and the server not switched while it dialed
// or refreshed a token, so it must not install the old server's client, report
// its errors, or start its authentication. Must be called on the GUI goroutine.
func (app *Gui) dirHealthCurrent(stop chan struct{}, addr string) bool {
	return app.state.dirReconnStop == stop && app.state.serverAddr == addr
}

func (app *Gui) dirHealthLoop(stop chan struct{}) {
	ticker := time.NewTicker(retryInterval)
	defer ticker.Stop()

	// Track consecutive ping failures for OIDC connections so we only
	// attempt a token refresh after a sustained outage, not on every blip.
	var oidcFailCount int
	const oidcRefreshThreshold = 3

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}

		type snapshot struct {
			client    *dirclient.Client
			cfg       *dirclient.Config
			status    connStatus
			activeDir config.DirectoryEntry
		}
		ch := make(chan snapshot, 1)
		app.g.Update(func(g *gocui.Gui) error {
			ch <- snapshot{
				client:    app.state.client,
				cfg:       app.state.dirLastCfg,
				status:    app.state.dirStatus,
				activeDir: app.state.activeDir,
			}
			return nil
		})
		snap := <-ch

		if snap.status == connTrying {
			ticker.Reset(healthInterval)
			continue
		}

		if snap.client != nil {
			ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
			err := snap.client.Ping(ctx)
			cancel()

			if err == nil {
				oidcFailCount = 0
				app.g.Update(func(g *gocui.Gui) error {
					if app.state.client != snap.client {
						return nil
					}
					// Reachable is enough: a daemon start is done and a
					// stale offer or failure popup can go, even if listing
					// records fails afterwards.
					if app.state.daemonStarting || app.daemonPopupOpen() {
						app.markDaemonReady()
						app.closeStaleDaemonPopup(g)
						app.renderDirectory(g)
					}
					if app.state.dirUnsupported {
						return nil // reachable, but too old to list records
					}
					prev := app.state.dirStatus
					app.state.dirStatus = connOK
					app.state.dirLastConnected = time.Now()
					app.state.dirError = ""
					if prev != connOK {
						app.renderDirectory(g)
					}
					if prev != connOK && len(app.state.page.records) == 0 {
						app.startQuery(true)
					}
					if prev != connOK {
						// A search that failed during the outage is rerun.
						app.startNetworkSearchIfActive()
					}
					return nil
				})
				ticker.Reset(healthInterval)
				continue
			}

			// Ping failed. For OIDC connections, try a silent token refresh
			// after several consecutive failures (avoids reacting to transient
			// blips). Never wipe cached records.
			isOIDC := snap.cfg != nil && snap.cfg.OIDCIssuer != ""
			if isOIDC {
				oidcFailCount++
				if oidcFailCount >= oidcRefreshThreshold {
					if app.tryOIDCTokenRefresh(snap) {
						oidcFailCount = 0
						ticker.Reset(healthInterval)
						continue
					}
				}
			}

			app.g.Update(func(g *gocui.Gui) error {
				if app.state.client != snap.client {
					return nil
				}
				prev := app.state.dirStatus
				app.state.dirStatus = connFailed
				app.state.dirError = err.Error()
				if prev != connFailed {
					app.renderDirectory(g)
				}
				return nil
			})
			ticker.Reset(retryInterval)
			continue
		}

		if snap.cfg == nil {
			ticker.Reset(healthInterval)
			continue
		}

		// No client yet (initial connect failed) — for OIDC connections,
		// refresh the token before reconnecting so we don't reuse a stale one.
		cfg := *snap.cfg
		if cfg.OIDCIssuer != "" {
			refreshCtx, refreshCancel := context.WithTimeout(context.Background(), pingTimeout)
			token, err := dirclient.TryGetCachedToken(refreshCtx, cfg.OIDCIssuer, cfg.OIDCClientID)
			refreshCancel()
			if err != nil || token == "" {
				// No valid cached token — trigger interactive re-auth.
				app.g.Update(func(g *gocui.Gui) error {
					if !app.dirHealthCurrent(stop, cfg.ServerAddress) {
						return nil
					}
					app.state.dirStatus = connFailed
					app.state.dirError = "OIDC token expired"
					app.renderDirectory(g)
					app.stopReconnectLoop()
					go app.connectWithOIDC(snap.activeDir, app.state.dirGen)
					return nil
				})
				return
			}
			cfg.AuthToken = token
		}

		c, err := dirclient.Connect(context.Background(), cfg)
		if err != nil {
			app.g.Update(func(g *gocui.Gui) error {
				if !app.dirHealthCurrent(stop, cfg.ServerAddress) {
					return nil
				}
				prev := app.state.dirStatus
				app.state.dirStatus = connFailed
				app.state.dirError = err.Error()
				if prev != connFailed {
					app.renderDirectory(g)
				}
				return nil
			})
			ticker.Reset(retryInterval)
			continue
		}

		app.g.Update(func(g *gocui.Gui) error {
			if app.state.client != nil || !app.dirHealthCurrent(stop, cfg.ServerAddress) {
				c.Close()
				return nil
			}
			app.state.client = c
			app.state.dirStatus = connOK
			app.state.dirLastConnected = time.Now()
			app.state.dirError = ""
			if app.state.infoPopupPanel == viewDirectory {
				_ = app.closeInfoPopup(g, nil)
			}
			app.renderDirectory(g)
			app.startQuery(true)
			app.startNetworkSearchIfActive()
			return nil
		})
		ticker.Reset(healthInterval)
	}
}

// tryOIDCTokenRefresh attempts to silently refresh the OIDC token from the
// local cache and reconnect with the new token. Returns true if the refresh
// succeeded and the connection was re-established. Never wipes cached records.
func (app *Gui) tryOIDCTokenRefresh(
	snap struct {
		client    *dirclient.Client
		cfg       *dirclient.Config
		status    connStatus
		activeDir config.DirectoryEntry
	},
) bool {
	refreshCtx, refreshCancel := context.WithTimeout(context.Background(), pingTimeout)
	token, err := dirclient.TryGetCachedToken(refreshCtx, snap.cfg.OIDCIssuer, snap.cfg.OIDCClientID)
	refreshCancel()
	if err != nil || token == "" {
		return false
	}

	// If the cached token is the same one we already have, refreshing
	// won't help — the failure is not auth-related.
	if token == snap.cfg.AuthToken {
		return false
	}

	cfg := *snap.cfg
	cfg.AuthToken = token

	c, err := dirclient.Connect(context.Background(), cfg)
	if err != nil {
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	pingErr := c.Ping(ctx)
	cancel()
	if pingErr != nil {
		c.Close()
		return false
	}

	app.g.Update(func(g *gocui.Gui) error {
		if app.state.client != snap.client {
			c.Close()
			return nil
		}
		app.dismissRecordTrust(g)
		snap.client.Close()
		app.closePeers()
		app.state.client = c
		app.state.dirLastCfg = &cfg
		app.state.dirStatus = connOK
		app.state.dirLastConnected = time.Now()
		app.state.dirError = ""
		app.renderDirectory(g)
		app.startNetworkSearchIfActive()
		return nil
	})
	return true
}

// startOASFReconnectLoop starts the OASF health/reconnect loop.
func (app *Gui) startOASFReconnectLoop() {
	if app.state.oasfReconnStop != nil {
		return
	}
	stop := make(chan struct{})
	app.state.oasfReconnStop = stop
	go app.oasfHealthLoop(stop)
}

func (app *Gui) stopOASFReconnectLoop() {
	if app.state.oasfReconnStop != nil {
		close(app.state.oasfReconnStop)
		app.state.oasfReconnStop = nil
	}
}

func (app *Gui) oasfHealthLoop(stop chan struct{}) {
	interval := healthInterval
	if app.state.oasfStatus == connFailed {
		interval = retryInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}

		client := app.state.oasfClient
		if client == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
		err := client.Ping(ctx)
		cancel()

		app.g.Update(func(g *gocui.Gui) error {
			if app.state.oasfClient != client {
				return nil
			}
			prev := app.state.oasfStatus
			if err == nil {
				app.state.oasfStatus = connOK
				app.state.oasfLastConnected = time.Now()
				app.state.oasfError = ""
			} else {
				app.state.oasfStatus = connFailed
				app.state.oasfError = err.Error()
			}
			if app.state.oasfStatus != prev {
				app.renderDirectory(g)
			}
			if err == nil && prev != connOK && app.state.browse == browseNetwork {
				// Retries a taxonomy fetch that failed during the outage.
				app.startNetworkTaxonomyFetch()
				app.renderFiltersView(g)
			}
			return nil
		})

		if err == nil {
			ticker.Reset(healthInterval)
		} else {
			ticker.Reset(retryInterval)
		}
	}
}

// pingOASF does the initial OASF connectivity check and starts the health loop.
func (app *Gui) pingOASF(client *oasf.Client) {
	if client == nil {
		return
	}
	err := client.Ping(context.Background())
	app.g.Update(func(g *gocui.Gui) error {
		if app.state.oasfClient != client {
			return nil
		}
		if err == nil {
			app.state.oasfStatus = connOK
			app.state.oasfLastConnected = time.Now()
			app.state.oasfError = ""
		} else {
			app.state.oasfStatus = connFailed
			app.state.oasfError = err.Error()
		}
		app.renderDirectory(g)
		app.startOASFReconnectLoop()
		return nil
	})
}

// startQuery resets pagination and fetches the first page plus the total for
// the current filter + name-query selection. The page and its total come from
// one ListRecordSummaries call on a background goroutine; the result is
// applied on the GUI goroutine.
//
// When resetCursor is true the selection resets to the first row; when false
// the current recordCursor is preserved (clamped by rebuildRecordRows). Both
// perform the same fetch.
func (app *Gui) startQuery(resetCursor bool) {
	client := app.state.client
	if client == nil {
		return
	}
	queries := buildServerQueries(app.state.filters, app.state.filterQuery)
	pageSize := app.pageSize()
	if app.syncSelectionKey(queryKey(app.state.serverAddr, queries)) {
		app.renderStatus(app.g)
	}

	// An open trust popup stays open across the reload: rebuildRecordRows puts
	// the cursor back on its record when the pages land, and the popup closes
	// if the record is no longer listed (D53). Its record may sit on a page the
	// user loaded by scrolling, so the reload reads on until the record turns
	// up, up to the loaded depth plus one page (D56).
	depth := app.reloadDepth()
	followCID := ""
	if app.trustPopupFollowsLocalRecord() {
		followCID = app.state.recordTrust.cid
	}
	app.state.page.reset()
	app.state.page.loadedDepth = depth
	app.state.queryGen++
	app.state.page.loading = true
	if resetCursor {
		app.state.recordCursor = 0
		// Clear the previous query's rows right away. The silent
		// (resetCursor=false) refresh keeps them on screen until the new page
		// lands, so the list does not collapse under the cursor.
		app.rebuildRecordRows()
		app.renderRecordsView(app.g)
	}

	if app.state.cancelLoad != nil {
		app.state.cancelLoad()
	}
	ctx, cancel := context.WithCancel(context.Background())
	app.state.cancelLoad = cancel

	go func() {
		page, err := listUntilRecord(func(limit, offset uint32) (*dirclient.SummaryPage, error) {
			return client.ListSummaries(ctx, queries, limit, offset)
		}, pageSize, followCID, depth+pageSize)
		app.g.Update(func(g *gocui.Gui) error {
			if ctx.Err() != nil {
				return nil // superseded by a newer query
			}
			if err == nil && app.reloadMissedPopup(followCID, page) {
				app.startQuery(false) // still loading: keeps loadedDepth
				return nil
			}
			app.state.page.loading = false
			app.state.page.loadedDepth = 0 // the pages landing now are the loaded depth
			if err != nil {
				// Surface the failure in a Records popup, so it is not
				// mistaken for an empty result, and start the
				// health/reconnect loop so the connection can recover.
				app.rebuildRecordRows()
				app.state.dirStatus = connFailed
				app.state.dirError = queryErrorText(err)
				app.state.dirUnsupported = rpcUnimplemented(err)
				app.showRecordsError(g, app.state.dirError)
				app.startReconnectLoop()
				app.renderRecordsView(g)
				app.renderDirectory(g)
				return nil
			}
			app.state.page.addSummaryPage(page)
			app.maybeStartClassEntriesFetch(page.Records)
			app.rebuildRecordRows()
			app.markQueryResponded(g, resetCursor)
			app.renderRecordsView(g)
			return nil
		})
	}()
}

// reloadDepth is how many records a reload must be able to read through to
// follow an open trust popup: the records loaded by scrolling, or still on
// screen during a silent reload. A reload that supersedes another, which has
// already cleared the pages, or a delete that rebuilt the rows meanwhile,
// keeps the depth the first one recorded. Must be called on the GUI
// goroutine, before the pages are reset.
func (app *Gui) reloadDepth() int {
	d := max(len(app.state.page.records), len(app.state.recordDisplayRows))
	if app.state.page.loading {
		d = max(d, app.state.page.loadedDepth)
	}
	return d
}

// reloadMissedPopup reports whether a trust popup opened while the reload was
// in flight, on a record the reload did not read through, and the record may
// still be on a later page: the reload must start over to follow it. The new
// reload follows the popup, so it does not start over again. Must be called
// on the GUI goroutine.
func (app *Gui) reloadMissedPopup(followCID string, page *dirclient.SummaryPage) bool {
	if !app.trustPopupFollowsLocalRecord() || !page.HasMore {
		return false
	}
	cid := app.state.recordTrust.cid
	return cid != followCID && !slices.ContainsFunc(page.Records, func(r *dirclient.RecordSummary) bool {
		return r != nil && r.CID == cid
	})
}

// listUntilRecord reads the first page, then further pages while cid is set,
// not yet read, and more pages remain, until depth records are read; the last
// page asks only for what is left of depth. It returns the pages read as one
// page. A page that adds no records ends the reading, so a server that does
// not advance cannot loop.
func listUntilRecord(fetch func(limit, offset uint32) (*dirclient.SummaryPage, error), pageSize int, cid string, depth int) (*dirclient.SummaryPage, error) {
	page, err := fetch(uint32(pageSize), 0)
	if err != nil || cid == "" {
		return page, err
	}
	has := func(recs []*dirclient.RecordSummary) bool {
		return slices.ContainsFunc(recs, func(r *dirclient.RecordSummary) bool { return r != nil && r.CID == cid })
	}
	for found := has(page.Records); !found && page.HasMore && len(page.Records) > 0 && len(page.Records) < depth; {
		limit := min(pageSize, depth-len(page.Records))
		next, err := fetch(uint32(limit), uint32(len(page.Records))) //nolint:gosec // both bounded by depth
		if err != nil {
			return nil, err
		}
		page.HasMore, page.Total = next.HasMore, next.Total
		if len(next.Records) == 0 {
			break
		}
		found = has(next.Records)
		page.Records = append(page.Records, next.Records...)
	}
	return page, nil
}

// showRecordsError opens the Records info popup with a listing error. Must be
// called on the GUI goroutine.
func (app *Gui) showRecordsError(g *gocui.Gui, text string) {
	app.state.recordInfoCID = ""
	app.state.recordInfoText = text
	app.state.recordInfoError = true
	app.state.recordInfoLoading = false
	app.openInfoPopup(g, viewRecords)
}

// markQueryResponded applies the side effects of the first server response
// to a query: a response confirms the connection is healthy, so it marks the
// server connected and starts the health/reconnect loop, publish enrichment
// and the filter-values fetch, and stamps staleness. Both loops are
// idempotent (guarded against duplicate goroutines), so firing them on every
// query is safe. Must be called on the GUI goroutine.
func (app *Gui) markQueryResponded(g *gocui.Gui, resetCursor bool) {
	app.markDaemonReady()
	app.closeStaleDaemonPopup(g)
	app.state.dirStatus = connOK
	app.state.dirLastConnected = time.Now()
	app.state.dirError = ""
	// A successful listing means the server supports ListRecordSummaries,
	// e.g. after an in-place upgrade, so health pings may report it again.
	app.state.dirUnsupported = false
	if app.state.infoPopupPanel == viewDirectory {
		_ = app.closeInfoPopup(g, nil)
	}
	app.startReconnectLoop()
	app.startPublishEnrichment()
	app.startFilterValuesFetch(false)
	app.renderFiltersView(g)
	app.renderDirectory(g)
	// Only the cursor-resetting (explicit) path moves the preview; the
	// resetCursor=false path (background reconciliation) stays silent.
	if resetCursor {
		app.autoPreviewRecord(g)
	}
}

// loadNextPage fetches and appends the next page unless already loading or
// exhausted. Wired to the records-panel scroll trigger.
func (app *Gui) loadNextPage() {
	client := app.state.client
	if client == nil || app.state.page.loading || app.state.page.exhausted {
		return
	}
	queries := buildServerQueries(app.state.filters, app.state.filterQuery)
	pageSize := app.pageSize()
	offset := app.state.page.offset
	app.state.page.loading = true

	// Next-page fetches are not cancelled by cursor moves — only superseded by
	// a new startQuery (or a server switch). Chaining this fetch's cancel onto
	// cancelLoad stops a superseded fetch early; the queryGen guard below
	// drops any results already queued for the GUI goroutine.
	ctx, cancel := context.WithCancel(context.Background())
	if prev := app.state.cancelLoad; prev != nil {
		app.state.cancelLoad = func() { prev(); cancel() }
	} else {
		app.state.cancelLoad = cancel
	}
	gen := app.state.queryGen

	go func() {
		page, err := client.ListSummaries(ctx, queries, uint32(pageSize), offset)
		app.g.Update(func(g *gocui.Gui) error {
			if gen != app.state.queryGen {
				return nil // superseded by a newer query; drop these results
			}
			if ctx.Err() != nil {
				return nil // query cancelled (e.g. server switch)
			}
			app.state.page.loading = false
			if err != nil {
				// Leave the offset where it is so the next scroll retries.
				app.renderRecordsView(g)
				return nil
			}
			app.state.page.addSummaryPage(page)
			app.maybeStartClassEntriesFetch(page.Records)
			app.rebuildRecordRows()
			app.renderRecordsView(g)
			app.renderFiltersView(g)
			return nil
		})
	}()
}

// queryErrorText describes a failed record listing. A server older than dir
// v1.8.0 lacks ListRecordSummaries; say so instead of showing the raw gRPC
// error.
func queryErrorText(err error) string {
	if rpcUnimplemented(err) {
		return "server does not support ListRecordSummaries; lazydir requires dir v1.9.0 or newer"
	}
	return err.Error()
}

// pageSize returns the configured page size, defaulting defensively.
func (app *Gui) pageSize() int {
	if app.cfg.PageSize > 0 {
		return app.cfg.PageSize
	}
	return 50
}

// applyFilters re-runs the server-side query for the current selection,
// resetting the cursor to the first row.
func (app *Gui) applyFilters() { app.startQuery(true) }

// startFilterValuesFetch fetches the complete, present-only filter option
// values from the server's ListFilterValues RPC in the background and replaces
// app.state.filterValues with the result. Must be called on the GUI goroutine.
//
// Non-forced calls (the per-query trigger) are no-ops once values are loaded,
// while a fetch is in flight, or after the server reported the RPC as
// Unimplemented on the current connection, so an older server is asked once per
// connection, not per query. Other errors are treated as transient and the next
// non-forced trigger retries.
// Forced calls (refresh, delete, post-sync reconcile) always fetch: an
// in-flight fetch is cancelled and restarted so the result reflects the latest
// server state.
//
// On failure the connection status is left untouched and the Filters panel
// title shows a short notice (see applyFilterValuesResult for what happens to
// the options).
func (app *Gui) startFilterValuesFetch(force bool) {
	client := app.state.client
	if client == nil {
		return
	}
	if !force && (app.state.filterValuesLoaded || app.state.filterValuesLoading || app.state.filterValuesUnsupported) {
		return
	}
	if app.state.filterValuesCancel != nil {
		app.state.filterValuesCancel()
	}
	app.state.filterValuesLoading = true
	ctx, cancel := context.WithCancel(context.Background())
	app.state.filterValuesCancel = cancel

	go func() {
		values, err := client.ListFilterValues(ctx)

		app.g.Update(func(g *gocui.Gui) error {
			if ctx.Err() != nil {
				return nil // superseded by a newer fetch or a server switch
			}
			app.state.filterValuesLoading = false
			app.state.filterValuesCancel = nil
			cancel()
			next, loaded, failed := applyFilterValuesResult(app.state.filterValues, app.state.filterValuesLoaded, values, err)
			app.state.filterValues = next
			app.state.filterValuesLoaded = loaded
			app.state.filterValuesFailed = failed
			app.state.filterValuesUnsupported = rpcUnimplemented(err)
			if err != nil {
				app.renderFiltersView(g)
				return nil
			}
			// Resolve captions for every schema version on the server, not just
			// the ones carried by loaded pages.
			app.startClassEntriesFetchFor(values[dirclient.FilterSchemaVersion])
			app.renderFiltersView(g)
			return nil
		})
	}()
}

// applyFilterValuesResult computes the next filter-option state from a
// ListFilterValues result. On success the options are replaced and the state
// is loaded and not failed. On failure, options already loaded on this
// connection are kept (shown as stale) so a transient error after a refetch
// does not wipe the pick-lists; if nothing was ever loaded (e.g. an older
// server returning Unimplemented) the options are empty.
func applyFilterValuesResult(
	prev *filterValueAggregator, loaded bool, values map[dirclient.FilterCategory][]string, err error,
) (next *filterValueAggregator, nextLoaded, failed bool) {
	if err == nil {
		return newFilterValuesFrom(values), true, false
	}
	if loaded && prev != nil {
		return prev, true, true
	}
	return newFilterValueAggregator(), false, true
}

// rpcUnimplemented reports whether err means the server does not implement
// the called RPC (an older dir release). For ListFilterValues it is the only
// failure not retried by non-forced triggers.
func rpcUnimplemented(err error) bool {
	return err != nil && status.Code(err) == codes.Unimplemented
}

// filterValuesNotice returns the Filters panel title suffix describing a
// failed ListFilterValues fetch, or "" when the last fetch succeeded.
func filterValuesNotice(loaded, failed bool) string {
	switch {
	case !failed:
		return ""
	case loaded:
		return "  [options stale]"
	default:
		return "  [options unavailable]"
	}
}

// syncCounts returns the number of overlay entries that are syncing vs reconciling.
func (app *Gui) syncCounts() (syncing, reconciling int) {
	for _, e := range app.state.syncStatus {
		switch e.status {
		case dirclient.StatusSyncing:
			syncing++
		case dirclient.StatusReconciling:
			reconciling++
		}
	}
	return
}

// hasSyncingRecords returns true if any overlay entry is still syncing or reconciling.
func (app *Gui) hasSyncingRecords() bool {
	s, r := app.syncCounts()
	return s+r > 0
}

// clearSyncState resets all sync-related tracking fields.
func (app *Gui) clearSyncState() {
	app.state.syncID = ""
	app.state.syncCancelFunc = nil
	app.state.syncCIDs = nil
}

// clearClipboard resets all clipboard-related fields.
func (app *Gui) clearClipboard() {
	app.state.clipboard = nil
	app.state.clipboardSource = ""
	app.state.clipboardSourceURL = ""
}

// rebuildRecordRows rebuilds the flat display rows from the current page. One
// row per record, in server (recency) order; no cross-version grouping. The
// cursor is clamped to remain within the new row set.
func (app *Gui) rebuildRecordRows() {
	// Color pages appended after enrichment (and rebuilt pages) from the
	// last-known published set; overrides re-apply any pending optimistic toggle.
	if app.state.publishedCIDs != nil {
		markPublished(app.state.page.records, app.state.publishedCIDs)
		app.applyPublishOverrides(app.state.publishedCIDs)
	}
	rows := make([]recordDisplayRow, 0, len(app.state.page.records))
	for _, r := range app.state.page.records {
		rows = append(rows, recordDisplayRow{record: r})
	}
	app.state.recordDisplayRows = rows
	if app.trustPopupFollowsLocalRecord() {
		for i, r := range rows {
			if r.record != nil && r.record.CID == app.state.recordTrust.cid {
				app.state.recordCursor = i
				break
			}
		}
	}
	if max := len(rows) - 1; app.state.recordCursor > max {
		app.state.recordCursor = max
	}
	if app.state.recordCursor < 0 {
		app.state.recordCursor = 0
	}
}

// openInput shows the shared input prompt, pre-fills it with initialValue,
// focuses it, and wires confirm/cancel/change callbacks. When onChange is
// non-nil the filter is applied live (debounced) as the user types.
func (app *Gui) openInput(title, initialValue string, onConfirm func(string), onCancel func(), onChange func(string)) {
	iv, err := app.g.View(viewInput)
	if err != nil {
		return
	}

	// Save the currently focused view so we can restore it on dismiss.
	if cv := app.g.CurrentView(); cv != nil {
		app.state.prevView = cv.Name()
	}

	app.state.inputVisible = true
	app.state.inputTitle = title
	app.state.onInputConfirm = onConfirm
	app.state.onInputCancel = onCancel
	app.state.onInputChange = onChange

	if onChange != nil {
		iv.Editor = &liveInputEditor{gui: app}
	} else {
		iv.Editor = gocui.DefaultEditor
	}

	iv.Title = title
	iv.Visible = true
	iv.Clear()
	iv.TextArea.Clear()
	iv.TextArea.TypeString(initialValue)
	iv.RenderTextArea()

	_, _ = app.g.SetCurrentView(viewInput)
	app.setFocusColors(app.g, viewInput)
}

// closeInput hides the input prompt and restores focus to the previous view.
func (app *Gui) closeInput() {
	if app.state.inputDebounce != nil {
		app.state.inputDebounce.Stop()
		app.state.inputDebounce = nil
	}
	app.state.onInputChange = nil

	iv, err := app.g.View(viewInput)
	if err != nil {
		return
	}
	iv.Visible = false
	iv.Editor = nil
	app.state.inputVisible = false

	target := app.state.prevView
	if target == "" {
		target = viewRecords
	}
	app.state.prevView = ""
	_ = app.focusTo(app.g, target)
}

// liveInputEditor wraps the default text-area editor and schedules a
// debounced onChange callback whenever the content changes.
type liveInputEditor struct {
	gui *Gui
}

func (e *liveInputEditor) Edit(v *gocui.View, key gocui.Key, ch rune, mod gocui.Modifier) bool {
	before := v.TextArea.GetContent()
	ret := gocui.DefaultEditor.Edit(v, key, ch, mod)
	if v.TextArea.GetContent() != before {
		e.gui.scheduleInputChange()
	}
	return ret
}

const defaultInputDebounceDelay = 150

// maybeStartClassEntriesFetch kicks off a background taxonomy fetch for
// skills/domains/modules for every OASF schema version present in the given
// summaries that has not already been fetched. Records can span multiple
// schema versions, so each distinct version needs its own taxonomy to resolve
// captions for values that only exist in that version.
//
// It must be called on the GUI goroutine so access to classEntriesVers is safe.
func (app *Gui) maybeStartClassEntriesFetch(summaries []*dirclient.RecordSummary) {
	app.startClassEntriesFetchFor(distinctNewSchemaVersions(summaries, app.state.classEntriesVers))
}

// startClassEntriesFetchFor kicks off a background taxonomy fetch for each
// given OASF schema version that is non-empty and not already fetched (or in
// flight). Must be called on the GUI goroutine.
func (app *Gui) startClassEntriesFetchFor(versions []string) {
	for _, v := range versions {
		if v == "" || app.state.classEntriesVers[v] {
			continue
		}
		if app.state.classEntriesVers == nil {
			app.state.classEntriesVers = map[string]bool{}
		}
		app.state.classEntriesVers[v] = true
		go app.fetchClassEntries(v)
	}
}

// distinctNewSchemaVersions returns the non-empty schema versions present in
// summaries that are absent from the fetched set, each listed once.
func distinctNewSchemaVersions(summaries []*dirclient.RecordSummary, fetched map[string]bool) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range summaries {
		v := r.SchemaVersion
		if v == "" || seen[v] || fetched[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// mergeClassEntries folds src into dst, keeping entries already present in dst.
// Captions for a given taxonomy name are stable across versions, so the first
// version that supplies a name wins and later versions only fill in the gaps.
func mergeClassEntries(dst, src map[string]oasf.ClassEntry) map[string]oasf.ClassEntry {
	if dst == nil {
		dst = make(map[string]oasf.ClassEntry, len(src))
	}
	for k, v := range src {
		if _, ok := dst[k]; !ok {
			dst[k] = v
		}
	}
	return dst
}

// fetchClassEntries fetches the full OASF taxonomy for all three class types
// (skills, domains, modules) and stores the flattened entries in app state.
// On any failure it clears the version from classEntriesVers so a later record
// batch carrying that version re-attempts the fetch, rather than leaving its
// captions permanently unresolved after a transient error.
func (app *Gui) fetchClassEntries(schemaVersion string) {
	client := app.state.oasfClient
	if client == nil {
		app.forgetClassEntriesVersion(schemaVersion)
		return
	}
	ctx := context.Background()

	failed := false
	for _, ct := range []oasf.ClassType{oasf.ClassTypeSkill, oasf.ClassTypeDomain, oasf.ClassTypeModule} {
		entries, err := client.FetchAll(ctx, ct, schemaVersion)
		if err != nil {
			failed = true
			continue
		}
		ct := ct
		app.g.Update(func(g *gocui.Gui) error {
			if app.state.classEntries == nil {
				app.state.classEntries = map[oasf.ClassType]map[string]oasf.ClassEntry{}
			}
			app.state.classEntries[ct] = mergeClassEntries(app.state.classEntries[ct], entries)
			app.renderFiltersView(g)
			app.refreshPreviewTree(g)
			return nil
		})
	}

	if failed {
		app.forgetClassEntriesVersion(schemaVersion)
	}
}

// forgetClassEntriesVersion clears a schema version from the fetched set so the
// next record batch that carries it triggers another taxonomy fetch. It runs on
// the GUI goroutine to keep classEntriesVers accessed from a single goroutine.
func (app *Gui) forgetClassEntriesVersion(schemaVersion string) {
	app.g.Update(func(g *gocui.Gui) error {
		delete(app.state.classEntriesVers, schemaVersion)
		return nil
	})
}

// startNetworkTaxonomyFetch loads, in the background, the OASF version list
// (once per OASF client) and then the taxonomy trees of every active version
// not yet fetched or in flight. Results land on the GUI goroutine and are
// dropped when the OASF client has changed meanwhile. Must be called on the GUI
// goroutine.
func (app *Gui) startNetworkTaxonomyFetch() {
	client := app.state.oasfClient
	if client == nil {
		return
	}
	if app.state.netVersions == nil {
		if app.state.netVersionsLoading {
			return
		}
		app.state.netVersionsLoading = true
		app.state.netTaxonomyFailed = false
		go app.fetchNetworkVersions(client)
		return
	}
	for _, v := range app.activeNetVersions() {
		if app.state.netTaxonomyVers[v] {
			continue
		}
		if app.state.netTaxonomyVers == nil {
			app.state.netTaxonomyVers = map[string]bool{}
		}
		app.state.netTaxonomyVers[v] = true
		app.state.netTaxonomyFailed = false
		go app.fetchNetworkTaxonomy(client, v)
	}
}

func (app *Gui) fetchNetworkVersions(client *oasf.Client) {
	versions, def, err := client.SchemaVersions(context.Background())
	app.g.Update(func(g *gocui.Gui) error {
		if app.state.oasfClient != client {
			return nil
		}
		app.state.netVersionsLoading = false
		if err != nil {
			app.state.netTaxonomyFailed = true
			app.renderFiltersView(g)
			return nil
		}
		if versions == nil {
			versions = []string{}
		}
		app.state.netVersions = versions
		app.state.netDefaultVersion = def
		app.startNetworkTaxonomyFetch()
		app.renderFiltersView(g)
		return nil
	})
}

// fetchNetworkTaxonomy fetches the skill, domain and module trees of one OASF
// version. On failure the version is forgotten so the next trigger retries it.
func (app *Gui) fetchNetworkTaxonomy(client *oasf.Client, version string) {
	trees := map[oasf.ClassType][]oasf.TreeNode{}
	var fetchErr error
	for _, ct := range []oasf.ClassType{oasf.ClassTypeSkill, oasf.ClassTypeDomain, oasf.ClassTypeModule} {
		tree, err := client.FetchTree(context.Background(), ct, version)
		if err != nil {
			fetchErr = err
			break
		}
		trees[ct] = tree
	}
	app.g.Update(func(g *gocui.Gui) error {
		if app.state.oasfClient != client {
			return nil
		}
		if fetchErr != nil {
			delete(app.state.netTaxonomyVers, version)
			app.state.netTaxonomyFailed = true
		} else {
			if app.state.netTaxonomy == nil {
				app.state.netTaxonomy = map[string]map[oasf.ClassType][]oasf.TreeNode{}
			}
			app.state.netTaxonomy[version] = trees
		}
		app.renderFiltersView(g)
		return nil
	})
}

// scheduleInputChange resets the debounce timer so the onChange callback
// fires inputDebounceDelay after the last keystroke.
func (app *Gui) scheduleInputChange() {
	if app.state.inputDebounce != nil {
		app.state.inputDebounce.Stop()
	}
	delay := app.cfg.InputDebounceDelay
	if delay <= 0 {
		delay = defaultInputDebounceDelay
	}
	app.state.inputDebounce = time.AfterFunc(time.Duration(delay)*time.Millisecond, func() {
		app.g.Update(func(g *gocui.Gui) error {
			if app.state.onInputChange == nil {
				return nil
			}
			iv, err := g.View(viewInput)
			if err != nil {
				return nil
			}
			app.state.onInputChange(strings.TrimSpace(iv.TextArea.GetContent()))
			return nil
		})
	})
}
