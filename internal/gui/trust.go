// Copyright AGNTCY Contributors (https://github.com/agntcy)
// SPDX-License-Identifier: Apache-2.0

package gui

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/agntcy/lazydir/internal/dirclient"
	"github.com/jesseduffield/gocui"
)

// trustFetchTimeout bounds each of the info popup's trust calls.
const trustFetchTimeout = 10 * time.Second

// maxFindingsPerReport bounds the findings listed under one scan report, so a
// peer cannot make the popup render an unbounded list. The most severe are
// listed first, so those left out are never worse than those shown.
const maxFindingsPerReport = 20

// severityRank orders finding severities for listing; "" (unspecified) and
// unknown names rank lowest.
var severityRank = map[string]int{"none": 1, "info": 2, "low": 3, "medium": 4, "high": 5, "critical": 6}

// section is one independently loading part of the info popup.
type section[T any] struct {
	loading bool
	val     T
	err     error
}

// recordTrust holds the trust details of the record whose info popup is open.
// Fetch results only land while it is app.state.recordTrust.
type recordTrust struct {
	cid     string
	summary *dirclient.RecordSummary // set for local records; nil → derive from details
	header  string                   // network rows: sync error and search-result info, shown under the summary
	syncErr string                   // network rows: why the sync failed, "" otherwise
	peer    string                   // peer ID when the details come from that peer, "" otherwise
	noFetch bool                     // no source to ask: only the summary and header render
	cancel  context.CancelFunc       // ends the fetches still running; nil when none started
	netKey  *netTrustKey             // network rows: the source the details came from; nil for local rows
	matched []dirclient.NetworkQuery // network rows: the search matches shown in the header
	body    string                   // formatRecordTrust's output, cached for layout passes; "" when stale
	sigs    section[*dirclient.SignatureStatus]
	scans   section[dirclient.ScanResult]
	ident   section[*dirclient.IdentityStatus]
	info    section[*dirclient.RecordInfo]
}

func newRecordTrust(cid string, summary *dirclient.RecordSummary) *recordTrust {
	return &recordTrust{
		cid:     cid,
		summary: summary,
		sigs:    section[*dirclient.SignatureStatus]{loading: true},
		scans:   section[dirclient.ScanResult]{loading: true},
		ident:   section[*dirclient.IdentityStatus]{loading: true},
		info:    section[*dirclient.RecordInfo]{loading: true},
	}
}

// stop cancels the fetches still running for rt.
func (rt *recordTrust) stop() {
	if rt != nil && rt.cancel != nil {
		rt.cancel()
	}
}

// startTrustFetch fetches each section of rt from src concurrently and
// re-renders the info popup as each one lands.
func (app *Gui) startTrustFetch(rt *recordTrust, src *dirclient.TrustSource) {
	parent, cancel := context.WithCancel(context.Background())
	rt.cancel = cancel
	run := func(fetch func(ctx context.Context) func() bool) {
		go func() {
			ctx, stop := context.WithTimeout(parent, trustFetchTimeout)
			apply := fetch(ctx)
			stop()
			if parent.Err() != nil {
				return // the popup was closed or replaced
			}
			app.g.Update(func(g *gocui.Gui) error {
				if apply() {
					app.refreshTrustPopup(g)
				}
				return nil
			})
		}()
	}
	run(func(ctx context.Context) func() bool {
		v, err := src.Signatures(ctx, rt.cid)
		return func() bool { return app.applyTrustSigs(rt, v, err) }
	})
	run(func(ctx context.Context) func() bool {
		v, err := src.ScanReports(ctx, rt.cid)
		return func() bool { return app.applyTrustScans(rt, v, err) }
	})
	run(func(ctx context.Context) func() bool {
		v, err := src.IdentityStatus(ctx, rt.cid)
		return func() bool { return app.applyTrustIdent(rt, v, err) }
	})
	run(func(ctx context.Context) func() bool {
		v, err := src.Info(ctx, rt.cid)
		return func() bool { return app.applyTrustInfo(rt, v, err) }
	})
}

// applySection stores a fetch result in s, unless rt is no longer the open
// popup's. It reports whether it stored it. Must run on the GUI goroutine.
func applySection[T any](app *Gui, rt *recordTrust, s *section[T], v T, err error) bool {
	if app.state.recordTrust != rt {
		return false
	}
	*s = section[T]{val: v, err: err}
	rt.body = ""
	return true
}

func (app *Gui) applyTrustSigs(rt *recordTrust, v *dirclient.SignatureStatus, err error) bool {
	return applySection(app, rt, &rt.sigs, v, err)
}

func (app *Gui) applyTrustScans(rt *recordTrust, v dirclient.ScanResult, err error) bool {
	return applySection(app, rt, &rt.scans, v, err)
}

func (app *Gui) applyTrustIdent(rt *recordTrust, v *dirclient.IdentityStatus, err error) bool {
	return applySection(app, rt, &rt.ident, v, err)
}

func (app *Gui) applyTrustInfo(rt *recordTrust, v *dirclient.RecordInfo, err error) bool {
	return applySection(app, rt, &rt.info, v, err)
}

// tri is a summary mark: a verdict the server gave, or unknown.
type tri int

const (
	triUnknown tri = iota
	triYes
	triNo
)

// trustSummary is the info popup's Trusted / Verified / Safe line.
type trustSummary struct{ trusted, verified, safe tri }

func triOf(b bool) tri {
	if b {
		return triYes
	}
	return triNo
}

func triOfScan(v dirclient.ScanVerdict) tri {
	switch v {
	case dirclient.ScanSafe:
		return triYes
	case dirclient.ScanUnsafe:
		return triNo
	default:
		return triUnknown
	}
}

// summaryFromRecord is the summary line for a listed record, whose status
// the server sent with the listing.
func summaryFromRecord(r *dirclient.RecordSummary) trustSummary {
	return trustSummary{trusted: triOf(r.Trusted), verified: triOf(r.Verified), safe: triOfScan(r.Scan)}
}

// summaryFromDetails derives the Trusted and Verified marks from the fetched
// details. A section still loading or failed leaves its mark unknown. Safe
// comes from scanViewOf.
func summaryFromDetails(rt *recordTrust) trustSummary {
	var s trustSummary
	if !rt.sigs.loading && rt.sigs.err == nil && rt.sigs.val != nil {
		s.trusted = triOf(rt.sigs.val.Success)
	}
	if !rt.ident.loading && rt.ident.err == nil && rt.ident.val != nil {
		// Like an empty signature result, a loaded status without a verified
		// owner claim is a verdict, not an unknown the listing can fill in.
		owner := rt.ident.val.Owner
		s.verified = triOf(owner != nil && owner.State == dirclient.ClaimVerified)
	}
	return s
}

// trustSummaryOf is the popup's summary line and its Scans section. The
// fetched details decide Trusted and Verified, and a local record's listing
// fills in a mark they leave unknown, except when a trust lookup says the
// server has no such record (NotFound): the listing's marks then describe a
// record that is gone (a listed unsafe verdict still stands in scanViewOf).
// On Directory v1.9 that answer comes from GetIdentityStatus: PullReferrer
// reports a missing record as an empty response, and Signatures maps a
// Verify NotFound to an empty status. A metadata Pull NotFound does not
// count: Directory also reports a resolve or blob-fetch failure that way.
// Every Safe rule is in scanViewOf.
func trustSummaryOf(rt *recordTrust, t Theme) (trustSummary, scanView) {
	gone := dirclient.IsNotFound(rt.sigs.err) || dirclient.IsNotFound(rt.ident.err) ||
		dirclient.IsNotFound(rt.scans.err)
	s := summaryFromDetails(rt)
	if rt.summary != nil && !gone {
		listed := summaryFromRecord(rt.summary)
		if s.trusted == triUnknown {
			s.trusted = listed.trusted
		}
		if s.verified == triUnknown {
			s.verified = listed.verified
		}
	}
	sv := scanViewOf(rt.summary, rt.scans, gone, t)
	s.safe = sv.mark
	return s, sv
}

// Info popup status marks: a check and a cross in the trust badges' colors,
// and a dim question mark for a status the server gave no verdict on.
const (
	markYes     = "✓"
	markNo      = "✗"
	markUnknown = "?"
)

func triMark(v tri, t Theme) string {
	switch v {
	case triYes:
		return t.Color9 + markYes + t.Reset
	case triNo:
		return t.Color6 + markNo + t.Reset
	default:
		return t.Color10 + markUnknown + t.Reset
	}
}

// formatTrustLine renders the summary line, each item led by its mark.
func formatTrustLine(s trustSummary, t Theme) string {
	return fmt.Sprintf("%s %sTrusted%s   %s %sVerified%s   %s %sSafe%s",
		triMark(s.trusted, t), t.Color5, t.Reset,
		triMark(s.verified, t), t.Color5, t.Reset,
		triMark(s.safe, t), t.Color5, t.Reset)
}

// formatRecordTrust renders the info popup body: the summary line, then the
// Signatures, Scans, Identity & ownership and Metadata sections.
func formatRecordTrust(rt *recordTrust, t Theme) string {
	summary, scans := trustSummaryOf(rt, t)
	var sb strings.Builder
	sb.WriteString(formatTrustLine(summary, t))
	if rt.peer != "" {
		sb.WriteString("  " + t.Color2 + fmt.Sprintf(netStateReportedByPeer, plainText(rt.peer)) + t.Reset)
	}
	if rt.header != "" {
		sb.WriteString("\n\n" + strings.TrimRight(rt.header, "\n"))
	}
	if rt.noFetch {
		return sb.String()
	}
	writeSection(&sb, "Signatures", rt.sigs, formatSignatures, t)
	writeLines(&sb, "Scans", scans.lines, t)
	writeSection(&sb, "Identity & ownership", rt.ident, formatIdentity, t)
	writeSection(&sb, "Metadata", rt.info, formatMetadata, t)
	return sb.String()
}

// writeSection appends a heading and the section's lines, or its loading,
// unsupported or error note.
func writeSection[T any](sb *strings.Builder, heading string, s section[T], render func(T, Theme) []string, t Theme) {
	var lines []string
	switch {
	case s.loading:
		lines = []string{muted("loading…", t)}
	case dirclient.IsUnsupported(s.err):
		lines = []string{muted("not supported by this server", t)}
	case s.err != nil:
		lines = []string{t.Color6 + plainText(s.err.Error()) + t.Reset}
	default:
		lines = render(s.val, t)
	}
	writeLines(sb, heading, lines, t)
}

// writeLines appends a heading and lines, each line indented once.
func writeLines(sb *strings.Builder, heading string, lines []string, t Theme) {
	fmt.Fprintf(sb, "\n\n%s%s%s", t.Color5, heading, t.Reset)
	for _, l := range lines {
		sb.WriteString("\n" + indent1 + l)
	}
}

func muted(s string, t Theme) string { return t.Color10 + s + t.Reset }

// plainText replaces every control character (ESC, CSI/OSC introducers, CR,
// LF, TAB, DEL, C1) and every format character (bidi overrides and isolates,
// zero-width characters) with a space, so text from a server or peer cannot
// add colors, escape sequences or rows to a gocui view, or reorder or hide
// parts of itself.
func plainText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
}

// unreadableKey stands in for a key signer's key that does not parse.
const unreadableKey = "unreadable key"

// keyFingerprint identifies a key signer by "SHA256:" plus the unpadded base64
// SHA-256 of the DER SubjectPublicKeyInfo. The server sends the key
// PEM-encoded; bare base64 DER is accepted too. The result is one line of
// ASCII and never echoes the input.
func keyFingerprint(k string) string {
	var der []byte
	if block, _ := pem.Decode([]byte(k)); block != nil {
		if block.Type != "PUBLIC KEY" {
			return unreadableKey
		}
		der = block.Bytes
	} else if b, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(k), "")); err == nil {
		der = b
	}
	if _, err := x509.ParsePKIXPublicKey(der); err != nil {
		return unreadableKey
	}
	sum := sha256.Sum256(der)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:])
}

func formatSignatures(s *dirclient.SignatureStatus, t Theme) []string {
	if s == nil {
		s = &dirclient.SignatureStatus{}
	}
	var lines []string
	switch {
	case s.Success: // the count stays, even "0 verified signers"
		noun := "signers"
		if len(s.Signers) == 1 {
			noun = "signer"
		}
		lines = append(lines, fmt.Sprintf("%s%d verified %s%s", t.Color9, len(s.Signers), noun, t.Reset))
	case s.Error != "":
		lines = append(lines, t.Color6+plainText(s.Error)+t.Reset)
	case len(s.Signers) == 0:
		return []string{muted("no verified signatures", t)}
	default:
		lines = append(lines, t.Color6+"verification failed"+t.Reset)
	}
	if s.Success && s.Error != "" { // some signature failed beside the verified ones
		lines = append(lines, t.Color6+plainText(s.Error)+t.Reset)
	}
	for _, sg := range s.Signers {
		switch sg.Kind {
		case dirclient.SignerKey:
			lines = append(lines, fmt.Sprintf("%skey%s   %s  %s", t.Color10, t.Reset, plainText(sg.Algorithm), keyFingerprint(sg.PublicKey)))
		case dirclient.SignerOIDC:
			// The subject (often a long workflow URL) gets its own line,
			// lined up under the issuer, so the view doesn't wrap it to
			// column 0.
			lines = append(lines,
				fmt.Sprintf("%soidc%s  %s", t.Color10, t.Reset, plainText(sg.Issuer)),
				"      "+plainText(sg.Subject))
		default:
			lines = append(lines, muted("unknown signer", t))
		}
	}
	return lines
}

// listedUnsafeNote says the listing marks the record unsafe; it shows in
// every Scans state of such a record (D52). listedNoScanNote explains the ?
// Safe mark of a record the listing has no scan verdict for (D51).
const (
	listedUnsafeNote = "The listing reports an unsafe scan."
	listedNoScanNote = "The listing has no scan verdict. All attached reports are safe."
)

// scanView is the Safe mark and the Scans section's lines.
type scanView struct {
	mark  tri
	lines []string
}

// scanViewOf decides a record's Safe mark and Scans section from its listing
// (nil for a network row, which has none) and the fetched scan reports. Every
// Safe rule lives here:
//   - A listed unsafe verdict always makes Safe ✗, and the section says so in
//     every state: the server indexes that verdict even when it could not
//     store the report.
//   - While the scans load, or when the lookup fails before any report
//     arrives, the listing's mark stands in, unless the record is gone (a
//     trust lookup answered NotFound; see trustSummaryOf).
//   - Any report read, listed or not, that is unsafe makes Safe ✗.
//   - Reports read before a stream error are listed under the error. The
//     result is incomplete, so Safe is ? unless one of them is unsafe.
//   - Complete safe reports give ✓, except when the listing has no scan
//     verdict (after a failed rescan, or on any v1.8 server): ? with a note.
//   - A complete result without reports is "not scanned" (?).
func scanViewOf(listed *dirclient.RecordSummary, s section[dirclient.ScanResult], gone bool, t Theme) scanView {
	red := func(x string) string { return t.Color6 + x + t.Reset }
	listedUnsafe := listed != nil && listed.Scan == dirclient.ScanUnsafe
	var sv scanView
	// head is the section's verdict line (or loading, unsupported or error
	// note); the listing's unsafe note follows it in every state.
	head := func(line string, rest ...string) {
		sv.lines = append(sv.lines, line)
		if listedUnsafe {
			sv.lines = append(sv.lines, red(listedUnsafeNote))
		}
		sv.lines = append(sv.lines, rest...)
	}
	res := s.val
	read := len(res.Reports) + res.Dropped
	if s.loading || (s.err != nil && read == 0) {
		switch {
		case s.loading:
			head(muted("loading…", t))
		case dirclient.IsUnsupported(s.err):
			head(muted("not supported by this server", t))
		default:
			head(red(plainText(s.err.Error())))
		}
		if listed != nil && (listedUnsafe || !gone) {
			sv.mark = triOfScan(listed.Scan)
		}
		return sv
	}
	if s.err != nil {
		sv.lines = append(sv.lines, red(plainText(s.err.Error())))
	}
	switch v := res.Verdict(); {
	case v == dirclient.ScanNone: // complete, and no report attached
		if listedUnsafe {
			sv.mark = triNo
			head(red("unsafe"), muted("no scan reports available", t))
		} else {
			head(muted("not scanned", t))
		}
		return sv
	case v == dirclient.ScanUnsafe || listedUnsafe:
		sv.mark = triNo
		head(red("unsafe"))
	case v == dirclient.ScanSafe && listed != nil && listed.Scan == dirclient.ScanNone:
		head(muted("unknown", t), muted(listedNoScanNote, t))
	case v == dirclient.ScanSafe:
		sv.mark = triYes
		head(t.Color9 + "safe" + t.Reset)
	default:
		head(muted("unknown", t))
	}
	if !res.Complete {
		sv.lines = append(sv.lines, red(fmt.Sprintf("scan report list incomplete (%d retained)", len(res.Reports))))
	}
	sv.lines = append(sv.lines, formatScanReports(res, t)...)
	return sv
}

// formatScanReports lists the reports kept, newest first: a line on the older
// ones not kept, then one line per report with its findings, then a count of
// the reports that could not be read.
func formatScanReports(res dirclient.ScanResult, t Theme) []string {
	reports := res.Reports
	var lines []string
	if res.Dropped > 0 {
		// The verdict counts the older reports too; say when one decides it.
		of := fmt.Sprintf("showing the %d newest of %d scan reports", len(reports), len(reports)+res.Dropped)
		if !res.Complete {
			of += " read" // more may exist on the server
		}
		lines = append(lines, muted(of, t))
		if res.DroppedUnsafe {
			lines = append(lines, t.Color6+"an older report not shown is unsafe"+t.Reset)
		}
		if res.DroppedUnreadable {
			// An unreadable report has no scan time, so it sorts oldest whatever its age.
			lines = append(lines, t.Color6+"a report not shown could not be read"+t.Reset)
		}
	}
	unreadable := 0
	for _, r := range reports {
		if r.Unreadable {
			unreadable++
			continue
		}
		verdict := t.Color9 + "safe" + t.Reset
		if !r.Safe {
			verdict = t.Color6 + "unsafe" + t.Reset
		}
		parts := []string{strings.TrimSpace(plainText(r.Scanner + " " + r.Version)), verdict}
		if r.MaxSeverity != "" {
			parts = append(parts, "max "+plainText(r.MaxSeverity))
		}
		if r.ScannedAt != "" {
			parts = append(parts, t.Color3+plainText(r.ScannedAt)+t.Reset)
		}
		lines = append(lines, strings.Join(parts, "  "))
		findings := slices.Clone(r.Findings)
		slices.SortStableFunc(findings, func(a, b dirclient.Finding) int {
			return cmp.Compare(severityRank[b.Severity], severityRank[a.Severity])
		})
		for i, f := range findings {
			if i == maxFindingsPerReport {
				lines = append(lines, indent1+muted(fmt.Sprintf("… %d more", len(findings)-i), t))
				break
			}
			lines = append(lines, indent1+formatFinding(f))
		}
	}
	switch {
	case unreadable == 1:
		lines = append(lines, t.Color6+"1 scan report could not be read"+t.Reset)
	case unreadable > 1:
		lines = append(lines, fmt.Sprintf("%s%d scan reports could not be read%s", t.Color6, unreadable, t.Reset))
	}
	return lines
}

func formatFinding(f dirclient.Finding) string {
	var parts []string
	for _, p := range []string{f.Severity, f.RuleID, f.Message} {
		if p != "" {
			parts = append(parts, plainText(p))
		}
	}
	line := strings.Join(parts, " ")
	if f.Location != "" {
		line += " (" + plainText(f.Location) + ")"
	}
	if f.Category != "" {
		line += "  Category: " + plainText(f.Category)
	}
	if f.Remediation != "" {
		line += "  Remediation: " + plainText(f.Remediation)
	}
	return line
}

func formatIdentity(s *dirclient.IdentityStatus, t Theme) []string {
	if s == nil {
		s = &dirclient.IdentityStatus{}
	}
	var lines []string
	claim := func(label string, c *dirclient.ClaimCheck) {
		if c == nil {
			lines = append(lines, fmt.Sprintf("%-8s  %s", label, muted("no claim verified yet", t)))
			return
		}
		state := muted("not verified", t)
		switch c.State {
		case dirclient.ClaimVerified:
			state = t.Color9 + "verified" + t.Reset
		case dirclient.ClaimFailed:
			state = t.Color6 + "failed" + t.Reset
		}
		parts := []string{label + strings.Repeat(" ", max(8-len(label), 0))}
		if c.Subject != "" {
			parts = append(parts, plainText(c.Subject))
		}
		parts = append(parts, state)
		if !c.VerifiedAt.IsZero() {
			parts = append(parts, t.Color3+c.VerifiedAt.Format(time.DateOnly)+t.Reset)
		}
		lines = append(lines, strings.Join(parts, "  "))
		if c.Error != "" {
			lines = append(lines, indent1+t.Color6+plainText(c.Error)+t.Reset)
		}
	}
	claim("owner", s.Owner)
	claim("identity", s.Identity)
	return lines
}

func formatMetadata(info *dirclient.RecordInfo, t Theme) []string {
	if info == nil {
		return []string{muted("no metadata", t)}
	}
	text := formatRecordInfo(info, t)
	if text == "" {
		return []string{muted("no metadata", t)}
	}
	return strings.Split(text, "\n")
}

// errorText lists why the sync failed, if it did, then the sections whose
// call failed (not those the server does not support), one
// "<Section>: <error>" per line.
func (rt *recordTrust) errorText() string {
	var lines []string
	if rt.syncErr != "" {
		lines = append(lines, rt.syncErr)
	}
	add := func(name string, err error) {
		if err != nil && !dirclient.IsUnsupported(err) {
			lines = append(lines, name+": "+err.Error())
		}
	}
	add("Signatures", rt.sigs.err)
	if err := rt.scans.err; err != nil && len(rt.scans.val.Reports) > 0 {
		// Reports arrived before it: the error shows above them, even Unimplemented.
		lines = append(lines, "Scans: "+err.Error())
	} else {
		add("Scans", err)
	}
	add("Identity & ownership", rt.ident.err)
	add("Metadata", rt.info.err)
	return strings.Join(lines, "\n")
}

// rendered is formatRecordTrust(rt, t), built again only after rt changed:
// layout asks for the popup text on every redraw. Whoever changes rt after
// it was rendered clears rt.body.
func (rt *recordTrust) rendered(t Theme) string {
	if rt.body == "" {
		rt.body = formatRecordTrust(rt, t)
	}
	return rt.body
}

// refreshTrustPopup re-renders the info popup after a trust section lands,
// keeping the scroll position: sections land one by one while the user may
// already be reading.
func (app *Gui) refreshTrustPopup(g *gocui.Gui) {
	v, err := g.View(viewInfoPopup)
	if err != nil || !v.Visible {
		return
	}
	x, y := v.Origin()
	app.renderInfoPopup(g)
	_ = v.SetOrigin(x, y)
}
