// Copyright AGNTCY Contributors (https://github.com/agntcy)
// SPDX-License-Identifier: Apache-2.0

package gui

import (
	"context"
	"net"
	"testing"

	corev1 "github.com/agntcy/dir/api/core/v1"
	storev1 "github.com/agntcy/dir/api/store/v1"
	"github.com/agntcy/lazydir/internal/dirclient"
	"github.com/jesseduffield/gocui"
	"google.golang.org/grpc"
)

// blockingPull serves one record per Pull stream and holds the reply until
// release is closed, so a test can switch servers while the pull is in flight.
type blockingPull struct {
	storev1.UnimplementedStoreServiceServer
	started chan struct{}
	release chan struct{}
}

func (s *blockingPull) Pull(stream storev1.StoreService_PullServer) error {
	if _, err := stream.Recv(); err != nil {
		return err
	}
	close(s.started)
	<-s.release
	return stream.Send(&corev1.Record{})
}

func startBlockingPull(t *testing.T) (string, *blockingPull) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	store := &blockingPull{started: make(chan struct{}), release: make(chan struct{})}
	storev1.RegisterStoreServiceServer(srv, store)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String(), store
}

// TestApplyPreviewResult_DropsAfterServerSwitch checks a pull result whose
// selection is no longer current is not rendered, while a current one is.
func TestApplyPreviewResult_DropsAfterServerSwitch(t *testing.T) {
	const (
		subtitle = "rec"
		jsonBody = `{"a":1}`
	)
	app := &Gui{}
	app.state.browse = browseLocal
	app.state.client = &dirclient.Client{}
	app.state.previewContent = testPreviewBefore
	app.state.previewSubtitle = testPreviewBefore

	dc, ok := app.newDirCall()
	if !ok {
		t.Fatal("no client bound to the selection")
	}
	app.state.dirGen++ // connectToDirectory: a server switch

	if app.applyPreviewResult(dc, browseLocal, subtitle, jsonBody, nil) {
		t.Error("a result from before the server switch still applied")
	}
	if app.state.previewContent != testPreviewBefore || app.state.previewSubtitle != testPreviewBefore {
		t.Errorf("preview = %q / %q, want unchanged", app.state.previewSubtitle, app.state.previewContent)
	}

	// The same result for the current selection renders.
	cur, _ := app.newDirCall()
	if !app.applyPreviewResult(cur, browseLocal, subtitle, jsonBody, nil) {
		t.Fatal("current result not rendered")
	}
	if app.state.previewSubtitle != subtitle || app.state.previewTree == nil {
		t.Errorf("subtitle %q tree %v; want record JSON", app.state.previewSubtitle, app.state.previewTree)
	}
}

// TestPullRecord_NoSharedClientRead runs a pull against a slow server while the
// GUI goroutine switches servers. Under -race it catches a pull goroutine that
// reads app.state.client instead of the client captured with its dirCall.
func TestPullRecord_NoSharedClientRead(t *testing.T) {
	addr, store := startBlockingPull(t)
	client, err := dirclient.Connect(context.Background(), dirclient.Config{
		ServerAddress: addr,
		AuthMode:      authModeInsecure,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	g, err := gocui.NewGui(gocui.NewGuiOpts{OutputMode: gocui.OutputTrue, Headless: true, Width: 80, Height: 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)

	app := &Gui{g: g, theme: defaultTheme}
	app.state.browse = browseLocal
	app.state.client = client
	app.state.dirGen = 1

	dc, ok := app.newDirCall()
	if !ok {
		t.Fatal("no client bound to the selection")
	}

	done := make(chan struct{})
	go func() {
		app.pullRecord(dc, browseLocal, "rec", "cid-1")
		close(done)
	}()

	// A server switch on the GUI goroutine while the pull is in flight.
	app.state.dirGen++
	app.state.client = nil
	close(store.release)
	<-done
}
