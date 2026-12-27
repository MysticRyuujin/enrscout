package enrich_test

import (
	"net"
	"testing"

	"github.com/MysticRyuujin/enrscout/internal/enrich/geotest"
)

func TestLookupUnmappedAddressIsNotGeolocated(t *testing.T) {
	geo := geotest.Open(t, geotest.Network{CIDR: "8.8.8.0/24", ASN: 64500, Org: "Test", Country: "DE", Lat: 50, Lon: 8})
	if r := geo.Lookup(net.ParseIP("8.8.8.1")); !r.Geolocated || r.Country != "DE" || r.ASN != 64500 {
		t.Errorf("mapped address = %+v", r)
	}
	if r := geo.Lookup(net.ParseIP("8.8.9.1")); r.Geolocated || r.ASN != 0 {
		t.Errorf("unmapped address = %+v", r)
	}
}
