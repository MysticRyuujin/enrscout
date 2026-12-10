package enrich

import (
	"context"
	"crypto/tls"
	"fmt"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
)

func TestWatchConnectionsReportsKeyExchange(t *testing.T) {
	testIP := privateTestIPv4(t)
	for _, tc := range []struct {
		listen, transport, kex string
	}{
		{"/ip4/" + testIP.String() + "/udp/0/quic-v1", "quic-v1", tls.X25519MLKEM768.String()},
		{"/ip4/" + testIP.String() + "/tcp/0", "tcp", "noise"},
	} {
		t.Run(tc.transport, func(t *testing.T) {
			local, err := NewCLFingerprinterWithLimits(2*time.Second, nil, true, 32, tc.listen)
			if err != nil {
				t.Fatal(err)
			}
			defer local.Close()
			remote, err := NewCLFingerprinterWithLimits(2*time.Second, nil, true, 32)
			if err != nil {
				t.Fatal(err)
			}
			defer remote.Close()
			reports := make(chan ConnKeyExchange, 8)
			if err := local.WatchConnections(func(kx ConnKeyExchange) { reports <- kx }); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := remote.host.Connect(ctx, peer.AddrInfo{ID: local.host.ID(), Addrs: local.host.Addrs()}); err != nil {
				t.Fatal(err)
			}

			// The two reports come from different goroutines, so their order is not fixed.
			want := ConnKeyExchange{Direction: "inbound", Transport: tc.transport, KEX: tc.kex}
			var sawConnected, sawIdentified bool
			for range 2 {
				select {
				case got := <-reports:
					if got.Identified {
						if sawIdentified || got.Client == "" {
							t.Fatalf("unexpected identified report: %+v", got)
						}
						sawIdentified = true
						got.Identified, got.Client = false, ""
					} else {
						if sawConnected {
							t.Fatalf("connection reported twice: %+v", got)
						}
						sawConnected = true
					}
					if got != want {
						t.Fatalf("report = %+v, want %+v", got, want)
					}
				case <-ctx.Done():
					t.Fatalf("missing report (connected=%v, identified=%v)", sawConnected, sawIdentified)
				}
			}
			select {
			case extra := <-reports:
				t.Fatalf("connection reported a third time: %+v", extra)
			case <-time.After(300 * time.Millisecond):
			}
		})
	}
}

func TestTLSGroupNameBoundsUnknownIDs(t *testing.T) {
	if got := tlsGroupName(0); got != "other" {
		t.Fatalf("zero group = %q, want other", got)
	}
	if got := tlsGroupName(tls.CurveID(0xfe00)); got != "other" {
		t.Fatalf("unknown group = %q, want other", got)
	}
	if got := tlsGroupName(tls.X25519); got != "X25519" {
		t.Fatalf("X25519 = %q", got)
	}
}

func TestIdentifiedConnsCountsOncePerConnection(t *testing.T) {
	c := identifiedConns{counted: make(map[string]bool)}
	if !c.first("a", false) || c.first("a", false) {
		t.Fatal("open connection not counted exactly once")
	}
	c.close("a")
	if c.first("a", true) {
		t.Fatal("push queued before close counted again")
	}
	if !c.first("b", true) || c.first("b", true) {
		t.Fatal("connection closed before its event not counted exactly once")
	}
	for i := range 3 * retiredConnLimit {
		id := fmt.Sprint("closed-", i)
		c.first(id, true)
		c.close(id)
	}
	if len(c.counted) > retiredConnLimit {
		t.Fatalf("remembered %d connections, want at most %d", len(c.counted), retiredConnLimit)
	}
}
