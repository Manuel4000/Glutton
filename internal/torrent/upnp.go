package torrent

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// upnpMap asks the home router (UPnP IGD) to forward port to this machine for
// both TCP and UDP, so peers and DHT nodes can connect in. Returns the external IP.
func upnpMap(ctx context.Context, port int) (string, error) {
	loc, err := ssdpDiscover(ctx)
	if err != nil {
		return "", err
	}
	ctrl, svc, err := igdControl(ctx, loc)
	if err != nil {
		return "", err
	}
	lu, _ := url.Parse(loc)
	c, err := net.Dial("udp", lu.Host)
	if err != nil {
		return "", err
	}
	local := c.LocalAddr().(*net.UDPAddr).IP.String()
	c.Close()
	for _, proto := range []string{"TCP", "UDP"} {
		args := fmt.Sprintf(`<NewRemoteHost></NewRemoteHost><NewExternalPort>%d</NewExternalPort><NewProtocol>%s</NewProtocol>`+
			`<NewInternalPort>%d</NewInternalPort><NewInternalClient>%s</NewInternalClient><NewEnabled>1</NewEnabled>`+
			`<NewPortMappingDescription>Glutton</NewPortMappingDescription><NewLeaseDuration>0</NewLeaseDuration>`, port, proto, port, local)
		if _, err := soap(ctx, ctrl, svc, "AddPortMapping", args); err != nil {
			return "", fmt.Errorf("router refused port mapping: %w", err)
		}
	}
	body, err := soap(ctx, ctrl, svc, "GetExternalIPAddress", "")
	if err != nil {
		return "", nil
	}
	if i := strings.Index(body, "<NewExternalIPAddress>"); i >= 0 {
		rest := body[i+len("<NewExternalIPAddress>"):]
		if j := strings.Index(rest, "<"); j >= 0 {
			return rest[:j], nil
		}
	}
	return "", nil
}

func ssdpDiscover(ctx context.Context) (string, error) {
	conn, err := net.ListenUDP("udp4", nil)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	dst := &net.UDPAddr{IP: net.IPv4(239, 255, 255, 250), Port: 1900}
	for _, st := range []string{"urn:schemas-upnp-org:device:InternetGatewayDevice:1", "urn:schemas-upnp-org:device:InternetGatewayDevice:2", "urn:schemas-upnp-org:service:WANIPConnection:1"} {
		msg := "M-SEARCH * HTTP/1.1\r\nHOST: 239.255.255.250:1900\r\nST: " + st + "\r\nMAN: \"ssdp:discover\"\r\nMX: 2\r\n\r\n"
		conn.WriteTo([]byte(msg), dst)
	}
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 4096)
	for {
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			return "", errors.New("no UPnP router found")
		}
		for _, line := range strings.Split(string(buf[:n]), "\r\n") {
			if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "location") {
				return strings.TrimSpace(v), nil
			}
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
	}
}

func igdControl(ctx context.Context, loc string) (string, string, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, loc, nil)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	type service struct {
		ServiceType string `xml:"serviceType"`
		ControlURL  string `xml:"controlURL"`
	}
	dec := xml.NewDecoder(io.LimitReader(resp.Body, 1<<20))
	base := loc
	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		switch se.Name.Local {
		case "URLBase":
			var s string
			if dec.DecodeElement(&s, &se) == nil && strings.TrimSpace(s) != "" {
				base = strings.TrimSpace(s)
			}
		case "service":
			var s service
			if dec.DecodeElement(&s, &se) != nil {
				continue
			}
			if strings.Contains(s.ServiceType, "WANIPConnection") || strings.Contains(s.ServiceType, "WANPPPConnection") {
				bu, _ := url.Parse(base)
				cu, err := bu.Parse(strings.TrimSpace(s.ControlURL))
				if err != nil {
					continue
				}
				return cu.String(), s.ServiceType, nil
			}
		}
	}
	return "", "", errors.New("router has no port-mapping service")
}

func soap(ctx context.Context, ctrl, svc, action, args string) (string, error) {
	body := `<?xml version="1.0"?><s:Envelope xmlns:s="http://schemas.xmlsoap.org/soap/envelope/" s:encodingStyle="http://schemas.xmlsoap.org/soap/encoding/"><s:Body>` +
		`<u:` + action + ` xmlns:u="` + svc + `">` + args + `</u:` + action + `></s:Body></s:Envelope>`
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ctrl, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", `text/xml; charset="utf-8"`)
	req.Header.Set("SOAPAction", `"`+svc+`#`+action+`"`)
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return string(b), nil
}
