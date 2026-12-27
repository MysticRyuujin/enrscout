package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/p2p/enr"
	"github.com/ethereum/go-ethereum/p2p/netutil"
	dto "github.com/prometheus/client_model/go"

	"github.com/MysticRyuujin/enrscout/internal/distinct"
	"github.com/MysticRyuujin/enrscout/internal/enrich/geotest"
	"github.com/MysticRyuujin/enrscout/internal/netconf"
	"github.com/MysticRyuujin/enrscout/internal/netconf/netconftest"
	"github.com/MysticRyuujin/enrscout/internal/nodeset"
	"github.com/MysticRyuujin/enrscout/internal/snapshot"
	"github.com/MysticRyuujin/enrscout/internal/store"
)

func TestRecoverPeerCallbackIncrementsMetric(t *testing.T) {
	counter := mCallbackPanics.WithLabelValues("mainnet", layerEL)
	metric := &dto.Metric{}
	if err := counter.Write(metric); err != nil {
		t.Fatal(err)
	}
	before := metric.GetCounter().GetValue()
	returned := false
	func() {
		defer recoverPeerCallback("mainnet", layerEL)
		panic("crafted callback panic")
	}()
	returned = true
	if !returned {
		t.Fatal("callback panic escaped recovery boundary")
	}
	metric.Reset()
	if err := counter.Write(metric); err != nil {
		t.Fatal(err)
	}
	if got := metric.GetCounter().GetValue(); got != before+1 {
		t.Fatalf("panic counter = %v, want %v", got, before+1)
	}
}

func TestProcessLockRejectsConcurrentCrawlerAndAllowsRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".crawler.lock")
	first, err := acquireProcessLock(path)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := acquireProcessLock(path); err == nil {
		releaseProcessLock(second)
		t.Fatal("concurrent process lock was accepted")
	}
	releaseProcessLock(first)
	restarted, err := acquireProcessLock(path)
	if err != nil {
		t.Fatalf("restart could not reuse unlocked file: %v", err)
	}
	releaseProcessLock(restarted)
}

func TestProcessLockRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ".crawler.lock")
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if lock, err := acquireProcessLock(path); err == nil {
		releaseProcessLock(lock)
		t.Fatal("symlink process lock was accepted")
	}
}

func TestInitializeDiscoveryMetricsCreatesZeroWalkerSeries(t *testing.T) {
	specs, err := identitySpecs([]string{"mainnet"}, 30303, 2, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	initializeDiscoveryMetrics(specs, []string{"udp4", "udp6"})
	for _, labels := range [][]string{
		{"mainnet-el", "v4", "udp4"},
		{"mainnet-el", "v5", "udp6"},
		{"mainnet-cl", "v5", "udp4"},
	} {
		metric := &dto.Metric{}
		if err := mDiscoveryWalkerSightings.WithLabelValues(labels...).Write(metric); err != nil {
			t.Fatal(err)
		}
		if got := metric.GetCounter().GetValue(); got != 0 {
			t.Fatalf("walker series %v = %v, want zero", labels, got)
		}
	}
}

func TestAttemptWindowExpiresAndEvictsInConstantWork(t *testing.T) {
	now := time.Unix(1700000000, 0)
	w := newExpiringMap[struct{}](time.Minute, 2)
	var ids [3]enode.ID
	for i := range ids {
		ids[i][0] = byte(i + 1)
	}
	if !w.Allow(ids[0], now) || w.Allow(ids[0], now) || !w.Allow(ids[1], now) || !w.Allow(ids[2], now) {
		t.Fatal("attempt admission/duplicate behavior is wrong")
	}
	if len(w.entries) != 2 {
		t.Fatalf("entries = %d, want bounded size 2", len(w.entries))
	}
	if !w.Allow(ids[0], now) {
		t.Fatal("oldest entry was not evicted at capacity")
	}
	if !w.Allow(ids[1], now.Add(time.Minute)) {
		t.Fatal("expired entry was not admitted again")
	}
}

// The legacy enqueue path claims the window before its budget and queue checks, then releases it
// when either rejects, so a deferred probe does not burn the node's next attempt.
func TestAttemptWindowReleaseRestoresTheClaim(t *testing.T) {
	now := time.Unix(1700000000, 0)
	w := newExpiringMap[struct{}](time.Hour, 8)
	var id enode.ID
	id[0] = 1
	if !w.Allow(id, now) {
		t.Fatal("first claim rejected")
	}
	if w.Allow(id, now) {
		t.Fatal("second claim granted while the first was outstanding")
	}
	w.Take(id, now)
	if !w.Allow(id, now) {
		t.Fatal("released claim did not free the window")
	}
}

func TestTargetDialBudgetSharesIPv4AndIPv6PrefixLimits(t *testing.T) {
	now := time.Unix(1700000000, 0)
	b := newTargetDialBudget(1, 1, 8, time.Hour)
	if !b.Allow(net.ParseIP("203.0.113.1"), now) || b.Allow(net.ParseIP("203.0.113.1"), now) {
		t.Fatal("IPv4 identities did not share one target budget")
	}
	if !b.Allow(net.ParseIP("2001:db8:1:2::1"), now) || b.Allow(net.ParseIP("2001:db8:1:2::ffff"), now) {
		t.Fatal("IPv6 addresses in one /64 did not share one target budget")
	}
	if !b.Allow(net.ParseIP("2001:db8:1:3::1"), now) {
		t.Fatal("unrelated IPv6 /64 was starved")
	}
}

func TestLoadOrCreateNodeKeyPersistsIdentity(t *testing.T) {
	path := t.TempDir() + "/nodekey"
	first, err := loadOrCreateNodeKey(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := loadOrCreateNodeKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(crypto.FromECDSA(first), crypto.FromECDSA(second)) {
		t.Fatal("node identity changed after reloading the persistent key")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("nodekey permissions = %04o, want 0600", got)
	}
}

func TestLoadOrCreateNodeKeyRejectsLoosePermissions(t *testing.T) {
	path := t.TempDir() + "/nodekey"
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := crypto.SaveECDSA(path, key); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOrCreateNodeKey(path); err == nil {
		t.Fatal("nodekey with group/world permissions was accepted")
	}
}

// Mainnet Frontier with its canonical Next: an earlier era that EIP-2124 accepts for
// peering but a current-fork view must not. Immutable history, so it cannot go stale.
const (
	earlierEraForkHash = "fc64ec04"
	earlierEraForkNext = 1150000
)

func TestMeasurementPointUsesSameForkAndFingerprintRules(t *testing.T) {
	at := time.Now().UTC()
	mainnet, _ := netconf.Get("mainnet")
	el := mainnet.CurrentForkIDAt(at)
	cl, err := netconf.CLForkStateAt("mainnet", at)
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string][]nodeset.Row{"mainnet": {
		{Layer: "el", ForkHash: hex.EncodeToString(el.Hash[:]), ForkNext: el.Next, MembershipSource: "status", FPStatus: "ok", FPAt: at.Unix(), FPDirection: "inbound"},
		{Layer: "el", ForkHash: "deadbeef"},
		{Layer: "el", ForkHash: earlierEraForkHash, ForkNext: earlierEraForkNext},
		{Layer: "cl", ForkHash: hex.EncodeToString(cl.Digest[:]), MembershipSource: "enr"},
		{Layer: "cl", ForkHash: "ffffffff"},
	}}
	point := measurementPointAt(at, &snapshot.RunMetadata{}, rows, nil)
	got := point.Networks["mainnet"]
	if got.Current != 2 || got.ExecutionCurrent != 1 || got.ConsensusCurrent != 1 || got.ExecutionStale != 2 || got.ConsensusStale != 1 ||
		got.MembershipVerified != 1 || got.MembershipClaimed != 1 || got.FingerprintIdentified != 1 || got.FingerprintDirection["inbound"] != 1 {
		t.Fatalf("measurement aggregate = %+v", got)
	}
}

func TestFingerprintAttemptBucket(t *testing.T) {
	for attempts, want := range map[int32]string{-1: "0", 0: "0", 1: "1", 5: "5", 6: "6+", 99: "6+"} {
		if got := fingerprintAttemptBucket(attempts); got != want {
			t.Errorf("fingerprintAttemptBucket(%d) = %q, want %q", attempts, got, want)
		}
	}
}

func TestAllowedByNetrestrictChecksResolvedAddress(t *testing.T) {
	restrict, err := netutil.ParseNetlist("172.16.0.0/12")
	if err != nil {
		t.Fatal(err)
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	private := enode.NewV4(&key.PublicKey, net.ParseIP("172.16.0.26"), 30303, 30303)
	public := enode.NewV4(&key.PublicKey, net.ParseIP("47.186.76.213"), 30303, 30303)
	if !allowedByNetrestrict(private, restrict) {
		t.Fatal("private enclave address should be allowed")
	}
	if allowedByNetrestrict(public, restrict) {
		t.Fatal("resolved WAN address should be rejected")
	}
	if !allowedByNetrestrict(public, nil) {
		t.Fatal("nil restriction should allow any address")
	}
	var dualRecord enr.Record
	dualRecord.Set(enr.IPv4{172, 16, 0, 26})
	dualRecord.Set(enr.IPv6{0xfd, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1})
	if err := enode.SignV4(&dualRecord, key); err != nil {
		t.Fatal(err)
	}
	dual, err := enode.New(enode.ValidSchemes, &dualRecord)
	if err != nil {
		t.Fatal(err)
	}
	if allowedByNetrestrict(dual, restrict) {
		t.Fatal("dual-stack record with an out-of-range secondary address was allowed")
	}
}

func TestIsCrawlerRecordRejectsStaleDevnetIdentityByIP(t *testing.T) {
	currentKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	oldKey, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	ip := net.ParseIP("172.16.0.6")
	current := enode.NewV4(&currentKey.PublicKey, ip, 30303, 30303)
	stale := enode.NewV4(&oldKey.PublicKey, ip, 30303, 30303)
	self := map[enode.ID]bool{current.ID(): true}

	if !isCrawlerRecord(current, self, false, nil) {
		t.Fatal("current identity was not rejected")
	}
	if !isCrawlerRecord(stale, self, true, ip) {
		t.Fatal("stale devnet identity on crawler IP was not rejected")
	}
	if isCrawlerRecord(stale, self, false, ip) {
		t.Fatal("production mode rejected a co-located identity by IP")
	}
}

func mainnetNode(t *testing.T) *enode.Node {
	t.Helper()
	nw, err := netconf.Get("mainnet")
	if err != nil {
		t.Fatal(err)
	}
	var r enr.Record
	r.Set(enr.IPv4{5, 6, 7, 8})
	r.Set(enr.TCP(30303))
	r.Set(netconf.EthEntry{ForkID: nw.CurrentForkID()})
	var id enode.ID
	id[0] = 99
	return enode.SignNull(&r, id)
}

func TestRestorePreviousSchema(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	layout := snapshot.Layout{}

	set := nodeset.NewWithLimit(0)
	set.Observe(mainnetNode(t), "v5", time.Unix(1700000000, 0))
	data, err := set.ParquetForNetwork("mainnet")
	if err != nil {
		t.Fatal(err)
	}
	gen := time.Unix(1700000000, 0)
	key := layout.GenerationKey("mainnet", gen)
	if err := st.Put(ctx, key, data, ""); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	m := &snapshot.Manifest{
		SchemaVersion: snapshot.OldestReadableSchemaVersion,
		GeneratedAt:   gen,
		CrawlerID:     "test-crawler",
		Run: snapshot.RunMetadata{
			RunID: "test-run", SourceRevision: "test-revision", SourceURL: "https://example.com/source",
			ConfigSHA256: hex.EncodeToString(make([]byte, sha256.Size)), CrawlerStartedAt: gen.Add(-time.Minute),
			MethodologyStartedAt: gen.Add(-time.Minute), MethodologyVersion: snapshot.MethodologyVersion,
			MethodologyID: "test-method",
		},
		Networks: map[string]snapshot.NetworkSnapshot{
			"mainnet": {GenerationKey: key, NodeCount: 1, Bytes: len(data), SHA256: hex.EncodeToString(sum[:])},
		},
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Put(ctx, layout.ManifestKey(), raw, "application/json"); err != nil {
		t.Fatal(err)
	}

	restored := nodeset.NewWithLimit(0)
	m, err = restore(ctx, st, layout, restored, nil, []string{"mainnet"})
	if err != nil {
		t.Fatal(err)
	}
	if m == nil {
		t.Fatal("restore returned nil manifest")
	}
	if restored.Len() != 1 {
		t.Errorf("restored %d nodes, want 1", restored.Len())
	}
	if got := len(restored.SnapshotNetworks([]string{"mainnet"})["mainnet"]); got != 1 {
		t.Errorf("mainnet count = %d, want 1", got)
	}
}

func TestRestoreBackfillsENRForkScheduleFromSchema3(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	layout := snapshot.Layout{}
	state, err := netconf.CLForkStateAt("mainnet", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	var r enr.Record
	r.Set(enr.IPv4{5, 6, 7, 9})
	r.Set(enr.TCP(9000))
	r.Set(netconf.Eth2Entry(state.ENRForkID()))
	if err := enode.SignV4(&r, key); err != nil {
		t.Fatal(err)
	}
	n, err := enode.New(enode.ValidSchemes, &r)
	if err != nil {
		t.Fatal(err)
	}
	set := nodeset.NewWithLimit(0)
	set.Observe(n, "v5", time.Now())
	rows := set.SnapshotNetworks([]string{"mainnet"})["mainnet"]
	if len(rows) != 1 {
		t.Fatalf("seeded %d rows, want 1", len(rows))
	}
	want := nodeset.CLForkScheduleOf(n)
	rows[0].ENRForkDigest, rows[0].ENRNextForkVersion, rows[0].ENRNextForkEpoch = "", "", 0
	data, err := nodeset.ParquetFromRows(rows)
	if err != nil {
		t.Fatal(err)
	}
	gen := time.Now().Truncate(time.Second)
	genKey := layout.GenerationKey("mainnet", gen)
	if err := st.Put(ctx, genKey, data, ""); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	m := &snapshot.Manifest{
		SchemaVersion: 3, GeneratedAt: gen, CrawlerID: "test-crawler",
		Run: snapshot.RunMetadata{
			RunID: "test-run", SourceRevision: "test-revision", SourceURL: "https://example.com/source",
			ConfigSHA256: hex.EncodeToString(make([]byte, sha256.Size)), CrawlerStartedAt: gen.Add(-time.Minute),
			MethodologyStartedAt: gen.Add(-time.Minute), MethodologyVersion: snapshot.MethodologyVersion,
			MethodologyID: "test-method",
		},
		Networks: map[string]snapshot.NetworkSnapshot{
			"mainnet": {GenerationKey: genKey, NodeCount: 1, Bytes: len(data), SHA256: hex.EncodeToString(sum[:])},
		},
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Put(ctx, layout.ManifestKey(), raw, "application/json"); err != nil {
		t.Fatal(err)
	}
	restored := nodeset.NewWithLimit(0)
	if _, err := restore(ctx, st, layout, restored, nil, []string{"mainnet"}); err != nil {
		t.Fatal(err)
	}
	got := restored.SnapshotNetworks([]string{"mainnet"})["mainnet"]
	if len(got) != 1 || got[0].ENRForkDigest != want.Digest || got[0].ENRNextForkVersion != want.NextVersion || got[0].ENRNextForkEpoch != want.NextEpoch {
		t.Fatalf("restored rows = %+v, want schedule %+v", got, want)
	}
	if want.Digest == "" {
		t.Fatal("fixture record carries no eth2 schedule")
	}
}

func TestRestoreSkipsUnconfiguredNetworks(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	layout := snapshot.Layout{}
	gen := time.Unix(1700000000, 0)

	set := nodeset.NewWithLimit(0)
	set.Observe(mainnetNode(t), "v5", gen)
	mainnetData, err := set.ParquetForNetwork("mainnet")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := nodeset.RowsFromParquet(mainnetData)
	if err != nil {
		t.Fatal(err)
	}
	rows[0].Network = "hoodi"
	rows[0].ID = rows[0].ID[:len(rows[0].ID)-1] + "f"
	hoodiData, err := nodeset.ParquetFromRows(rows)
	if err != nil {
		t.Fatal(err)
	}

	networks := map[string]snapshot.NetworkSnapshot{}
	for network, data := range map[string][]byte{"mainnet": mainnetData, "hoodi": hoodiData} {
		key := layout.GenerationKey(network, gen)
		if err := st.Put(ctx, key, data, ""); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		networks[network] = snapshot.NetworkSnapshot{GenerationKey: key, NodeCount: 1, Bytes: len(data), SHA256: hex.EncodeToString(sum[:])}
	}
	m := &snapshot.Manifest{
		SchemaVersion: snapshot.SchemaVersion,
		GeneratedAt:   gen,
		CrawlerID:     "test-crawler",
		Run: snapshot.RunMetadata{
			RunID: "test-run", SourceRevision: "test-revision", SourceURL: "https://example.com/source",
			ConfigSHA256: hex.EncodeToString(make([]byte, sha256.Size)), CrawlerStartedAt: gen.Add(-time.Minute),
			MethodologyStartedAt: gen.Add(-time.Minute), MethodologyVersion: snapshot.MethodologyVersion,
			MethodologyID: "test-method",
		},
		Networks: networks,
	}
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Put(ctx, layout.ManifestKey(), raw, "application/json"); err != nil {
		t.Fatal(err)
	}

	restored := nodeset.NewWithLimit(0)
	m, err = restore(ctx, st, layout, restored, nil, []string{"mainnet"})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(restored.SnapshotNetworks([]string{"mainnet"})["mainnet"]); got != 1 {
		t.Errorf("mainnet count = %d, want 1", got)
	}
	if got := len(restored.SnapshotNetworks([]string{"hoodi"})["hoodi"]); got != 0 {
		t.Errorf("hoodi count = %d, want 0 for an unconfigured network", got)
	}
	if len(m.Networks) != 2 {
		t.Errorf("returned manifest has %d networks, want the full stored set of 2", len(m.Networks))
	}
}

func TestRestoreBackfillsMissingGeo(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	layout := snapshot.Layout{}
	gen := time.Unix(1700000000, 0)

	set := nodeset.NewWithLimit(0)
	set.Observe(mainnetNode(t), "v5", gen)
	data, err := set.ParquetForNetwork("mainnet")
	if err != nil {
		t.Fatal(err)
	}
	base, err := nodeset.RowsFromParquet(data)
	if err != nil {
		t.Fatal(err)
	}
	row := func(tag, ip string) nodeset.Row {
		r := base[0]
		r.ID = r.ID[:len(r.ID)-1] + tag
		r.IP, r.IP6 = ip, ""
		return r
	}
	missing := row("1", "8.8.8.1")
	stored := row("2", "8.8.8.2")
	stored.ASN, stored.Org, stored.Country, stored.Lat, stored.Lon, stored.Geolocated = 64501, "Stored", "FR", 48, 2, true
	zero := row("3", "8.8.9.3")
	zero.Geolocated = true
	data, err = nodeset.ParquetFromRows([]nodeset.Row{missing, stored, zero})
	if err != nil {
		t.Fatal(err)
	}
	key := layout.GenerationKey("mainnet", gen)
	if err := st.Put(ctx, key, data, ""); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	raw, err := json.Marshal(&snapshot.Manifest{
		SchemaVersion: snapshot.SchemaVersion,
		GeneratedAt:   gen,
		CrawlerID:     "test-crawler",
		Run: snapshot.RunMetadata{
			RunID: "test-run", SourceRevision: "test-revision", SourceURL: "https://example.com/source",
			ConfigSHA256: hex.EncodeToString(make([]byte, sha256.Size)), CrawlerStartedAt: gen.Add(-time.Minute),
			MethodologyStartedAt: gen.Add(-time.Minute), MethodologyVersion: snapshot.MethodologyVersion,
			MethodologyID: "test-method",
		},
		Networks: map[string]snapshot.NetworkSnapshot{
			"mainnet": {GenerationKey: key, NodeCount: 3, Bytes: len(data), SHA256: hex.EncodeToString(sum[:])},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Put(ctx, layout.ManifestKey(), raw, "application/json"); err != nil {
		t.Fatal(err)
	}

	geo := geotest.Open(t, geotest.Network{CIDR: "8.8.8.0/24", ASN: 24940, Org: "Hetzner Online GmbH", Country: "DE", Lat: 50, Lon: 8})
	restored := nodeset.NewWithLimit(0)
	if _, err := restore(ctx, st, layout, restored, geo, []string{"mainnet"}); err != nil {
		t.Fatal(err)
	}
	got := map[string]nodeset.Row{}
	for _, r := range restored.SnapshotNetworks([]string{"mainnet"})["mainnet"] {
		got[r.IP] = r
	}
	if r := got["8.8.8.1"]; r.ASN != 24940 || !r.Hosting || r.Country != "DE" || !r.Geolocated {
		t.Errorf("row without geo was not filled: asn=%d hosting=%v country=%q geolocated=%v", r.ASN, r.Hosting, r.Country, r.Geolocated)
	}
	if r := got["8.8.8.2"]; r.ASN != 64501 || r.Org != "Stored" || r.Country != "FR" || r.Lat != 48 {
		t.Errorf("stored geo was replaced: asn=%d org=%q country=%q lat=%v", r.ASN, r.Org, r.Country, r.Lat)
	}
	if r := got["8.8.9.3"]; r.IP == "" || r.Geolocated {
		t.Errorf("unmapped row at (0,0) is still geolocated: %+v", r)
	}
}

func TestRestoreNoManifestStartsEmpty(t *testing.T) {
	st, err := store.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	set := nodeset.NewWithLimit(0)
	m, err := restore(context.Background(), st, snapshot.Layout{}, set, nil, []string{"mainnet"})
	if err != nil {
		t.Fatal(err)
	}
	if m != nil {
		t.Errorf("restore with no manifest should return nil, got %+v", m)
	}
	if set.Len() != 0 {
		t.Errorf("set should be empty, got %d", set.Len())
	}
}

func TestRestoreManifestErrorIsFatal(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	layout := snapshot.Layout{}
	if err := st.Put(ctx, layout.ManifestKey(), []byte("not json"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := restore(ctx, st, layout, nodeset.NewWithLimit(0), nil, []string{"mainnet"}); err == nil {
		t.Fatal("restore should fail on an unreadable manifest, not start empty")
	}
}

func TestValidateSnapshotRows(t *testing.T) {
	good := []nodeset.Row{{ID: "a", Network: "mainnet"}}
	if err := snapshot.ValidateRows("mainnet", 1, good); err != nil {
		t.Fatalf("valid rows rejected: %v", err)
	}
	for _, rows := range [][]nodeset.Row{
		good,
		{{ID: "a", Network: "hoodi"}},
		{{ID: "a", Network: "mainnet"}, {ID: "a", Network: "mainnet"}},
	} {
		expected := len(rows)
		if len(rows) == 1 && rows[0].Network == "mainnet" {
			expected = 2
		}
		if err := snapshot.ValidateRows("mainnet", expected, rows); err == nil {
			t.Errorf("invalid rows accepted: %+v", rows)
		}
	}
}

func TestCleanupOrphanGenerationsRemovesUploadedKeys(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	layout := snapshot.Layout{}
	keys := []string{
		layout.GenerationKey("mainnet", time.Unix(1700000000, 0)),
		layout.GenerationKey("hoodi", time.Unix(1700000000, 0)),
	}
	for _, key := range keys {
		if err := st.Put(ctx, key, []byte("parquet"), ""); err != nil {
			t.Fatal(err)
		}
	}
	cleanupOrphanGenerations(ctx, st, layout, keys)
	for _, key := range keys {
		if _, err := st.Get(ctx, key); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("key %s still present: %v", key, err)
		}
	}
}

func TestCleanupOrphanGenerationsProtectsCommittedGeneration(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	layout := snapshot.Layout{}
	gen := time.Unix(1700000000, 0).UTC()
	committed := layout.GenerationKey("mainnet", gen)
	orphan := layout.GenerationKey("mainnet", gen.Add(time.Second))
	data := []byte("parquet")
	for _, key := range []string{committed, orphan} {
		if err := st.Put(ctx, key, data, ""); err != nil {
			t.Fatal(err)
		}
	}
	sum := sha256.Sum256(data)
	m := &snapshot.Manifest{
		SchemaVersion: snapshot.SchemaVersion, GeneratedAt: gen, CrawlerID: "crawler",
		Run: snapshot.RunMetadata{
			RunID: "run", SourceRevision: "revision", SourceURL: "https://example.com/source",
			ConfigSHA256: hex.EncodeToString(make([]byte, sha256.Size)), CrawlerStartedAt: gen.Add(-time.Hour),
			MethodologyStartedAt: gen.Add(-time.Hour), MethodologyVersion: snapshot.MethodologyVersion, MethodologyID: "method",
		},
		Networks: map[string]snapshot.NetworkSnapshot{"mainnet": {
			GenerationKey: committed, NodeCount: 1, SHA256: hex.EncodeToString(sum[:]), Bytes: len(data),
		}},
	}
	if err := snapshot.Write(ctx, st, layout, m); err != nil {
		t.Fatal(err)
	}
	cleanupOrphanGenerations(ctx, st, layout, []string{committed, orphan})
	if _, err := st.Get(ctx, committed); err != nil {
		t.Fatalf("committed generation was deleted: %v", err)
	}
	if _, err := st.Get(ctx, orphan); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("orphan generation remains: %v", err)
	}
}

func TestPruneGenerations(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	layout := snapshot.Layout{}
	base := time.Unix(1700000000, 0)
	for i := 0; i < 5; i++ {
		key := layout.GenerationKey("mainnet", base.Add(time.Duration(i)*time.Second))
		if err := st.Put(ctx, key, []byte("x"), ""); err != nil {
			t.Fatal(err)
		}
	}

	pruneGenerationsForNetworks(ctx, st, layout, 2, nil, netconf.Names())

	keys, err := st.List(ctx, layout.NetworkPrefix("mainnet"))
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 {
		t.Fatalf("kept %d generations, want 2", len(keys))
	}
	newest := layout.GenerationKey("mainnet", base.Add(4*time.Second))
	oldest := layout.GenerationKey("mainnet", base)
	var keptNewest, keptOldest bool
	for _, k := range keys {
		if k == newest {
			keptNewest = true
		}
		if k == oldest {
			keptOldest = true
		}
	}
	if !keptNewest || keptOldest {
		t.Errorf("retention kept wrong generations: %v", keys)
	}
}

func TestPruneGenerationsProtectsManifestGenerationAfterClockRollback(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	layout := snapshot.Layout{}
	base := time.Unix(1700000000, 0)
	currentKey := layout.GenerationKey("mainnet", base)
	for i := 0; i < 4; i++ {
		key := layout.GenerationKey("mainnet", base.Add(time.Duration(i)*time.Hour))
		if err := st.Put(ctx, key, []byte("x"), ""); err != nil {
			t.Fatal(err)
		}
	}
	current := &snapshot.Manifest{Networks: map[string]snapshot.NetworkSnapshot{
		"mainnet": {GenerationKey: currentKey},
	}}
	pruneGenerationsForNetworks(ctx, st, layout, 2, current, netconf.Names())
	keys, err := st.List(ctx, layout.NetworkPrefix("mainnet"))
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 2 || !slices.Contains(keys, currentKey) {
		t.Fatalf("retained generations = %v; current %q was not protected", keys, currentKey)
	}
}

func TestPruneAggregatesSweepsEveryMethodology(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0).UTC()
	key := func(methodology string, at time.Time) string {
		return fmt.Sprintf("snapshots/aggregates/%s/%s.json", methodology, at.Format(aggregateTimeFormat))
	}
	fresh := key("2026-07-v1-current0", now.Add(-time.Hour))
	staleCurrent := key("2026-07-v1-current0", now.Add(-40*24*time.Hour))
	stalePrior := key("2026-07-v1-retired0", now.Add(-40*24*time.Hour))
	unparseable := "snapshots/aggregates/2026-07-v1-current0/not-a-timestamp.json"
	for _, k := range []string{fresh, staleCurrent, stalePrior, unparseable} {
		if err := st.Put(ctx, k, []byte("{}"), "application/json"); err != nil {
			t.Fatal(err)
		}
	}

	pruneAggregates(ctx, st, "snapshots", 30*24*time.Hour, now)

	for _, k := range []string{fresh, unparseable} {
		if _, err := st.Get(ctx, k); err != nil {
			t.Fatalf("%s was removed: %v", k, err)
		}
	}
	for _, k := range []string{staleCurrent, stalePrior} {
		if _, err := st.Get(ctx, k); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s survived pruning: %v", k, err)
		}
	}
}

func guardManifest(total, current int) *snapshot.Manifest {
	return &snapshot.Manifest{Networks: map[string]snapshot.NetworkSnapshot{
		"mainnet": {NodeCount: total, CurrentNodeCount: current},
	}}
}

func TestShrankTooMuch(t *testing.T) {
	prev := guardManifest(20000, 18000)
	tests := []struct {
		name        string
		total, curr int
		want        string
	}{
		{"steady", 20000, 18000, ""},
		{"growth is never blocked", 200000, 180000, ""},
		{"small dip", 12000, 11000, ""},
		{"gutted set", 200, 180, "collapse_total"},
		{"fork regression holds the row count", 20000, 100, "collapse_current"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := shrankTooMuch(prev, guardManifest(test.total, test.curr), 50); got != test.want {
				t.Fatalf("shrankTooMuch = %q, want %q", got, test.want)
			}
		})
	}
	if got := shrankTooMuch(nil, guardManifest(1, 1), 50); got != "" {
		t.Fatalf("first publish = %q, want no reason", got)
	}
	// A network dropped from --advertiser-networks is a scope change, not a collapse; blocking on it
	// would wedge publishing forever because the reference only advances on success.
	dropped := &snapshot.Manifest{Networks: map[string]snapshot.NetworkSnapshot{"hoodi": {NodeCount: 5, CurrentNodeCount: 5}}}
	if got := shrankTooMuch(prev, dropped, 50); got != "" {
		t.Fatalf("dropped network = %q, want no reason", got)
	}
}

func TestShrankTooMuchAcrossForkActivation(t *testing.T) {
	activation := netconftest.Activation
	manifestAt := func(at time.Time, total, current int) *snapshot.Manifest {
		return &snapshot.Manifest{GeneratedAt: at, Networks: map[string]snapshot.NetworkSnapshot{
			netconftest.Network: {NodeCount: total, CurrentNodeCount: current},
		}}
	}
	prev := manifestAt(activation.Add(-2*time.Minute), 3000, 2700)
	if got := shrankTooMuch(prev, manifestAt(activation.Add(3*time.Minute), 3000, 40), 50); got != "" {
		t.Fatalf("collapse across Glamsterdam = %q, want no reason", got)
	}
	if got := shrankTooMuch(prev, manifestAt(activation.Add(3*time.Minute), 200, 40), 50); got != "collapse_total" {
		t.Fatalf("gutted set across Glamsterdam = %q, want collapse_total", got)
	}
	after := manifestAt(activation.Add(3*time.Minute), 3000, 2700)
	if got := shrankTooMuch(after, manifestAt(activation.Add(8*time.Minute), 3000, 40), 50); got != "collapse_current" {
		t.Fatalf("collapse after Glamsterdam = %q, want collapse_current", got)
	}
}

func TestBelowFloor(t *testing.T) {
	networks := []string{"mainnet", "hoodi"}
	if got := belowFloor(guardManifest(10, 10), networks, 1); got != "current_below_floor" {
		t.Fatalf("missing network = %q, want current_below_floor", got)
	}
	full := &snapshot.Manifest{Networks: map[string]snapshot.NetworkSnapshot{
		"mainnet": {NodeCount: 10, CurrentNodeCount: 10},
		"hoodi":   {NodeCount: 10, CurrentNodeCount: 0},
	}}
	if got := belowFloor(full, networks, 1); got != "current_below_floor" {
		t.Fatalf("zero current = %q, want current_below_floor", got)
	}
	if got := belowFloor(full, networks, 0); got != "" {
		t.Fatalf("disabled floor = %q, want no reason", got)
	}
}

func TestCurrentForkCount(t *testing.T) {
	now := time.Now()
	nw, _ := netconf.Get("mainnet")
	id := nw.CurrentForkIDAt(now)
	rows := []nodeset.Row{
		{Layer: "el", ForkHash: hex.EncodeToString(id.Hash[:]), ForkNext: id.Next},
		{Layer: "el", ForkHash: "deadbeef"},
		{Layer: "el", ForkHash: earlierEraForkHash, ForkNext: earlierEraForkNext},
		{Layer: "cl", ForkHash: "deadbeef"},
	}
	if got := currentForkCount("mainnet", rows, now); got != 1 {
		t.Fatalf("currentForkCount = %d, want 1", got)
	}
}

func TestForcePublishConsumedOnlyByCommittedPublish(t *testing.T) {
	p := &publisher{
		cfg:      publishConfig{forcePublish: true, maxCollapsePct: 50},
		networks: []string{"mainnet"},
		prev:     guardManifest(20000, 18000),
	}
	shrunk := guardManifest(100, 90)

	admitted, forced := p.admit(shrunk)
	if !admitted || !forced {
		t.Fatalf("forced shrink admit = %v/%v, want true/true", admitted, forced)
	}
	admitted, forced = p.admit(shrunk)
	if !admitted || !forced {
		t.Fatalf("forced shrink admit after a failed commit = %v/%v, want true/true", admitted, forced)
	}

	admitted, forced = p.admit(guardManifest(20000, 18000))
	if !admitted || forced {
		t.Fatalf("benign admit = %v/%v, want true without consuming force", admitted, forced)
	}

	p.forceUsed = true
	if admitted, _ = p.admit(shrunk); admitted {
		t.Fatal("force override survived a committed forced publish")
	}

	pending := &publisher{
		cfg:          publishConfig{forcePublish: true, maxCollapsePct: 50},
		networks:     []string{"mainnet"},
		prev:         guardManifest(20000, 18000),
		forcePending: true,
	}
	if admitted, _ := pending.admit(shrunk); admitted {
		t.Fatal("an unsettled ambiguous forced commit admitted another forced shrink")
	}
	if admitted, forced := pending.admit(guardManifest(20000, 18000)); !admitted || forced {
		t.Fatalf("benign admit with a pending force = %v/%v, want admitted without forcing", admitted, forced)
	}
}

func TestDistinctStatePersistsHourlyAndAtShutdownDespiteRejectedPublish(t *testing.T) {
	ctx := context.Background()
	st, err := store.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state := distinct.New("test", distinct.DefaultPrecision)
	state.Observe([]byte("node"), time.Now(), "all/all")
	// An empty set with a current-node floor rejects every publish, so persistence must not depend
	// on admission.
	p := &publisher{
		cfg: publishConfig{minCurrentNodes: 1}, store: st, layout: snapshot.Layout{}, set: nodeset.NewWithLimit(0),
		distinct: state, run: &snapshot.RunMetadata{}, crawlerID: "test", networks: []string{"mainnet"},
		distinctKey: "state/distinct.json.gz",
	}
	saved := func() bool {
		_, err := st.Get(ctx, p.distinctKey)
		return err == nil
	}
	if err := p.Publish(ctx); err != nil || !saved() {
		t.Fatalf("first publish: err=%v saved=%v, want the state saved", err, saved())
	}
	if err := st.Delete(ctx, p.distinctKey); err != nil {
		t.Fatal(err)
	}
	if err := p.Publish(ctx); err != nil || saved() {
		t.Fatalf("second publish within the hour: err=%v saved=%v, want no save", err, saved())
	}
	p.final = true
	if err := p.Publish(ctx); err != nil || !saved() {
		t.Fatalf("shutdown publish: err=%v saved=%v, want the state saved", err, saved())
	}
}

func TestPublishIntervalShortensNearActivation(t *testing.T) {
	activation := netconftest.Activation
	networks := []string{"mainnet", netconftest.Network}
	for _, tc := range []struct {
		name string
		at   time.Time
		base time.Duration
		want time.Duration
	}{
		{"a day before", activation.Add(-24 * time.Hour), 5 * time.Minute, 5 * time.Minute},
		{"an hour before", activation.Add(-forkPublishWindow), 5 * time.Minute, forkPublishInterval},
		{"just after", activation.Add(time.Minute), 5 * time.Minute, forkPublishInterval},
		{"already faster", activation, 30 * time.Second, 30 * time.Second},
		{"two hours after", activation.Add(2 * time.Hour), 5 * time.Minute, 5 * time.Minute},
		{"a long interval stops at the window", activation.Add(-forkPublishWindow - 10*time.Minute), 3 * time.Hour, 10 * time.Minute},
	} {
		if got := nextPublishDelay(tc.at, tc.base, networks); got != tc.want {
			t.Errorf("%s: nextPublishDelay = %s, want %s", tc.name, got, tc.want)
		}
	}
}

type casFaultStore struct {
	store.ConditionalStore
	putIfVersion  func(ctx context.Context, key, version string, data []byte, contentType string) (string, error)
	staleManifest []byte
}

func (s *casFaultStore) PutIfVersion(ctx context.Context, key, version string, data []byte, contentType string) (string, error) {
	if fault := s.putIfVersion; fault != nil {
		s.putIfVersion = nil
		return fault(ctx, key, version, data, contentType)
	}
	return s.ConditionalStore.PutIfVersion(ctx, key, version, data, contentType)
}

func (s *casFaultStore) Get(ctx context.Context, key string) ([]byte, error) {
	if s.staleManifest != nil && key == (snapshot.Layout{}).ManifestKey() {
		return s.staleManifest, nil
	}
	return s.ConditionalStore.Get(ctx, key)
}

func newConflictTestPublisher(t *testing.T) (*publisher, *casFaultStore) {
	t.Helper()
	fs, err := store.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st := &casFaultStore{ConditionalStore: fs.(store.ConditionalStore)}
	started := time.Now().UTC().Add(-time.Hour)
	p := &publisher{
		store: st, layout: snapshot.Layout{}, set: nodeset.NewWithLimit(0),
		distinct: distinct.New("test", distinct.DefaultPrecision), crawlerID: "crawler", networks: []string{"mainnet"},
		distinctKey: "state/distinct.json.gz",
		run: &snapshot.RunMetadata{
			RunID: "run", SourceRevision: "revision", SourceURL: "https://example.com/source",
			ConfigSHA256: hex.EncodeToString(make([]byte, sha256.Size)), CrawlerStartedAt: started,
			MethodologyStartedAt: started, MethodologyVersion: snapshot.MethodologyVersion, MethodologyID: "method",
		},
	}
	if err := p.Publish(context.Background()); err != nil || p.prev == nil {
		t.Fatalf("first publish: err=%v prev=%v, want a committed manifest", err, p.prev)
	}
	return p, st
}

func casConflict(context.Context, string, string, []byte, string) (string, error) {
	return "", fmt.Errorf("%w: precheck: object missing", store.ErrCASConflict)
}

func storedManifest(t *testing.T, st *casFaultStore) *snapshot.Manifest {
	t.Helper()
	m, err := snapshot.Read(context.Background(), st.ConditionalStore, snapshot.Layout{})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestPublishSurvivesConflictThatLeftManifestUnchanged(t *testing.T) {
	ctx := context.Background()
	p, st := newConflictTestPublisher(t)
	prev := p.prev
	st.putIfVersion = casConflict
	if err := p.Publish(ctx); err != nil {
		t.Fatalf("publish over a false conflict = %v, want nil", err)
	}
	if p.prev != prev {
		t.Fatal("prev advanced past an uncommitted manifest")
	}
	if err := p.Publish(ctx); err != nil {
		t.Fatalf("retry publish: %v", err)
	}
	if !p.prev.GeneratedAt.After(prev.GeneratedAt) || !storedManifest(t, st).GeneratedAt.Equal(p.prev.GeneratedAt) {
		t.Fatal("retry publish did not commit")
	}
}

func TestPublishStopsOnCompetingWriter(t *testing.T) {
	ctx := context.Background()
	p, st := newConflictTestPublisher(t)
	competitor := *p.prev
	competitor.CrawlerID = "crawler-2"
	competitor.Run.RunID = "run-2"
	competitor.GeneratedAt = p.prev.GeneratedAt.Add(time.Second)
	ns := p.prev.Networks["mainnet"]
	ns.GenerationKey = p.layout.GenerationKey("mainnet", competitor.GeneratedAt)
	competitor.Networks = map[string]snapshot.NetworkSnapshot{"mainnet": ns}
	if err := snapshot.Write(ctx, st.ConditionalStore, snapshot.Layout{}, &competitor); err != nil {
		t.Fatal(err)
	}
	if err := p.Publish(ctx); !errors.Is(err, snapshot.ErrManifestConflict) {
		t.Fatalf("publish behind a competing writer = %v, want ErrManifestConflict", err)
	}
}

func TestPublishAdoptsCommitReportedAsConflict(t *testing.T) {
	p, st := newConflictTestPublisher(t)
	st.putIfVersion = func(ctx context.Context, key, version string, data []byte, contentType string) (string, error) {
		if _, err := st.ConditionalStore.PutIfVersion(ctx, key, version, data, contentType); err != nil {
			return "", err
		}
		return casConflict(ctx, key, version, data, contentType)
	}
	if err := p.Publish(context.Background()); err != nil {
		t.Fatalf("publish = %v, want nil", err)
	}
	if !storedManifest(t, st).GeneratedAt.Equal(p.prev.GeneratedAt) {
		t.Fatal("prev is not the landed manifest")
	}
}

func TestPublishKeepsUploadsWhenStaleReadHidesCommit(t *testing.T) {
	ctx := context.Background()
	p, st := newConflictTestPublisher(t)
	prev := p.prev
	stale, err := st.ConditionalStore.Get(ctx, snapshot.Layout{}.ManifestKey())
	if err != nil {
		t.Fatal(err)
	}
	st.putIfVersion = func(ctx context.Context, key, version string, data []byte, contentType string) (string, error) {
		if _, err := st.ConditionalStore.PutIfVersion(ctx, key, version, data, contentType); err != nil {
			return "", err
		}
		st.staleManifest = stale
		return casConflict(ctx, key, version, data, contentType)
	}
	if err := p.Publish(ctx); err != nil {
		t.Fatalf("publish = %v, want nil", err)
	}
	landed := storedManifest(t, st)
	if landed.GeneratedAt.Equal(prev.GeneratedAt) {
		t.Fatal("fault did not commit the manifest")
	}
	for network, ns := range landed.Networks {
		if _, err := st.ConditionalStore.Get(ctx, ns.GenerationKey); err != nil {
			t.Fatalf("%s generation of the landed manifest was deleted: %v", network, err)
		}
	}
	st.staleManifest = nil
	if err := p.Publish(ctx); err != nil {
		t.Fatalf("publish after the stale read cleared: %v", err)
	}
	if !p.prev.GeneratedAt.After(landed.GeneratedAt) {
		t.Fatal("next publish did not advance past the landed manifest")
	}
}

func TestForcedPublishConflictKeepsForcePending(t *testing.T) {
	p, st := newConflictTestPublisher(t)
	big := *p.prev
	big.Networks = map[string]snapshot.NetworkSnapshot{"mainnet": {NodeCount: 20000, CurrentNodeCount: 18000}}
	p.prev = &big
	p.cfg = publishConfig{forcePublish: true, maxCollapsePct: 50}
	st.putIfVersion = casConflict
	if err := p.Publish(context.Background()); err != nil {
		t.Fatalf("forced publish over a false conflict = %v, want nil", err)
	}
	if !p.forcePending {
		t.Fatal("ambiguous forced publish did not set forcePending")
	}
	if admitted, _ := p.admit(guardManifest(100, 90)); admitted {
		t.Fatal("a second forced shrink was admitted while the first is unsettled")
	}
}

func TestPublishStopsOnSameCrawlerFromAnotherRun(t *testing.T) {
	ctx := context.Background()
	p, st := newConflictTestPublisher(t)
	overlap := *p.prev
	overlap.Run.RunID = "run-2"
	overlap.GeneratedAt = p.prev.GeneratedAt.Add(time.Second)
	ns := p.prev.Networks["mainnet"]
	ns.GenerationKey = p.layout.GenerationKey("mainnet", overlap.GeneratedAt)
	overlap.Networks = map[string]snapshot.NetworkSnapshot{"mainnet": ns}
	if err := snapshot.Write(ctx, st.ConditionalStore, snapshot.Layout{}, &overlap); err != nil {
		t.Fatal(err)
	}
	if err := p.Publish(ctx); !errors.Is(err, snapshot.ErrManifestConflict) {
		t.Fatalf("publish behind another run of this crawler = %v, want ErrManifestConflict", err)
	}
}

func TestPublishAdoptsEarlierCommitHiddenByStaleReads(t *testing.T) {
	ctx := context.Background()
	p, st := newConflictTestPublisher(t)
	stale, err := st.ConditionalStore.Get(ctx, snapshot.Layout{}.ManifestKey())
	if err != nil {
		t.Fatal(err)
	}
	st.putIfVersion = func(ctx context.Context, key, version string, data []byte, contentType string) (string, error) {
		if _, err := st.ConditionalStore.PutIfVersion(ctx, key, version, data, contentType); err != nil {
			return "", err
		}
		st.staleManifest = stale
		return casConflict(ctx, key, version, data, contentType)
	}
	if err := p.Publish(ctx); err != nil {
		t.Fatalf("first publish = %v, want nil", err)
	}
	landed := storedManifest(t, st)
	st.putIfVersion = func(ctx context.Context, key, version string, data []byte, contentType string) (string, error) {
		st.staleManifest = nil
		return casConflict(ctx, key, version, data, contentType)
	}
	if err := p.Publish(ctx); err != nil {
		t.Fatalf("second publish = %v, want nil", err)
	}
	if !p.prev.GeneratedAt.Equal(landed.GeneratedAt) {
		t.Fatalf("prev = %s, want the hidden commit %s", p.prev.GeneratedAt, landed.GeneratedAt)
	}
	if err := p.Publish(ctx); err != nil || !storedManifest(t, st).GeneratedAt.Equal(p.prev.GeneratedAt) {
		t.Fatalf("third publish = %v, want a commit", err)
	}
}

func TestPublishStopsWhenStaleReadHidesCompetitor(t *testing.T) {
	ctx := context.Background()
	p, st := newConflictTestPublisher(t)
	stale, err := st.ConditionalStore.Get(ctx, snapshot.Layout{}.ManifestKey())
	if err != nil {
		t.Fatal(err)
	}
	competitor := *p.prev
	competitor.CrawlerID = "crawler-2"
	competitor.Run.RunID = "run-2"
	competitor.GeneratedAt = p.prev.GeneratedAt.Add(time.Second)
	ns := p.prev.Networks["mainnet"]
	ns.GenerationKey = p.layout.GenerationKey("mainnet", competitor.GeneratedAt)
	competitor.Networks = map[string]snapshot.NetworkSnapshot{"mainnet": ns}
	if err := snapshot.Write(ctx, st.ConditionalStore, snapshot.Layout{}, &competitor); err != nil {
		t.Fatal(err)
	}
	st.staleManifest = stale
	if err := p.Publish(ctx); !errors.Is(err, snapshot.ErrManifestConflict) {
		t.Fatalf("publish after a seen competitor = %v, want ErrManifestConflict", err)
	}
}

func TestAdoptedCommitConsumesForceOverride(t *testing.T) {
	ctx := context.Background()
	p, st := newConflictTestPublisher(t)
	hidden := *p.prev
	hidden.GeneratedAt = p.prev.GeneratedAt.Add(time.Microsecond)
	ns := p.prev.Networks["mainnet"]
	ns.GenerationKey = p.layout.GenerationKey("mainnet", hidden.GeneratedAt)
	ns.NodeCount, ns.CurrentNodeCount = 20000, 18000
	hidden.Networks = map[string]snapshot.NetworkSnapshot{"mainnet": ns}
	if err := snapshot.Write(ctx, st.ConditionalStore, snapshot.Layout{}, &hidden); err != nil {
		t.Fatal(err)
	}
	big := *p.prev
	big.Networks = map[string]snapshot.NetworkSnapshot{"mainnet": {NodeCount: 20000, CurrentNodeCount: 18000}}
	p.prev = &big
	p.cfg = publishConfig{forcePublish: true, maxCollapsePct: 50}
	st.putIfVersion = casConflict
	if err := p.Publish(ctx); err != nil {
		t.Fatalf("forced publish over an earlier own commit = %v, want nil", err)
	}
	if !p.prev.GeneratedAt.Equal(hidden.GeneratedAt) || !p.forceUsed || p.forcePending {
		t.Fatalf("prev=%s forceUsed=%v forcePending=%v, want the adopted commit to settle the override",
			p.prev.GeneratedAt, p.forceUsed, p.forcePending)
	}
	if admitted, _ := p.admit(guardManifest(100, 90)); admitted {
		t.Fatal("force override was reusable after an adopted commit")
	}
}

func TestCancelledForkTimeExemptsCollapseAndSpeedsPublishing(t *testing.T) {
	netconftest.Cancel(t)
	activation := netconftest.Activation
	manifestAt := func(at time.Time, total, current int) *snapshot.Manifest {
		return &snapshot.Manifest{GeneratedAt: at, Networks: map[string]snapshot.NetworkSnapshot{
			netconftest.Network: {NodeCount: total, CurrentNodeCount: current},
		}}
	}
	prev := manifestAt(activation.Add(-2*time.Minute), 3000, 2700)
	if got := shrankTooMuch(prev, manifestAt(activation.Add(3*time.Minute), 3000, 40), 50); got != "" {
		t.Fatalf("collapse across the cancelled time = %q, want no reason", got)
	}
	if got := nextPublishDelay(activation.Add(-time.Minute), 5*time.Minute, []string{netconftest.Network}); got != forkPublishInterval {
		t.Fatalf("publish delay near the cancelled time = %s, want %s", got, forkPublishInterval)
	}
}
