package enrich

import (
	"crypto/tls"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/libp2p/go-libp2p/core/event"
	libp2pnetwork "github.com/libp2p/go-libp2p/core/network"
	"github.com/quic-go/quic-go"
)

// ConnKeyExchange describes the secure channel of one libp2p connection. Every label is from a
// fixed set, so a peer cannot grow metric cardinality.
type ConnKeyExchange struct {
	Direction string
	Transport string
	KEX       string
	// Identified marks the one report made when identify first completes; only it carries Client.
	Identified bool
	Client     string
}

// WatchConnections reports each connection once when it is established, and once more when
// identify first completes on it. Counting per connection, not per probe, matters: an outbound
// probe can reuse an inbound connection, and identify push repeats the completion event.
func (f *CLFingerprinter) WatchConnections(onConn func(ConnKeyExchange)) error {
	if f.connSub != nil {
		return errors.New("connection watcher already running")
	}
	sub, err := f.host.EventBus().Subscribe(new(event.EvtPeerIdentificationCompleted))
	if err != nil {
		return err
	}
	counted := identifiedConns{counted: make(map[string]bool)}
	f.connNotifiee = &libp2pnetwork.NotifyBundle{
		ConnectedF: func(_ libp2pnetwork.Network, c libp2pnetwork.Conn) {
			safeConnCallback(onConn, connKeyExchange(c))
		},
		DisconnectedF: func(_ libp2pnetwork.Network, c libp2pnetwork.Conn) {
			counted.close(c.ID())
		},
	}
	f.host.Network().Notify(f.connNotifiee)
	f.connSub = sub
	f.connLoop.Add(1)
	go func() {
		defer f.connLoop.Done()
		for e := range sub.Out() {
			evt := e.(event.EvtPeerIdentificationCompleted)
			if evt.Conn == nil {
				continue
			}
			if !counted.first(evt.Conn.ID(), evt.Conn.IsClosed()) {
				continue
			}
			kx := connKeyExchange(evt.Conn)
			kx.Identified = true
			kx.Client, _, _, _ = parseCLAgent(evt.AgentVersion)
			safeConnCallback(onConn, kx)
		}
	}()
	return nil
}

// retiredConnLimit bounds how many closed connections stay remembered. It is far above the event
// bus buffer, so a push event still queued at close cannot outlive its connection's entry.
const retiredConnLimit = 1024

// identifiedConns remembers the connections whose identification was reported, so that identify
// push does not count again. A closed connection is forgotten only after retiredConnLimit later
// closures, because its events can still be queued when it closes, and because identify can
// complete before ConnectedF runs or after DisconnectedF has run.
type identifiedConns struct {
	mu      sync.Mutex
	counted map[string]bool
	retired []string
}

func (c *identifiedConns) first(id string, closed bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.counted[id] {
		return false
	}
	c.counted[id] = true
	if closed {
		c.retireLocked(id)
	}
	return true
}

func (c *identifiedConns) close(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.retireLocked(id)
}

func (c *identifiedConns) retireLocked(id string) {
	c.retired = append(c.retired, id)
	if len(c.retired) > retiredConnLimit {
		delete(c.counted, c.retired[0])
		c.retired = c.retired[1:]
	}
}

func safeConnCallback(callback func(ConnKeyExchange), kx ConnKeyExchange) {
	defer func() {
		if recovered := recover(); recovered != nil {
			slog.Error("panic in libp2p connection callback", "panic", recovered)
		}
	}()
	callback(kx)
}

func connKeyExchange(c libp2pnetwork.Conn) ConnKeyExchange {
	kx := ConnKeyExchange{Direction: "other", Transport: "other", KEX: "other"}
	switch c.Stat().Direction {
	case libp2pnetwork.DirInbound:
		kx.Direction = "inbound"
	case libp2pnetwork.DirOutbound:
		kx.Direction = "outbound"
	}
	// WebTransport also exposes a *quic.Conn through As, so the transport decides first.
	state := c.ConnState()
	switch state.Transport {
	case "quic-v1":
		kx.Transport = "quic-v1"
		var qc *quic.Conn
		if c.As(&qc) && qc != nil {
			kx.KEX = tlsGroupName(qc.ConnectionState().TLS.CurveID)
		}
	case "tcp":
		kx.Transport = "tcp"
		if strings.HasPrefix(string(state.Security), "/noise") {
			kx.KEX = "noise"
		}
	case "webtransport":
		kx.Transport = "webtransport"
	}
	return kx
}

// tlsGroupName keeps the label to the groups crypto/tls knows; String formats any other ID,
// including the zero value of an unfinished handshake, as "CurveID(n)".
func tlsGroupName(id tls.CurveID) string {
	name := id.String()
	if strings.HasPrefix(name, "CurveID(") {
		return "other"
	}
	return name
}
