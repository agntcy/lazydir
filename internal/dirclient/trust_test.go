// Copyright AGNTCY Contributors (https://github.com/agntcy)
// SPDX-License-Identifier: Apache-2.0

package dirclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	corev1 "github.com/agntcy/dir/api/core/v1"
	identityv1 "github.com/agntcy/dir/api/identity/v1"
	securityv1 "github.com/agntcy/dir/api/security/v1"
	signv1 "github.com/agntcy/dir/api/sign/v1"
	storev1 "github.com/agntcy/dir/api/store/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// testCID is the record the TrustSource tests ask about.
const testCID = "bafytrust"

func TestSignatureStatusFromRPC(t *testing.T) {
	t.Parallel()

	msg := "one signature failed"
	got := signatureStatusFromRPC(&signv1.VerifyResponse{
		Success: true,
		Signers: []*signv1.SignerInfo{
			{Type: &signv1.SignerInfo_Oidc{Oidc: &signv1.SignerInfoOIDC{Issuer: "https://github.com/login/oauth", Subject: "alice@example.com"}}},
			{Type: &signv1.SignerInfo_Key{Key: &signv1.SignerInfoKey{Algorithm: "ecdsa-p256", PublicKey: "MFkw..."}}},
		},
		ErrorMessage: &msg,
	})
	if !got.Success || got.Error != msg || len(got.Signers) != 2 {
		t.Fatalf("status = %+v", got)
	}
	if s := got.Signers[0]; s.Kind != SignerOIDC || s.Issuer != "https://github.com/login/oauth" || s.Subject != "alice@example.com" {
		t.Errorf("oidc signer = %+v", s)
	}
	if s := got.Signers[1]; s.Kind != SignerKey || s.Algorithm != "ecdsa-p256" || s.PublicKey != "MFkw..." {
		t.Errorf("key signer = %+v", s)
	}

	if got := signatureStatusFromRPC(&signv1.VerifyResponse{}); got.Error != "" {
		t.Errorf("unset error message = %q, want empty", got.Error)
	}
	if got := signatureStatusFromRPC(nil); got == nil || got.Success || len(got.Signers) != 0 {
		t.Errorf("nil response = %+v, want empty status", got)
	}
	// A signer type this client does not know is kept, not dropped.
	if got := signatureStatusFromRPC(&signv1.VerifyResponse{Success: true, Signers: []*signv1.SignerInfo{{}}}); len(got.Signers) != 1 || got.Signers[0].Kind != SignerUnknown {
		t.Errorf("unknown signer = %+v, want one SignerUnknown", got)
	}
}

func TestScanReportFromRPC(t *testing.T) {
	t.Parallel()

	got := scanReportFromRPC(&securityv1.ScanReport{
		ScannerType:    securityv1.ScannerType_SCANNER_TYPE_MCP,
		ScannerVersion: "0.4.2",
		ScannedAt:      "2026-11-01T10:00:00Z",
		IsSafe:         false,
		MaxSeverity:    securityv1.Severity_SEVERITY_HIGH,
		Findings: []*securityv1.Finding{
			{RuleId: "R1", Severity: securityv1.Severity_SEVERITY_HIGH, Message: "shell exec", Location: "tool.py:3"},
			{RuleId: "R2", Severity: securityv1.Severity_SEVERITY_LOW, Message: "verbose", Category: "logging", Remediation: "drop debug output"},
		},
	})
	if got.Scanner != "mcp" || got.Version != "0.4.2" || got.Safe || got.MaxSeverity != "high" || got.ScannedAt != "2026-11-01T10:00:00Z" {
		t.Errorf("report = %+v", got)
	}
	want := []Finding{{RuleID: "R1", Severity: "high", Message: "shell exec", Location: "tool.py:3"}, {RuleID: "R2", Severity: "low", Message: "verbose", Category: "logging", Remediation: "drop debug output"}}
	if fmt.Sprint(got.Findings) != fmt.Sprint(want) {
		t.Errorf("findings = %+v, want %+v", got.Findings, want)
	}

	if got := scanReportFromRPC(&securityv1.ScanReport{ScannerType: securityv1.ScannerType_SCANNER_TYPE_A2A}); got.Scanner != "a2a" {
		t.Errorf("a2a scanner = %q, want a2a", got.Scanner)
	}
	if got := scanReportFromRPC(&securityv1.ScanReport{}); got.MaxSeverity != "" || got.Scanner != "unknown" {
		t.Errorf("unspecified = %+v, want empty severity and unknown scanner", got)
	}
}

func TestIdentityStatusFromRPC(t *testing.T) {
	t.Parallel()

	when := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	errMsg := "dns txt missing"
	got := identityStatusFromRPC(&identityv1.GetIdentityStatusResponse{
		Identity: &identityv1.ClaimVerification{Subject: "spiffe://x", Status: identityv1.ClaimVerificationStatus_CLAIM_VERIFICATION_STATUS_FAILED, Error: &errMsg},
	})
	if got.Owner != nil {
		t.Errorf("unset owner = %+v, want nil", got.Owner)
	}
	if c := got.Identity; c == nil || c.State != ClaimFailed || c.Error != errMsg || c.Subject != "spiffe://x" {
		t.Errorf("identity = %+v", c)
	}

	got = identityStatusFromRPC(&identityv1.GetIdentityStatusResponse{
		Owner:    &identityv1.ClaimVerification{Subject: "https://example.com", Status: identityv1.ClaimVerificationStatus_CLAIM_VERIFICATION_STATUS_VERIFIED, VerifiedAt: timestamppb.New(when)},
		Identity: &identityv1.ClaimVerification{},
	})
	if c := got.Owner; c == nil || c.State != ClaimVerified || !c.VerifiedAt.Equal(when) {
		t.Errorf("owner = %+v", c)
	}
	if c := got.Identity; c == nil || c.State != ClaimUnknown || !c.VerifiedAt.IsZero() {
		t.Errorf("unspecified identity = %+v", c)
	}
}

func TestScanRollup(t *testing.T) {
	t.Parallel()

	if got := ScanRollup(nil); got != ScanNone {
		t.Errorf("no reports = %v, want ScanNone", got)
	}
	if got := ScanRollup([]ScanReport{{Safe: true}}); got != ScanSafe {
		t.Errorf("one safe = %v, want ScanSafe", got)
	}
	if got := ScanRollup([]ScanReport{{Safe: true}, {Safe: false}}); got != ScanUnsafe {
		t.Errorf("safe+unsafe = %v, want ScanUnsafe", got)
	}
	if got := ScanRollup([]ScanReport{{Safe: true}, {Unreadable: true}}); got != ScanUnknown {
		t.Errorf("safe+unreadable = %v, want ScanUnknown", got)
	}
	if got := ScanRollup([]ScanReport{{Unreadable: true}}); got != ScanUnknown {
		t.Errorf("only unreadable = %v, want ScanUnknown", got)
	}
	if got := ScanRollup([]ScanReport{{Unreadable: true}, {Safe: false}}); got != ScanUnsafe {
		t.Errorf("unreadable+unsafe = %v, want ScanUnsafe", got)
	}
}

func TestIsUnsupported(t *testing.T) {
	t.Parallel()

	unimpl := status.Error(codes.Unimplemented, "x")
	if !IsUnsupported(unimpl) {
		t.Error("Unimplemented not unsupported")
	}
	if !IsUnsupported(fmt.Errorf("verify: %w", unimpl)) {
		t.Error("wrapped Unimplemented not unsupported")
	}
	if IsUnsupported(status.Error(codes.Unavailable, "x")) {
		t.Error("Unavailable reported unsupported")
	}
	if IsUnsupported(nil) {
		t.Error("nil reported unsupported")
	}
}

// fakeSign, fakeStore and fakeIdentity are in-process dir services for the
// TrustSource tests. A nil handler leaves the RPC unimplemented.
type fakeSign struct {
	signv1.UnimplementedSignServiceServer
	verify func(*signv1.VerifyRequest) (*signv1.VerifyResponse, error)
}

func (f *fakeSign) Verify(_ context.Context, req *signv1.VerifyRequest) (*signv1.VerifyResponse, error) {
	if f.verify == nil {
		return nil, status.Error(codes.Unimplemented, "verify")
	}
	return f.verify(req)
}

type fakeStore struct {
	storev1.UnimplementedStoreServiceServer
	referrers    func(*storev1.PullReferrerRequest) []*corev1.RecordReferrer
	referrersErr error // returned after the referrers are sent
	record       *corev1.Record
}

func (f *fakeStore) PullReferrer(s storev1.StoreService_PullReferrerServer) error {
	req, err := s.Recv()
	if err != nil {
		return err
	}
	for _, r := range f.referrers(req) {
		if err := s.Send(&storev1.PullReferrerResponse{Referrer: r}); err != nil {
			return err
		}
	}
	return f.referrersErr
}

func (f *fakeStore) Pull(s storev1.StoreService_PullServer) error {
	for {
		if _, err := s.Recv(); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if err := s.Send(f.record); err != nil {
			return err
		}
	}
}

type fakeIdentity struct {
	identityv1.UnimplementedIdentityServiceServer
	status func(*identityv1.GetIdentityStatusRequest) (*identityv1.GetIdentityStatusResponse, error)
}

func (f *fakeIdentity) GetIdentityStatus(_ context.Context, req *identityv1.GetIdentityStatusRequest) (*identityv1.GetIdentityStatusResponse, error) {
	if f.status == nil {
		return nil, status.Error(codes.Unimplemented, "identity")
	}
	return f.status(req)
}

// newFakeTrustSource serves the fakes over bufconn and returns a TrustSource
// talking to them.
func newFakeTrustSource(t *testing.T, sign *fakeSign, store *fakeStore, identity *fakeIdentity) *TrustSource {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	signv1.RegisterSignServiceServer(srv, sign)
	storev1.RegisterStoreServiceServer(srv, store)
	identityv1.RegisterIdentityServiceServer(srv, identity)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return newTrustSource(conn)
}

func TestTrustSource_Signatures(t *testing.T) {
	t.Parallel()

	src := newFakeTrustSource(t, &fakeSign{verify: func(req *signv1.VerifyRequest) (*signv1.VerifyResponse, error) {
		if !req.GetFromServer() || req.GetRecordRef().GetCid() != testCID {
			return nil, status.Errorf(codes.InvalidArgument, "got from_server=%v cid=%q", req.GetFromServer(), req.GetRecordRef().GetCid())
		}
		return &signv1.VerifyResponse{Success: true, Signers: []*signv1.SignerInfo{
			{Type: &signv1.SignerInfo_Oidc{Oidc: &signv1.SignerInfoOIDC{Issuer: "iss", Subject: "sub"}}},
		}}, nil
	}}, &fakeStore{}, &fakeIdentity{})

	got, err := src.Signatures(context.Background(), testCID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Success || len(got.Signers) != 1 || got.Signers[0].Subject != "sub" {
		t.Errorf("status = %+v", got)
	}
}

func TestTrustSource_SignaturesNoVerifiedMessage(t *testing.T) {
	t.Parallel()

	msg := noVerifiedSignatures
	for _, tc := range []struct {
		name      string
		signers   []*signv1.SignerInfo
		wantError string
	}{
		{"no signers: the unsigned-record answer", nil, ""},
		{"with signers: kept as a failure", []*signv1.SignerInfo{
			{Type: &signv1.SignerInfo_Oidc{Oidc: &signv1.SignerInfoOIDC{Issuer: "issuer", Subject: "subject"}}},
		}, noVerifiedSignatures},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			src := newFakeTrustSource(t, &fakeSign{verify: func(*signv1.VerifyRequest) (*signv1.VerifyResponse, error) {
				return &signv1.VerifyResponse{Signers: tc.signers, ErrorMessage: &msg}, nil
			}}, &fakeStore{}, &fakeIdentity{})
			got, err := src.Signatures(context.Background(), testCID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Error != tc.wantError {
				t.Errorf("Error = %q, want %q", got.Error, tc.wantError)
			}
		})
	}
}

func TestTrustSource_ScanReports(t *testing.T) {
	t.Parallel()

	ref := func(r *securityv1.ScanReport) *corev1.RecordReferrer {
		out, err := r.MarshalReferrer()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	reports := []*corev1.RecordReferrer{
		ref(&securityv1.ScanReport{ScannerType: securityv1.ScannerType_SCANNER_TYPE_MCP, IsSafe: true}),
		ref(&securityv1.ScanReport{ScannerType: securityv1.ScannerType_SCANNER_TYPE_SKILL, IsSafe: false}),
		{Type: corev1.ScanReportReferrerType, Data: nil},                // does not decode as a scan report
		{Type: corev1.ScanReportReferrerType, Data: &structpb.Struct{}}, // decodes, but carries no verdict
	}
	src := newFakeTrustSource(t, &fakeSign{}, &fakeStore{referrers: func(req *storev1.PullReferrerRequest) []*corev1.RecordReferrer {
		if req.GetReferrerType() != corev1.ScanReportReferrerType || req.GetRecordRef().GetCid() != testCID {
			return nil
		}
		return reports
	}}, &fakeIdentity{})

	got, err := src.ScanReports(context.Background(), testCID)
	if err != nil {
		t.Fatal(err)
	}
	r := got.Reports
	if !got.Complete || len(r) != 4 || r[0].Scanner != "mcp" || !r[0].Safe || r[1].Scanner != "skill" || r[1].Safe || !r[2].Unreadable || !r[3].Unreadable {
		t.Errorf("result = %+v", got)
	}
}

func TestTrustSource_IdentityStatus(t *testing.T) {
	t.Parallel()

	src := newFakeTrustSource(t, &fakeSign{}, &fakeStore{}, &fakeIdentity{status: func(req *identityv1.GetIdentityStatusRequest) (*identityv1.GetIdentityStatusResponse, error) {
		if req.GetCid() != testCID {
			return nil, status.Error(codes.InvalidArgument, "cid")
		}
		return &identityv1.GetIdentityStatusResponse{Owner: &identityv1.ClaimVerification{Status: identityv1.ClaimVerificationStatus_CLAIM_VERIFICATION_STATUS_VERIFIED}}, nil
	}})

	got, err := src.IdentityStatus(context.Background(), testCID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Owner == nil || got.Owner.State != ClaimVerified || got.Identity != nil {
		t.Errorf("status = %+v", got)
	}
}

func TestTrustSource_Info(t *testing.T) {
	t.Parallel()

	data, err := structpb.NewStruct(map[string]any{
		"schema_version": "1.0.0",
		"name":           "agent",
		"version":        "v1",
		"annotations":    map[string]any{"team": "x"},
	})
	if err != nil {
		t.Fatal(err)
	}
	src := newFakeTrustSource(t, &fakeSign{}, &fakeStore{record: &corev1.Record{Data: data}}, &fakeIdentity{})

	got, err := src.Info(context.Background(), testCID)
	if err != nil {
		t.Fatal(err)
	}
	if got.CID != testCID || got.Annotations["team"] != "x" || got.SchemaVersion != "1.0.0" {
		t.Errorf("info = %+v", got)
	}
}

// TestTrustSource_NotFound covers NotFound from each call. Verify has no
// verified signatures to report: an empty status. For identity status,
// Directory answers a known record without claims with an empty success, so
// NotFound means the record itself is missing: an error, not "no claims".
func TestTrustSource_NotFound(t *testing.T) {
	t.Parallel()

	notFound := status.Error(codes.NotFound, "nothing here")
	src := newFakeTrustSource(t,
		&fakeSign{verify: func(*signv1.VerifyRequest) (*signv1.VerifyResponse, error) { return nil, notFound }},
		&fakeStore{},
		&fakeIdentity{status: func(*identityv1.GetIdentityStatusRequest) (*identityv1.GetIdentityStatusResponse, error) {
			return nil, notFound
		}})

	sigs, err := src.Signatures(context.Background(), testCID)
	if err != nil || sigs == nil || sigs.Success || len(sigs.Signers) != 0 {
		t.Errorf("Signatures = %+v, %v; want empty status, nil error", sigs, err)
	}
	ident, err := src.IdentityStatus(context.Background(), testCID)
	if ident != nil || status.Code(err) != codes.NotFound {
		t.Errorf("IdentityStatus = %+v, %v; want nil status, NotFound error", ident, err)
	}
}

func TestTrustSource_Unimplemented(t *testing.T) {
	t.Parallel()

	src := newFakeTrustSource(t, &fakeSign{}, &fakeStore{}, &fakeIdentity{})
	if _, err := src.IdentityStatus(context.Background(), testCID); !IsUnsupported(err) {
		t.Errorf("err = %v, want unsupported", err)
	}
}

// The server answers an unsigned record (or one whose signatures never
// verified) with this message; it is the empty state, not an error.
func TestTrustSource_NoVerifiedSignaturesIsEmpty(t *testing.T) {
	t.Parallel()

	msg := "no verified signatures found"
	src := newFakeTrustSource(t, &fakeSign{verify: func(*signv1.VerifyRequest) (*signv1.VerifyResponse, error) {
		return &signv1.VerifyResponse{Success: false, ErrorMessage: &msg}, nil
	}}, &fakeStore{}, &fakeIdentity{})

	got, err := src.Signatures(context.Background(), testCID)
	if err != nil || got.Success || got.Error != "" || len(got.Signers) != 0 {
		t.Errorf("Signatures = %+v, %v; want empty status", got, err)
	}
}

// scanSource serves the given scan reports, then ends the stream with err.
func scanSource(t *testing.T, reports []*securityv1.ScanReport, err error) *TrustSource {
	t.Helper()
	refs := make([]*corev1.RecordReferrer, len(reports))
	for i, r := range reports {
		ref, mErr := r.MarshalReferrer()
		if mErr != nil {
			t.Fatal(mErr)
		}
		refs[i] = ref
	}
	return newFakeTrustSource(t, &fakeSign{}, &fakeStore{
		referrers:    func(*storev1.PullReferrerRequest) []*corev1.RecordReferrer { return refs },
		referrersErr: err,
	}, &fakeIdentity{})
}

// safeScans returns n safe scan reports.
func safeScans(n int) []*securityv1.ScanReport {
	out := make([]*securityv1.ScanReport, n)
	for i := range out {
		out[i] = &securityv1.ScanReport{ScannerType: securityv1.ScannerType_SCANNER_TYPE_MCP, IsSafe: true}
	}
	return out
}

func TestTrustSource_ScanReportsCapped(t *testing.T) {
	t.Parallel()

	unsafe := &securityv1.ScanReport{ScannerType: securityv1.ScannerType_SCANNER_TYPE_SKILL}
	boom := status.Error(codes.Internal, "boom")
	tests := []struct {
		name     string
		reports  []*securityv1.ScanReport
		err      error
		wantN    int
		complete bool
		verdict  ScanVerdict
		wantErr  bool
	}{
		// UD5: every report read counts toward the verdict, kept or not, and a
		// stream error is always returned.
		{"exactly the cap", safeScans(maxScanReports), nil, maxScanReports, true, ScanSafe, false},
		{"more than the cap", safeScans(maxScanReports + 10), nil, maxScanReports, true, ScanSafe, false},
		{"unsafe past the cap", append(safeScans(maxScanReports), unsafe), nil, maxScanReports, true, ScanUnsafe, false},
		{"error at the cap", safeScans(maxScanReports), boom, maxScanReports, false, ScanUnknown, true},
		{"error past the cap", safeScans(maxScanReports + 5), boom, maxScanReports, false, ScanUnknown, true},
		{"error before the cap", append(safeScans(2), unsafe), boom, 3, false, ScanUnsafe, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := scanSource(t, tt.reports, tt.err).ScanReports(context.Background(), testCID)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
			if len(got.Reports) != tt.wantN || got.Complete != tt.complete || got.Verdict() != tt.verdict {
				t.Errorf("got %d reports, complete %v, verdict %v; want %d, %v, %v",
					len(got.Reports), got.Complete, got.Verdict(), tt.wantN, tt.complete, tt.verdict)
			}
		})
	}
}

// TestTrustSource_ScanReportsMixedStream covers what Directory's referrer walk
// sends besides scan reports: other custom referrers, which its type filter lets
// through, and the empty response it sends when it could not list referrers. A
// nil entry below is that empty response.
func TestTrustSource_ScanReportsMixedStream(t *testing.T) {
	t.Parallel()

	scans := func(n int) []*corev1.RecordReferrer {
		out := make([]*corev1.RecordReferrer, n)
		for i, r := range safeScans(n) {
			ref, err := r.MarshalReferrer()
			if err != nil {
				t.Fatal(err)
			}
			out[i] = ref
		}
		return out
	}
	// Decodes as a default (unsafe) scan report if its type is not checked.
	other := &corev1.RecordReferrer{Type: "agntcy.dir.example.v1.Other", Data: &structpb.Struct{}}
	cat := func(parts ...[]*corev1.RecordReferrer) []*corev1.RecordReferrer {
		var out []*corev1.RecordReferrer
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	one := []*corev1.RecordReferrer{other}
	empty := []*corev1.RecordReferrer{nil}
	others := func(n int) []*corev1.RecordReferrer {
		out := make([]*corev1.RecordReferrer, n)
		for i := range out {
			out[i] = other
		}
		return out
	}
	tests := []struct {
		name     string
		refs     []*corev1.RecordReferrer
		wantN    int
		complete bool
		verdict  ScanVerdict
		wantErr  bool
	}{
		{"other referrers only", cat(one, one), 0, true, ScanNone, false},
		{"other referrers around a full list", cat(one, scans(maxScanReports), one), maxScanReports, true, ScanSafe, false},
		{"a scan report past the cap after another referrer", cat(one, scans(maxScanReports), one, scans(1)), maxScanReports, true, ScanSafe, false},
		{"empty response before any report", empty, 0, false, ScanUnknown, true},
		{"empty response after a report", cat(scans(1), empty), 1, false, ScanUnknown, true},
		{"empty response at the cap", cat(scans(maxScanReports), empty), maxScanReports, false, ScanUnknown, true},
		{"exactly the referrer budget", others(maxReferrerMessages), 0, true, ScanNone, false},
		{"one past the referrer budget", others(maxReferrerMessages + 1), 0, false, ScanUnknown, false},
		{"a scan report in the last budgeted slot", cat(others(maxReferrerMessages-1), scans(1)), 1, true, ScanSafe, false},
		{"a scan report past the referrer budget", cat(others(maxReferrerMessages), scans(1)), 0, false, ScanUnknown, false},
		{"empty response after the referrer budget", cat(others(maxReferrerMessages), empty), 0, false, ScanUnknown, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			src := newFakeTrustSource(t, &fakeSign{}, &fakeStore{
				referrers: func(*storev1.PullReferrerRequest) []*corev1.RecordReferrer { return tt.refs },
			}, &fakeIdentity{})
			got, err := src.ScanReports(context.Background(), testCID)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
			if len(got.Reports) != tt.wantN || got.Complete != tt.complete || got.Verdict() != tt.verdict {
				t.Errorf("got %d reports, complete %v, verdict %v; want %d, %v, %v",
					len(got.Reports), got.Complete, got.Verdict(), tt.wantN, tt.complete, tt.verdict)
			}
		})
	}
}

func TestTrustSource_ScanReportsNewestKept(t *testing.T) {
	t.Parallel()

	// UD5: the maxScanReports newest by scan time are kept, newest first; an
	// older unsafe report that is dropped still makes the verdict unsafe.
	at := func(i int) string { return time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC).Format(time.RFC3339) }
	var reports []*securityv1.ScanReport
	oldUnsafe := &securityv1.ScanReport{ScannerType: securityv1.ScannerType_SCANNER_TYPE_SKILL, ScannedAt: at(0)}
	reports = append(reports, oldUnsafe)
	for i := 1; i <= maxScanReports; i++ {
		reports = append(reports, &securityv1.ScanReport{ScannerType: securityv1.ScannerType_SCANNER_TYPE_MCP, IsSafe: true, ScannedAt: at(i)})
	}
	got, err := scanSource(t, reports, nil).ScanReports(context.Background(), testCID)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Reports) != maxScanReports || got.Dropped != 1 || !got.DroppedUnsafe || !got.Complete {
		t.Fatalf("got %d reports, dropped %d (unsafe %v), complete %v", len(got.Reports), got.Dropped, got.DroppedUnsafe, got.Complete)
	}
	if got.Reports[0].ScannedAt != at(maxScanReports) || got.Reports[maxScanReports-1].ScannedAt != at(1) {
		t.Errorf("not newest first: first %s, last %s", got.Reports[0].ScannedAt, got.Reports[maxScanReports-1].ScannedAt)
	}
	if got.Verdict() != ScanUnsafe {
		t.Errorf("verdict = %v, want unsafe from the dropped report", got.Verdict())
	}
}

func TestKeepNewest_UnreadableSortsOldest(t *testing.T) {
	t.Parallel()

	// An unreadable report has no scan time: it is the one dropped past the cap,
	// and it is not mistaken for an unsafe one.
	var r ScanResult
	keepNewest(&r, ScanReport{Unreadable: true})
	for i := range maxScanReports {
		keepNewest(&r, ScanReport{Safe: true, ScannedAt: time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC).Format(time.RFC3339)})
	}
	if r.Dropped != 1 || !r.DroppedUnreadable || r.DroppedUnsafe {
		t.Errorf("dropped %d, unreadable %v, unsafe %v; want 1, true, false", r.Dropped, r.DroppedUnreadable, r.DroppedUnsafe)
	}
}

func TestScanResultVerdict(t *testing.T) {
	t.Parallel()

	safe, unsafe := ScanReport{Safe: true}, ScanReport{}
	tests := []struct {
		r    ScanResult
		want ScanVerdict
	}{
		{ScanResult{Complete: true}, ScanNone},
		{ScanResult{Reports: []ScanReport{safe}, Complete: true}, ScanSafe},
		{ScanResult{Reports: []ScanReport{safe}}, ScanUnknown},
		{ScanResult{}, ScanUnknown},
		{ScanResult{Reports: []ScanReport{safe, unsafe}}, ScanUnsafe},
		// Reports read but not kept still count (UD5).
		{ScanResult{Reports: []ScanReport{safe}, Dropped: 1, DroppedUnsafe: true, Complete: true}, ScanUnsafe},
		{ScanResult{Reports: []ScanReport{safe}, Dropped: 1, DroppedUnreadable: true, Complete: true}, ScanUnknown},
		{ScanResult{Reports: []ScanReport{safe}, Dropped: 2, DroppedUnsafe: true, DroppedUnreadable: true, Complete: true}, ScanUnsafe},
	}
	for _, tt := range tests {
		if got := tt.r.Verdict(); got != tt.want {
			t.Errorf("Verdict(%+v) = %v, want %v", tt.r, got, tt.want)
		}
	}
}

// eofStore is a StoreServiceClient whose streams fail Send with io.EOF, as
// grpc-go does when the server ended the stream first, then send referrers
// and end with recvErr on Recv.
type eofStore struct {
	storev1.StoreServiceClient
	referrers []*corev1.RecordReferrer
	recvErr   error
	ctxs      []context.Context // the stream contexts, to check they end
}

type eofReferrerStream struct {
	grpc.ClientStream
	refs []*corev1.RecordReferrer
	err  error
}

func (s *eofReferrerStream) Send(*storev1.PullReferrerRequest) error { return io.EOF }

// CloseSend fails: after Send returned io.EOF the caller must go straight to Recv.
func (s *eofReferrerStream) CloseSend() error { return errors.New("CloseSend after io.EOF") }

func (s *eofReferrerStream) Recv() (*storev1.PullReferrerResponse, error) {
	if len(s.refs) == 0 {
		return nil, s.err
	}
	r := s.refs[0]
	s.refs = s.refs[1:]
	return &storev1.PullReferrerResponse{Referrer: r}, nil
}

type eofPullStream struct {
	grpc.ClientStream
	err error
}

func (s *eofPullStream) Send(*corev1.RecordRef) error { return io.EOF }
func (s *eofPullStream) CloseSend() error             { return errors.New("CloseSend after io.EOF") }

func (s *eofPullStream) Recv() (*corev1.Record, error) {
	return nil, s.err
}

func (f *eofStore) PullReferrer(ctx context.Context, _ ...grpc.CallOption) (storev1.StoreService_PullReferrerClient, error) {
	f.ctxs = append(f.ctxs, ctx)
	return &eofReferrerStream{refs: f.referrers, err: f.recvErr}, nil
}

func (f *eofStore) Pull(ctx context.Context, _ ...grpc.CallOption) (storev1.StoreService_PullClient, error) {
	f.ctxs = append(f.ctxs, ctx)
	return &eofPullStream{err: f.recvErr}, nil
}

// A server that ends a stream before reading the request makes Send return
// io.EOF; its status is on Recv and must reach the caller.
func TestTrustSource_SendEOFKeepsStatus(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	unimplemented := &TrustSource{store: &eofStore{recvErr: status.Error(codes.Unimplemented, "unknown method")}}
	if _, err := unimplemented.ScanReports(ctx, testCID); !IsUnsupported(err) {
		t.Errorf("ScanReports err = %v, want unsupported", err)
	}
	if _, err := unimplemented.Info(ctx, testCID); !IsUnsupported(err) {
		t.Errorf("Info err = %v, want unsupported", err)
	}

	// The request never got through: not a complete empty list.
	closed := &TrustSource{store: &eofStore{recvErr: io.EOF}}
	if res, err := closed.ScanReports(ctx, testCID); err == nil || res.Complete {
		t.Errorf("ScanReports = %+v, %v; want an error and an incomplete result", res, err)
	}

	// A report arrived, so the server read the request: EOF ends the list.
	ref, err := safeScans(1)[0].MarshalReferrer()
	if err != nil {
		t.Fatal(err)
	}
	answered := &TrustSource{store: &eofStore{referrers: []*corev1.RecordReferrer{ref}, recvErr: io.EOF}}
	if res, err := answered.ScanReports(ctx, testCID); err != nil || !res.Complete || len(res.Reports) != 1 {
		t.Errorf("ScanReports = %+v, %v; want one report, complete", res, err)
	}

	// Only other referrers arrived: the server still read the request.
	other := &corev1.RecordReferrer{Type: "agntcy.dir.example.v1.Other", Data: &structpb.Struct{}}
	othersOnly := &TrustSource{store: &eofStore{referrers: []*corev1.RecordReferrer{other}, recvErr: io.EOF}}
	if res, err := othersOnly.ScanReports(ctx, testCID); err != nil || !res.Complete || len(res.Reports) != 0 {
		t.Errorf("ScanReports = %+v, %v; want no reports, complete", res, err)
	}
}

// ScanReports and Info stop reading early (at the cap, or after one record),
// so they must end their streams themselves instead of relying on the caller.
func TestTrustSource_StreamsEndOnReturn(t *testing.T) {
	t.Parallel()

	store := &eofStore{recvErr: io.EOF}
	src := &TrustSource{store: store}
	_, _ = src.ScanReports(context.Background(), testCID)
	_, _ = src.Info(context.Background(), testCID)
	if len(store.ctxs) != 2 {
		t.Fatalf("streams opened = %d, want 2", len(store.ctxs))
	}
	for i, ctx := range store.ctxs {
		if ctx.Err() == nil {
			t.Errorf("stream %d context still live after return", i)
		}
	}
}
