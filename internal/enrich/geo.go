package enrich

import (
	"net"
	"strings"

	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/oschwald/geoip2-golang"

	"github.com/MysticRyuujin/enrscout/internal/nodeset"
)

type GeoResult struct {
	Country          string
	City             string
	Subdivision      string
	Lat              float64
	Lon              float64
	ASN              uint
	Org              string
	Hosting          bool
	HostingKnown     bool
	Geolocated       bool
	AccuracyRadiusKM uint16
}

var hostingKeywords = []string{
	"amazon", "aws", "google", "microsoft", "azure", "hetzner", "ovh", "digitalocean",
	"digital ocean", "linode", "akamai", "cloudflare", "contabo", "vultr", "leaseweb",
	"oracle", "alibaba", "tencent", "scaleway",
	"choopa", "upcloud", "gcore", "netcup", "ionos", "fastly", "equinix",
	"kamatera", "latitude", "constant",
	"teraswitch", "allnodes", "limestone", "hivelocity", "velia", "atlantis capital",
	"inovare", "worldstream", "webnx", "exaion", "nessus", "veloxserv",
	"nebius", "zenlayer", "coolhousing", "aeza", "mevspace", "melbikomas",
	"host africa", "eurohoster", "gthost", "cherry servers",
}

var residentialExceptions = []string{"google fiber", "google-fiber"}

// accessASNs are access networks whose GeoLite organization name matches a hosting keyword.
var accessASNs = map[uint]string{
	29447: "Iliad Italia", // registered to Scaleway SAS
}

// hostingASNs classifies providers whose GeoLite organization name carries no
// hosting keyword. Keyed by ASN because org strings churn across GeoLite
// releases and generic name substrings collide; the value records the brand
// the entry was verified against. AS6939 (Hurricane Electric) is deliberately
// absent: its 2001:470::/32 tunnelbroker space terminates in homes, so the
// ASN cannot be classified without a prefix split. Networks that mainly carry VPN
// exits (GSL Networks, M247, Datacamp, 31173 Services) are absent too: the exit
// hides where the node runs.
var hostingASNs = map[uint]string{
	906:    "DMIT",
	2734:   "CoreSite",
	6206:   "Netrouting",
	6698:   "Virtual Systems",
	7979:   "Servers.com",
	9123:   "Timeweb",
	11878:  "tzulo",
	13649:  "Flexential",
	13767:  "DataBank",
	14315:  "1GServers",
	16003:  "Fornex Hosting",
	17378:  "TierPoint",
	18779:  "EGIHosting",
	18978:  "Enzu",
	19318:  "Interserver",
	19437:  "Secured Servers",
	20860:  "iomart",
	21529:  "Novva Data Centers",
	22611:  "InMotion Hosting",
	22612:  "Namecheap",
	23470:  "ReliableSite",
	23881:  "UDomain",
	24875:  "NovoServe",
	24961:  "WIIT",
	25369:  "Hydra Communications",
	26042:  "FiberState",
	26666:  "Interserver",
	26832:  "ServaRICA",
	27176:  "DataWagon",
	27424:  "Lucky Friday Labs",
	29014:  "ScaleUp Technologies",
	29182:  "ISPsystem",
	29909:  "Metro Optic",
	30058:  "FDCservers",
	30176:  "Priority Colo",
	30860:  "Virtual Systems",
	32475:  "Internap",
	32489:  "Amanah Tech",
	34989:  "ServeTheWorld",
	36236:  "NetActuate",
	36352:  "ColoCrossing",
	37153:  "xneelo",
	39498:  "LMAX Digital",
	39572:  "DataWeb Global Group",
	41536:  "01node",
	42708:  "Glesys",
	42831:  "UK Dedicated Servers",
	43350:  "NForce Entertainment",
	43641:  "Sollutium",
	44051:  "Fornex Hosting",
	44486:  "SYNLINQ",
	44684:  "Mythic Beasts",
	44901:  "BelCloud",
	45671:  "Servers Australia",
	46844:  "Sharktech",
	46873:  "Host Color",
	47447:  "23M",
	48018:  "Fornex Hosting",
	48282:  "Hosting technology",
	48314:  "IP-Projects",
	49063:  "Data Storage Center",
	49282:  "Glesys",
	49453:  "Global Layer",
	49505:  "Selectel",
	50049:  "RedSwitches",
	50245:  "Serverel",
	50340:  "Selectel",
	50372:  "Planetary Networks",
	51396:  "Pfcloud",
	51852:  "Private Layer",
	53340:  "VegasNAP",
	53755:  "IOFlood",
	53850:  "GorillaServers",
	53999:  "Priority Colo",
	54600:  "RAKsmart",
	55990:  "Huawei Cloud",
	57043:  "Hostkey",
	58061:  "Scalaxy",
	58212:  "dataforest",
	59711:  "HZ Hosting",
	59780:  "Surfboxx",
	60439:  "Server.net",
	60558:  "PhoenixNAP",
	60800:  "Netwise Hosting",
	61098:  "Exoscale",
	61272:  "BAcloud",
	62005:  "BlueVPS",
	62240:  "Clouvider",
	63018:  "Dedicated.com",
	135377: "UCloud (HK)",
	136907: "Huawei Cloud",
	142002: "Scloud",
	150436: "BytePlus",
	152194: "CTG Server",
	197352: "Tinext Cloud",
	199524: "Gcore",
	200019: "AlexHost",
	200295: "Skoed",
	200350: "Yandex Cloud",
	200651: "FlokiNET",
	200871: "RockawayX",
	202015: "HZ Hosting",
	202613: "Aruba",
	204601: "NovoServe",
	206264: "KoDDoS",
	208677: "Cloud.ru",
	210656: "Yandex Cloud",
	210976: "Timeweb",
	212027: "PebbleHost",
	212477: "RoyaleHosting",
	214036: "Ultahost",
	216071: "VDSina",
	395839: "Hostkey",
	397423: "Tier.Net",
	398779: "Ace Host",
	399244: "AME Hosting",
	400963: "Galaxy Digital",
}

// HostingClassification labels a node's autonomous system as cloud/datacenter by
// ASN or organization-name keyword.
func HostingClassification(asn uint, org string) (hosting, known bool) {
	if _, ok := accessASNs[asn]; ok {
		return false, true
	}
	l := strings.ToLower(org)
	for _, k := range residentialExceptions {
		if strings.Contains(l, k) {
			return false, true
		}
	}
	if _, ok := hostingASNs[asn]; ok {
		return true, true
	}
	for _, k := range hostingKeywords {
		if strings.Contains(l, k) {
			return true, true
		}
	}
	return false, false
}

type Geo struct {
	city *geoip2.Reader
	asn  *geoip2.Reader
}

func OpenGeo(cityPath, asnPath string) (*Geo, error) {
	g := &Geo{}
	if cityPath != "" {
		r, err := geoip2.Open(cityPath)
		if err != nil {
			return nil, err
		}
		g.city = r
	}
	if asnPath != "" {
		r, err := geoip2.Open(asnPath)
		if err != nil {
			g.Close()
			return nil, err
		}
		g.asn = r
	}
	if g.city == nil && g.asn == nil {
		return nil, nil
	}
	return g, nil
}

func (g *Geo) Lookup(ip net.IP) GeoResult {
	var r GeoResult
	if ip == nil {
		return r
	}
	if g.city != nil {
		if c, err := g.city.City(ip); err == nil {
			r.Country = c.Country.IsoCode
			r.City = c.City.Names["en"]
			if len(c.Subdivisions) > 0 {
				r.Subdivision = c.Subdivisions[0].Names["en"]
			}
			r.Lat = c.Location.Latitude
			r.Lon = c.Location.Longitude
			// The reader returns an empty record, not an error, for an unmapped address.
			r.Geolocated = r.Lat != 0 || r.Lon != 0
			r.AccuracyRadiusKM = c.Location.AccuracyRadius
		}
	}
	if g.asn != nil {
		if a, err := g.asn.ASN(ip); err == nil {
			r.ASN = a.AutonomousSystemNumber
			r.Org = a.AutonomousSystemOrganization
			r.Hosting, r.HostingKnown = HostingClassification(r.ASN, r.Org)
		}
	}
	return r
}

// Record looks up addr and stores the result on id. It is a no-op without a database, so every
// ingress path can call it unconditionally when an observation changed the node.
func (g *Geo) Record(set *nodeset.Set, id enode.ID, addr net.IP) {
	if g == nil {
		return
	}
	r := g.Lookup(addr)
	set.SetGeo(id, addr, r.Country, r.City, r.Subdivision, r.Lat, r.Lon, r.ASN, r.Org, r.Hosting, r.HostingKnown, r.Geolocated, r.AccuracyRadiusKM)
}

// Backfill looks up the field groups a restored row lacks. Stored values stay, because a newer
// database must not relabel a node that has not moved.
func (g *Geo) Backfill(row *nodeset.Row) {
	noLocation := !row.Geolocated || (row.Lat == 0 && row.Lon == 0)
	noASN := row.ASN == 0 && row.Org == ""
	if g == nil || (!noLocation && !noASN) {
		return
	}
	ip := net.ParseIP(row.IP)
	if ip == nil {
		ip = net.ParseIP(row.IP6)
	}
	r := g.Lookup(ip)
	if noLocation {
		row.Country, row.City, row.Subdivision, row.Lat, row.Lon = r.Country, r.City, r.Subdivision, r.Lat, r.Lon
		row.Geolocated, row.GeoAccuracyRadiusKM = r.Geolocated, r.AccuracyRadiusKM
	}
	if noASN {
		row.ASN, row.Org = uint32(r.ASN), r.Org
	}
}

func (g *Geo) Close() {
	if g.city != nil {
		g.city.Close()
	}
	if g.asn != nil {
		g.asn.Close()
	}
}
