package portmap

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const deviceXML = `<?xml version="1.0"?>
<root xmlns="urn:schemas-upnp-org:device-1-0">
 <specVersion><major>1</major><minor>0</minor></specVersion>
 <device>
  <deviceType>urn:schemas-upnp-org:device:InternetGatewayDevice:1</deviceType>
  <friendlyName>Fake router</friendlyName>
  <UDN>uuid:fake-igd</UDN>
  <deviceList><device>
   <deviceType>urn:schemas-upnp-org:device:WANDevice:1</deviceType>
   <UDN>uuid:fake-wan</UDN>
   <deviceList><device>
    <deviceType>urn:schemas-upnp-org:device:WANConnectionDevice:1</deviceType>
    <UDN>uuid:fake-wanconn</UDN>
    <serviceList><service>
     <serviceType>urn:schemas-upnp-org:service:WANIPConnection:1</serviceType>
     <serviceId>urn:upnp-org:serviceId:WANIPConn1</serviceId>
     <controlURL>/ctl</controlURL>
     <eventSubURL>/evt</eventSubURL>
     <SCPDURL>/scpd.xml</SCPDURL>
    </service></serviceList>
   </device></deviceList>
  </device></deviceList>
 </device>
</root>`

// fakeRouter emulates a picky IGD: only permanent leases, and the first
// requested external port is already taken.
type fakeRouter struct {
	mu       sync.Mutex
	taken    map[string]bool
	mappings map[string]string // ext port -> "client:port"
	deleted  []string
}

func (f *fakeRouter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/desc.xml" {
		io.WriteString(w, deviceXML)
		return
	}
	body, _ := io.ReadAll(r.Body)
	var env struct {
		Body struct {
			Inner struct {
				XMLName        xml.Name
				ExternalPort   string `xml:"NewExternalPort"`
				Protocol       string `xml:"NewProtocol"`
				InternalPort   string `xml:"NewInternalPort"`
				InternalClient string `xml:"NewInternalClient"`
				Lease          string `xml:"NewLeaseDuration"`
			} `xml:",any"`
		}
	}
	if err := xml.Unmarshal(body, &env); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	in := env.Body.Inner
	action := in.XMLName.Local
	f.mu.Lock()
	defer f.mu.Unlock()
	fault := func(code int, desc string) {
		w.WriteHeader(500)
		fmt.Fprintf(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/"><s:Body><s:Fault><faultcode>s:Client</faultcode><faultstring>UPnPError</faultstring><detail><UPnPError xmlns="urn:schemas-upnp-org:control-1-0"><errorCode>%d</errorCode><errorDescription>%s</errorDescription></UPnPError></detail></s:Fault></s:Body></s:Envelope>`, code, desc)
	}
	reply := func(inner string) {
		fmt.Fprintf(w, `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body><u:%sResponse xmlns:u="urn:schemas-upnp-org:service:WANIPConnection:1">%s</u:%sResponse></s:Body></s:Envelope>`, action, inner, action)
	}
	switch action {
	case "GetExternalIPAddress":
		reply("<NewExternalIPAddress>203.0.113.5</NewExternalIPAddress>")
	case "AddPortMapping":
		if in.Protocol != "UDP" {
			fault(402, "InvalidArgs")
			return
		}
		if in.Lease != "0" {
			fault(725, "OnlyPermanentLeasesSupported")
			return
		}
		if f.taken[in.ExternalPort] {
			fault(718, "ConflictInMappingEntry")
			return
		}
		f.mappings[in.ExternalPort] = in.InternalClient + ":" + in.InternalPort
		reply("")
	case "DeletePortMapping":
		delete(f.mappings, in.ExternalPort)
		f.deleted = append(f.deleted, in.ExternalPort)
		reply("")
	default:
		fault(401, "InvalidAction")
	}
}

func TestUPnPMapping(t *testing.T) {
	fr := &fakeRouter{taken: map[string]bool{"41641": true}, mappings: map[string]string{}}
	srv := httptest.NewServer(fr)
	defer srv.Close()
	loc, _ := url.Parse(srv.URL + "/desc.xml")

	m := New(41641, "BeamWG test", t.Logf)
	m.discover = func(ctx context.Context) ([]igd, error) { return clientsByURL(ctx, loc) }
	got := make(chan *Mapping, 4)
	m.OnChange = func(mp *Mapping) { got <- mp }
	m.Start()

	var mp *Mapping
	select {
	case mp = <-got:
	case <-time.After(10 * time.Second):
		_, err := m.Current()
		t.Fatalf("no mapping: %v", err)
	}
	if mp == nil || mp.Method != "UPnP" || mp.External.Addr().String() != "203.0.113.5" {
		t.Fatalf("unexpected mapping %+v", mp)
	}
	if mp.External.Port() == 41641 {
		t.Fatal("conflicting port was not avoided")
	}
	if mp.Lease != 0 {
		t.Fatal("expected a permanent lease after error 725")
	}
	fr.mu.Lock()
	target := fr.mappings[fmt.Sprint(mp.External.Port())]
	fr.mu.Unlock()
	if !strings.HasSuffix(target, ":41641") || !strings.HasPrefix(target, "127.0.0.1") {
		t.Fatalf("mapping points to %q", target)
	}

	m.Close()
	fr.mu.Lock()
	defer fr.mu.Unlock()
	if len(fr.mappings) != 0 || len(fr.deleted) != 1 {
		t.Fatalf("mapping not released: %v %v", fr.mappings, fr.deleted)
	}
}
