package netconf

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/forkid"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
)

const (
	forkHeadBlock      = uint64(30_000_000)
	timestampThreshold = uint64(1_438_269_973)
)

type EthEntry struct {
	ForkID forkid.ID
	Rest   []rlp.RawValue `rlp:"tail"`
}

func (EthEntry) ENRKey() string { return "eth" }

type Eth2Entry []byte

func (Eth2Entry) ENRKey() string { return "eth2" }

type AttnetsEntry []byte

func (AttnetsEntry) ENRKey() string { return "attnets" }

type SyncnetsEntry []byte

func (SyncnetsEntry) ENRKey() string { return "syncnets" }

type CGCEntry []byte

func (CGCEntry) ENRKey() string { return "cgc" }

// Uint32 decodes the Fulu custody group count: big-endian, zero as an empty
// byte string. Leading zeros are tolerated (some clients write fixed-width);
// a value wider than 32 bits is undecodable, never truncated.
func (e CGCEntry) Uint32() (uint32, bool) {
	b := bytes.TrimLeft(e, "\x00")
	if len(b) > 4 {
		return 0, false
	}
	var v uint32
	for _, c := range b {
		v = v<<8 | uint32(c)
	}
	return v, true
}

type NFDEntry []byte

func (NFDEntry) ENRKey() string { return "nfd" }

type Network struct {
	Name        string
	NetworkID   uint64
	ChainConfig *params.ChainConfig
	genesisFn   func() *core.Genesis
	cl          *clNetwork
	bootnodes   []string
	clBootnodes []string

	// extraELForks are devnet genesis forks that the pinned go-ethereum has no field for.
	extraELForks []elForkTime
	// Set only by ApplyCancellations at startup.
	cancellations []cancellation
	originalCL    *clNetwork
	// Derived from cancellations: EL ones in load, CL ones once every cancellation is applied.
	cancelledHashes []timedHash
	cancelledELHex  []string
	cancelledCLHex  []string

	once     sync.Once
	genesis  *types.Block
	elForks  []elForkTime
	idBlocks []uint64
	idTimes  []uint64
	hashMu   sync.RWMutex
	hashes   map[[4]byte]struct{}
	hashAt   time.Time
	fork     atomic.Pointer[forkMemo]
}

// Racing writers compute the same id for the same era, so the store is benign.
type forkMemo struct {
	era int64
	id  forkid.ID
}

func (n *Network) load() {
	n.once.Do(func() {
		n.genesis = n.genesisFn().ToBlock()
		n.elForks = slices.DeleteFunc(n.compiledELForks(), func(f elForkTime) bool {
			return slices.ContainsFunc(n.cancellations, func(c cancellation) bool { return c.elName == f.name && c.elTime == f.time })
		})
		n.idBlocks = forkBlocks(n.ChainConfig)
		n.idTimes = idForkTimes(n.elForks, n.genesis.Time())
		n.indexCancellations()
	})
}

// Sound cache key: the fork evaluators vary with at only across scheduled fork
// times, and constant forkHeadBlock keeps block-activated forks out of it.
func (n *Network) forkEraAt(at time.Time) int64 {
	unix := clampUnix(at)
	var era int64
	for _, f := range n.elForks {
		if t := int64(f.time); t <= unix && t > era {
			era = t
		}
	}
	return era
}

// Recent-window fork ids only (not back to genesis) so genesis-sharing forks like PulseChain, which reuse mainnet's ancient Frontier hash, don't misclassify.
func (n *Network) gatherHashes(at time.Time) map[[4]byte]struct{} {
	const (
		lookback = int64(730 * 24 * 3600)
		ahead    = int64(365 * 24 * 3600)
	)
	now := at.Unix()
	start := int64(n.genesis.Time())
	if lb := now - lookback; lb > start {
		start = lb
	}
	set := make(map[[4]byte]struct{})
	if start > now+ahead {
		return set
	}
	// With the head block fixed, the id changes only at scheduled fork times (the same invariant
	// forkEraAt relies on), so the window is the id at its start plus each boundary inside it.
	set[n.forkIDAt(uint64(start)).Hash] = struct{}{}
	for _, f := range n.elForks {
		if t := int64(f.time); t >= start && t <= now+ahead {
			set[n.forkIDAt(f.time).Hash] = struct{}{}
		}
	}
	for _, h := range n.cancelledELHashes(start, now+ahead) {
		set[h] = struct{}{}
	}
	return set
}

// RefreshClassifyWindowAt updates the recent membership hash window. It is safe
// to call from the hourly advertiser refresh and from concurrent classifiers.
func (n *Network) RefreshClassifyWindowAt(at time.Time) {
	n.load()
	hashes := n.gatherHashes(at)
	n.hashMu.Lock()
	n.hashes, n.hashAt = hashes, at
	n.hashMu.Unlock()
}

type elForkTime struct {
	name string
	time uint64
}

// Reflection over *Time fields, not a hand-kept list, so geth upgrades add forks for free. Fields are
// in activation order, and the name is the field name without "Time", such as "Amsterdam".
func forkTimes(cfg *params.ChainConfig) []elForkTime {
	v := reflect.ValueOf(cfg).Elem()
	t := v.Type()
	var out []elForkTime
	for i := 0; i < t.NumField(); i++ {
		name, ok := strings.CutSuffix(t.Field(i).Name, "Time")
		if !ok {
			continue
		}
		if p, ok := v.Field(i).Interface().(*uint64); ok && p != nil {
			out = append(out, elForkTime{name: name, time: *p})
		}
	}
	return out
}

func (n *Network) CurrentForkID() forkid.ID {
	return n.CurrentForkIDAt(time.Now())
}

func (n *Network) CurrentForkIDAt(at time.Time) forkid.ID {
	n.load()
	era := n.forkEraAt(at)
	if memo := n.fork.Load(); memo != nil && memo.era == era {
		return memo.id
	}
	id := n.currentForkIDAt(at)
	n.fork.Store(&forkMemo{era: era, id: id})
	return id
}

func (n *Network) currentForkIDAt(at time.Time) forkid.ID {
	return n.forkIDAt(uint64(clampUnix(at)))
}

// Every fork evaluator clamps: a pre-1970 evaluation time would otherwise wrap into a
// far-future head and read as the latest era rather than genesis.
func clampUnix(at time.Time) int64 {
	if unix := at.Unix(); unix > 0 {
		return unix
	}
	return 0
}

func (n *Network) IsCurrentForkAt(raw string, at time.Time) bool {
	got, ok := parseHash4(raw)
	return ok && got == n.CurrentForkIDAt(at).Hash
}

// parseHash4 accepts a 4-byte fork hash or digest as hex, with optional 0x and surrounding space.
func parseHash4(raw string) ([4]byte, bool) {
	var out [4]byte
	b, err := hex.DecodeString(strings.TrimPrefix(strings.ToLower(strings.TrimSpace(raw)), "0x"))
	if err != nil || len(b) != len(out) {
		return out, false
	}
	copy(out[:], b)
	return out, true
}

func IsCurrentForkAt(network, hash string, at time.Time) bool {
	n, err := Get(network)
	return err == nil && n.IsCurrentForkAt(hash, at)
}

// ForkEraTokenAt identifies every EL and CL fork state used by a request and
// returns the earliest scheduled wall-clock transition among those networks.
func ForkEraTokenAt(at time.Time, requested ...string) (string, time.Time, error) {
	if len(requested) == 0 {
		requested = append([]string(nil), Names()...)
	} else {
		requested = append([]string(nil), requested...)
	}
	sort.Strings(requested)
	parts := make([]string, 0, len(requested))
	var next time.Time
	for _, name := range requested {
		n, err := Get(name)
		if err != nil {
			return "", time.Time{}, err
		}
		el := n.CurrentForkIDAt(at).Hash
		state, err := CLForkStateAt(name, at)
		if err != nil {
			return "", time.Time{}, err
		}
		passed, cancelledNext := n.cancelledEraAt(at)
		parts = append(parts, name+":"+hex.EncodeToString(el[:])+":"+hex.EncodeToString(state.Digest[:])+passed)
		for _, t := range []time.Time{state.NextTransition, cancelledNext} {
			if !t.IsZero() && (next.IsZero() || t.Before(next)) {
				next = t
			}
		}
		for _, f := range n.elForks {
			transition := time.Unix(int64(f.time), 0).UTC()
			if transition.After(at) && (next.IsZero() || transition.Before(next)) {
				next = transition
			}
		}
	}
	return strings.Join(parts, ","), next, nil
}

func (n *Network) GenesisHash() common.Hash {
	n.load()
	return n.genesis.Hash()
}

// GenesisDifficulty is the total difficulty at genesis — the correct eth/68 Status TD for a not-yet-synced node.
func (n *Network) GenesisDifficulty() *big.Int {
	n.load()
	return n.genesis.Difficulty()
}

func (n *Network) Matches(id forkid.ID) bool {
	n.load()
	n.hashMu.RLock()
	refresh := n.hashes == nil || time.Since(n.hashAt) >= time.Hour
	n.hashMu.RUnlock()
	if refresh {
		n.RefreshClassifyWindowAt(time.Now())
	}
	n.hashMu.RLock()
	_, ok := n.hashes[id.Hash]
	n.hashMu.RUnlock()
	return ok
}

// CanonicalCurrentNextRanges is the Next values a row already on the current fork hash
// may carry, as inclusive ranges: absent, a block-numbered hint above our head, or a
// timestamp still in the future. Both the Go matcher and the query engine's SQL predicate
// must derive from this one place or they can disagree with no compile error.
func CanonicalCurrentNextRanges(at time.Time) [3][2]uint64 {
	unix := clampUnix(at)
	future := timestampThreshold
	if uint64(unix) > future {
		future = uint64(unix)
	}
	return [3][2]uint64{
		{0, 0},
		{forkHeadBlock + 1, timestampThreshold},
		{future + 1, math.MaxUint64},
	}
}

// IsCanonicalForkCompatibleAt applies the persisted-row policy used by public
// current-fork views: the exact current hash, with a Next that is absent or still
// ahead. EIP-2124's acceptance of an earlier era carrying its own canonical Next is a
// connection-admission rule for peers that may still be syncing, so it is deliberately
// not honoured here - the advertised id tracks a node's synced head, not its
// capability, and an earlier era means the node is behind.
func IsCanonicalForkCompatibleAt(network, raw string, next uint64, at time.Time) bool {
	if !IsCurrentForkAt(network, raw, at) {
		return false
	}
	for _, r := range CanonicalCurrentNextRanges(at) {
		if next >= r[0] && next <= r[1] {
			return true
		}
	}
	return false
}

// RowForkCurrentAt is the single fork-currency rule for a persisted row. Query predicates,
// snapshot counts, measurement aggregates and DNS selection must agree exactly, so none of
// them may repeat this layer switch.
func RowForkCurrentAt(layer, network, forkHash string, forkNext uint64, at time.Time) bool {
	switch layer {
	case "el":
		return IsCanonicalForkCompatibleAt(network, forkHash, forkNext, at)
	case "cl":
		return IsCurrentCLForkAt(network, forkHash, at)
	default:
		return false
	}
}

// registry lists every network in classification priority order.
var registry = []*Network{
	{Name: "mainnet", NetworkID: 1, ChainConfig: params.MainnetChainConfig, genesisFn: core.DefaultGenesisBlock,
		cl: mainnetCL, bootnodes: mainnetELBootnodes, clBootnodes: mainnetCLBootnodes},
	{Name: "hoodi", NetworkID: 560048, ChainConfig: params.HoodiChainConfig, genesisFn: core.DefaultHoodiGenesisBlock,
		cl: hoodiCL, bootnodes: hoodiELBootnodes, clBootnodes: hoodiCLBootnodes},
	{Name: "sepolia", NetworkID: 11155111, ChainConfig: params.SepoliaChainConfig, genesisFn: core.DefaultSepoliaGenesisBlock,
		cl: sepoliaCL, bootnodes: sepoliaELBootnodes, clBootnodes: sepoliaCLBootnodes},
}

// elScheduleOverrides schedules EL forks that the pinned go-ethereum does not carry yet, by network.
// A name is the genesis key without "Time", such as "Amsterdam". Delete an entry once go-ethereum
// ships it: TestELScheduleOverridesAreStillNeeded fails from that upgrade on.
var elScheduleOverrides = map[string][]elForkTime{
	// ethereum/consensus-specs#6010 and eth-clients/mainnet#20; go-ethereum does not schedule it yet.
	"mainnet": {{name: "Amsterdam", time: 1800974423}},
}

// Execution bootnodes are the NodeOps fleet's dual-stack records (discv4 and discv5 on the EL
// port), as go-ethereum PR #35682 ships them. They carry no eth entry, so they never need
// re-signing at a fork.
var mainnetELBootnodes = []string{
	"enr:-KG4QCF1Mj32xpKHjinNb6ocCtMZG6IR_tyF5dkio5Hkek7zVbT6MM5eJwhjJFdiksQl51T33IRgryE0XLXiy1QOqsUBgmlkgnY0gmlwhNRj2kKDaXA2kCoAHKALAA0CAAAAAAAAAF6Jc2VjcDI1NmsxoQLKlnQYuhZRBTA8-7cz37kr_KuA1lAJ1eXxWMjp5fLJB4N1ZHCCTreEdWRwNoJOtw", // nodeops-bootnode-dcl1-01
	"enr:-KG4QMHihBfLI_tpXLWmfTi28HItJa4wDADDAaVjkfSELAb0BajqVWXM2GEMds5J63SCkpDRlqct5E8ftfQi4U93pigBgmlkgnY0gmlwhIHUpj2DaXA2kCYEqIAABAHQAAAAA2GdUACJc2VjcDI1NmsxoQLeQmW8OMuoUIoUImNW-r9IC4jaiAwZ2knfV4BqWyQvKoN1ZHCCdl-EdWRwNoJ2Xw", // nodeops-bootnode-sfo3-01
	"enr:-KG4QKsHcKQvIX8UPbJgw2cIEP_9EislF1srNGdYom4dcSsobt-92iEDNkHTt9dcdKXHaDMVbCM8QQ4V1RP8HcExLDsBgmlkgnY0gmlwhJB-_BiDaXA2kCQAYYABAADQAAAAAYEgYAGJc2VjcDI1NmsxoQILdc6UClD5s_N8-hYhIGQtFqRYR3Qxf9qgLQ7sj4qvEYN1ZHCCdl-EdWRwNoJ2Xw", // nodeops-bootnode-blr1-01
	"enr:-KG4QFplptv1jVEhFeNNxRN7qe5p9rAGGlMeNnmGvUJV23W4Kr8hmiSzdWjZZHFqwi7nOuQrM32VO6uHBORXOdLG98gBgmlkgnY0gmlwhLKc14yDaXA2kCoBBP8A9DxKAAAAAAAAAAGJc2VjcDI1NmsxoQMBRycp4yiHbGzOqZPPMmuKGslp1NpOrFf_predLYM4-oN1ZHCCdl-EdWRwNoJ2Xw", // nodeops-bootnode-ash-01
	"enr:-KG4QGY74qTrst5NbQDAMIF8B7jEC8CMBSo6C5Ljea5I4PxYV1VSYdsGUqqIBlOYRBfwhl6YpEyvvvZOqNCa4dvmSXgBgmlkgnY0gmlwhAXfXlGDaXA2kCoBBP8C8BytAAAAAAAAAAGJc2VjcDI1NmsxoQIMlJp7yNcblauYicEeSBpHQzFAk9Wg3lhx3ie9gpTohIN1ZHCCdl-EdWRwNoJ2Xw", // nodeops-bootnode-sin-01
}

var sepoliaELBootnodes = []string{
	"enr:-KG4QHn1Os72NN5Z44Ehf9CHPmN490GBphTFirfk33pFuWnkY9UNrQMfHkuCw6a-ykeRhGKrPL5ppMXiZQchgPrCDJQBgmlkgnY0gmlwhNRj2kKDaXA2kCoAHKALAA0CAAAAAAAAAF6Jc2VjcDI1NmsxoQJK_ye9jx9mela-ME_Kt5e017Ywv3hYH_5rwNhIUrtzNoN1ZHCCTriEdWRwNoJOuA", // nodeops-bootnode-dcl1-01
	"enr:-KG4QCpiRltiyX7LgozCkQ8XBrcDzejBXbE7YRUQFmIEgv46SC8B4CJLcOO3O2bH-_u-B242GTzO_hQPhv3rpyvAHXMBgmlkgnY0gmlwhIHUpj2DaXA2kCYEqIAABAHQAAAAA2GdUACJc2VjcDI1NmsxoQNmVWXve5c0uvsn_agjTKQ8pR6gl9DynZyTQNruBDfJ4YN1ZHCCdsOEdWRwNoJ2ww", // nodeops-bootnode-sfo3-01
	"enr:-KG4QJUWvc8qvCUr7x-qCFWee6HPLgmRUfVn-M_yqXD-sjSoAalKCV3NgUhmlqozjTJIj_nPr7J_uT8WJwbWiIx3Cv4BgmlkgnY0gmlwhJB-_BiDaXA2kCQAYYABAADQAAAAAYEgYAGJc2VjcDI1NmsxoQKOQetrA-97TELUzuGegVD1_cHKKNnjOmJ9CYdeSTor7YN1ZHCCdsOEdWRwNoJ2ww", // nodeops-bootnode-blr1-01
	"enr:-KG4QIBsIiST0JBBvgSNxvHQOeH5PkRgWeufahVXYQQWj7GLYPFDsviuQ6qU-3Xx4qnARaZiI-qqVRyw_2qqmOKRY1UBgmlkgnY0gmlwhLKc14yDaXA2kCoBBP8A9DxKAAAAAAAAAAGJc2VjcDI1NmsxoQKx4n3wy0KtwnuZCHmlxMmc4b0VvfC4Ka_f3sUPvjUq1oN1ZHCCdsOEdWRwNoJ2ww", // nodeops-bootnode-ash-01
	"enr:-KG4QPM5C6wuTxu5yk4jkI9Mm64iSUKMPNt8y8kmoFzOlYrnYV4SBeZK7UiS4YWrkX4y2FD9_eH7xiPGvLQ-nXoXIcYBgmlkgnY0gmlwhAXfXlGDaXA2kCoBBP8C8BytAAAAAAAAAAGJc2VjcDI1NmsxoQIC3FMD8Si9DIBVofsSbJkpvXTUAfyi8q66XXQgjRhUsIN1ZHCCdsOEdWRwNoJ2ww", // nodeops-bootnode-sin-01
}

var hoodiELBootnodes = []string{
	"enr:-KG4QHqPRT-PQyT1l2-DzAJ4WiSGWDbLvzqV8umrSRmBVvzfaYAIjswgIY3S4iZFBtOGGdFeUXh5uaFXI4FdN4ib-S0BgmlkgnY0gmlwhNRj2kKDaXA2kCoAHKALAA0CAAAAAAAAAF6Jc2VjcDI1NmsxoQNwurkRdfm7zrv78VVkT0bAPtRO9JJ9gW42Abpf0y96JIN1ZHCCTrmEdWRwNoJOuQ", // nodeops-bootnode-dcl1-01
	"enr:-KG4QO3rOpovULG1tqfd5prt30FBF_0_dbh6z13W1CS94yZvObO3BDatF6v_5p0Fol4ayvf32rtLy9IoeIrllRNO6mEBgmlkgnY0gmlwhIHUpj2DaXA2kCYEqIAABAHQAAAAA2GdUACJc2VjcDI1NmsxoQKv1QQH20VixQSfOvSJdDoktzLLpq8hleYiBb5ZrmRaoIN1ZHCCdyeEdWRwNoJ3Jw", // nodeops-bootnode-sfo3-01
	"enr:-KG4QK3lmOaDQ5f-OLtwBQDwZZwORygbjDKbSWR79YFuQBQMbdStUfUKBucPPB8BW2mIZPcAHmsKan6HK9_CLv1ntfsBgmlkgnY0gmlwhJB-_BiDaXA2kCQAYYABAADQAAAAAYEgYAGJc2VjcDI1NmsxoQL3h68BwVT7D-gnmNXHLKgePyp4l5ikdqbJPaesuz9YAIN1ZHCCdyeEdWRwNoJ3Jw", // nodeops-bootnode-blr1-01
	"enr:-KG4QC1VbcxVmJVOBrQFyaTshr7kGgI8_IgGhkXMlPGQN6ijWpc72mLFR9qx6islo-bcG5gcfJDBA85Pjjk3zXdhsckBgmlkgnY0gmlwhLKc14yDaXA2kCoBBP8A9DxKAAAAAAAAAAGJc2VjcDI1NmsxoQJxxADpm6ox6R2Op72lhQ7xQ7nalLB0E9vUwchMS1_EdIN1ZHCCdyeEdWRwNoJ3Jw", // nodeops-bootnode-ash-01
	"enr:-KG4QACXfYMzVZrG5YGEM6JoAyALZrmSG_0rtTtRQK3Z7q3TUYgb1gqEbyXfA07HpqJq9i4ZaG1EmRwgZbwNFIa9M8gBgmlkgnY0gmlwhAXfXlGDaXA2kCoBBP8C8BytAAAAAAAAAAGJc2VjcDI1NmsxoQOBqr1yI_NF5xO381XMdmgLqOw6ewmPEAZVpGfkBJETWIN1ZHCCdyeEdWRwNoJ3Jw", // nodeops-bootnode-sin-01
}

// Consensus bootnodes are the NodeOps fleet's records followed by the third-party entries of
// Lighthouse's built-in network configuration (the legacy EF records they replace are gone):
// https://github.com/sigp/lighthouse/tree/stable/common/eth2_network_config/built_in_network_configs
// Keep the signed ENRs current: an updated record can retain its node ID while
// changing address, so a stale entry silently points discovery at a dead endpoint.
var mainnetCLBootnodes = []string{
	"enr:-Iu4QLm7bZGdAt9NSeJG0cEnJohWcQTQaI9wFLu3Q7eHIDfrI4cwtzvEW3F3VbG9XdFXlrHyFGeXPn9snTCQJ9bnMRABgmlkgnY0gmlwhAOTJQCJc2VjcDI1NmsxoQIZdZD6tDYpkpEfVo5bgiU8MGRjhcOmHGD2nErK0UKRrIN0Y3CCIyiDdWRwgiMo",
	"enr:-Iu4QEDJ4Wa_UQNbK8Ay1hFEkXvd8psolVK6OhfTL9irqz3nbXxxWyKwEplPfkju4zduVQj6mMhUCm9R2Lc4YM5jPcIBgmlkgnY0gmlwhANrfESJc2VjcDI1NmsxoQJCYz2-nsqFpeEj6eov9HSi9QssIVIVNr0I89J1vXM9foN0Y3CCIyiDdWRwgiMo",
	"enr:-Ku4QImhMc1z8yCiNJ1TyUxdcfNucje3BGwEHzodEZUan8PherEo4sF7pPHPSIB1NNuSg5fZy7qFsjmUKs2ea1Whi0EBh2F0dG5ldHOIAAAAAAAAAACEZXRoMpD1pf1CAAAAAP__________gmlkgnY0gmlwhBLf22SJc2VjcDI1NmsxoQOVphkDqal4QzPMksc5wnpuC3gvSC8AfbFOnZY_On34wIN1ZHCCIyg",
	"enr:-Ku4QP2xDnEtUXIjzJ_DhlCRN9SN99RYQPJL92TMlSv7U5C1YnYLjwOQHgZIUXw6c-BvRg2Yc2QsZxxoS_pPRVe0yK8Bh2F0dG5ldHOIAAAAAAAAAACEZXRoMpD1pf1CAAAAAP__________gmlkgnY0gmlwhBLf22SJc2VjcDI1NmsxoQMeFF5GrS7UZpAH2Ly84aLK-TyvH-dRo0JM1i8yygH50YN1ZHCCJxA",
	"enr:-Ku4QPp9z1W4tAO8Ber_NQierYaOStqhDqQdOPY3bB3jDgkjcbk6YrEnVYIiCBbTxuar3CzS528d2iE7TdJsrL-dEKoBh2F0dG5ldHOIAAAAAAAAAACEZXRoMpD1pf1CAAAAAP__________gmlkgnY0gmlwhBLf22SJc2VjcDI1NmsxoQMw5fqqkw2hHC4F5HZZDPsNmPdB1Gi8JPQK7pRc9XHh-oN1ZHCCKvg",
	"enr:-Le4QPUXJS2BTORXxyx2Ia-9ae4YqA_JWX3ssj4E_J-3z1A-HmFGrU8BpvpqhNabayXeOZ2Nq_sbeDgtzMJpLLnXFgAChGV0aDKQtTA_KgEAAAAAIgEAAAAAAIJpZIJ2NIJpcISsaa0Zg2lwNpAkAIkHAAAAAPA8kv_-awoTiXNlY3AyNTZrMaEDHAD2JKYevx89W0CcFJFiskdcEzkH_Wdv9iW42qLK79ODdWRwgiMohHVkcDaCI4I",
	"enr:-Le4QLHZDSvkLfqgEo8IWGG96h6mxwe_PsggC20CL3neLBjfXLGAQFOPSltZ7oP6ol54OvaNqO02Rnvb8YmDR274uq8ChGV0aDKQtTA_KgEAAAAAIgEAAAAAAIJpZIJ2NIJpcISLosQxg2lwNpAqAX4AAAAAAPA8kv_-ax65iXNlY3AyNTZrMaEDBJj7_dLFACaxBfaI8KZTh_SSJUjhyAyfshimvSqo22WDdWRwgiMohHVkcDaCI4I",
	"enr:-Le4QH6LQrusDbAHPjU_HcKOuMeXfdEB5NJyXgHWFadfHgiySqeDyusQMvfphdYWOzuSZO9Uq2AMRJR5O4ip7OvVma8BhGV0aDKQtTA_KgEAAAAAIgEAAAAAAIJpZIJ2NIJpcISLY9ncg2lwNpAkAh8AgQIBAAAAAAAAAAmXiXNlY3AyNTZrMaECDYCZTZEksF-kmgPholqgVt8IXr-8L7Nu7YrZ7HUpgxmDdWRwgiMohHVkcDaCI4I",
	"enr:-Le4QIqLuWybHNONr933Lk0dcMmAB5WgvGKRyDihy1wHDIVlNuuztX62W51voT4I8qD34GcTEOTmag1bcdZ_8aaT4NUBhGV0aDKQtTA_KgEAAAAAIgEAAAAAAIJpZIJ2NIJpcISLY04ng2lwNpAkAh8AgAIBAAAAAAAAAA-fiXNlY3AyNTZrMaEDscnRV6n1m-D9ID5UsURk0jsoKNXt1TIrj8uKOGW6iluDdWRwgiMohHVkcDaCI4I",
	"enr:-KG4QIH7EyRfHFmXLZaG6j0bMvow18k63nKWPfppuKh6iBHMPGM93HX3W3hl7jZdv_Hz8yd_jXVHX2loStJKOZqNRu0BgmlkgnY0gmlwhNRj2kKDaXA2kCoAHKALAA0CAAAAAAAAAF6Jc2VjcDI1NmsxoQMngQgKvKJR49-jugrZ_05LhAHbUlSCwZ_HyqVCb3SXYoN1ZHCCTrqEdWRwNoJOug", // nodeops-bootnode-dcl1-01
	"enr:-KG4QJIyNiCpvXrnK8dugxmFckcIduvuQraNlX0GlKwF-XyPeZ-ZG7_yHhsr08K85X1utedECuRXhXiPYJoMogs8ai4BgmlkgnY0gmlwhIHUpj2DaXA2kCYEqIAABAHQAAAAA2GdUACJc2VjcDI1NmsxoQNQbzy36fddhPGH1I6D5rQyj8zUDGWQAkkWS37qBLB_yIN1ZHCCIyiEdWRwNoIjKA", // nodeops-bootnode-sfo3-01
	"enr:-KG4QDU7s2q7Cl_qGr2BucsrhN1bKywwstBqMLUtR6f_pOejVAjXLAQsFBOCSgALH_Oy7eshQ2ic7CbFwRZIxZGIMMsBgmlkgnY0gmlwhJB-_BiDaXA2kCQAYYABAADQAAAAAYEgYAGJc2VjcDI1NmsxoQLACT5Njs8OjnCiL4_11wgqunT0BPxQ5PndoKoF6ICNWYN1ZHCCIyiEdWRwNoIjKA", // nodeops-bootnode-blr1-01
	"enr:-KG4QD_qJswcSJKmI_kjUZ-QbUuLUzniIakQbJKgh4YFzluGEKikFzaVoIbS7jpbw2K9hjmWTn7Ha3zyNIm0Ysu-dSgBgmlkgnY0gmlwhLKc14yDaXA2kCoBBP8A9DxKAAAAAAAAAAGJc2VjcDI1NmsxoQOVp1YSg2ZkGenRZi4iGebFira2xZrER7F_WW55-Rd3boN1ZHCCIyiEdWRwNoIjKA", // nodeops-bootnode-ash-01
	"enr:-KG4QIFbm7kLOmOeiDwjSxLXEN0Ms4advV742CYLpGUCndm2XvAnM9uKVdWpydb8Gpstk44eFDlZlPDyV2gX7uH7KHgBgmlkgnY0gmlwhAXfXlGDaXA2kCoBBP8C8BytAAAAAAAAAAGJc2VjcDI1NmsxoQIAizAK-MKs-s08GzGzoPVIaBmfdKqosqxSkwxUuV2UnIN1ZHCCIyiEdWRwNoIjKA", // nodeops-bootnode-sin-01
	"enr:-LK4QA8FfhaAjlb_BXsXxSfiysR7R52Nhi9JBt4F8SPssu8hdE1BXQQEtVDC3qStCW60LSO7hEsVHv5zm8_6Vnjhcn0Bh2F0dG5ldHOIAAAAAAAAAACEZXRoMpC1MD8qAAAAAP__________gmlkgnY0gmlwhAN4aBKJc2VjcDI1NmsxoQJerDhsJ-KxZ8sHySMOCmTO6sHM3iCFQ6VMvLTe948MyYN0Y3CCI4yDdWRwgiOM",
	"enr:-LK4QKWrXTpV9T78hNG6s8AM6IO4XH9kFT91uZtFg1GcsJ6dKovDOr1jtAAFPnS2lvNltkOGA9k29BUN7lFh_sjuc9QBh2F0dG5ldHOIAAAAAAAAAACEZXRoMpC1MD8qAAAAAP__________gmlkgnY0gmlwhANAdd-Jc2VjcDI1NmsxoQLQa6ai7y9PMN5hpLe5HmiJSlYzMuzP7ZhwRiwHvqNXdoN0Y3CCI4yDdWRwgiOM",
	"enr:-IS4QPi-onjNsT5xAIAenhCGTDl4z-4UOR25Uq-3TmG4V3kwB9ljLTb_Kp1wdjHNj-H8VVLRBSSWVZo3GUe3z6k0E-IBgmlkgnY0gmlwhKB3_qGJc2VjcDI1NmsxoQMvAfgB4cJXvvXeM6WbCG86CstbSxbQBSGx31FAwVtOTYN1ZHCCIyg",
	"enr:-KG4QPUf8-g_jU-KrwzG42AGt0wWM1BTnQxgZXlvCEIfTQ5hSmptkmgmMbRkpOqv6kzb33SlhPHJp7x4rLWWiVq5lSECgmlkgnY0gmlwhFPlR9KDaXA2kCoGxcAJAAAVAAAAAAAAABCJc2VjcDI1NmsxoQLdUv9Eo9sxCt0tc_CheLOWnX59yHJtkBSOL7kpxdJ6GYN1ZHCCIyiEdWRwNoIjKA",
}

var sepoliaCLBootnodes = []string{
	"enr:-KG4QCK5YeEoL55e2hoS6nCregwx0Zd6NQ3rhVDfeg5Q8ozUNmUYTskpmuqo2WYFo3z24-cWC9qrU3yYKDSJ299lh8sBgmlkgnY0gmlwhNRj2kKDaXA2kCoAHKALAA0CAAAAAAAAAF6Jc2VjcDI1NmsxoQLzqnTxu_nlM8V_semraAjfbH9HZpcbVUCXH2qanVPsroN1ZHCCTruEdWRwNoJOuw", // nodeops-bootnode-dcl1-01
	"enr:-KG4QF0FvRL7Eqc4oURFhOkS0V6guntLnw54dYgTruM7z9TAMWhRpCrxZ7Pd536-q4qlwdW13czht8_UEWwGyJesu1gBgmlkgnY0gmlwhIHUpj2DaXA2kCYEqIAABAHQAAAAA2GdUACJc2VjcDI1NmsxoQL5iA7gNCs4SDmnXz8Isacq0EJbJfvV_uJlccoHxHU5ZYN1ZHCCI4yEdWRwNoIjjA", // nodeops-bootnode-sfo3-01
	"enr:-KG4QI4reJ1D_BwCwg6EKAuo2HEWoIVVNjphtOTJP2gzPVLSTYM3NFwp39TAKw-7QiQ2NVts7DK4rjJR2BEcAwh3BckBgmlkgnY0gmlwhJB-_BiDaXA2kCQAYYABAADQAAAAAYEgYAGJc2VjcDI1NmsxoQLXzHa5K0M3F4pqErIhleMByA8votAUhUXylRT6SWX2HoN1ZHCCI4yEdWRwNoIjjA", // nodeops-bootnode-blr1-01
	"enr:-KG4QI1KOrogxK8u3Oc0QLdgkNTbAPuAMtixa6Vx05N-Bl7IOCVURUvqZ2N6JA97ts7YG1B4D3hQvZ9uQlCPYVjy1DABgmlkgnY0gmlwhLKc14yDaXA2kCoBBP8A9DxKAAAAAAAAAAGJc2VjcDI1NmsxoQLB0ZhHGRmVwXja_4o-GRN1VVJYRI11F45CTAlu1s00Q4N1ZHCCI4yEdWRwNoIjjA", // nodeops-bootnode-ash-01
	"enr:-KG4QKU4YfXfB3_BVI7u0VvXnSJI6cqo-tCRm-Ggh3XxBImcYvrUoKUDbIjJjG9-QphuH6gzScdf69t597M0nHut4kABgmlkgnY0gmlwhAXfXlGDaXA2kCoBBP8C8BytAAAAAAAAAAGJc2VjcDI1NmsxoQL0y83XKpPgvY7XReWg9S8bdI2UUIe5dE0N7rjOIIj4xYN1ZHCCI4yEdWRwNoIjjA", // nodeops-bootnode-sin-01
	// Lighthouse's current Sepolia Teku record is invalid under go-ethereum
	// (duplicate ENR key), so retain its previous valid signed record until fixed.
	"enr:-Iu4QKvMF7Ne_RSQoZGvavTuZ1QA5_Pgeb0nq_hrjhU8s0UDV3KhcMXJkGwOWhsDGZL3ISjL0CTP-hfoTjZtEtCEwR4BgmlkgnY0gmlwhAOAaySJc2VjcDI1NmsxoQNta5b_bexSSwwrGW2Re24MjfMntzFd0f2SAxQtMj3ueYN0Y3CCIyiDdWRwgiMo",
	"enr:-KG4QJejf8KVtMeAPWFhN_P0c4efuwu1pZHELTveiXUeim6nKYcYcMIQpGxxdgT2Xp9h-M5pr9gn2NbbwEAtxzu50Y8BgmlkgnY0gmlwhEEVkQCDaXA2kCoBBPnAEJg4AAAAAAAAAAGJc2VjcDI1NmsxoQLEh_eVvk07AQABvLkTGBQTrrIOQkzouMgSBtNHIRUxOIN1ZHCCIyiEdWRwNoIjKA",
	"enr:-Iq4QMCTfIMXnow27baRUb35Q8iiFHSIDBJh6hQM5Axohhf4b6Kr_cOCu0htQ5WvVqKvFgY28893DHAg8gnBAXsAVqmGAX53x8JggmlkgnY0gmlwhLKAlv6Jc2VjcDI1NmsxoQK6S-Cii_KmfFdUJL2TANL3ksaKUnNXvTCv1tLwXs0QgIN1ZHCCIyk",
	"enr:-L64QC9Hhov4DhQ7mRukTOz4_jHm4DHlGL726NWH4ojH1wFgEwSin_6H95Gs6nW2fktTWbPachHJ6rUFu0iJNgA0SB2CARqHYXR0bmV0c4j__________4RldGgykDb6UBOQAABx__________-CaWSCdjSCaXCEA-2vzolzZWNwMjU2azGhA17lsUg60R776rauYMdrAz383UUgESoaHEzMkvm4K6k6iHN5bmNuZXRzD4N0Y3CCIyiDdWRwgiMo",
}

var hoodiCLBootnodes = []string{
	"enr:-KG4QEfvG40PslpTF5F0SAnDMHYwQu7u9dMxVmglDyR0iKEsTUr0MilWHWKPh_Cyo0cHt0muy2SsrWpiC2sC_TRPiMcBgmlkgnY0gmlwhNRj2kKDaXA2kCoAHKALAA0CAAAAAAAAAF6Jc2VjcDI1NmsxoQIM-dQNDiL8ldy7S8t_bkW9awktKz1HHSF2Qups_K5S64N1ZHCCTryEdWRwNoJOvA", // nodeops-bootnode-dcl1-01
	"enr:-KG4QDNae3UVXdwSvWbZYotO9IpGRiBDzXr4owQ1_ONk_sOtIuZoI55Ja8EGtD-kzY5I_0bTaYpVefgRK2q2hD1T8sABgmlkgnY0gmlwhIHUpj2DaXA2kCYEqIAABAHQAAAAA2GdUACJc2VjcDI1NmsxoQMu3GRf_l288UJNQcXiLp4NbOQmigxSx14ddTal4tBp9IN1ZHCCI_CEdWRwNoIj8A", // nodeops-bootnode-sfo3-01
	"enr:-KG4QOOHORt2Kmo3lgoRTcqJnxH07aELtuidFEuBzN8Xdbzkfb4MblrUOXJnDEJ8RzXpTXWBEqM3q0DRphMm8xOIVbIBgmlkgnY0gmlwhJB-_BiDaXA2kCQAYYABAADQAAAAAYEgYAGJc2VjcDI1NmsxoQOf6T6A1lri5bTBzvb3sAb42Ki9L1pSqQsNzqvBUr7BjoN1ZHCCI_CEdWRwNoIj8A", // nodeops-bootnode-blr1-01
	"enr:-KG4QM0TIrjoocAJvIY2XYOa1UzeSM1c2d3rBf1QzyxchGmzJ3OPdLKUFrjBRCPDYHhq69pEB5YKmFtKOBuF63k1pB4BgmlkgnY0gmlwhLKc14yDaXA2kCoBBP8A9DxKAAAAAAAAAAGJc2VjcDI1NmsxoQNFCY3Kl3VQfYl3lqOTN8YG0598xcIrlg1mmqKzdpLm5IN1ZHCCI_CEdWRwNoIj8A", // nodeops-bootnode-ash-01
	"enr:-KG4QLBt5eeWOp11A7l2WfR-sC5j3SYybU0PeEepotPzpt4kZE0nDFFZCy8NPjun3dcM8D4_xmYxZCB0WTnitKj7dAMBgmlkgnY0gmlwhAXfXlGDaXA2kCoBBP8C8BytAAAAAAAAAAGJc2VjcDI1NmsxoQLhrnwm2X7ZcxLideAlCmQvGkyHXMl7KXL0K-WDOdAoLIN1ZHCCI_CEdWRwNoIj8A", // nodeops-bootnode-sin-01
	"enr:-LK4QDwhXMitMbC8xRiNL-XGMhRyMSOnxej-zGifjv9Nm5G8EF285phTU-CAsMHRRefZimNI7eNpAluijMQP7NDC8kEMh2F0dG5ldHOIAAAAAAAABgCEZXRoMpDS8Zl_YAAJEAAIAAAAAAAAgmlkgnY0gmlwhAOIT_SJc2VjcDI1NmsxoQMoHWNL4MAvh6YpQeM2SUjhUrLIPsAVPB8nyxbmckC6KIN0Y3CCIyiDdWRwgiMo",
	"enr:-LK4QPYl2HnMPQ7b1es6Nf_tFYkyya5bj9IqAKOEj2cmoqVkN8ANbJJJK40MX4kciL7pZszPHw6vLNyeC-O3HUrLQv8Mh2F0dG5ldHOIAAAAAAAAAMCEZXRoMpDS8Zl_YAAJEAAIAAAAAAAAgmlkgnY0gmlwhAMYRG-Jc2VjcDI1NmsxoQPQ35tjr6q1qUqwAnegQmYQyfqxC_6437CObkZneI9n34N0Y3CCIyiDdWRwgiMo",
	"enr:-KG4QKRSUi4IOAIK_xt5ERrwW_J47wmNCLWFh7Jo0hFE69drZsiZ5Pb5CEcM_njFTTLlIR6SCf67HTcSV1g6hCXdhWkCgmlkgnY0gmlwhLkvrBODaXA2kCoGxcAWAAAYAAAAAAAAABCJc2VjcDI1NmsxoQPU7g2jQGTz8BYbB2vLTb39S_PrcZAehwMM0b3bWsM5rIN1ZHCCIyiEdWRwNoIjKA",
}

func Get(name string) (*Network, error) {
	for _, n := range registry {
		if n.Name == name {
			return n, nil
		}
	}
	return nil, fmt.Errorf("unknown network %q", name)
}

// ParseNetworkList parses a comma-separated list of registered networks, skipping empty entries
// and rejecting unknown or repeated names.
func ParseNetworkList(csv string) ([]string, error) {
	var out []string
	seen := make(map[string]bool)
	for _, name := range strings.Split(csv, ",") {
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		if _, err := Get(name); err != nil {
			return nil, err
		}
		if seen[name] {
			return nil, fmt.Errorf("duplicate network %q", name)
		}
		seen[name] = true
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil, errors.New("must list at least one network")
	}
	return out, nil
}

func Names() []string {
	out := make([]string, len(registry))
	for i, n := range registry {
		out[i] = n.Name
	}
	return out
}

func Bootnodes(name string) ([]*enode.Node, error) {
	n, err := Get(name)
	if err != nil || len(n.bootnodes) == 0 {
		return nil, fmt.Errorf("no bootnodes for network %q", name)
	}
	nodes := make([]*enode.Node, 0, len(n.bootnodes))
	for _, u := range n.bootnodes {
		node, err := enode.Parse(enode.ValidSchemes, u)
		if err != nil {
			return nil, fmt.Errorf("parse bootnode %q: %w", u, err)
		}
		nodes = append(nodes, node)
	}
	return nodes, nil
}

// CLBootnodes skips an unparseable record rather than failing, unlike Bootnodes: consensus lists
// are copied from upstream configs that occasionally ship a record go-ethereum rejects.
func CLBootnodes(name string) ([]*enode.Node, error) {
	n, err := Get(name)
	if err != nil || len(n.clBootnodes) == 0 {
		return nil, fmt.Errorf("no consensus bootnodes for network %q", name)
	}
	nodes := make([]*enode.Node, 0, len(n.clBootnodes))
	for _, u := range n.clBootnodes {
		if node, err := enode.Parse(enode.ValidSchemes, u); err == nil {
			nodes = append(nodes, node)
		}
	}
	if len(nodes) == 0 {
		return nil, fmt.Errorf("no valid consensus bootnodes for network %q", name)
	}
	return nodes, nil
}

func Classify(id forkid.ID) string {
	for _, n := range registry {
		if n.Matches(id) {
			return n.Name
		}
	}
	return ""
}

// ClassifyStatus classifies an eth Status handshake. Genesis is authoritative;
// network ID is checked as an additional guard against malformed peers.
func ClassifyStatus(networkID uint64, genesis common.Hash) string {
	for _, n := range registry {
		if n.NetworkID == networkID && n.GenesisHash() == genesis {
			return n.Name
		}
	}
	return ""
}
