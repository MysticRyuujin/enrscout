import { useEffect, useState } from "react";
import { useLocation } from "react-router";
import { fetchMeta } from "../api";
import { useNetwork } from "../network";

const DEFAULT_SOURCE_URL = "https://github.com/MysticRyuujin/enrscout";

export default function About() {
  const shared = useNetwork().meta;
  const [fetched, setFetched] = useState<string | undefined>();
  const sourceURL = shared?.source_url || fetched || DEFAULT_SOURCE_URL;
  const { hash } = useLocation();

  // App's single /meta fetch may have failed; retry here rather than show the default for the session.
  useEffect(() => {
    if (shared) return;
    let live = true;
    fetchMeta()
      .then((meta) => live && setFetched(meta.source_url))
      .catch(() => {});
    return () => {
      live = false;
    };
  }, [shared]);

  useEffect(() => {
    if (hash) document.getElementById(hash.slice(1))?.scrollIntoView();
  }, [hash]);

  return (
    <div className="page about">
      <div className="page-head">
        <h1>About ENRScout</h1>
      </div>
      <div className="card prose">
        <p>
          ENRScout continuously crawls the Ethereum peer-to-peer discovery
          network over both <b>discv5</b> and <b>discv4</b>, across IPv4 and
          IPv6, and builds a live picture of nodes on <b>Mainnet</b>,{" "}
          <b>Hoodi</b>, and <b>Sepolia</b>.
        </p>

        <div className="note">
          <b>This is not a full census of the network.</b> ENRScout only shows
          nodes our crawler has discovered, resolved, and classified. Nodes
          behind restrictive NATs or firewalls, nodes that never advertise
          themselves over discovery, and nodes we simply haven't encountered yet
          are missing. Treat the counts and breakdowns as an observed,
          non-random identity sample, not the complete set of participants on
          each network. Coverage gaps can reduce the sample, while Sybil ENRs,
          key rotation, and the lack of per-IP or per-ASN caps can increase
          identity counts relative to machines or operators. A typical Ethereum
          full node runs one execution identity and one consensus identity, so
          adding both layers can already produce roughly twice as many
          identities as machines. ENRScout observes from a single crawler
          vantage point, and none of its figures are a census, machine or
          operator count, validator count, or stake-weighted client-diversity
          estimate. The filter works in the other direction too: an identity is
          published only after the crawler directly resolves its record or
          authenticates it over a real connection, so DHT-served leads that
          never respond are held back rather than counted.
        </div>

        <h3>How classification works</h3>
        <p>
          The discv5 and discv4 DHTs are a single shared keyspace, so a node
          from any chain can turn up in the crawl. We assign each node to a
          network rather than filtering the crawl: <b>execution</b> nodes are
          bucketed by their EIP-2124 fork id, and <b>consensus</b> nodes by
          their fork digest. When an execution node is fingerprinted, the
          crawler also completes the authenticated <code>eth</code>{" "}
          <b>Status</b> exchange: the peer makes a live membership claim
          containing its genesis and network ID, and its live fork id replaces
          whatever the discovery record claimed. Execution peers on an old fork
          remain available through the API for audits, but are excluded from the
          website's totals, lists, maps, and DNS trees. Nodes that don't match
          one of the three tracked networks are excluded.
        </p>

        <h3 id="membership">
          Membership evidence: Status-verified vs ENR-claimed
        </h3>
        <p>
          Every identity records <i>how</i> its network membership was
          established. <b>Status-verified</b> means the peer made a live
          membership claim over an authenticated handshake - the RLPx{" "}
          <code>eth</code> Status exchange for execution nodes, or the consensus
          Status exchange for beacon nodes - so its network ID, genesis, or fork
          digest came from the holder of that node key during a real connection.{" "}
          <b>ENR-claimed</b> means the network is asserted only by the node's
          self-signed discovery record and has not yet been confirmed over a
          connection. Authentication binds the claim to the node key, but cannot
          prove a malicious or experimental peer honestly follows the claimed
          chain. The overview's membership toggle filters map points only;
          counts and charts continue to describe the full selected-network
          snapshot.
        </p>

        <h3 id="fork-readiness">Fork readiness and sync</h3>
        <p>
          The Forks page reads each node's <i>own</i> schedule for the next
          fork, not its version string. An execution node is ready when its
          EIP-2124 fork ID names the fork time as <code>Next</code>; a consensus
          node is ready when the <code>eth2</code> entry of its signed record
          names the fork version and epoch. Consensus nodes seen only over
          libp2p have no record and read as unknown. After activation, ready
          means upgraded, and a node still on the fork before it is pending when
          it had scheduled the fork and left behind when it had not.
        </p>
        <p>
          The bars on the Forks page split each client into these states. Before
          activation, <b>fork scheduled</b> means the node names this fork in
          its own schedule and <b>not scheduled</b> means it names none: the
          fork ID
          <code>Next</code> is 0, or the next fork epoch is far-future.{" "}
          <b>Other schedule</b> means the node names a next fork that is not
          this one. It is kept apart from "not scheduled" on purpose: a cluster
          under one client points at a bug in how that client encodes its
          schedule, and a lone node points at a custom or overridden fork time.{" "}
          <b>No schedule advertised</b> is consensus-only: the record carries no{" "}
          <code>eth2</code> entry, or its digest does not match the fork
          observed over Status, so its claim cannot be read. After activation
          the bars read <b>upgraded</b>, <b>pending</b> and <b>left behind</b>.
          Pending means the node scheduled the fork, but the crawler has not
          seen it on the fork yet: it was last seen before activation, or it has
          not synced to the fork. Nodes on an older fork are counted per layer
          but never appear in a client bar, and the Nodes page filter{" "}
          <i>older fork</i> lists them.
        </p>
        <p>
          The adoption chart plots the share of identities that have the fork in
          their schedule, from a point every 15 minutes, and every minute within
          3 hours of activation. After activation the solid line also counts
          pending nodes, and the dashed line counts only nodes seen on the new
          fork.
        </p>
        <p>
          Release labels come from a release file that the operator maintains,
          and never change the counts. Without that file, no release labels
          show. Each client entry lists the first release of each release line
          that ships the fork, so later releases on that line count without a
          table change, and a backport to an older line gets its own entry.
          Release candidates, unstable and development builds never earn the
          label; they count only by the schedule they advertise. Each entry also
          records the fork date it was checked against: if a fork is
          rescheduled, its labels are hidden as outdated until the entry is
          checked again. A node can advertise the fork while its fingerprint
          still shows an older version, because a fingerprint can be up to seven
          days old.
        </p>
        <p>
          Sync state compares the head a node reported in its last Status with
          the median head that other peers of the same network reported in the
          same ten minutes. It is an observed consensus of peer reports, not a
          trusted chain head, and it is shown for information only. Older{" "}
          <code>eth</code> protocol versions report no block number, so those
          nodes read as unknown.
        </p>

        <h3>Enrichment</h3>
        <p>
          Client, version and OS are gathered by connecting to each node
          directly: an RLPx Hello plus the authenticated <code>eth</code> Status
          exchange for execution identities, and a libp2p identify probe for
          consensus nodes. Fingerprints arrive over two paths - outbound probes
          to discovered nodes, and inbound connections from peers that dial the
          crawler's own advertised per-network identities. The inbound path
          matters: many nodes are at their peer limit or rate-limit unknown
          dialers, so the connection they initiate is often the only way to
          identify them. Client-distribution charts use identified identities as
          their denominator; an identity whose client is still unknown counts
          toward network totals but not toward client percentages. A node's{" "}
          <b>discovery history</b> is separate from its fingerprint: it
          summarizes repeated successful direct resolutions, while failed
          resolutions reduce the score. It describes how consistently the
          crawler can resolve the node, not the accuracy of its identified
          client. Geolocation (country, subdivision, city, coordinates) and
          network operator (ASN and organization) come from MaxMind GeoLite2.
          Geolocation is approximate: coordinates are database locations or city
          centroids, and VPNs, hosting networks, or stale registrations can
          attribute an identity to the wrong place. Data is a rolling snapshot.
          The explorer exposes only the latest committed generation, and every
          figure reflects only the most recent crawl; operators may retain
          bounded older generations for rollback.
        </p>
        <p>
          Client names and versions remain self-reported: the successful
          handshake ties a claim to the peer's cryptographic identity, but does
          not independently prove which software produced it. The crawler's RLPx
          Hello deliberately advertises <code>eth/66..72 + snap</code> for
          interoperability. With the default three networks and one EL identity
          per network, its DHT footprint is six persistent advertiser identities
          (one EL and one CL per network).
        </p>

        <h3>Cloud hosting</h3>
        <p>
          Each node's IP is mapped to its autonomous system (ASN) and operator
          name via GeoLite2. We label a node as <b>cloud / datacenter</b> when
          the ASN or operator name matches a known hosting or cloud provider
          (for example AWS, Google, Azure, Hetzner, OVH, DigitalOcean, Contabo,
          and similar). Every other network is <b>unknown</b>, except a few
          known access networks: unknown includes residential ISPs, business
          networks, and providers we don't yet recognize. Networks that mainly
          carry VPN exits also stay unknown, because the exit hides where the
          node runs. This is a heuristic, not a guarantee: an ISP that also
          sells hosting can be mislabeled. Reachability (<b>dialable</b> vs.{" "}
          <b>discovery-only</b>) is tracked separately and reflects whether the node advertises a
          usable TCP or QUIC port.
        </p>

        <h3 id="privacy">Data & privacy</h3>
        <p>
          ENRScout publishes information that Ethereum nodes broadcast on the
          public discovery network: node ID, IP address and ports, the signed
          ENR, observation timestamps, self-reported client/version/OS,
          membership evidence, and MaxMind GeoLite2 geolocation and ASN/operator
          for the node's IP. This is observed public network data — ENRScout has
          no accounts or login and collects no first-party analytics on
          visitors.
        </p>
        <p>
          When you view the map, your browser requests basemap tiles directly
          from CARTO, which necessarily exposes ordinary request metadata (such
          as your IP address and user agent) to CARTO under their terms.
          Questions or corrections about published node data can be sent to{" "}
          <a href="mailto:mysticryuujin@protonmail.com">
            mysticryuujin@protonmail.com
          </a>
          .
        </p>

        <h3>Data sources & credits</h3>
        <ul>
          <li>Discovery built on go-ethereum p2p libraries.</li>
          <li>
            GeoLite2 data © MaxMind -{" "}
            <a href="https://www.maxmind.com">https://www.maxmind.com</a>
          </li>
          <li>Basemap tiles © CARTO, map data © OpenStreetMap contributors.</li>
        </ul>

        <h3>Source and license</h3>
        <p>
          Copyright © 2026 the ENRScout authors. ENRScout is free software
          licensed under the GNU Affero General Public License, version 3 or
          later, and comes with no warranty. You may view, run, modify, and
          redistribute its source under that license. The corresponding source
          and license text are available in the{" "}
          <a href={sourceURL}>source corresponding to this deployment</a>.
        </p>
      </div>
    </div>
  );
}
