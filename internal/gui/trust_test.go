// Copyright AGNTCY Contributors (https://github.com/agntcy)
// SPDX-License-Identifier: Apache-2.0

package gui

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	securityv1 "github.com/agntcy/dir/api/security/v1"
	"github.com/agntcy/lazydir/internal/dirclient"
	"github.com/jesseduffield/gocui"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// trustCID and scannerMCP are the record and scanner the trust tests use.
const (
	trustCID      = "bafytrust"
	scannerMCP    = "mcp"
	sevLow        = "low"
	trustPeer     = "12D3KooWpeer"
	trustPeerAddr = "trustpeer:8888"
	syncBoom      = "sync boom"
	otherCID      = "bafyother"
)

// testKey is a P-256 public key as the server sends it (PEM) and its
// expected fingerprint.
var testKeyPEM, testKeyFP = pemKey(mustECDSA())

func mustECDSA() crypto.PublicKey {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		panic(err)
	}
	return k.Public()
}

// pemKey returns pub PEM-encoded and the fingerprint keyFingerprint must give.
func pemKey(pub crypto.PublicKey) (pemText, fingerprint string) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(der)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

// loadedTrust is a recordTrust with every section loaded: one OIDC and one
// key signer, a safe MCP scan, a verified owner claim and some metadata.
func loadedTrust() *recordTrust {
	rt := newRecordTrust(trustCID, nil)
	rt.sigs = section[*dirclient.SignatureStatus]{val: &dirclient.SignatureStatus{Success: true, Signers: []dirclient.Signer{
		{Kind: dirclient.SignerOIDC, Issuer: "https://github.com/login/oauth", Subject: "alice@example.com"},
		{Kind: dirclient.SignerKey, Algorithm: "ecdsa-p256", PublicKey: testKeyPEM},
	}}}
	rt.scans = section[dirclient.ScanResult]{val: dirclient.ScanResult{Complete: true, Reports: []dirclient.ScanReport{
		{Scanner: scannerMCP, Version: "0.4.2", Safe: true, MaxSeverity: "info", ScannedAt: "2026-11-01T10:00:00Z"},
	}}}
	rt.ident = section[*dirclient.IdentityStatus]{val: &dirclient.IdentityStatus{
		Owner: &dirclient.ClaimCheck{Subject: "https://example.com", State: dirclient.ClaimVerified, VerifiedAt: time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)},
	}}
	rt.info = section[*dirclient.RecordInfo]{val: &dirclient.RecordInfo{CID: trustCID, SchemaVersion: "1.0.0"}}
	return rt
}

func plainTrust(rt *recordTrust) string { return stripANSI(formatRecordTrust(rt, defaultTheme)) }

// summaryOf is the summary line formatRecordTrust shows for rt.
func summaryOf(rt *recordTrust) trustSummary {
	s, _ := trustSummaryOf(rt, defaultTheme)
	return s
}

func TestTrustSummaryOf(t *testing.T) {
	t.Parallel()

	if got := summaryOf(newRecordTrust(trustCID, nil)); got != (trustSummary{}) {
		t.Errorf("loading = %+v, want all unknown", got)
	}
	if got := summaryOf(loadedTrust()); got != (trustSummary{triYes, triYes, triYes}) {
		t.Errorf("loaded = %+v, want all yes", got)
	}

	rt := loadedTrust()
	rt.sigs.val.Success = false
	rt.ident.val.Owner.State = dirclient.ClaimFailed
	rt.scans.val = dirclient.ScanResult{Complete: true}
	if got := summaryOf(rt); got != (trustSummary{triNo, triNo, triUnknown}) {
		t.Errorf("unverified = %+v, want no/no/unknown", got)
	}

	rt = loadedTrust()
	rt.sigs.err = errors.New("boom")
	rt.ident.val.Owner = nil
	if got := summaryOf(rt); got.trusted != triUnknown || got.verified != triNo {
		t.Errorf("failed sigs, no owner = %+v, want unknown trusted, unverified", got)
	}

	rt = loadedTrust()
	rt.ident.val.Owner.State = dirclient.ClaimUnknown
	if got := summaryOf(rt); got.verified != triNo {
		t.Errorf("owner claim not checked = %+v, want unverified", got)
	}

	rt = loadedTrust()
	rt.ident = section[*dirclient.IdentityStatus]{err: errors.New("boom")}
	if got := summaryOf(rt); got.verified != triUnknown {
		t.Errorf("failed identity = %+v, want unknown verified", got)
	}
}

func TestTrustSummaryOf_NotFoundSkipsListing(t *testing.T) {
	t.Parallel()

	// A server that no longer has the record says NotFound: the listing's
	// marks describe a record that is gone, so they do not fill in.
	// Identity status is where Directory says NotFound; the scan lookup only
	// sees an empty referrer response. Every listed mark stays out.
	notFound := fmt.Errorf("identity status: %w", status.Error(codes.NotFound, "no such record"))
	rt := newRecordTrust(trustCID, &dirclient.RecordSummary{Trusted: true, Verified: true, Scan: dirclient.ScanSafe})
	rt.ident = section[*dirclient.IdentityStatus]{err: notFound}
	rt.sigs = section[*dirclient.SignatureStatus]{err: errors.New("boom")}
	rt.scans = section[dirclient.ScanResult]{err: errors.New("pulling scan reports: server could not list referrers")}
	if got := summaryOf(rt); got != (trustSummary{}) {
		t.Errorf("NotFound = %+v, want all unknown", got)
	}
	// A listed unsafe verdict still stands for a gone record.
	rt.summary.Scan = dirclient.ScanUnsafe
	if got := summaryOf(rt); got.safe != triNo {
		t.Errorf("gone record listed unsafe: safe = %v, want ✗", got.safe)
	}
	// A metadata Pull NotFound alone does not mean the record is gone.
	rt.summary.Scan = dirclient.ScanSafe
	rt.ident.err = errors.New("boom")
	rt.info = section[*dirclient.RecordInfo]{err: fmt.Errorf("pull: %w", status.Error(codes.NotFound, "blob"))}
	if got := summaryOf(rt); got != (trustSummary{triYes, triYes, triYes}) {
		t.Errorf("other errors = %+v, want the listing's marks", got)
	}
}

func TestFormatTrustLine(t *testing.T) {
	t.Parallel()

	tests := []struct {
		s    trustSummary
		want string
	}{
		{trustSummary{}, "? Trusted   ? Verified   ? Safe"},
		{trustSummary{triYes, triYes, triYes}, "✓ Trusted   ✓ Verified   ✓ Safe"},
		{trustSummary{triNo, triNo, triNo}, "✗ Trusted   ✗ Verified   ✗ Safe"},
	}
	for _, tt := range tests {
		raw := formatTrustLine(tt.s, defaultTheme)
		if got := stripANSI(raw); got != tt.want {
			t.Errorf("trust line = %q, want %q", got, tt.want)
		}
		if !strings.Contains(raw, defaultTheme.Color5+"Trusted"+defaultTheme.Reset) {
			t.Errorf("Trusted label not in Color5: %q", raw)
		}
	}
	raw := formatTrustLine(trustSummary{triYes, triNo, triUnknown}, defaultTheme)
	for _, want := range []string{defaultTheme.Color9 + markYes, defaultTheme.Color6 + markNo, defaultTheme.Color10 + markUnknown} {
		if !strings.Contains(raw, want) {
			t.Errorf("trust line %q lacks %q", raw, want)
		}
	}
}

func TestSummaryFromRecord(t *testing.T) {
	t.Parallel()

	if got := summaryFromRecord(&dirclient.RecordSummary{}); got != (trustSummary{triNo, triNo, triUnknown}) {
		t.Errorf("empty = %+v", got)
	}
	got := summaryFromRecord(&dirclient.RecordSummary{Trusted: true, Verified: true, Scan: dirclient.ScanUnsafe})
	if got != (trustSummary{triYes, triYes, triNo}) {
		t.Errorf("trusted unsafe = %+v", got)
	}
}

func TestFormatRecordTrust_Order(t *testing.T) {
	t.Parallel()

	got := plainTrust(loadedTrust())
	last := -1
	for _, h := range []string{"Trusted", "Signatures", "Scans", "Identity & ownership", "Metadata"} {
		i := strings.Index(got, h)
		if i <= last {
			t.Fatalf("%q out of order in:\n%s", h, got)
		}
		last = i
	}
	if !strings.Contains(got, "Schema version: 1.0.0") {
		t.Errorf("metadata missing:\n%s", got)
	}
}

func TestFormatRecordTrust_Loading(t *testing.T) {
	t.Parallel()

	got := plainTrust(newRecordTrust(trustCID, nil))
	for _, h := range []string{"Signatures", "Scans", "Identity & ownership", "Metadata"} {
		if !strings.Contains(got, h+"\n"+indent1+"loading…") {
			t.Errorf("%s not loading in:\n%s", h, got)
		}
	}
}

func TestFormatSignatures(t *testing.T) {
	t.Parallel()

	got := plainTrust(loadedTrust())
	for _, want := range []string{"2 verified signers", "https://github.com/login/oauth", "alice@example.com", "key   ecdsa-p256  " + testKeyFP + "\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("signatures lack %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "BEGIN PUBLIC KEY") || strings.Contains(got, "-----") {
		t.Errorf("raw PEM shown:\n%s", got)
	}

	rt := loadedTrust()
	rt.sigs.val = &dirclient.SignatureStatus{Error: "no signatures"}
	if got := plainTrust(rt); !strings.Contains(got, "Signatures\n"+indent1+"no signatures") {
		t.Errorf("failed verify:\n%s", got)
	}
	rt.sigs.val = &dirclient.SignatureStatus{}
	if got := plainTrust(rt); !strings.Contains(got, "Signatures\n"+indent1+"no verified signatures") {
		t.Errorf("unsigned:\n%s", got)
	}
	// The empty state is a muted note, not an error.
	if raw := formatRecordTrust(rt, defaultTheme); !strings.Contains(raw, defaultTheme.Color10+"no verified signatures") {
		t.Errorf("empty signatures not muted: %q", raw)
	}
}

func TestFormatScans(t *testing.T) {
	t.Parallel()

	got := plainTrust(loadedTrust())
	if !strings.Contains(got, "Scans\n"+indent1+"safe\n") {
		t.Errorf("verdict not safe:\n%s", got)
	}
	for _, want := range []string{"mcp", "0.4.2", "2026-11-01T10:00:00Z"} {
		if !strings.Contains(got, want) {
			t.Errorf("scan line lacks %q:\n%s", want, got)
		}
	}

	rt := loadedTrust()
	rt.scans.val.Reports = append(rt.scans.val.Reports, dirclient.ScanReport{Scanner: "skill", Safe: false, MaxSeverity: "high", Findings: []dirclient.Finding{
		{RuleID: "R1", Severity: "high", Message: "shell exec", Location: "tool.py:3"},
		{RuleID: "R2", Severity: sevLow, Message: "verbose"},
	}})
	got = plainTrust(rt)
	if !strings.Contains(got, "Scans\n"+indent1+"unsafe\n") {
		t.Errorf("verdict not unsafe:\n%s", got)
	}
	if !strings.Contains(got, "high R1 shell exec (tool.py:3)") || !strings.Contains(got, "low R2 verbose\n") {
		t.Errorf("findings missing:\n%s", got)
	}

	rt.scans.val = dirclient.ScanResult{Complete: true}
	if got := plainTrust(rt); !strings.Contains(got, "Scans\n"+indent1+"not scanned\n") {
		t.Errorf("no reports:\n%s", got)
	}
}

func TestFormatScans_CapsFindings(t *testing.T) {
	t.Parallel()

	var findings []dirclient.Finding
	for i := range 25 {
		findings = append(findings, dirclient.Finding{RuleID: fmt.Sprintf("R%02d", i), Severity: sevLow, Message: "m"})
	}
	rt := loadedTrust()
	rt.scans.val = dirclient.ScanResult{Complete: true, Reports: []dirclient.ScanReport{{Scanner: scannerMCP, Findings: findings}}}
	got := plainTrust(rt)
	if n := strings.Count(got, "low R"); n != maxFindingsPerReport {
		t.Errorf("%d finding lines, want %d", n, maxFindingsPerReport)
	}
	if !strings.Contains(got, "… 5 more") {
		t.Errorf("no overflow line:\n%s", got)
	}
}

func TestFormatIdentity(t *testing.T) {
	t.Parallel()

	got := plainTrust(loadedTrust())
	if !strings.Contains(got, "owner") || !strings.Contains(got, "https://example.com  verified  2026-11-02") {
		t.Errorf("owner claim:\n%s", got)
	}
	if !strings.Contains(got, "identity  no claim verified yet") {
		t.Errorf("identity claim:\n%s", got)
	}

	rt := loadedTrust()
	rt.ident.val.Owner = &dirclient.ClaimCheck{Subject: "https://example.com", State: dirclient.ClaimFailed, Error: "dns txt missing"}
	if got := plainTrust(rt); !strings.Contains(got, "failed") || !strings.Contains(got, "dns txt missing") {
		t.Errorf("failed claim:\n%s", got)
	}
}

func TestFormatRecordTrust_Unsupported(t *testing.T) {
	t.Parallel()

	rt := loadedTrust()
	rt.ident = section[*dirclient.IdentityStatus]{err: status.Error(codes.Unimplemented, "")}
	if got := plainTrust(rt); !strings.Contains(got, "Identity & ownership\n"+indent1+"not supported by this server") {
		t.Errorf("unsupported:\n%s", got)
	}
	if e := rt.errorText(); e != "" {
		t.Errorf("errorText = %q, want empty", e)
	}
}

func TestFormatRecordTrust_SectionError(t *testing.T) {
	t.Parallel()

	rt := loadedTrust()
	rt.scans = section[dirclient.ScanResult]{err: errors.New("boom")}
	got := plainTrust(rt)
	if !strings.Contains(got, "Scans\n"+indent1+"boom") {
		t.Errorf("scan error:\n%s", got)
	}
	if !strings.Contains(got, "2 verified signers") || !strings.Contains(got, "Schema version: 1.0.0") {
		t.Errorf("other sections hidden:\n%s", got)
	}
	if e := rt.errorText(); e != "Scans: boom" {
		t.Errorf("errorText = %q", e)
	}
}

func TestApplyTrust_DropsStale(t *testing.T) {
	t.Parallel()

	app := &Gui{}
	rtA, rtB := newRecordTrust("a", nil), newRecordTrust("b", nil)
	app.state.recordTrust = rtB
	v := &dirclient.SignatureStatus{Success: true}

	if app.applyTrustSigs(rtA, v, nil) {
		t.Error("stale result applied")
	}
	if !rtA.sigs.loading || !rtB.sigs.loading {
		t.Error("stale result changed a section")
	}
	if !app.applyTrustSigs(rtB, v, nil) {
		t.Error("current result dropped")
	}
	if rtB.sigs.loading || rtB.sigs.val != v {
		t.Errorf("sigs = %+v", rtB.sigs)
	}
}

func TestRecordInfoBody_Trust(t *testing.T) {
	t.Parallel()

	app := &Gui{theme: defaultTheme}
	rt := loadedTrust()
	app.state.recordInfoCID = trustCID
	app.state.recordTrust = rt
	got, isErr := app.recordInfoBody("loading")
	if got != formatRecordTrust(rt, defaultTheme) || isErr {
		t.Errorf("body = %q, %v", got, isErr)
	}

	rt.scans = section[dirclient.ScanResult]{err: errors.New("boom")}
	if _, isErr := app.recordInfoBody("loading"); !isErr {
		t.Error("section error not reported")
	}
}

func TestFormatRecordTrust_PeerLabel(t *testing.T) {
	t.Parallel()

	r := dirclient.NetworkResult{CID: trustCID, PeerID: trustPeer, DirAddr: trustPeerAddr}
	rt := loadedTrust()
	rt.header = networkInfoText(r, defaultTheme, "")
	rt.peer = r.PeerID
	got := plainTrust(rt)
	first, _, _ := strings.Cut(got, "\n")
	if !strings.HasPrefix(first, "✓ Trusted") || !strings.HasSuffix(first, "(reported by peer 12D3KooWpeer, not verified here)") {
		t.Errorf("summary line lacks the peer label: %q", first)
	}
	if n := strings.Count(got, "reported by peer"); n != 1 {
		t.Errorf("peer label shown %d times, want 1:\n%s", n, got)
	}
	if raw := formatRecordTrust(rt, defaultTheme); !strings.Contains(raw, defaultTheme.Color2+"(reported by peer") {
		t.Errorf("peer label not in the accent color: %q", raw)
	}
	if strings.Index(got, "Signatures") < strings.Index(got, "CID") {
		t.Errorf("want summary, header, sections in order:\n%s", got)
	}

	rt.peer = ""
	if strings.Contains(plainTrust(rt), "reported by peer") {
		t.Error("label shown for a record from this node")
	}
}

func TestFormatRecordTrust_PeerAllFailed(t *testing.T) {
	t.Parallel()

	rt := newRecordTrust(trustCID, nil)
	rt.header = "CID      " + trustCID
	rt.peer = trustPeer
	fail := errors.New("unauthenticated")
	rt.sigs = section[*dirclient.SignatureStatus]{err: fail}
	rt.scans = section[dirclient.ScanResult]{err: fail}
	rt.ident = section[*dirclient.IdentityStatus]{err: fail}
	rt.info = section[*dirclient.RecordInfo]{err: fail}

	got := plainTrust(rt)
	if !strings.HasPrefix(got, "? Trusted   ? Verified   ? Safe") {
		t.Errorf("summary not all unknown:\n%s", got)
	}
	if !strings.Contains(got, "CID      "+trustCID) || !strings.Contains(got, "reported by peer 12D3KooWpeer") {
		t.Errorf("header or label missing:\n%s", got)
	}
	if n := strings.Count(got, indent1+"unauthenticated"); n != 4 {
		t.Errorf("%d section errors, want 4:\n%s", n, got)
	}
	if n := len(strings.Split(rt.errorText(), "\n")); n != 4 {
		t.Errorf("errorText has %d lines, want 4: %q", n, rt.errorText())
	}
}

func TestFormatRecordTrust_NoAddr(t *testing.T) {
	t.Parallel()

	r := dirclient.NetworkResult{CID: trustCID, PeerID: trustPeer}
	rt := newRecordTrust(trustCID, nil)
	rt.header = networkInfoText(r, defaultTheme, netStateNoAddress)
	rt.noFetch = true

	got := plainTrust(rt)
	if !strings.HasPrefix(got, "? Trusted   ? Verified   ? Safe") || !strings.Contains(got, noticeNoDirAddr) {
		t.Errorf("no-address popup:\n%s", got)
	}
	if strings.Contains(got, "Signatures") || strings.Contains(got, "loading…") {
		t.Errorf("sections rendered without a source:\n%s", got)
	}
}

func TestNetworkTrustFromRow(t *testing.T) {
	t.Parallel()

	row := dirclient.NetworkResult{CID: trustCID, PeerID: trustPeer, DirAddr: trustPeerAddr}
	peerErr := errors.New("dial peer")
	failed := netSyncEntry{status: netFailed, err: syncBoom}

	// failed + address, peerFor error: Color6 header prefix, origin peer, four section errors
	rt := networkTrustFromRow(row, failed, defaultTheme, peerErr)
	if rt.syncErr != syncBoom || !strings.HasPrefix(rt.header, defaultTheme.Color6+syncBoom) {
		t.Errorf("failed header: syncErr=%q header=%q", rt.syncErr, rt.header)
	}
	if rt.peer != trustPeer || rt.noFetch || !errors.Is(rt.sigs.err, peerErr) || !errors.Is(rt.scans.err, peerErr) || !errors.Is(rt.ident.err, peerErr) || !errors.Is(rt.info.err, peerErr) {
		t.Errorf("want origin peer with peerFor on all sections: peer=%q noFetch=%v sigs=%v", rt.peer, rt.noFetch, rt.sigs.err)
	}
	app := &Gui{theme: defaultTheme}
	app.state.recordInfoCID, app.state.recordTrust = rt.cid, rt
	if _, isErr := app.recordInfoBody("loading"); !isErr {
		t.Error("failed row must set isErr")
	}
	if et := rt.errorText(); !strings.HasPrefix(et, syncBoom) || !strings.Contains(et, peerErr.Error()) {
		t.Errorf("errorText = %q, want sync boom then section errors", et)
	}

	// failed + address, peerFor ok: syncErr alone still sets isErr
	rt = networkTrustFromRow(row, failed, defaultTheme, nil)
	if rt.syncErr != syncBoom || rt.peer != trustPeer || rt.sigs.err != nil || rt.noFetch {
		t.Errorf("failed without peerErr: %+v", rt)
	}
	app.state.recordTrust = rt
	if _, isErr := app.recordInfoBody("loading"); !isErr {
		t.Error("syncErr must set isErr")
	}
	if et := rt.errorText(); et != syncBoom {
		t.Errorf("errorText = %q, want only sync boom", et)
	}

	// unsynced, no address: noFetch, no fetch, no error
	rt = networkTrustFromRow(dirclient.NetworkResult{CID: trustCID, PeerID: trustPeer}, netSyncEntry{}, defaultTheme, peerErr)
	if !rt.noFetch || rt.peer != "" || rt.syncErr != "" || rt.sigs.err != nil {
		t.Errorf("no-addr: noFetch=%v peer=%q syncErr=%q sigs=%v", rt.noFetch, rt.peer, rt.syncErr, rt.sigs.err)
	}
	app.state.recordTrust = rt
	if _, isErr := app.recordInfoBody("loading"); isErr {
		t.Error("no-addr must not set isErr")
	}

	// synced: origin node, no error prefix, fetch left to the caller
	rt = networkTrustFromRow(row, netSyncEntry{status: netSynced}, defaultTheme, peerErr)
	if rt.peer != "" || rt.noFetch || rt.syncErr != "" || strings.Contains(rt.header, syncBoom) || rt.sigs.err != nil {
		t.Errorf("synced: peer=%q noFetch=%v syncErr=%q header=%q", rt.peer, rt.noFetch, rt.syncErr, rt.header)
	}
}

func TestNetRecordToggleInfo_NoClient(t *testing.T) {
	t.Parallel()

	app := &Gui{theme: defaultTheme}
	app.state.net.results = []dirclient.NetworkResult{{CID: trustCID, PeerID: trustPeer, DirAddr: trustPeerAddr}}
	app.state.recordInfoCID = otherCID
	if err := app.netRecordToggleInfo(nil, nil); err != nil {
		t.Fatalf("netRecordToggleInfo: %v", err)
	}
	if app.state.recordInfoCID != otherCID || app.state.recordTrust != nil {
		t.Errorf("nil client must not open info: cid=%q rt=%v", app.state.recordInfoCID, app.state.recordTrust)
	}
}

func TestFormatSignatures_PartialFailure(t *testing.T) {
	t.Parallel()

	rt := loadedTrust()
	rt.sigs.val.Error = "one signature failed"
	raw := formatRecordTrust(rt, defaultTheme)
	if !strings.Contains(stripANSI(raw), "2 verified signers\n"+indent1+"one signature failed") {
		t.Errorf("partial failure message missing:\n%s", stripANSI(raw))
	}
	if !strings.Contains(raw, defaultTheme.Color6+"one signature failed") {
		t.Errorf("partial failure message not red: %q", raw)
	}
}

func TestFormatSignatures_OddShapes(t *testing.T) {
	t.Parallel()

	oidc := dirclient.Signer{Kind: dirclient.SignerOIDC, Issuer: "iss", Subject: "sub"}
	tests := []struct {
		name string
		val  *dirclient.SignatureStatus
		want string
	}{
		// Failed with signers and no message: say so above the signers.
		{"failed, signers, no message", &dirclient.SignatureStatus{Signers: []dirclient.Signer{oidc}}, "Signatures\n" + indent1 + "verification failed\n" + indent1 + "oidc  iss\n" + indent1 + "      sub"},
		// Verified with an empty list: the server's contradiction stays visible.
		{"verified, no signers", &dirclient.SignatureStatus{Success: true}, "Signatures\n" + indent1 + "0 verified signers\n"},
		// A zero Signer is unknown, not a blank OIDC signer.
		{"zero signer", &dirclient.SignatureStatus{Success: true, Signers: []dirclient.Signer{{}}}, "1 verified signer\n" + indent1 + "unknown signer"},
		{"unknown signer type", &dirclient.SignatureStatus{Success: true, Signers: []dirclient.Signer{{Kind: dirclient.SignerUnknown}}}, "1 verified signer\n" + indent1 + "unknown signer"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rt := loadedTrust()
			rt.sigs.val = tt.val
			if got := plainTrust(rt); !strings.Contains(got, tt.want) {
				t.Errorf("signatures lack %q:\n%s", tt.want, got)
			}
		})
	}
}

func TestFormatScans_Unreadable(t *testing.T) {
	t.Parallel()

	rt := loadedTrust()
	rt.scans.val.Reports = append(rt.scans.val.Reports, dirclient.ScanReport{Unreadable: true})
	got := plainTrust(rt)
	if !strings.HasPrefix(got, "✓ Trusted   ✓ Verified   ? Safe") {
		t.Errorf("Safe mark not unknown with an unreadable report:\n%s", got)
	}
	if !strings.Contains(got, "Scans\n"+indent1+"unknown\n") || !strings.Contains(got, "1 scan report could not be read") {
		t.Errorf("unreadable report not surfaced:\n%s", got)
	}

	// An unsafe report that was read still decides the verdict.
	rt.scans.val.Reports = append(rt.scans.val.Reports, dirclient.ScanReport{Scanner: scannerMCP, Safe: false}, dirclient.ScanReport{Unreadable: true})
	got = plainTrust(rt)
	if !strings.Contains(got, "Scans\n"+indent1+"unsafe\n") || !strings.Contains(got, "2 scan reports could not be read") {
		t.Errorf("unsafe with unreadable:\n%s", got)
	}
}

func TestKeyFingerprint(t *testing.T) {
	t.Parallel()

	if got := keyFingerprint(testKeyPEM); got != testKeyFP {
		t.Errorf("fingerprint = %q, want %q", got, testKeyFP)
	}
	otherPEM, otherFP := pemKey(mustECDSA())
	if otherFP == testKeyFP || keyFingerprint(otherPEM) != otherFP {
		t.Errorf("two P-256 keys: %q vs %q", keyFingerprint(otherPEM), testKeyFP)
	}
	// Bare base64 DER, wrapped like a PEM body, gives the same fingerprint.
	block, _ := pem.Decode([]byte(testKeyPEM))
	b64 := base64.StdEncoding.EncodeToString(block.Bytes)
	if got := keyFingerprint(b64[:40] + "\n" + b64[40:]); got != testKeyFP {
		t.Errorf("bare base64 = %q, want %q", got, testKeyFP)
	}

	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for name, pub := range map[string]crypto.PublicKey{"rsa": rsaKey.Public(), "ed25519": edPub} {
		p, fp := pemKey(pub)
		if got := keyFingerprint(p); got != fp {
			t.Errorf("%s fingerprint = %q, want %q", name, got, fp)
		}
	}

	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: block.Bytes}))
	for _, in := range []string{"", "not a key", "abcd", testKeyPEM[:40], privPEM} {
		if got := keyFingerprint(in); got != unreadableKey {
			t.Errorf("keyFingerprint(%q) = %q, want %q", in, got, unreadableKey)
		}
	}
}

// spoof is server text that tries to draw a green "verified" line and add a row.
const spoof = "\x1b[38;5;46m✓ verified\x1b[0m\nfake"

func TestFormatRecordTrust_SanitizesServerText(t *testing.T) {
	t.Parallel()

	rt := loadedTrust()
	rt.sigs.val.Signers[0].Subject = spoof
	rt.sigs.val.Signers[1].Algorithm = spoof
	rt.scans.val.Reports[0].Version = spoof
	rt.scans.val.Reports[0].Findings = []dirclient.Finding{{RuleID: "R1", Message: spoof, Location: spoof}}
	rt.ident.val.Owner.Subject = spoof
	rt.info.val.Annotations = map[string]string{"k" + spoof: spoof}
	rt.info.val.CreatedAt = spoof

	raw := formatRecordTrust(rt, defaultTheme)
	if strings.Contains(raw, "\x1b[38;5;46m") {
		t.Errorf("server escape sequence reached the view: %q", raw)
	}
	if strings.Contains(stripANSI(raw), "\nfake") {
		t.Errorf("server newline added a row:\n%s", stripANSI(raw))
	}

	rt = loadedTrust()
	rt.sigs = section[*dirclient.SignatureStatus]{err: errors.New(spoof)}
	if raw := formatRecordTrust(rt, defaultTheme); strings.Contains(raw, "\x1b[38;5;46m") || strings.Contains(stripANSI(raw), "\nfake") {
		t.Errorf("section error not sanitized: %q", raw)
	}
	if !strings.Contains(rt.errorText(), spoof) {
		t.Errorf("errorText should stay raw for the clipboard: %q", rt.errorText())
	}

	row := dirclient.NetworkResult{CID: trustCID, PeerID: trustPeer, DirAddr: trustPeerAddr}
	nrt := networkTrustFromRow(row, netSyncEntry{status: netFailed, err: spoof}, defaultTheme, nil)
	if strings.Contains(nrt.header, "\x1b[38;5;46m") || strings.Contains(nrt.header, "\nfake") {
		t.Errorf("sync error not sanitized in header: %q", nrt.header)
	}
	if nrt.syncErr != spoof {
		t.Errorf("syncErr = %q, want raw", nrt.syncErr)
	}
}

func TestFormatRecordTrust_SummaryPrefersDetails(t *testing.T) {
	t.Parallel()

	// The listing said untrusted; the fetched details say otherwise. The
	// listing has no scan verdict, so all-safe reports leave Safe unknown (D51).
	rt := loadedTrust()
	rt.summary = &dirclient.RecordSummary{Verified: true}
	if got := plainTrust(rt); !strings.HasPrefix(got, "✓ Trusted   ✓ Verified   ? Safe") {
		t.Errorf("summary ignores fetched details:\n%s", got)
	}
	// A loaded identity status without a verified owner wins over the listing.
	rt = loadedTrust()
	rt.ident.val = &dirclient.IdentityStatus{}
	rt.summary = &dirclient.RecordSummary{Trusted: true, Verified: true, Scan: dirclient.ScanSafe}
	if got := plainTrust(rt); !strings.HasPrefix(got, "✓ Trusted   ✗ Verified   ✓ Safe") || !strings.Contains(got, "no claim verified yet") {
		t.Errorf("listing Verified kept beside an empty identity status:\n%s", got)
	}
	// While loading, the listing's marks stand in.
	rt = newRecordTrust(trustCID, &dirclient.RecordSummary{Trusted: true, Verified: true, Scan: dirclient.ScanSafe})
	if got := plainTrust(rt); !strings.HasPrefix(got, "✓ Trusted   ✓ Verified   ✓ Safe") {
		t.Errorf("summary while loading:\n%s", got)
	}
}

func TestFormatScans_Incomplete(t *testing.T) {
	t.Parallel()

	// More reports exist than were read: never Safe, and say so.
	rt := loadedTrust()
	rt.scans.val.Complete = false
	got := plainTrust(rt)
	if !strings.HasPrefix(got, "✓ Trusted   ✓ Verified   ? Safe") {
		t.Errorf("incomplete result shown as safe:\n%s", got)
	}
	if !strings.Contains(got, "Scans\n"+indent1+"unknown\n") || !strings.Contains(got, "scan report list incomplete (1 retained)") {
		t.Errorf("incomplete result not surfaced:\n%s", got)
	}

	// A listing that said Safe does not cover it.
	rt.summary = &dirclient.RecordSummary{Trusted: true, Verified: true, Scan: dirclient.ScanSafe}
	if got := plainTrust(rt); !strings.HasPrefix(got, "✓ Trusted   ✓ Verified   ? Safe") {
		t.Errorf("listing covers an incomplete result:\n%s", got)
	}
}

func TestFormatRecordTrust_ListingSafeFallback(t *testing.T) {
	t.Parallel()

	listing := &dirclient.RecordSummary{Trusted: true, Verified: true, Scan: dirclient.ScanSafe}
	boom := errors.New("boom")
	unsafe := dirclient.ScanReport{Scanner: scannerMCP}
	const unknown, listed = "? Safe", "✓ Safe"
	tests := []struct {
		name  string
		scans section[dirclient.ScanResult]
		want  string
	}{
		{"fetched, no reports", section[dirclient.ScanResult]{val: dirclient.ScanResult{Complete: true}}, unknown},
		{"fetched, unreadable", section[dirclient.ScanResult]{val: dirclient.ScanResult{Complete: true, Reports: []dirclient.ScanReport{{Unreadable: true}}}}, unknown},
		{"failed before any report", section[dirclient.ScanResult]{err: boom}, listed},
		{"failed after an unsafe report", section[dirclient.ScanResult]{err: boom, val: dirclient.ScanResult{Reports: []dirclient.ScanReport{unsafe}}}, "✗ Safe"},
		{"failed after a safe report", section[dirclient.ScanResult]{err: boom, val: dirclient.ScanResult{Reports: []dirclient.ScanReport{{Scanner: scannerMCP, Safe: true}}}}, unknown},
		{"loading", section[dirclient.ScanResult]{loading: true}, listed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rt := loadedTrust()
			rt.summary = listing
			rt.scans = tt.scans
			first, _, _ := strings.Cut(plainTrust(rt), "\n")
			if !strings.HasSuffix(first, tt.want) {
				t.Errorf("summary = %q, want it to end with %q", first, tt.want)
			}
		})
	}
}

func TestFormatRecordTrust_ListedUnsafeStands(t *testing.T) {
	t.Parallel()

	// The server indexes an unsafe verdict even when it could not store the
	// report, so no fetched scan result turns a listed unsafe record safe or unknown.
	listing := &dirclient.RecordSummary{Trusted: true, Verified: true, Scan: dirclient.ScanUnsafe}
	boom := errors.New("boom")
	safe := dirclient.ScanReport{Scanner: scannerMCP, Safe: true}
	for name, scans := range map[string]section[dirclient.ScanResult]{
		"fetched, no reports":        {val: dirclient.ScanResult{Complete: true}},
		"fetched, all safe":          {val: dirclient.ScanResult{Complete: true, Reports: []dirclient.ScanReport{safe}}},
		"failed after a safe report": {err: boom, val: dirclient.ScanResult{Reports: []dirclient.ScanReport{safe}}},
		"scans loading":              {loading: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt := loadedTrust()
			rt.summary = listing
			rt.scans = scans
			got := plainTrust(rt)
			first, _, _ := strings.Cut(got, "\n")
			if !strings.HasSuffix(first, "✗ Safe") {
				t.Errorf("summary = %q, want it to end with %q", first, "✗ Safe")
			}
			// The Scans section agrees with the summary once it has a result.
			_, scansPart, _ := strings.Cut(got, "Scans\n")
			if !scans.loading && !strings.Contains(scansPart, indent1+"The listing reports an unsafe scan.") {
				t.Errorf("Scans section does not say unsafe from the listing:\n%s", got)
			}
		})
	}

	rt := loadedTrust()
	rt.summary = listing
	rt.scans = section[dirclient.ScanResult]{val: dirclient.ScanResult{Complete: true}}
	if got := plainTrust(rt); !strings.Contains(got, "no scan reports available") || strings.Contains(got, "not scanned") {
		t.Errorf("empty fetch under a listed unsafe verdict:\n%s", got)
	}
	rt.scans = section[dirclient.ScanResult]{val: dirclient.ScanResult{Complete: true, Reports: []dirclient.ScanReport{safe}}}
	if got := plainTrust(rt); !strings.Contains(got, "unsafe\n"+indent1+"The listing reports an unsafe scan.") || !strings.Contains(got, scannerMCP+"  safe") {
		t.Errorf("all-safe fetch under a listed unsafe verdict should keep the scanner's own verdict:\n%s", got)
	}
}

func TestNetworkTrustFromRow_PeerLabel(t *testing.T) {
	t.Parallel()

	row := dirclient.NetworkResult{CID: trustCID, PeerID: spoof, DirAddr: trustPeerAddr}
	raw := formatRecordTrust(networkTrustFromRow(row, netSyncEntry{}, defaultTheme, nil), defaultTheme)
	first, _, _ := strings.Cut(raw, "\n")
	if strings.Contains(first, "\x1b[38;5;46m") || !strings.Contains(stripANSI(first), "not verified here") {
		t.Errorf("peer ID not sanitized on the summary line: %q", first)
	}

	// Every routing field reaches the whole popup sanitized, on a peer row and
	// on a synced row, which carries no peer label.
	bodyRow := dirclient.NetworkResult{
		CID: spoof, PeerID: spoof, DirAddr: trustPeerAddr + spoof + "\u202e",
		Matched: []dirclient.NetworkQuery{{Category: dirclient.FilterSkill, Value: spoof + "\u2066"}},
	}
	for _, st := range []netSyncEntry{{}, {status: netSynced}} {
		raw := formatRecordTrust(networkTrustFromRow(bodyRow, st, defaultTheme, nil), defaultTheme)
		if strings.Contains(raw, "\x1b[38;5;46m") || strings.ContainsAny(raw, "\u202e\u2066") || strings.Contains(stripANSI(raw), "\nfake") {
			t.Errorf("network header not sanitized (status %v): %q", st.status, raw)
		}
	}

	// A peer row with a blank ID still says where the details came from.
	row.PeerID = " \t"
	got := plainTrust(networkTrustFromRow(row, netSyncEntry{}, defaultTheme, nil))
	if !strings.Contains(got, "(reported by peer unknown, not verified here)") {
		t.Errorf("blank peer ID drops the label:\n%s", got)
	}

	// The label is sanitized even when rt.peer is set directly.
	rt := loadedTrust()
	rt.peer = spoof
	if raw := formatRecordTrust(rt, defaultTheme); strings.Contains(raw, "\x1b[38;5;46m") || strings.Contains(stripANSI(raw), "\nfake") {
		t.Errorf("rt.peer not sanitized: %q", raw)
	}
}

func TestFormatScans_MostSevereFirst(t *testing.T) {
	t.Parallel()

	var findings []dirclient.Finding
	for i := range 25 {
		findings = append(findings, dirclient.Finding{RuleID: fmt.Sprintf("R%02d", i), Severity: sevLow, Message: "m"})
	}
	findings[20] = dirclient.Finding{RuleID: "CRIT", Severity: "critical", Message: "m"}
	findings[3] = dirclient.Finding{RuleID: "NOSEV", Message: "m"}
	rt := loadedTrust()
	rt.scans.val = dirclient.ScanResult{Complete: true, Reports: []dirclient.ScanReport{{Scanner: scannerMCP, Findings: findings}}}
	got := plainTrust(rt)

	crit, low := strings.Index(got, "CRIT"), strings.Index(got, "low R00")
	if crit < 0 || low < 0 || crit > low {
		t.Errorf("critical finding not listed first:\n%s", got)
	}
	if strings.Contains(got, "NOSEV") {
		t.Errorf("finding with no severity listed ahead of low ones:\n%s", got)
	}
	if !strings.Contains(got, "… 5 more") {
		t.Errorf("no overflow line:\n%s", got)
	}
	if rt.scans.val.Reports[0].Findings[20].RuleID != "CRIT" {
		t.Error("formatScans reordered the report's findings")
	}
}

func TestPlainText_FormatCharacters(t *testing.T) {
	t.Parallel()

	// Bidi overrides and isolates, and zero-width characters, can reorder or
	// hide parts of a subject the user is asked to trust.
	for _, r := range []rune{'\u202e', '\u202a', '\u2066', '\u2069', '\u200b', '\u200d', '\ufeff'} {
		if got := plainText("a" + string(r) + "b"); got != "a b" {
			t.Errorf("plainText(%U) = %q, want %q", r, got, "a b")
		}
	}
	if got := plainText("ünïcødé ✓"); got != "ünïcødé ✓" {
		t.Errorf("printable text changed: %q", got)
	}
}

// trustPopupGui returns a headless GUI showing a record trust popup over
// Records, with Filters and help views to move focus between. gocui keeps one
// global screen, so tests using it run serially, one GUI each.
func trustPopupGui(t *testing.T) (*Gui, *gocui.Gui, *recordTrust) {
	t.Helper()
	g, err := gocui.NewGui(gocui.NewGuiOpts{OutputMode: gocui.OutputTrue, Headless: true, Width: 80, Height: 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Close)
	for _, name := range []string{viewRecords, viewFilters, viewHelp, viewInfoPopup} {
		if _, err := g.SetView(name, 0, 0, 79, 19, 0); err != nil && !gocui.IsUnknownView(err) {
			t.Fatal(err)
		}
	}
	ipv, _ := g.View(viewInfoPopup)
	ipv.Visible = true
	rt := loadedTrust()
	app := &Gui{g: g, theme: defaultTheme}
	app.state.infoPopupPanel = viewRecords
	app.state.recordInfoCID = rt.cid
	app.state.recordTrust = rt
	return app, g, rt
}

func TestDismissRecordTrust_FocusedPopup(t *testing.T) {
	app, g, rt := trustPopupGui(t)
	app.state.popupPrevView = viewFilters
	if _, err := g.SetCurrentView(viewInfoPopup); err != nil {
		t.Fatal(err)
	}
	app.dismissRecordTrust(g)

	if ipv, _ := g.View(viewInfoPopup); ipv.Visible {
		t.Error("trust popup still visible")
	}
	if cv := g.CurrentView(); cv == nil || cv.Name() != viewFilters {
		t.Errorf("focus = %v, want the view the popup was opened from", cv)
	}
	// A result queued before the switch lands after it: dropped.
	if applySection(app, rt, &rt.sigs, &dirclient.SignatureStatus{Success: true}, nil) {
		t.Error("a queued result still applied after the dismissal")
	}
}

func TestDismissRecordTrust_OtherPopupFocused(t *testing.T) {
	// Help opened over the trust popup returns to it; after a token refresh
	// dismisses the trust popup, help must return to Records instead.
	app, g, rt := trustPopupGui(t)
	app.state.popupPrevView = viewInfoPopup
	if _, err := g.SetCurrentView(viewHelp); err != nil {
		t.Fatal(err)
	}
	app.dismissRecordTrust(g)

	if cv := g.CurrentView(); cv == nil || cv.Name() != viewHelp {
		t.Errorf("focus = %v, want help to keep it", cv)
	}
	if app.state.popupPrevView != viewRecords {
		t.Errorf("popupPrevView = %q, want %q", app.state.popupPrevView, viewRecords)
	}
	if app.state.recordTrust != nil || applySection(app, rt, &rt.scans, dirclient.ScanResult{Complete: true}, nil) {
		t.Error("recordTrust kept after the dismissal")
	}
}

func TestDismissRecordTrust_KeepsOtherReturnTarget(t *testing.T) {
	// Another popup's return target stays as it was.
	app, g, _ := trustPopupGui(t)
	app.state.popupPrevView = viewFilters
	_, _ = g.SetCurrentView(viewHelp)
	app.dismissRecordTrust(g)
	if app.state.popupPrevView != viewFilters {
		t.Errorf("popupPrevView = %q, want it untouched", app.state.popupPrevView)
	}
}

func TestDismissRecordTrust_LeavesOtherInfoPopups(t *testing.T) {
	// A Directory error popup is not record trust: it stays.
	app, g, _ := trustPopupGui(t)
	app.state.recordTrust = nil
	app.state.infoPopupPanel = viewDirectory
	app.dismissRecordTrust(g)
	if ipv, _ := g.View(viewInfoPopup); !ipv.Visible || app.state.infoPopupPanel != viewDirectory {
		t.Error("a non-trust info popup was closed")
	}
}

// Runs serially: gocui keeps one global screen.
func TestRefreshTrustPopup_KeepsScroll(t *testing.T) {
	g, err := gocui.NewGui(gocui.NewGuiOpts{OutputMode: gocui.OutputTrue, Headless: true, Width: 80, Height: 10})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	v, err := g.SetView(viewInfoPopup, 0, 0, 79, 9, 0)
	if err != nil && !gocui.IsUnknownView(err) {
		t.Fatal(err)
	}
	v.Visible = true

	rt := loadedTrust()
	app := &Gui{g: g, theme: defaultTheme}
	app.state.infoPopupPanel = viewRecords
	app.state.recordInfoCID = rt.cid
	app.state.recordTrust = rt
	app.renderInfoPopup(g)
	_ = v.SetOrigin(0, 5)

	app.refreshTrustPopup(g)
	if _, y := v.Origin(); y != 5 {
		t.Errorf("origin y = %d after a section landed, want 5", y)
	}
	if !strings.Contains(stripANSI(v.Buffer()), "Scans") {
		t.Errorf("popup not re-rendered:\n%s", v.Buffer())
	}
}

// severityRank must rank every severity the API defines, so a new or renamed
// one cannot sort below "none" and fall past the findings cap.
func TestSeverityRankCoversAPI(t *testing.T) {
	t.Parallel()

	for v, name := range securityv1.Severity_name {
		sev := securityv1.Severity(v)
		if sev == securityv1.Severity_SEVERITY_UNSPECIFIED {
			continue // "" ranks lowest by design
		}
		short := strings.ToLower(sev.ShortName()) // as dirclient's severityName
		if severityRank[short] <= 0 {
			t.Errorf("severityRank has no rank for %q (%s=%d)", short, name, v)
		}
	}
}

func TestFormatFinding_CategoryAndRemediation(t *testing.T) {
	t.Parallel()

	got := formatFinding(dirclient.Finding{RuleID: "R1", Severity: sevLow, Message: "verbose", Location: "a.py:1", Category: "logging", Remediation: "drop debug output"})
	want := "low R1 verbose (a.py:1)  Category: logging  Remediation: drop debug output"
	if got != want {
		t.Errorf("formatFinding = %q, want %q", got, want)
	}
	if got := formatFinding(dirclient.Finding{RuleID: "R1", Message: "m"}); strings.Contains(got, "Category") || strings.Contains(got, "Remediation") {
		t.Errorf("formatFinding without extras = %q", got)
	}
}

func TestRefreshTrustPopup_KeepsOtherViewsFocusColors(t *testing.T) {
	// A section landing while help is focused over the popup must not
	// recolor help's frame.
	app, g, rt := trustPopupGui(t)
	if _, err := g.SetCurrentView(viewHelp); err != nil {
		t.Fatal(err)
	}
	g.SelFrameColor = app.theme.ActiveBorderColor
	g.SelFgColor = app.theme.ActiveBorderColor
	rt.sigs = section[*dirclient.SignatureStatus]{err: errors.New("boom")}
	app.refreshTrustPopup(g)
	if g.SelFrameColor != app.theme.ActiveBorderColor || g.SelFgColor != app.theme.ActiveBorderColor {
		t.Errorf("focus colors = %v/%v, want the active border color", g.SelFrameColor, g.SelFgColor)
	}
	if ipv, _ := g.View(viewInfoPopup); ipv.FrameColor != gocui.ColorRed {
		t.Errorf("popup frame = %v, want red for the error", ipv.FrameColor)
	}
}

func TestDismissRecordTrust_CancelsFetches(t *testing.T) {
	app, g, rt := trustPopupGui(t)
	ctx, cancel := context.WithCancel(context.Background())
	rt.cancel = cancel
	_, _ = g.SetCurrentView(viewInfoPopup)
	app.dismissRecordTrust(g)
	if ctx.Err() == nil {
		t.Error("fetches still running after the popup was dismissed")
	}
}

func TestDismissStaleRecordTrust_CursorMoved(t *testing.T) {
	app, g, rt := trustPopupGui(t)
	app.state.recordDisplayRows = []recordDisplayRow{{record: &dirclient.RecordSummary{CID: rt.cid}}, {record: &dirclient.RecordSummary{CID: "other"}}}
	app.dismissStaleRecordTrust(g)
	if app.state.recordTrust != rt {
		t.Fatal("popup dismissed while its record is still highlighted")
	}
	app.state.recordCursor = 1
	app.dismissStaleRecordTrust(g)
	if app.state.recordTrust != nil {
		t.Error("popup kept after the cursor moved to another record")
	}
	if ipv, _ := g.View(viewInfoPopup); ipv.Visible {
		t.Error("info popup still visible after the cursor moved")
	}
}

func TestDismissStaleRecordTrust_NetworkSourceChanged(t *testing.T) {
	app, g, _ := trustPopupGui(t)
	row := dirclient.NetworkResult{CID: trustCID, PeerID: trustPeerID, DirAddr: trustPeerAddr}
	app.state.browse = browseNetwork
	app.state.net.results = []dirclient.NetworkResult{row}
	rt := networkTrustFromRow(row, netSyncEntry{status: netSyncing}, defaultTheme, nil)
	app.state.recordTrust = rt
	app.dismissStaleRecordTrust(g)
	if app.state.recordTrust != rt {
		t.Fatal("popup dismissed while the row still has the same source")
	}
	// The sync finished (D53): the popup stays with the peer's details and its
	// label; only the row status in the header changes, with no new fetch.
	rt.sigs = section[*dirclient.SignatureStatus]{val: &dirclient.SignatureStatus{Success: true}}
	app.state.net.status = map[string]netSyncEntry{trustCID: {status: netSynced}}
	app.dismissStaleRecordTrust(g)
	if app.state.recordTrust != rt {
		t.Fatal("popup closed when its row synced")
	}
	if rt.peer == "" || rt.sigs.val == nil || rt.cancel != nil {
		t.Errorf("peer label %q, sections %+v, cancel set %v: want the fetched peer details kept, no new fetch", rt.peer, rt.sigs, rt.cancel != nil)
	}
	if rt.netKey.origin != originNode {
		t.Errorf("row status not refreshed: origin %v", rt.netKey.origin)
	}
}

func TestHelpOverErroredInfoPopup(t *testing.T) {
	// Help opened over an info popup holding an error neither inherits its
	// red frame nor leaves it red for the next panel, and closing the popup
	// afterwards returns focus to Records, not to the hidden popup.
	app, g, rt := trustPopupGui(t)
	app.state.popupPrevView = viewRecords
	rt.sigs = section[*dirclient.SignatureStatus]{err: errors.New("boom")}
	_, _ = g.SetCurrentView(viewInfoPopup)
	app.renderInfoPopup(g)
	if g.SelFrameColor != gocui.ColorRed {
		t.Fatalf("info popup focus color = %v, want red", g.SelFrameColor)
	}

	_ = app.openHelp(g, nil)
	if g.SelFrameColor != app.theme.ActiveBorderColor {
		t.Errorf("help frame = %v, want the active border color", g.SelFrameColor)
	}
	app.hidePopup(g, viewHelp)
	if cv := g.CurrentView(); cv == nil || cv.Name() != viewInfoPopup || g.SelFrameColor != gocui.ColorRed {
		t.Errorf("back on %v with frame %v, want the info popup in red", cv, g.SelFrameColor)
	}

	_ = app.infoPopupClose(g, nil)
	if cv := g.CurrentView(); cv == nil || cv.Name() != viewRecords {
		t.Errorf("focus after closing = %v, want Records", cv)
	}
	if g.SelFrameColor != app.theme.ActiveBorderColor {
		t.Errorf("frame after closing = %v, want the active border color", g.SelFrameColor)
	}
}

func TestFormatScans_PartialAfterError(t *testing.T) {
	t.Parallel()

	// UD1: reports read before a stream error are shown under the error note.
	rt := loadedTrust()
	rt.scans = section[dirclient.ScanResult]{
		err: errors.New("pulling scan reports: server could not list referrers"),
		val: dirclient.ScanResult{Reports: []dirclient.ScanReport{{Scanner: scannerMCP, Version: "1.0", Findings: []dirclient.Finding{{RuleID: "R1", Message: "shell exec"}}}}},
	}
	got := plainTrust(rt)
	if !strings.HasPrefix(got, "✓ Trusted   ✓ Verified   ✗ Safe") {
		t.Errorf("Safe mark not unsafe after an unsafe report and an error:\n%s", got)
	}
	want := "Scans\n" + indent1 + "pulling scan reports: server could not list referrers\n" + indent1 + "unsafe\n" + indent1 + "scan report list incomplete (1 retained)"
	if !strings.Contains(got, want) || !strings.Contains(got, "shell exec") {
		t.Errorf("partial reports not shown under the error:\n%s", got)
	}
	if raw := formatRecordTrust(rt, defaultTheme); !strings.Contains(raw, defaultTheme.Color6+"pulling scan reports") {
		t.Errorf("stream error not red: %q", raw)
	}
}

func TestFormatScans_DroppedReports(t *testing.T) {
	t.Parallel()

	// UD5: older reports past the cap are not listed, but still decide the verdict.
	rt := loadedTrust()
	rt.scans.val.Dropped = 3
	rt.scans.val.DroppedUnsafe = true
	got := plainTrust(rt)
	if !strings.HasPrefix(got, "✓ Trusted   ✓ Verified   ✗ Safe") {
		t.Errorf("Safe mark ignores a dropped unsafe report:\n%s", got)
	}
	n := len(rt.scans.val.Reports)
	for _, want := range []string{fmt.Sprintf("showing the %d newest of %d scan reports", n, n+3), "an older report not shown is unsafe"} {
		if !strings.Contains(got, want) {
			t.Errorf("Scans lack %q:\n%s", want, got)
		}
	}
}

func TestFormatRecordTrust_ListedUnsafeNote(t *testing.T) {
	t.Parallel()

	// UD7: a listed unsafe verdict decides Safe whatever the reports or errors,
	// with a red note; the received reports still show with the error.
	listing := &dirclient.RecordSummary{Trusted: true, Verified: true, Scan: dirclient.ScanUnsafe}
	safe := dirclient.ScanReport{Scanner: scannerMCP, Safe: true}
	boom := errors.New("boom")
	for name, scans := range map[string]section[dirclient.ScanResult]{
		"error after safe reports": {err: boom, val: dirclient.ScanResult{Reports: []dirclient.ScanReport{safe}}},
		"error before any report":  {err: boom},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt := loadedTrust()
			rt.summary = listing
			rt.scans = scans
			raw := formatRecordTrust(rt, defaultTheme)
			got := stripANSI(raw)
			if !strings.HasPrefix(got, "✓ Trusted   ✓ Verified   ✗ Safe") || !strings.Contains(got, "boom") {
				t.Errorf("want ✗ Safe and the error:\n%s", got)
			}
			if !strings.Contains(raw, defaultTheme.Color6+"The listing reports an unsafe scan.") {
				t.Errorf("red listing note missing: %q", raw)
			}
			if len(scans.val.Reports) > 0 && !strings.Contains(got, scannerMCP+"  safe") {
				t.Errorf("received report not shown:\n%s", got)
			}
		})
	}
}

func TestDismissStaleRecordTrust_SyncFailureUpdatesInPlace(t *testing.T) {
	// Same peer, new sync error: the popup stays, with the error, and keeps
	// the details already fetched.
	app, g, _ := trustPopupGui(t)
	row := dirclient.NetworkResult{CID: trustCID, PeerID: trustPeerID, DirAddr: trustPeerAddr}
	app.state.browse = browseNetwork
	app.state.net.results = []dirclient.NetworkResult{row}
	rt := networkTrustFromRow(row, netSyncEntry{status: netSyncing}, defaultTheme, nil)
	rt.sigs = section[*dirclient.SignatureStatus]{val: &dirclient.SignatureStatus{Success: true}}
	_ = rt.rendered(defaultTheme) // the cached body must be rebuilt too
	app.state.recordTrust = rt
	app.state.net.status = map[string]netSyncEntry{trustCID: {status: netFailed, err: "sync refused"}}
	app.dismissStaleRecordTrust(g)
	if app.state.recordTrust != rt {
		t.Fatal("popup dismissed although its source did not change")
	}
	if got := stripANSI(rt.rendered(defaultTheme)); rt.syncErr != "sync refused" || !strings.Contains(got, "sync refused") || rt.sigs.val == nil {
		t.Errorf("sync error not shown in place:\n%s", got)
	}
}

func TestDismissStaleRecordTrust_ListingRefreshed(t *testing.T) {
	// A refreshed listing that now marks the same record unsafe updates the popup.
	app, g, rt := trustPopupGui(t)
	rt.summary = &dirclient.RecordSummary{CID: rt.cid, Trusted: true, Verified: true, Scan: dirclient.ScanSafe}
	_ = rt.rendered(defaultTheme)
	app.state.recordDisplayRows = []recordDisplayRow{{record: &dirclient.RecordSummary{CID: rt.cid, Trusted: true, Verified: true, Scan: dirclient.ScanUnsafe}}}
	app.dismissStaleRecordTrust(g)
	if app.state.recordTrust != rt || rt.summary.Scan != dirclient.ScanUnsafe {
		t.Fatal("popup kept the old listing marks")
	}
	if got := stripANSI(rt.rendered(defaultTheme)); !strings.Contains(got, "✗ Safe") {
		t.Errorf("summary not re-rendered after the listing changed:\n%s", got)
	}
}

func TestFormatScans_UnsupportedAfterReports(t *testing.T) {
	t.Parallel()

	// Unimplemented after some reports: show them with the error, and keep the
	// error for copying; with no report it stays "not supported".
	unimpl := status.Error(codes.Unimplemented, "pull referrer")
	rt := loadedTrust()
	rt.scans = section[dirclient.ScanResult]{err: unimpl, val: dirclient.ScanResult{Reports: []dirclient.ScanReport{{Scanner: scannerMCP}}}}
	got := plainTrust(rt)
	if strings.Contains(got, "not supported by this server") || !strings.Contains(got, "pull referrer") || !strings.Contains(got, scannerMCP+"  unsafe") {
		t.Errorf("reports hidden behind Unimplemented:\n%s", got)
	}
	if !strings.Contains(rt.errorText(), "Scans: ") {
		t.Errorf("error not kept for copying: %q", rt.errorText())
	}
	rt.scans = section[dirclient.ScanResult]{err: unimpl}
	if got := plainTrust(rt); !strings.Contains(got, "not supported by this server") || rt.errorText() != "" {
		t.Errorf("unsupported without reports:\n%s\nerrorText %q", got, rt.errorText())
	}
}

func TestRecordTrustRendered_InvalidatedBySection(t *testing.T) {
	app := &Gui{}
	rt := newRecordTrust(trustCID, nil)
	app.state.recordTrust = rt
	before := rt.rendered(defaultTheme)
	if !applySection(app, rt, &rt.sigs, &dirclient.SignatureStatus{Success: true}, nil) {
		t.Fatal("section not applied")
	}
	if after := rt.rendered(defaultTheme); after == before {
		t.Error("cached body not rebuilt after a section landed")
	}
}

func TestFormatRecordTrust_ListedUnsafeNoteWithUnsafeReports(t *testing.T) {
	t.Parallel()

	// D48: the listing note also shows when fetched reports are unsafe too.
	listing := &dirclient.RecordSummary{Trusted: true, Verified: true, Scan: dirclient.ScanUnsafe}
	safe := dirclient.ScanReport{Scanner: scannerMCP, Safe: true}
	for name, val := range map[string]dirclient.ScanResult{
		"kept unsafe report":    {Complete: true, Reports: []dirclient.ScanReport{{Scanner: scannerMCP}}},
		"dropped unsafe report": {Complete: true, Reports: []dirclient.ScanReport{safe}, Dropped: 1, DroppedUnsafe: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt := loadedTrust()
			rt.summary = listing
			rt.scans = section[dirclient.ScanResult]{val: val}
			if raw := formatRecordTrust(rt, defaultTheme); !strings.Contains(raw, defaultTheme.Color6+"The listing reports an unsafe scan.") {
				t.Errorf("listing note missing:\n%s", stripANSI(raw))
			}
		})
	}
}

func TestFormatScans_DroppedUnreadableAndIncomplete(t *testing.T) {
	t.Parallel()

	rt := loadedTrust()
	rt.scans.val.Dropped = 1
	rt.scans.val.DroppedUnreadable = true
	raw := formatRecordTrust(rt, defaultTheme)
	got := stripANSI(raw)
	if !strings.HasPrefix(got, "✓ Trusted   ✓ Verified   ? Safe") || !strings.Contains(raw, defaultTheme.Color6+"a report not shown could not be read") {
		t.Errorf("dropped unreadable report not reflected:\n%s", got)
	}
	// An incomplete list counts only the reports read.
	rt.scans.val.Complete = false
	rt.body = ""
	if got := plainTrust(rt); !strings.Contains(got, "scan reports read") {
		t.Errorf("incomplete count reads as a total:\n%s", got)
	}
}

func TestDismissStaleRecordTrust_SearchMatchesChanged(t *testing.T) {
	// The same row back from a new search with other matches refreshes the header.
	app, g, _ := trustPopupGui(t)
	two := []dirclient.NetworkQuery{{Category: dirclient.FilterSkill, Value: "alpha"}, {Category: dirclient.FilterSkill, Value: "beta"}}
	row := dirclient.NetworkResult{CID: trustCID, PeerID: trustPeerID, DirAddr: trustPeerAddr, Matched: two}
	app.state.browse = browseNetwork
	app.state.net.results = []dirclient.NetworkResult{row}
	rt := networkTrustFromRow(row, netSyncEntry{}, defaultTheme, nil)
	_ = rt.rendered(defaultTheme) // the cached body must be rebuilt too
	app.state.recordTrust = rt
	row.Matched = two[:1]
	app.state.net.results = []dirclient.NetworkResult{row}
	app.dismissStaleRecordTrust(g)
	if got := stripANSI(rt.rendered(defaultTheme)); app.state.recordTrust != rt || strings.Contains(got, "beta") {
		t.Errorf("header kept the old matches:\n%s", got)
	}
}

// trustPeerID is the announcing peer of the network rows in these tests.
const trustPeerID = "peer-1"

func TestFormatRecordTrust_ListedUnsafeNoteEveryState(t *testing.T) {
	t.Parallel()

	// UD9: a listed unsafe record shows ✗ Safe and the red note in every
	// Scans state, loading included, exactly once.
	listing := &dirclient.RecordSummary{Trusted: true, Verified: true, Scan: dirclient.ScanUnsafe}
	safe := dirclient.ScanReport{Scanner: scannerMCP, Safe: true}
	boom := errors.New("boom")
	for name, scans := range map[string]section[dirclient.ScanResult]{
		"while scans load":     {loading: true},
		"failed, no report":    {err: boom},
		"unsupported":          {err: status.Error(codes.Unimplemented, "pull referrer")},
		"failed after reports": {err: boom, val: dirclient.ScanResult{Reports: []dirclient.ScanReport{safe}}},
		"complete, safe":       {val: dirclient.ScanResult{Complete: true, Reports: []dirclient.ScanReport{safe}}},
		"complete, unsafe":     {val: dirclient.ScanResult{Complete: true, Reports: []dirclient.ScanReport{{Scanner: scannerMCP}}}},
		"complete, no reports": {val: dirclient.ScanResult{Complete: true}},
		"partial, safe":        {val: dirclient.ScanResult{Reports: []dirclient.ScanReport{safe}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rt := loadedTrust()
			rt.summary = listing
			rt.scans = scans
			raw := formatRecordTrust(rt, defaultTheme)
			if !strings.HasPrefix(stripANSI(raw), "✓ Trusted   ✓ Verified   ✗ Safe") {
				t.Errorf("Safe not ✗:\n%s", stripANSI(raw))
			}
			if n := strings.Count(raw, defaultTheme.Color6+"The listing reports an unsafe scan."); n != 1 {
				t.Errorf("listing note shown %d times, want once:\n%s", n, stripANSI(raw))
			}
		})
	}
}

func TestRecordTrust_FollowsRecordAcrossReload(t *testing.T) {
	// D53: a reload that still lists the popup's record keeps the cursor on it
	// and the popup open; once it is gone the popup closes.
	app, g, rt := trustPopupGui(t)
	rt.summary = &dirclient.RecordSummary{CID: rt.cid, Scan: dirclient.ScanSafe}
	app.state.page.records = []*dirclient.RecordSummary{{CID: "a"}, {CID: "b"}, {CID: rt.cid}}
	app.rebuildRecordRows()
	if app.state.recordCursor != 2 {
		t.Fatalf("cursor = %d, want 2 (the popup's record)", app.state.recordCursor)
	}
	app.state.page.records = []*dirclient.RecordSummary{{CID: rt.cid, Scan: dirclient.ScanUnsafe}, {CID: "a"}}
	app.rebuildRecordRows()
	app.dismissStaleRecordTrust(g)
	if app.state.recordCursor != 0 || app.state.recordTrust != rt || rt.summary.Scan != dirclient.ScanUnsafe {
		t.Fatalf("cursor %d, popup kept %v, marks %v: want the record followed and its marks refreshed", app.state.recordCursor, app.state.recordTrust == rt, rt.summary.Scan)
	}
	app.state.page.records = []*dirclient.RecordSummary{{CID: "a"}}
	app.rebuildRecordRows()
	app.dismissStaleRecordTrust(g)
	if app.state.recordTrust != nil {
		t.Error("popup kept after its record left the list")
	}
}

func TestNetRecordTrust_FollowsRowAcrossReload(t *testing.T) {
	app, g, _ := trustPopupGui(t)
	row := dirclient.NetworkResult{CID: trustCID, PeerID: trustPeerID, DirAddr: trustPeerAddr}
	app.state.browse = browseNetwork
	app.state.net.results = []dirclient.NetworkResult{row}
	rt := networkTrustFromRow(row, netSyncEntry{}, defaultTheme, nil)
	app.state.recordTrust = rt
	// While the search reloads the row may be missing: the popup waits.
	app.state.net.loading = true
	app.state.net.results = nil
	app.dismissStaleRecordTrust(g)
	if app.state.recordTrust != rt {
		t.Fatal("popup closed while the search reloads")
	}
	app.state.net.loading = false
	app.state.net.results = []dirclient.NetworkResult{{CID: "another-cid", PeerID: trustPeerID, DirAddr: trustPeerAddr}, row}
	app.renderNetRecords()
	app.dismissStaleRecordTrust(g)
	if app.state.net.cursor != 1 || app.state.recordTrust != rt {
		t.Errorf("cursor %d, popup kept %v: want the row followed", app.state.net.cursor, app.state.recordTrust == rt)
	}
}

func TestNetRecordTrust_HandMoveCloses(t *testing.T) {
	for _, loading := range []bool{false, true} {
		t.Run(fmt.Sprintf("loading=%v", loading), func(t *testing.T) {
			app, g, _ := trustPopupGui(t)
			row := dirclient.NetworkResult{CID: trustCID, PeerID: trustPeerID, DirAddr: trustPeerAddr}
			other := dirclient.NetworkResult{CID: "another-cid", PeerID: trustPeerID, DirAddr: trustPeerAddr}
			app.state.browse = browseNetwork
			app.state.net.results = []dirclient.NetworkResult{row, other}
			app.state.recordTrust = networkTrustFromRow(row, netSyncEntry{}, defaultTheme, nil)
			app.state.net.loading = loading
			// A redraw alone never moves the cursor back (D53: only a reload follows).
			app.netRecordCursorDown(g)
			app.renderRecordsView(g)
			if app.state.net.cursor != 1 {
				t.Errorf("cursor = %d after j, want 1", app.state.net.cursor)
			}
			if app.state.recordTrust != nil {
				t.Error("popup kept after moving the cursor by hand")
			}
		})
	}
}

func TestNetRecordTrust_NoFetchHeaderAfterReload(t *testing.T) {
	app, g, _ := trustPopupGui(t)
	app.state.browse = browseNetwork
	noAddr := dirclient.NetworkResult{CID: trustCID, PeerID: trustPeerID}
	app.state.net.results = []dirclient.NetworkResult{noAddr}
	rt := networkTrustFromRow(noAddr, netSyncEntry{}, defaultTheme, nil)
	app.state.recordTrust = rt
	// A later search finds an address: the popup still has no sections, and says why.
	app.state.net.results = []dirclient.NetworkResult{{CID: trustCID, PeerID: trustPeerID, DirAddr: trustPeerAddr}}
	app.dismissStaleRecordTrust(g)
	if got := plainTrust(rt); !strings.Contains(got, netStateNotFetched) || strings.Contains(got, netStateNoAddress) {
		t.Errorf("no-fetch popup after an address appeared:\n%s", got)
	}

	// A popup that fetched from the peer never claims the row has no address.
	withAddr := dirclient.NetworkResult{CID: trustCID, PeerID: trustPeerID, DirAddr: trustPeerAddr}
	app.state.net.results = []dirclient.NetworkResult{withAddr}
	rt = networkTrustFromRow(withAddr, netSyncEntry{}, defaultTheme, nil)
	app.state.recordTrust = rt
	app.state.net.results = []dirclient.NetworkResult{noAddr}
	app.dismissStaleRecordTrust(g)
	if got := plainTrust(rt); strings.Contains(got, netStateNoAddress) || strings.Contains(got, netStateNotFetched) {
		t.Errorf("fetched popup after the address disappeared:\n%s", got)
	}
}

func TestFormatRecordTrust_ListedNoScanVerdict(t *testing.T) {
	t.Parallel()

	// D51: listed not scanned + all reports safe -> ? Safe with a muted note;
	// listed safe -> ✓ Safe; a network record (no listing) -> ✓ Safe.
	rt := loadedTrust()
	rt.summary = &dirclient.RecordSummary{Trusted: true, Verified: true, Scan: dirclient.ScanNone}
	raw := formatRecordTrust(rt, defaultTheme)
	got := stripANSI(raw)
	if !strings.HasPrefix(got, "✓ Trusted   ✓ Verified   ? Safe") || !strings.Contains(raw, defaultTheme.Color10+"The listing has no scan verdict. All attached reports are safe.") {
		t.Errorf("listed not scanned with safe reports:\n%s", got)
	}
	if !strings.Contains(got, scannerMCP+" 0.4.2  safe") {
		t.Errorf("each report should keep its own verdict:\n%s", got)
	}
	rt.summary = &dirclient.RecordSummary{Trusted: true, Verified: true, Scan: dirclient.ScanSafe}
	rt.body = ""
	if got := plainTrust(rt); !strings.HasPrefix(got, "✓ Trusted   ✓ Verified   ✓ Safe") || strings.Contains(got, "no scan verdict") {
		t.Errorf("listed safe with safe reports:\n%s", got)
	}
	rt.summary = nil
	if got := plainTrust(rt); !strings.Contains(got, "✓ Safe") || strings.Contains(got, "no scan verdict") {
		t.Errorf("network record with safe reports:\n%s", got)
	}
}

func TestNetworkRows_KeptRowShowsCurrentMatches(t *testing.T) {
	t.Parallel()

	// A kept row lists only the current search's matches; kept keeps them all.
	alpha := dirclient.NetworkQuery{Category: dirclient.FilterSkill, Value: "alpha"}
	beta := dirclient.NetworkQuery{Category: dirclient.FilterSkill, Value: "beta"}
	kept := map[string]dirclient.NetworkResult{trustCID: {CID: trustCID, Matched: []dirclient.NetworkQuery{alpha, beta}}}
	rows := networkRows(nil, kept, []dirclient.NetworkQuery{alpha}, 1)
	if len(rows) != 1 || rows[0].Score != 1 || !slices.Equal(rows[0].Matched, []dirclient.NetworkQuery{alpha}) {
		t.Fatalf("rows = %+v, want the kept row with only alpha", rows)
	}
	if len(kept[trustCID].Matched) != 2 {
		t.Error("kept row lost its other matches")
	}
}

// TestScanViewOf_Matrix pins the Safe mark and the Scans notes for every
// listing verdict against every scan state, so a change to one rule cannot
// silently break another.
func TestScanViewOf_Matrix(t *testing.T) {
	t.Parallel()

	safeRep := dirclient.ScanReport{Scanner: scannerMCP, Version: "1.5", Safe: true, ScannedAt: "2026-01-02T00:00:00Z"}
	unsafeRep := dirclient.ScanReport{Scanner: scannerMCP, Version: "2.0", ScannedAt: "2026-01-01T00:00:00Z"}
	unreadable := dirclient.ScanReport{Unreadable: true}
	streamErr := errors.New("pulling scan reports: server could not list referrers")
	unimpl := fmt.Errorf("pulling scan reports: %w", status.Error(codes.Unimplemented, "nope"))
	res := func(complete bool, reps ...dirclient.ScanReport) dirclient.ScanResult {
		return dirclient.ScanResult{Reports: reps, Complete: complete}
	}

	listings := []struct {
		name string
		l    *dirclient.RecordSummary
	}{
		{"network", nil},
		{"listed none", &dirclient.RecordSummary{Scan: dirclient.ScanNone}},
		{"listed safe", &dirclient.RecordSummary{Scan: dirclient.ScanSafe}},
		{"listed unsafe", &dirclient.RecordSummary{Scan: dirclient.ScanUnsafe}},
	}
	const y, n, u = triYes, triNo, triUnknown
	states := []struct {
		name  string
		s     section[dirclient.ScanResult]
		marks [4]tri // per listing, in the order above
	}{
		{"still loading", section[dirclient.ScanResult]{loading: true}, [4]tri{u, u, y, n}},
		{"unsupported", section[dirclient.ScanResult]{err: unimpl}, [4]tri{u, u, y, n}},
		{"error before reports", section[dirclient.ScanResult]{err: streamErr}, [4]tri{u, u, y, n}},
		{"error after safe", section[dirclient.ScanResult]{err: streamErr, val: res(false, safeRep)}, [4]tri{u, u, u, n}},
		{"error after unsafe", section[dirclient.ScanResult]{err: streamErr, val: res(false, unsafeRep)}, [4]tri{n, n, n, n}},
		{"error after unreadable", section[dirclient.ScanResult]{err: streamErr, val: res(false, unreadable)}, [4]tri{u, u, u, n}},
		{"unimplemented after safe", section[dirclient.ScanResult]{err: unimpl, val: res(false, safeRep)}, [4]tri{u, u, u, n}},
		{"complete empty", section[dirclient.ScanResult]{val: res(true)}, [4]tri{u, u, u, n}},
		{"complete safe", section[dirclient.ScanResult]{val: res(true, safeRep)}, [4]tri{y, u, y, n}},
		{"complete unsafe", section[dirclient.ScanResult]{val: res(true, safeRep, unsafeRep)}, [4]tri{n, n, n, n}},
		{"complete safe and unreadable", section[dirclient.ScanResult]{val: res(true, safeRep, unreadable)}, [4]tri{u, u, u, n}},
		{"budget exceeded safe", section[dirclient.ScanResult]{val: res(false, safeRep)}, [4]tri{u, u, u, n}},
		{"budget exceeded unsafe", section[dirclient.ScanResult]{val: res(false, unsafeRep)}, [4]tri{n, n, n, n}},
		{"older unsafe dropped", section[dirclient.ScanResult]{val: dirclient.ScanResult{Reports: []dirclient.ScanReport{safeRep}, Dropped: 1, DroppedUnsafe: true, Complete: true}}, [4]tri{n, n, n, n}},
		{"older unreadable dropped", section[dirclient.ScanResult]{val: dirclient.ScanResult{Reports: []dirclient.ScanReport{safeRep}, Dropped: 1, DroppedUnreadable: true, Complete: true}}, [4]tri{u, u, u, n}},
	}
	for _, st := range states {
		for i, ls := range listings {
			t.Run(st.name+"/"+ls.name, func(t *testing.T) {
				t.Parallel()
				sv := scanViewOf(ls.l, st.s, false, defaultTheme)
				// A gone record (a trust lookup said NotFound) lets only a listed
				// unsafe verdict stand in for the scans.
				if gone := scanViewOf(ls.l, st.s, true, defaultTheme); (st.s.loading || st.s.err != nil && len(st.s.val.Reports) == 0 && st.s.val.Dropped == 0) &&
					ls.l != nil && ls.l.Scan == dirclient.ScanSafe && gone.mark != triUnknown {
					t.Errorf("gone record: mark = %v, want unknown", gone.mark)
				}
				text := stripANSI(strings.Join(sv.lines, "\n"))
				if sv.mark != st.marks[i] {
					t.Errorf("mark = %v, want %v\n%s", sv.mark, st.marks[i], text)
				}
				// The listing's unsafe verdict is explained in every state.
				if hasNote := strings.Contains(text, listedUnsafeNote); hasNote != (ls.l != nil && ls.l.Scan == dirclient.ScanUnsafe) {
					t.Errorf("listed-unsafe note shown = %v\n%s", hasNote, text)
				}
				// The no-verdict note explains exactly the ? of complete safe reports.
				wantNoScan := ls.l != nil && ls.l.Scan == dirclient.ScanNone && st.s.err == nil && !st.s.loading && st.s.val.Verdict() == dirclient.ScanSafe
				if got := strings.Contains(text, listedNoScanNote); got != wantNoScan {
					t.Errorf("no-verdict note shown = %v, want %v\n%s", got, wantNoScan, text)
				}
				// A stream error is never swallowed, and reports read before it stay listed.
				if st.s.err != nil && !dirclient.IsUnsupported(st.s.err) && !strings.Contains(text, "could not list referrers") {
					t.Errorf("stream error not shown\n%s", text)
				}
				if st.s.err != nil && len(st.s.val.Reports) > 0 && !strings.Contains(text, "nope") && dirclient.IsUnsupported(st.s.err) {
					t.Errorf("error after reports not shown\n%s", text)
				}
				for _, r := range st.s.val.Reports {
					if !r.Unreadable && !strings.Contains(text, scannerMCP+" "+r.Version) {
						t.Errorf("report %s %s not listed\n%s", r.Scanner, r.Version, text)
					}
				}
			})
		}
	}
}

func TestRecordTrust_WaitsForResetReload(t *testing.T) {
	// startQuery(true) clears the rows and resets the cursor (so nothing from
	// the old query can be selected or acted on), then the popup waits for the
	// page: kept on its record if listed, closed with the cursor on top if not.
	app, g, rt := trustPopupGui(t)
	app.state.page.records = []*dirclient.RecordSummary{{CID: "a"}, {CID: "b"}, {CID: rt.cid}}
	app.rebuildRecordRows()
	reload := func(records ...*dirclient.RecordSummary) {
		app.state.page.reset()
		app.state.page.loading = true
		app.state.recordCursor = 0
		app.rebuildRecordRows()
		app.dismissStaleRecordTrust(g)
		if app.state.recordTrust != rt || len(app.state.recordDisplayRows) != 0 {
			t.Fatalf("while the page loads: popup kept %v, %d rows", app.state.recordTrust == rt, len(app.state.recordDisplayRows))
		}
		app.state.page.loading = false
		app.state.page.records = records
		app.rebuildRecordRows()
		app.dismissStaleRecordTrust(g)
	}
	reload(&dirclient.RecordSummary{CID: "x"}, &dirclient.RecordSummary{CID: rt.cid})
	if app.state.recordCursor != 1 || app.state.recordTrust != rt {
		t.Fatalf("cursor %d, popup kept %v: want the record followed", app.state.recordCursor, app.state.recordTrust == rt)
	}
	reload(&dirclient.RecordSummary{CID: "x"}, &dirclient.RecordSummary{CID: "y"}, &dirclient.RecordSummary{CID: "z"})
	if app.state.recordCursor != 0 || app.state.recordTrust != nil {
		t.Errorf("cursor %d, popup kept %v: want the popup closed and the cursor on top", app.state.recordCursor, app.state.recordTrust != nil)
	}
}

func TestRecordTrust_FilterClickKeepsPopup(t *testing.T) {
	// A filter click, like a keyboard toggle, leaves the record's trust popup
	// to the reload (D53) instead of closing it first.
	app, g, rt := trustPopupGui(t)
	v, err := g.View(viewFilters)
	if err != nil {
		t.Fatal(err)
	}
	_ = v.SetOrigin(0, 10000) // a click below every row: nothing toggles
	_ = app.filterMouseClick(g, v)
	if app.state.recordTrust != rt {
		t.Error("filter click closed the record trust popup")
	}
}

func TestNetRecordTrust_RedrawFollowsRow(t *testing.T) {
	// A background delete drops a kept row and redraws through
	// renderRecordsView: the cursor stays on the popup's row.
	app, g, _ := trustPopupGui(t)
	row := dirclient.NetworkResult{CID: trustCID, PeerID: trustPeerID, DirAddr: trustPeerAddr}
	other := dirclient.NetworkResult{CID: "deleted-cid", PeerID: trustPeerID, DirAddr: trustPeerAddr}
	app.state.browse = browseNetwork
	rt := networkTrustFromRow(row, netSyncEntry{}, defaultTheme, nil)
	app.state.recordTrust = rt
	third := dirclient.NetworkResult{CID: "third-cid", PeerID: trustPeerID, DirAddr: trustPeerAddr}
	app.state.net.results = []dirclient.NetworkResult{other, row, third}
	app.state.net.cursor = 1
	app.state.net.results = []dirclient.NetworkResult{row, third} // "other" deleted
	app.renderRecordsView(g)
	if app.state.net.cursor != 0 || app.state.recordTrust != rt {
		t.Errorf("cursor %d, popup kept %v: want the row followed", app.state.net.cursor, app.state.recordTrust == rt)
	}
}

func TestOpenInfoPopup_OtherPanelClearsRecordState(t *testing.T) {
	// A filter description replacing a record's trust popup leaves no record
	// state behind, so Records i opens the record instead of closing the
	// filter popup.
	app, g, rt := trustPopupGui(t)
	ctx, cancel := context.WithCancel(context.Background())
	rt.cancel = cancel
	app.state.filters.inlineDesc = "skill-1"
	app.openInfoPopup(g, viewFilters)
	if app.state.recordInfoCID != "" || app.state.recordTrust != nil || ctx.Err() == nil {
		t.Errorf("record state kept: cid %q, trust %v", app.state.recordInfoCID, app.state.recordTrust != nil)
	}
	if app.state.filters.inlineDesc != "skill-1" {
		t.Error("the opening panel's own state was cleared")
	}
	app.state.recordInfoCID = trustCID
	app.openInfoPopup(g, viewRecords)
	if app.state.filters.inlineDesc != "" {
		t.Error("filter state kept after a Records popup replaced it")
	}
	if app.state.recordInfoCID != trustCID {
		t.Error("the opening panel's own state was cleared")
	}
}

func TestListUntilRecord(t *testing.T) {
	recs := func(cids ...string) []*dirclient.RecordSummary {
		out := make([]*dirclient.RecordSummary, len(cids))
		for i, c := range cids {
			out[i] = &dirclient.RecordSummary{CID: c}
		}
		return out
	}
	server := recs("a", "b", "c", "d", "e", "f")
	var calls int
	fetch := func(limit, offset uint32) (*dirclient.SummaryPage, error) {
		calls++
		end := min(int(offset+limit), len(server))
		return &dirclient.SummaryPage{Records: slices.Clone(server[offset:end]), HasMore: end < len(server), Total: uint32(len(server))}, nil
	}
	for _, tc := range []struct {
		name      string
		cid       string
		depth     int
		wantLen   int
		wantCalls int
	}{
		{"no popup reads one page", "", 6, 2, 1},
		{"on the first page", "b", 6, 2, 1},
		{"on a later page", "e", 6, 6, 3},
		{"beyond the depth", "f", 4, 4, 2},
		{"the last page asks only for the rest of depth", "f", 5, 5, 3},
		{"not listed", "zz", 100, 6, 3},
	} {
		calls = 0
		page, err := listUntilRecord(fetch, 2, tc.cid, tc.depth)
		if err != nil || len(page.Records) != tc.wantLen || calls != tc.wantCalls {
			t.Errorf("%s: err %v, %d records in %d calls; want %d in %d", tc.name, err, len(page.Records), calls, tc.wantLen, tc.wantCalls)
		}
		if tc.wantLen == 6 && page.HasMore {
			t.Errorf("%s: HasMore after the last page", tc.name)
		}
	}
	stuck := func(_, offset uint32) (*dirclient.SummaryPage, error) {
		if offset > 0 {
			return &dirclient.SummaryPage{HasMore: true}, nil
		}
		return &dirclient.SummaryPage{Records: recs("a"), HasMore: true}, nil
	}
	if page, err := listUntilRecord(stuck, 2, "zz", 100); err != nil || len(page.Records) != 1 {
		t.Errorf("a server that does not advance: err %v, %d records", err, len(page.Records))
	}
	shrunk := func(_, offset uint32) (*dirclient.SummaryPage, error) {
		if offset > 0 {
			return &dirclient.SummaryPage{Total: 1}, nil // the rest was deleted meanwhile
		}
		return &dirclient.SummaryPage{Records: recs("a"), HasMore: true, Total: 3}, nil
	}
	if page, _ := listUntilRecord(shrunk, 2, "zz", 100); page.HasMore || page.Total != 1 {
		t.Errorf("an empty last page: HasMore %v, Total %d; want false, 1", page.HasMore, page.Total)
	}
	failing := func(_, offset uint32) (*dirclient.SummaryPage, error) {
		if offset > 0 {
			return nil, errors.New("boom")
		}
		return &dirclient.SummaryPage{Records: recs("a"), HasMore: true}, nil
	}
	if _, err := listUntilRecord(failing, 2, "zz", 100); err == nil {
		t.Error("a failed later page was not reported")
	}
}

func TestRecordTrust_DeletingItsRecordCloses(t *testing.T) {
	// Deleting the popup's own record closes it before the reload, which
	// would otherwise read pages looking for it.
	app, g, rt := trustPopupGui(t)
	app.state.browse = browseLocal
	other := &dirclient.RecordSummary{CID: "kept-cid"}
	app.state.page.records = []*dirclient.RecordSummary{{CID: rt.cid}, other}
	app.removeRecordFromState(other.CID)
	if app.state.recordTrust != rt {
		t.Fatal("deleting another record closed the popup")
	}
	app.removeRecordFromState(rt.cid)
	if app.state.recordTrust != nil {
		t.Error("popup still open on its deleted record")
	}
	if app.trustPopupFollowsLocalRecord() {
		t.Error("a reload follows the deleted record")
	}
	if ipv, _ := g.View(viewInfoPopup); ipv.Visible {
		t.Error("popup view still visible")
	}
}

func TestReloadMissedPopup(t *testing.T) {
	app, _, rt := trustPopupGui(t)
	app.state.browse = browseLocal
	more := &dirclient.SummaryPage{Records: []*dirclient.RecordSummary{{CID: "first"}}, HasMore: true}
	if !app.reloadMissedPopup("", more) {
		t.Error("a popup opened during the reload, on a later page, was not followed")
	}
	if app.reloadMissedPopup(rt.cid, more) {
		t.Error("a reload that followed the popup starts over")
	}
	if app.reloadMissedPopup("", &dirclient.SummaryPage{Records: more.Records}) {
		t.Error("starts over although no pages remain")
	}
	if app.reloadMissedPopup("", &dirclient.SummaryPage{Records: []*dirclient.RecordSummary{{CID: rt.cid}}, HasMore: true}) {
		t.Error("starts over although the record was read")
	}
	app.state.recordTrust = nil
	if app.reloadMissedPopup("", more) {
		t.Error("starts over with no popup")
	}
}

func TestNetTrustHeader_SyncStatus(t *testing.T) {
	row := dirclient.NetworkResult{CID: trustCID, PeerID: trustPeerID, DirAddr: trustPeerAddr}
	for _, tc := range []struct {
		name     string
		st       netSyncEntry
		fromPeer bool
		want     string
		reopen   bool
	}{
		{"not synced", netSyncEntry{}, true, "", false},
		{"syncing", netSyncEntry{status: netSyncing}, true, netStatusSyncing, false},
		{"synced, details from this node", netSyncEntry{status: netSynced}, false, netStatusSynced, false},
		{"synced, details from the peer", netSyncEntry{status: netSynced}, true, netStatusSynced, true},
	} {
		h, _ := netTrustHeader(row, tc.st, defaultTheme, "", tc.fromPeer)
		if tc.want != "" && !strings.Contains(h, tc.want) || tc.want == "" && (strings.Contains(h, netStatusSyncing) || strings.Contains(h, netStatusSynced)) {
			t.Errorf("%s: header %q", tc.name, h)
		}
		if strings.Contains(h, netStatusReopen) != tc.reopen {
			t.Errorf("%s: reopen hint %v, want %v", tc.name, !tc.reopen, tc.reopen)
		}
	}
	if netTrustKeyOf(row, netSyncEntry{}) == netTrustKeyOf(row, netSyncEntry{status: netSyncing}) {
		t.Error("starting a sync does not change the key, so the header is not refreshed")
	}
}

func TestReloadDepth(t *testing.T) {
	app := &Gui{}
	rows := func(n int) []*dirclient.RecordSummary {
		out := make([]*dirclient.RecordSummary, n)
		for i := range out {
			out[i] = &dirclient.RecordSummary{CID: fmt.Sprint(i)}
		}
		return out
	}
	app.state.page.records = rows(120)
	if d := app.reloadDepth(); d != 120 {
		t.Fatalf("loaded pages: depth %d, want 120", d)
	}
	// startQuery records the depth, then a reload is in flight with the
	// pages cleared and the rows on screen.
	app.state.page.reset()
	app.state.page.loadedDepth, app.state.page.loading = 120, true
	app.state.page.records = nil
	app.rebuildRecordRows() // a delete meanwhile rebuilt the rows from no pages
	if d := app.reloadDepth(); d != 120 {
		t.Errorf("superseding reload after the rows collapsed: depth %d, want 120", d)
	}
	// The reload landed with one page: that is the depth from now on.
	app.state.page.loading, app.state.page.loadedDepth = false, 0
	app.state.page.records = rows(50)
	app.rebuildRecordRows()
	if d := app.reloadDepth(); d != 50 {
		t.Errorf("after the reload landed: depth %d, want 50", d)
	}
}

func TestNetRecordTrust_HeaderRefreshesWhileSearchReloads(t *testing.T) {
	// A sync that finishes while a search reloads updates the popup of a
	// row still on screen.
	app, g, _ := trustPopupGui(t)
	row := dirclient.NetworkResult{CID: trustCID, PeerID: trustPeerID, DirAddr: trustPeerAddr}
	app.state.browse = browseNetwork
	app.state.net.results = []dirclient.NetworkResult{row}
	app.state.net.status = map[string]netSyncEntry{trustCID: {status: netSyncing}}
	rt := networkTrustFromRow(row, app.state.net.status[trustCID], defaultTheme, nil)
	app.state.recordTrust = rt
	app.state.net.loading = true
	app.state.net.status[trustCID] = netSyncEntry{status: netSynced}
	app.dismissStaleRecordTrust(g)
	if app.state.recordTrust != rt || !strings.Contains(rt.header, netStatusSynced) {
		t.Errorf("popup kept %v, header %q: want the synced status", app.state.recordTrust == rt, rt.header)
	}
}

func TestNetRecordTrust_NodeCopyGone(t *testing.T) {
	// A popup that fetched from this node says so once the row is no longer
	// marked synced, instead of showing the node's verdicts under the peer.
	app, g, _ := trustPopupGui(t)
	row := dirclient.NetworkResult{CID: trustCID, PeerID: trustPeerID, DirAddr: trustPeerAddr}
	app.state.browse = browseNetwork
	app.state.net.results = []dirclient.NetworkResult{row}
	app.state.net.status = map[string]netSyncEntry{trustCID: {status: netSynced}}
	rt := networkTrustFromRow(row, app.state.net.status[trustCID], defaultTheme, nil)
	if rt.peer != "" {
		t.Fatal("details of a synced row did not come from this node")
	}
	app.state.recordTrust = rt
	app.state.net.status = nil // the local copy was deleted
	app.dismissStaleRecordTrust(g)
	if app.state.recordTrust != rt || !strings.Contains(rt.header, netStateNodeCopyGone) || !strings.Contains(rt.header, netStateAskPeer) {
		t.Errorf("popup kept %v, header %q", app.state.recordTrust == rt, rt.header)
	}
}

func TestRemoveRecordFromState_DuringReloadKeepsRows(t *testing.T) {
	// A delete that lands while a reload has cleared the pages drops only its
	// row: the rest stay on screen, so the cursor and Preview have a record.
	app := &Gui{}
	for _, c := range []string{"a", "b", "c"} {
		app.state.page.records = append(app.state.page.records, &dirclient.RecordSummary{CID: c})
	}
	app.rebuildRecordRows()
	app.state.recordCursor = 2 // on "c"
	app.state.page.reset()
	app.state.page.loading = true
	app.removeRecordFromState("a")
	if n := len(app.state.recordDisplayRows); n != 2 {
		t.Fatalf("%d rows, want 2", n)
	}
	if cid := app.cursorRecordCID(); cid != "c" {
		t.Errorf("cursor on %q, want c", cid)
	}
	app.removeRecordFromState("c")
	if cid := app.cursorRecordCID(); cid != "b" {
		t.Errorf("cursor on %q after its row went, want b", cid)
	}
}

func TestHangWrap(t *testing.T) {
	t.Parallel()

	red := "\x1b[31m"
	wide := "\u65e5\u672c\u8a9e" // three double-width characters
	tests := []struct {
		name  string
		in    string
		width int
		want  string
	}{
		{"fits", "    short line", 20, "    short line"},
		{"hangs under the indent", "    aaa bbb ccc ddd", 12, "    aaa bbb\n    ccc ddd"},
		{"colors take no room", "  " + red + "aaa bbb" + ansiReset, 9, "  " + red + "aaa bbb" + ansiReset},
		{"long word is cut", "  abcdefghij", 6, "  abcd\n  efgh\n  ij"},
		{"each line on its own", "a b c\n  d e f", 3, "a b\nc\n  d\ne f"}, // too deep to hang at width 3,
		{"no width", "aaa bbb", 0, "aaa bbb"},
		{"accents are one column", "a éééééé", 6, "a\néééééé"},
		{"accents after a break", "  aa éé éé", 7, "  aa éé\n  éé"},
		{"wide characters take two", wide + " " + wide, 6, wide + "\n" + wide},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := hangWrap(tt.in, tt.width); got != tt.want {
				t.Errorf("hangWrap(%q, %d) = %q, want %q", tt.in, tt.width, got, tt.want)
			}
			for _, line := range strings.Split(hangWrap(tt.in, tt.width), "\n") {
				if tt.width > 0 && displayWidth(line) > tt.width {
					t.Errorf("line %q is wider than %d", line, tt.width)
				}
			}
		})
	}
}

func TestNetRecordTrust_OtherPeerCloses(t *testing.T) {
	// A refreshed search that lists the CID from another peer closes a popup
	// whose details came from the first peer, instead of putting the second
	// peer's address above the first peer's verdicts. Details from this node
	// stay: they don't depend on the peer.
	for _, synced := range []bool{false, true} {
		t.Run(fmt.Sprintf("synced=%v", synced), func(t *testing.T) {
			testNetTrustOtherPeer(t, synced)
		})
	}
}

func testNetTrustOtherPeer(t *testing.T, synced bool) {
	t.Helper()
	app, g, _ := trustPopupGui(t)
	row := dirclient.NetworkResult{CID: trustCID, PeerID: trustPeerID, DirAddr: trustPeerAddr}
	app.state.browse = browseNetwork
	app.state.net.results = []dirclient.NetworkResult{row}
	if synced {
		app.state.net.status = map[string]netSyncEntry{trustCID: {status: netSynced}}
	}
	rt := networkTrustFromRow(row, app.state.net.status[trustCID], defaultTheme, nil)
	app.state.recordTrust = rt
	app.state.net.results = []dirclient.NetworkResult{{CID: trustCID, PeerID: "peer-b", DirAddr: "b.example:8888"}}
	app.dismissStaleRecordTrust(g)
	if kept := app.state.recordTrust == rt; kept != synced {
		t.Errorf("synced %v: popup kept %v, want %v", synced, kept, synced)
	}
	if synced && !strings.Contains(stripANSI(rt.header), "peer-b") {
		t.Errorf("node-sourced header not refreshed: %q", stripANSI(rt.header))
	}
}

func TestRewrapInfoPopup_AfterResize(t *testing.T) {
	// The popup's text is written again, at the same scroll position, only
	// when the width it was wrapped for changed.
	app, g, _ := trustPopupGui(t)
	app.renderInfoPopup(g)
	maxW := app.infoPopupMaxWidth()
	if app.state.infoPopupWrapW != maxW {
		t.Fatalf("wrap width %d after render, want %d", app.state.infoPopupWrapW, maxW)
	}
	ipv, _ := g.View(viewInfoPopup)
	_ = ipv.SetOrigin(0, 2)
	app.rewrapInfoPopup(g, maxW)
	if _, y := ipv.Origin(); y != 2 {
		t.Fatalf("same width: origin %d, want the popup left alone", y)
	}
	app.state.infoPopupWrapW = maxW + 20 // written before the terminal shrank
	app.rewrapInfoPopup(g, maxW)
	if app.state.infoPopupWrapW != maxW {
		t.Errorf("after a resize: wrap width %d, want %d", app.state.infoPopupWrapW, maxW)
	}
	if _, y := ipv.Origin(); y != 2 {
		t.Errorf("after a resize: origin %d, want the scroll position kept", y)
	}
}
