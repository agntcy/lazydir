// Copyright AGNTCY Contributors (https://github.com/agntcy)
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agntcy/lazydir/internal/dirclient"
)

const (
	defaultDirAddr = "localhost:8888"

	// seedSkill is the skill every seeded record carries.
	seedSkill = "natural_language_processing/analytical_reasoning"
)

func dirAddr(t *testing.T) string {
	t.Helper()

	if addr := os.Getenv("DIR_SERVER"); addr != "" {
		return addr
	}

	return defaultDirAddr
}

func dirctlBin(t *testing.T) string {
	t.Helper()

	if bin := os.Getenv("DIRCTL_BIN"); bin != "" {
		return bin
	}

	path, err := exec.LookPath("dirctl")
	if err != nil {
		t.Fatal("dirctl not found: set DIRCTL_BIN or add dirctl to PATH")
	}

	return path
}

func requireDaemon(t *testing.T) string {
	t.Helper()

	addr := dirAddr(t)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c, err := dirclient.Connect(ctx, dirclient.Config{ServerAddress: addr, AuthMode: "insecure"})
	if err != nil {
		t.Fatalf("cannot connect to dir daemon at %s: %v", addr, err)
	}

	if err := c.Ping(ctx); err != nil {
		c.Close()
		t.Fatalf("dir daemon at %s not reachable: %v", addr, err)
	}

	c.Close()

	return addr
}

func seedRecord(t *testing.T, ctx context.Context, addr, dirctl string) (string, string) {
	t.Helper()

	name := fmt.Sprintf("e2e-test-agent-%d", time.Now().UnixNano())
	record := map[string]any{
		"name":           name,
		"version":        "0.0.1-test",
		"schema_version": "1.0.0",
		"description":    "lazydir e2e test record",
		"authors":        []string{"lazydir-e2e"},
		"skills": []map[string]string{
			{"name": seedSkill},
		},
		"created_at": "2025-01-01T00:00:00Z",
	}

	payload, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("json marshal record: %v", err)
	}

	cmd := exec.CommandContext(ctx, dirctl,
		"push", "--server-addr", addr, "--stdin", "--output", "raw")
	cmd.Stdin = strings.NewReader(string(payload))

	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("dirctl push failed: %v\noutput: %s", err, out)
	}

	cid := strings.TrimSpace(string(out))
	if cid == "" {
		t.Fatal("dirctl push returned empty CID")
	}

	return cid, name
}

func TestDir_Ping(t *testing.T) {
	addr := requireDaemon(t)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	c, err := dirclient.Connect(ctx, dirclient.Config{ServerAddress: addr, AuthMode: "insecure"})
	if err != nil {
		t.Fatalf("Connect(%s): %v", addr, err)
	}
	defer c.Close()

	if err := c.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

func TestDir_ListSummaries(t *testing.T) {
	addr := requireDaemon(t)
	dirctl := dirctlBin(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cid, _ := seedRecord(t, ctx, addr, dirctl)
	seedRecord(t, ctx, addr, dirctl)

	c, err := dirclient.Connect(ctx, dirclient.Config{ServerAddress: addr, AuthMode: "insecure"})
	if err != nil {
		t.Fatalf("Connect(%s): %v", addr, err)
	}
	defer c.Close()

	first, err := c.ListSummaries(ctx, nil, 1, 0)
	if err != nil {
		t.Fatalf("ListSummaries: %v", err)
	}
	if len(first.Records) != 1 || !first.HasMore {
		t.Errorf("expected 1 record and HasMore with limit 1, got %d HasMore=%v", len(first.Records), first.HasMore)
	}
	if first.Total < 2 {
		t.Errorf("expected Total >= 2 after seeding two records, got %d", first.Total)
	}

	all, err := c.ListSummaries(ctx, nil, 100, 0)
	if err != nil {
		t.Fatalf("ListSummaries(all): %v", err)
	}
	var seeded *dirclient.RecordSummary
	for _, s := range all.Records {
		if s.CID == cid {
			seeded = s
		}
	}
	if seeded == nil {
		t.Fatalf("seeded record %s not listed", cid)
	}
	if seeded.Name == "" || seeded.SchemaVersion == "" || len(seeded.Skills) == 0 || len(seeded.Authors) == 0 {
		t.Errorf("seeded summary missing fields: %+v", seeded)
	}

	none, err := c.ListSummaries(ctx, nil, 1, 1_000_000)
	if err != nil {
		t.Fatalf("ListSummaries(large offset): %v", err)
	}
	if len(none.Records) != 0 || none.HasMore {
		t.Errorf("expected empty, no more past the end, got %d HasMore=%v", len(none.Records), none.HasMore)
	}
}

// TestDir_ListSummaries_Safe checks that the server accepts the safe filter in
// both directions. The test daemon runs no scanners, so a freshly seeded record
// has no scan verdict and matches neither "safe" nor "excluded safe".
func TestDir_ListSummaries_Safe(t *testing.T) {
	addr := requireDaemon(t)
	dirctl := dirctlBin(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cid, _ := seedRecord(t, ctx, addr, dirctl)

	c, err := dirclient.Connect(ctx, dirclient.Config{ServerAddress: addr, AuthMode: "insecure"})
	if err != nil {
		t.Fatalf("Connect(%s): %v", addr, err)
	}
	defer c.Close()

	for _, negate := range []bool{false, true} {
		q := []dirclient.Query{{Category: dirclient.FilterSafe, Value: "true", Negate: negate}}
		page, err := c.ListSummaries(ctx, q, 100, 0)
		if err != nil {
			t.Fatalf("ListSummaries(safe, negate=%v): %v", negate, err)
		}
		for _, s := range page.Records {
			if s.CID == cid {
				t.Errorf("unscanned record %s matched safe filter (negate=%v)", cid, negate)
			}
		}
	}
}

func TestDir_PushAndPull(t *testing.T) {
	addr := requireDaemon(t)
	dirctl := dirctlBin(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cid, _ := seedRecord(t, ctx, addr, dirctl)

	t.Logf("pushed record, CID: %s", cid)

	c, err := dirclient.Connect(ctx, dirclient.Config{ServerAddress: addr, AuthMode: "insecure"})
	if err != nil {
		t.Fatalf("Connect(%s): %v", addr, err)
	}
	defer c.Close()

	jsonStr, err := c.PullJSON(ctx, cid)
	if err != nil {
		t.Fatalf("PullJSON(%s): %v", cid, err)
	}

	if jsonStr == "" || jsonStr == "{}" {
		t.Errorf("PullJSON returned empty record for CID %s", cid)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(jsonStr), &payload); err != nil {
		t.Fatalf("PullJSON(%s) returned invalid JSON: %v", cid, err)
	}
	if _, ok := payload["name"]; !ok {
		t.Fatalf("PullJSON(%s) missing expected name field", cid)
	}

	t.Logf("pulled record JSON (first 200 chars): %.200s", jsonStr)
}

func TestDir_ListFilterValues(t *testing.T) {
	addr := requireDaemon(t)
	dirctl := dirctlBin(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	seedRecord(t, ctx, addr, dirctl)

	c, err := dirclient.Connect(ctx, dirclient.Config{ServerAddress: addr, AuthMode: "insecure"})
	if err != nil {
		t.Fatalf("Connect(%s): %v", addr, err)
	}
	defer c.Close()

	got, err := c.ListFilterValues(ctx)
	if err != nil {
		t.Fatalf("ListFilterValues: %v", err)
	}

	want := map[dirclient.FilterCategory]string{
		dirclient.FilterSkill:         seedSkill,
		dirclient.FilterAuthor:        "lazydir-e2e",
		dirclient.FilterSchemaVersion: "1.0.0",
	}
	for cat, v := range want {
		if !slices.Contains(got[cat], v) {
			t.Errorf("category %v: %q not in %v", cat, v, got[cat])
		}
	}
}

// TestDir_TrustDetails fetches the info popup's trust details for a freshly
// pushed record: unsigned, never scanned and without claims, every call must
// answer (or report the RPC unsupported) rather than fail.
func TestDir_TrustDetails(t *testing.T) {
	addr := requireDaemon(t)
	dirctl := dirctlBin(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cid, _ := seedRecord(t, ctx, addr, dirctl)

	c, err := dirclient.Connect(ctx, dirclient.Config{ServerAddress: addr, AuthMode: "insecure"})
	if err != nil {
		t.Fatalf("Connect(%s): %v", addr, err)
	}
	defer c.Close()
	src := c.TrustSource()

	if sigs, err := src.Signatures(ctx, cid); err != nil && !dirclient.IsUnsupported(err) {
		t.Errorf("Signatures: %v", err)
	} else if err == nil && (sigs.Success || len(sigs.Signers) != 0 || sigs.Error != "") {
		t.Errorf("unsigned record reported signed: %+v", sigs)
	}
	if res, err := src.ScanReports(ctx, cid); err != nil && !dirclient.IsUnsupported(err) {
		t.Errorf("ScanReports: %v", err)
	} else if len(res.Reports) != 0 {
		t.Errorf("unscanned record has reports: %+v", res.Reports)
	}
	if _, err := src.IdentityStatus(ctx, cid); err != nil && !dirclient.IsUnsupported(err) {
		t.Errorf("IdentityStatus: %v", err)
	}
	if info, err := src.Info(ctx, cid); err != nil {
		t.Errorf("Info: %v", err)
	} else if info.CID != cid {
		t.Errorf("Info CID = %q, want %q", info.CID, cid)
	}
}
