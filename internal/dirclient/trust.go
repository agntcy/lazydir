// Copyright AGNTCY Contributors (https://github.com/agntcy)
// SPDX-License-Identifier: Apache-2.0

package dirclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	corev1 "github.com/agntcy/dir/api/core/v1"
	identityv1 "github.com/agntcy/dir/api/identity/v1"
	securityv1 "github.com/agntcy/dir/api/security/v1"
	signv1 "github.com/agntcy/dir/api/sign/v1"
	storev1 "github.com/agntcy/dir/api/store/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// SignerKind tells how a signer is identified.
type SignerKind int

const (
	SignerUnknown SignerKind = iota // a signer type this client does not know
	SignerOIDC                      // keyless signature: OIDC issuer and subject
	SignerKey                       // signature made with a key pair
)

// Signer is one signer whose signature on a record verified.
type Signer struct {
	Kind                 SignerKind
	Issuer, Subject      string // SignerOIDC
	Algorithm, PublicKey string // SignerKey
}

// noVerifiedSignatures is the dir server's Verify message for a record with no
// verified signature: unsigned, or none of its signatures verified (yet).
const noVerifiedSignatures = "no verified signatures found"

// SignatureStatus is the server's cached signature verification of a record.
type SignatureStatus struct {
	Success bool
	Signers []Signer
	Error   string // why verification failed, "" if the server gave no reason
}

// Finding is one issue a scanner reported, with the scanner's category and
// suggested remediation if it gave them.
type Finding struct{ RuleID, Severity, Message, Location, Category, Remediation string }

// ScanReport is one scanner's verdict on a record. An Unreadable report is a
// scan-report referrer that did not decode; its other fields are empty.
type ScanReport struct {
	Unreadable       bool
	Scanner, Version string // Scanner: "mcp", "skill", "a2a" or "unknown"
	Safe             bool
	MaxSeverity      string // "none", "info", "low", "medium", "high", "critical", "" if unspecified
	ScannedAt        string
	Findings         []Finding

	scanTime time.Time // ScannedAt parsed once for ordering; zero when unreadable
}

// ClaimState is the outcome of a claim's last verification.
type ClaimState int

const (
	ClaimUnknown ClaimState = iota
	ClaimVerified
	ClaimFailed
)

// ClaimCheck is the last verification of one identity or ownership claim.
type ClaimCheck struct {
	Subject    string
	State      ClaimState
	Error      string
	VerifiedAt time.Time // zero if unset
}

// IdentityStatus holds a record's identity and ownership claim checks. A nil
// claim has not been verified yet.
type IdentityStatus struct{ Identity, Owner *ClaimCheck }

// TrustSource fetches a record's trust details over one directory
// connection: this node's or a peer's.
type TrustSource struct {
	sign     signv1.SignServiceClient
	store    storev1.StoreServiceClient
	identity identityv1.IdentityServiceClient
}

// TrustSource returns a TrustSource on this node's connection.
func (c *Client) TrustSource() *TrustSource {
	// The SDK client's Verify / PullReferrer / GetIdentityStatus methods
	// shadow the generated ones, so pass the embedded service clients.
	return &TrustSource{
		sign:     c.c.SignServiceClient,
		store:    c.c.StoreServiceClient,
		identity: c.c.IdentityServiceClient,
	}
}

// TrustSource returns a TrustSource on the peer connection.
func (p *PeerClient) TrustSource() *TrustSource {
	return newTrustSource(p.conn)
}

func newTrustSource(conn grpc.ClientConnInterface) *TrustSource {
	return &TrustSource{
		sign:     signv1.NewSignServiceClient(conn),
		store:    storev1.NewStoreServiceClient(conn),
		identity: identityv1.NewIdentityServiceClient(conn),
	}
}

// Signatures returns the server's cached signature verification. A record
// the server has no verification for comes back as an empty status.
func (s *TrustSource) Signatures(ctx context.Context, cid string) (*SignatureStatus, error) {
	resp, err := s.sign.Verify(ctx, &signv1.VerifyRequest{RecordRef: &corev1.RecordRef{Cid: cid}, FromServer: true})
	if status.Code(err) == codes.NotFound {
		return &SignatureStatus{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("verify: %w", err)
	}
	out := signatureStatusFromRPC(resp)
	if !out.Success && len(out.Signers) == 0 && out.Error == noVerifiedSignatures {
		out.Error = "" // the server's answer for a record with no verified signature
	}
	return out, nil
}

// maxScanReports caps the scan reports read for one record, and
// maxReferrerMessages caps every referrer message read, other types included,
// so a peer cannot make the popup hold an unbounded stream.
const (
	maxScanReports      = 50
	maxReferrerMessages = 500
)

// ScanResult is the scan reports read for one record: the maxScanReports
// newest by ScannedAt, newest first. Dropped counts the older reports read
// but not kept, and DroppedUnsafe and DroppedUnreadable say whether one of
// them was unsafe or did not decode, so the verdict still counts them.
// Complete is set only when the stream ended: false when it sent more than
// maxReferrerMessages referrers or failed part-way.
type ScanResult struct {
	Reports                          []ScanReport
	Dropped                          int
	DroppedUnsafe, DroppedUnreadable bool
	Complete                         bool
}

// Verdict folds every report read, kept or dropped, into one verdict. An
// incomplete result is never safe, since a report not read could be unsafe:
// it is unsafe if a report read is, otherwise unknown.
func (r ScanResult) Verdict() ScanVerdict {
	v := ScanRollup(r.Reports)
	switch {
	case v == ScanUnsafe || r.DroppedUnsafe:
		return ScanUnsafe
	case !r.Complete || r.DroppedUnreadable:
		return ScanUnknown
	}
	return v
}

// keepNewest adds rep to r, keeping the maxScanReports newest reports by
// ScannedAt, newest first. A report without a readable time sorts oldest;
// reports with equal times keep the order they arrived in.
func keepNewest(r *ScanResult, rep ScanReport) {
	rep.scanTime = scannedAt(rep)
	r.Reports = append(r.Reports, rep)
	slices.SortStableFunc(r.Reports, func(a, b ScanReport) int { return b.scanTime.Compare(a.scanTime) })
	if len(r.Reports) <= maxScanReports {
		return
	}
	old := r.Reports[maxScanReports]
	r.Reports = r.Reports[:maxScanReports]
	r.Dropped++
	switch {
	case old.Unreadable:
		r.DroppedUnreadable = true
	case !old.Safe:
		r.DroppedUnsafe = true
	}
}

func scannedAt(r ScanReport) time.Time {
	t, err := time.Parse(time.RFC3339Nano, r.ScannedAt)
	if err != nil {
		return time.Time{}
	}
	return t
}

// ScanReports returns the scan reports attached to a record: it reads up to
// maxReferrerMessages referrers and keeps the maxScanReports newest reports
// (see ScanResult). Referrers of other types are skipped, and a scan report
// referrer that does not decode comes back Unreadable. On a stream error, or
// when the server could not list referrers, the reports read so far come back
// with the error, however many were read.
func (s *TrustSource) ScanReports(ctx context.Context, cid string) (ScanResult, error) {
	// The loop can stop before the stream ends; cancel ends the stream then.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var out ScanResult
	stream, err := s.store.PullReferrer(ctx)
	if err != nil {
		return out, fmt.Errorf("pulling scan reports: %w", err)
	}
	typ := corev1.ScanReportReferrerType
	// io.EOF from Send means the server ended the stream; Recv has its status.
	sendErr := stream.Send(&storev1.PullReferrerRequest{RecordRef: &corev1.RecordRef{Cid: cid}, ReferrerType: &typ})
	if sendErr != nil && !errors.Is(sendErr, io.EOF) {
		return out, fmt.Errorf("pulling scan reports: %w", sendErr)
	}
	if sendErr == nil {
		if err := stream.CloseSend(); err != nil {
			return out, fmt.Errorf("pulling scan reports: %w", err)
		}
	}
	// Past the referrer-message budget the list is incomplete, without an error.
	seen := 0 // referrer messages read, other types included
	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			if sendErr != nil && seen == 0 {
				// The request never got through: not a complete empty list.
				return out, fmt.Errorf("pulling scan reports: %w", sendErr)
			}
			out.Complete = true
			return out, nil
		}
		if err != nil {
			return out, fmt.Errorf("pulling scan reports: %w", err)
		}
		ref := resp.GetReferrer()
		if ref == nil {
			// The server sends an empty response when it could not list referrers.
			return out, errors.New("pulling scan reports: server could not list referrers")
		}
		seen++
		if seen > maxReferrerMessages {
			return out, nil
		}
		// The server's type filter also lets other custom referrers through.
		if ref.GetType() != typ {
			continue
		}
		// An empty payload would decode to a default report, whose is_safe
		// reads false: it carries no verdict, so it counts as unreadable.
		var r securityv1.ScanReport
		if len(ref.GetData().GetFields()) == 0 || r.UnmarshalReferrer(ref) != nil {
			keepNewest(&out, ScanReport{Unreadable: true})
			continue
		}
		keepNewest(&out, scanReportFromRPC(&r))
	}
}

// IdentityStatus returns the last verification of a record's identity and
// ownership claims. A record the server knows no claims for comes back empty;
// NotFound means the server has no such record, and is returned as an error.
func (s *TrustSource) IdentityStatus(ctx context.Context, cid string) (*IdentityStatus, error) {
	resp, err := s.identity.GetIdentityStatus(ctx, &identityv1.GetIdentityStatusRequest{Cid: &cid})
	if err != nil {
		return nil, fmt.Errorf("identity status: %w", err)
	}
	return identityStatusFromRPC(resp), nil
}

// Info pulls the record and returns its metadata, matching "dirctl info".
func (s *TrustSource) Info(ctx context.Context, cid string) (*RecordInfo, error) {
	record, err := pullRecord(ctx, s.store, cid)
	if err != nil {
		return nil, err
	}
	return recordInfoFrom(cid, record), nil
}

// ScanRollup folds scan reports into one verdict: unsafe if any readable
// report is, unknown if any report could not be read, safe if at least one
// report exists, otherwise not scanned.
func ScanRollup(reports []ScanReport) ScanVerdict {
	if len(reports) == 0 {
		return ScanNone
	}
	unreadable := false
	for _, r := range reports {
		switch {
		case r.Unreadable:
			unreadable = true
		case !r.Safe:
			return ScanUnsafe
		}
	}
	if unreadable {
		return ScanUnknown
	}
	return ScanSafe
}

// IsNotFound reports whether err says the server has no such record.
func IsNotFound(err error) bool {
	var se interface{ GRPCStatus() *status.Status }
	return errors.As(err, &se) && se.GRPCStatus().Code() == codes.NotFound
}

// IsUnsupported reports whether err says the server does not implement the
// call, as an older directory does.
func IsUnsupported(err error) bool {
	var se interface{ GRPCStatus() *status.Status }
	return errors.As(err, &se) && se.GRPCStatus().Code() == codes.Unimplemented
}

func signatureStatusFromRPC(resp *signv1.VerifyResponse) *SignatureStatus {
	out := &SignatureStatus{Success: resp.GetSuccess(), Error: resp.GetErrorMessage()}
	for _, si := range resp.GetSigners() {
		if si == nil {
			continue
		}
		switch {
		case si.GetOidc() != nil:
			out.Signers = append(out.Signers, Signer{Kind: SignerOIDC, Issuer: si.GetOidc().GetIssuer(), Subject: si.GetOidc().GetSubject()})
		case si.GetKey() != nil:
			out.Signers = append(out.Signers, Signer{Kind: SignerKey, Algorithm: si.GetKey().GetAlgorithm(), PublicKey: si.GetKey().GetPublicKey()})
		default:
			out.Signers = append(out.Signers, Signer{Kind: SignerUnknown})
		}
	}
	return out
}

func scanReportFromRPC(r *securityv1.ScanReport) ScanReport {
	out := ScanReport{
		Scanner:     "unknown",
		Version:     r.GetScannerVersion(),
		Safe:        r.GetIsSafe(),
		MaxSeverity: severityName(r.GetMaxSeverity()),
		ScannedAt:   r.GetScannedAt(),
	}
	switch r.GetScannerType() {
	case securityv1.ScannerType_SCANNER_TYPE_MCP:
		out.Scanner = "mcp"
	case securityv1.ScannerType_SCANNER_TYPE_SKILL:
		out.Scanner = "skill"
	case securityv1.ScannerType_SCANNER_TYPE_A2A:
		out.Scanner = "a2a"
	}
	for _, f := range r.GetFindings() {
		out.Findings = append(out.Findings, Finding{
			RuleID:      f.GetRuleId(),
			Severity:    severityName(f.GetSeverity()),
			Message:     f.GetMessage(),
			Location:    f.GetLocation(),
			Category:    f.GetCategory(),
			Remediation: f.GetRemediation(),
		})
	}
	return out
}

func severityName(s securityv1.Severity) string {
	if s == securityv1.Severity_SEVERITY_UNSPECIFIED {
		return ""
	}
	return strings.ToLower(s.ShortName())
}

func identityStatusFromRPC(resp *identityv1.GetIdentityStatusResponse) *IdentityStatus {
	return &IdentityStatus{Identity: claimCheckFromRPC(resp.GetIdentity()), Owner: claimCheckFromRPC(resp.GetOwner())}
}

func claimCheckFromRPC(c *identityv1.ClaimVerification) *ClaimCheck {
	if c == nil {
		return nil
	}
	out := &ClaimCheck{Subject: c.GetSubject(), Error: c.GetError()}
	switch c.GetStatus() {
	case identityv1.ClaimVerificationStatus_CLAIM_VERIFICATION_STATUS_VERIFIED:
		out.State = ClaimVerified
	case identityv1.ClaimVerificationStatus_CLAIM_VERIFICATION_STATUS_FAILED:
		out.State = ClaimFailed
	}
	if c.GetVerifiedAt() != nil {
		out.VerifiedAt = c.GetVerifiedAt().AsTime()
	}
	return out
}

// pullRecord pulls one record by CID over a store client.
func pullRecord(ctx context.Context, store storev1.StoreServiceClient, cid string) (*corev1.Record, error) {
	// Only the first message is read; cancel ends the stream after it.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := store.Pull(ctx)
	if err != nil {
		return nil, fmt.Errorf("opening pull stream: %w", err)
	}
	// io.EOF from Send means the server ended the stream; Recv has its status.
	sendErr := stream.Send(&corev1.RecordRef{Cid: cid})
	if sendErr != nil && !errors.Is(sendErr, io.EOF) {
		return nil, fmt.Errorf("pulling record %s: %w", cid, sendErr)
	}
	if sendErr == nil {
		if err := stream.CloseSend(); err != nil {
			return nil, fmt.Errorf("pulling record %s: %w", cid, err)
		}
	}
	record, err := stream.Recv()
	if err != nil {
		return nil, fmt.Errorf("pulling record %s: %w", cid, err)
	}
	return record, nil
}
