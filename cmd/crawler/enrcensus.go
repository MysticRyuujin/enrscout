package main

import (
	"encoding/base64"
	"errors"
	"math"
	"slices"
	"strings"

	"github.com/ethereum/go-ethereum/p2p/enr"
	"github.com/ethereum/go-ethereum/rlp"

	"github.com/MysticRyuujin/enrscout/internal/nodeset"
)

// pqHashEntrySize is the transition entry of ethereum/network-specs#294: a 32-byte public-key hash.
// The issue names no key, so a 2-byte key is assumed.
const pqHashEntrySize = 3 + 33

// censusKeys bounds the key label; a peer-chosen key never becomes a series. Add the PQ hash
// key here once the spec names it.
var censusKeys = map[string]bool{
	"id": true, "secp256k1": true, "ip": true, "ip6": true, "tcp": true, "tcp6": true,
	"udp": true, "udp6": true, "quic": true, "quic6": true, "eth": true, "eth2": true,
	"attnets": true, "syncnets": true, "cgc": true, "nfd": true, "snap": true, "client": true,
}

var censusQuantiles = []struct {
	label string
	q     float64
}{{"0.5", 0.5}, {"0.9", 0.9}, {"0.99", 0.99}, {"1", 1}}

type enrShape struct {
	size, content int
	keys          []string
}

func parseENRShape(text string) (enrShape, error) {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(text, "enr:"))
	if err != nil {
		return enrShape{}, err
	}
	content, rest, err := rlp.SplitList(raw)
	if err != nil {
		return enrShape{}, err
	}
	if len(rest) != 0 {
		return enrShape{}, errors.New("trailing bytes after record")
	}
	shape := enrShape{size: len(raw), content: len(content)}
	for range 2 {
		if _, _, content, err = rlp.Split(content); err != nil {
			return enrShape{}, err
		}
	}
	for len(content) > 0 {
		key, value, err := rlp.SplitString(content)
		if err != nil {
			return enrShape{}, err
		}
		if _, _, content, err = rlp.Split(value); err != nil {
			return enrShape{}, err
		}
		shape.keys = append(shape.keys, string(key))
	}
	return shape, nil
}

func (s enrShape) overflowsWith(entrySize int) bool {
	return rlp.ListSize(uint64(s.content+entrySize)) > enr.SizeLimit
}

type censusLabels struct{ network, layer, label string }

// updateENRCensusMetrics computes every value before it resets the gauges, so a scrape between the
// reset and the last Set sees at most a few missing series, not partial counts.
func updateENRCensusMetrics(byNetwork map[string][]nodeset.Row) {
	sizes := map[censusLabels]float64{}
	overflow := map[censusLabels]float64{}
	keys := map[censusLabels]float64{}
	for network, rows := range byNetwork {
		values := map[string][]int{}
		for _, row := range rows {
			if row.Layer != layerEL && row.Layer != layerCL {
				continue
			}
			shape, err := parseENRShape(row.ENR)
			if err != nil {
				continue
			}
			values[row.Layer] = append(values[row.Layer], shape.size)
			layerKey := censusLabels{network, row.Layer, ""}
			overflow[layerKey] += 0
			if shape.overflowsWith(pqHashEntrySize) {
				overflow[layerKey]++
			}
			other := false
			for _, key := range shape.keys {
				if censusKeys[key] {
					keys[censusLabels{network, row.Layer, key}]++
				} else {
					other = true
				}
			}
			if other {
				keys[censusLabels{network, row.Layer, "other"}]++
			}
		}
		for layer, layerSizes := range values {
			slices.Sort(layerSizes)
			for _, q := range censusQuantiles {
				rank := max(int(math.Ceil(q.q*float64(len(layerSizes))))-1, 0)
				sizes[censusLabels{network, layer, q.label}] = float64(layerSizes[rank])
			}
		}
	}
	mENRSize.Reset()
	mENRPQHashOverflow.Reset()
	mENRKeyNodes.Reset()
	for l, v := range sizes {
		mENRSize.WithLabelValues(l.network, l.layer, l.label).Set(v)
	}
	for l, v := range overflow {
		mENRPQHashOverflow.WithLabelValues(l.network, l.layer).Set(v)
	}
	for l, v := range keys {
		mENRKeyNodes.WithLabelValues(l.network, l.layer, l.label).Set(v)
	}
}
