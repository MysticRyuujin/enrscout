package main

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/p2p/enr"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/MysticRyuujin/enrscout/internal/distinct"
	"github.com/MysticRyuujin/enrscout/internal/netconf"
	"github.com/MysticRyuujin/enrscout/internal/nodeset"
	"github.com/MysticRyuujin/enrscout/internal/snapshot"
	"github.com/MysticRyuujin/enrscout/internal/store"
)

func signedENRText(t *testing.T, entries ...enr.Entry) string {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	var r enr.Record
	r.Set(enr.IPv4(net.IPv4(1, 2, 3, 4)))
	r.Set(enr.UDP(30303))
	for _, e := range entries {
		r.Set(e)
	}
	if err := enode.SignV4(&r, key); err != nil {
		t.Fatal(err)
	}
	n, err := enode.New(enode.ValidSchemes, &r)
	if err != nil {
		t.Fatal(err)
	}
	return n.String()
}

func TestParseENRShape(t *testing.T) {
	text := signedENRText(t, enr.WithEntry("zz-unlisted", uint8(1)))
	shape, err := parseENRShape(text)
	if err != nil {
		t.Fatal(err)
	}
	n := enode.MustParse(text)
	raw, err := rlp.EncodeToBytes(n.Record())
	if err != nil {
		t.Fatal(err)
	}
	if shape.size != len(raw) {
		t.Fatalf("size = %d, want %d", shape.size, len(raw))
	}
	want := []string{"id", "ip", "secp256k1", "udp", "zz-unlisted"}
	if len(shape.keys) != len(want) {
		t.Fatalf("keys = %v, want %v", shape.keys, want)
	}
	for i := range want {
		if shape.keys[i] != want[i] {
			t.Fatalf("keys = %v, want %v", shape.keys, want)
		}
	}
	if _, err := parseENRShape("enr:not-base64!"); err == nil {
		t.Fatal("invalid text parsed")
	}
}

func TestENRShapeOverflowCountsListHeaderGrowth(t *testing.T) {
	// Content over 255 bytes needs a third list-header byte, so the limit falls at 261 + 36.
	for _, tc := range []struct {
		content int
		want    bool
	}{
		{content: 219, want: false},
		{content: 220, want: false},
		{content: 261, want: false},
		{content: 262, want: true},
	} {
		if got := (enrShape{content: tc.content}).overflowsWith(pqHashEntrySize); got != tc.want {
			t.Fatalf("content %d: overflow = %v, want %v", tc.content, got, tc.want)
		}
	}
}

func TestUpdateENRCensusMetrics(t *testing.T) {
	small := signedENRText(t)
	big := signedENRText(t, enr.WithEntry("client", bytes.Repeat([]byte{'x'}, 140)), enr.WithEntry("zz-a", uint8(1)), enr.WithEntry("zz-b", uint8(2)))
	updateENRCensusMetrics(map[string][]nodeset.Row{
		"mainnet": {
			{Layer: "cl", ENR: small},
			{Layer: "cl", ENR: big},
			{Layer: "el", ENR: small},
			{Layer: "cl", ENR: "enr:broken"},
		},
	})
	if got := testutil.ToFloat64(mENRPQHashOverflow.WithLabelValues("mainnet", "cl")); got != 1 {
		t.Fatalf("cl overflow = %v, want 1", got)
	}
	if got := testutil.ToFloat64(mENRPQHashOverflow.WithLabelValues("mainnet", "el")); got != 0 {
		t.Fatalf("el overflow = %v, want 0", got)
	}
	if got := testutil.ToFloat64(mENRKeyNodes.WithLabelValues("mainnet", "cl", "other")); got != 1 {
		t.Fatalf("cl other = %v, want 1: a record with two unlisted keys counts once", got)
	}
	if got := testutil.ToFloat64(mENRKeyNodes.WithLabelValues("mainnet", "cl", "secp256k1")); got != 2 {
		t.Fatalf("cl secp256k1 = %v, want 2", got)
	}
	shape, err := parseENRShape(big)
	if err != nil {
		t.Fatal(err)
	}
	if got := testutil.ToFloat64(mENRSize.WithLabelValues("mainnet", "cl", "1")); got != float64(shape.size) {
		t.Fatalf("cl max = %v, want %d", got, shape.size)
	}
}

func TestENRCensusSkipsRejectedPublish(t *testing.T) {
	st, err := store.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	state, err := netconf.CLForkStateAt("mainnet", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	set := nodeset.NewWithLimit(0)
	if !set.Observe(enode.MustParse(signedENRText(t, enr.WithEntry("eth2", state.ENRForkID()))), "v5", time.Now()) {
		t.Fatal("consensus record was not observed")
	}
	updateENRCensusMetrics(nil)
	p := &publisher{
		cfg: publishConfig{minCurrentNodes: 1000}, store: st, layout: snapshot.Layout{}, set: set,
		distinct: distinct.New("test", distinct.DefaultPrecision), run: &snapshot.RunMetadata{}, crawlerID: "test",
		networks: []string{"mainnet"}, distinctKey: "state/distinct.json.gz",
	}
	if err := p.Publish(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := testutil.CollectAndCount(mENRSize); n != 0 {
		t.Fatalf("census has %d size series after a rejected publish, want 0", n)
	}
}
