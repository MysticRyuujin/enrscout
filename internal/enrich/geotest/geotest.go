// Package geotest builds synthetic MaxMind databases, because GeoLite files cannot be committed.
package geotest

import (
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"

	"github.com/MysticRyuujin/enrscout/internal/enrich"
)

type Network struct {
	CIDR     string
	ASN      uint32
	Org      string
	Country  string
	Lat, Lon float64
}

// Open returns a Geo whose ASN and city databases hold only the given networks.
func Open(t *testing.T, networks ...Network) *enrich.Geo {
	t.Helper()
	asn, city := newTree(t, "GeoLite2-ASN"), newTree(t, "GeoLite2-City")
	for _, n := range networks {
		_, cidr, err := net.ParseCIDR(n.CIDR)
		if err != nil {
			t.Fatal(err)
		}
		if n.ASN != 0 {
			insert(t, asn, cidr, mmdbtype.Map{
				"autonomous_system_number":       mmdbtype.Uint32(n.ASN),
				"autonomous_system_organization": mmdbtype.String(n.Org),
			})
		}
		if n.Country != "" {
			insert(t, city, cidr, mmdbtype.Map{
				"country":  mmdbtype.Map{"iso_code": mmdbtype.String(n.Country)},
				"location": mmdbtype.Map{"latitude": mmdbtype.Float64(n.Lat), "longitude": mmdbtype.Float64(n.Lon)},
			})
		}
	}
	geo, err := enrich.OpenGeo(write(t, city, "city.mmdb"), write(t, asn, "asn.mmdb"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(geo.Close)
	return geo
}

func newTree(t *testing.T, databaseType string) *mmdbwriter.Tree {
	t.Helper()
	tree, err := mmdbwriter.New(mmdbwriter.Options{DatabaseType: databaseType, RecordSize: 24})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func insert(t *testing.T, tree *mmdbwriter.Tree, cidr *net.IPNet, record mmdbtype.Map) {
	t.Helper()
	if err := tree.Insert(cidr, record); err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, tree *mmdbwriter.Tree, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tree.WriteTo(f); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}
