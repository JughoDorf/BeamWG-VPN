package engine

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/jughodorf/beamwg-vpn/internal/magicsock"
	"github.com/jughodorf/beamwg-vpn/internal/netconf"
	"github.com/jughodorf/beamwg-vpn/internal/wgkey"
)

// PhoneConfig is everything needed to connect a phone with the AmneziaWG app.
type PhoneConfig struct {
	Key      string `json:"key"`
	Name     string `json:"name"`
	IP       string `json:"ip"`
	Endpoint string `json:"endpoint"`
	Source   string `json:"source"`
	Warning  string `json:"warning,omitempty"`
	// Config is the awg-quick configuration text encoded in the QR code.
	Config string `json:"config"`
	// QR is a PNG image of the QR code.
	QR []byte `json:"qr"`
}

// ClientConfig describes a stock AmneziaWG client of the hub.
type ClientConfig struct {
	PrivateKey wgkey.Key
	Address    netip.Addr
	Prefix     netip.Prefix
	MTU        int
	Obf        netconf.Obfuscation
	HubKey     wgkey.Key
	Endpoint   string
}

// Text renders the configuration in the awg-quick format understood by the
// AmneziaWG apps for Android, iOS, Windows and macOS.
func (c ClientConfig) Text() string {
	var b strings.Builder
	b.WriteString("[Interface]\n")
	fmt.Fprintf(&b, "PrivateKey = %s\n", c.PrivateKey)
	fmt.Fprintf(&b, "Address = %s\n", netip.PrefixFrom(c.Address, c.Prefix.Bits()))
	if c.MTU > 0 {
		fmt.Fprintf(&b, "MTU = %d\n", c.MTU)
	}
	for _, l := range c.Obf.ConfLines() {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	b.WriteString("\n[Peer]\n")
	fmt.Fprintf(&b, "PublicKey = %s\n", c.HubKey)
	fmt.Fprintf(&b, "AllowedIPs = %s\n", c.Prefix.Masked())
	fmt.Fprintf(&b, "Endpoint = %s\n", c.Endpoint)
	fmt.Fprintf(&b, "PersistentKeepalive = %d\n", netconf.Keepalive)
	return b.String()
}

// publicEndpointLocked picks the address phones should use to reach the
// hub, with the reason and an optional warning for the UI.
func (e *Engine) publicEndpointLocked() (ep, source, warning string) {
	port := e.sock.Port()
	if e.cfg.EndpointOverride != "" {
		return e.cfg.EndpointOverride, "manual", ""
	}
	if m := e.mapping; m != nil && m.External.IsValid() {
		if magicsock.IsPublic(m.External.Addr()) {
			// STUN shows where this computer's traffic really leaves for the
			// Internet. A different address means the router's own address
			// is not the way out: a VPN on the router or the computer, or
			// NAT at the provider. Replies to phones then leave from another
			// address and the mobile network drops them.
			var other netip.Addr
			for _, r := range e.reflexive {
				if r.Addr().Is4() {
					if r.Addr() == m.External.Addr() {
						other = netip.Addr{}
						break
					}
					other = r.Addr()
				}
			}
			if other.IsValid() {
				warning = fmt.Sprintf("Роутер открыл порт на адресе %s, но в интернет этот компьютер выходит с адреса %s. Обычно так бывает, когда включён VPN (на роутере или на компьютере) или провайдер делает свой NAT. Телефоны и компьютеры из интернета не смогут подключиться: исключите этот компьютер (или UDP-порт %d) из VPN, либо узнайте у провайдера о белом IP.", m.External.Addr(), other, port)
			}
			return m.External.String(), m.Method, warning
		}
		warning = fmt.Sprintf("Роутер открыл порт, но сам получил от провайдера внутренний адрес %s (двойной NAT / CGNAT). Телефоны из интернета не смогут подключиться — нужен белый IP или проброс порта на вышестоящем роутере.", m.External.Addr())
	}
	for _, r := range e.reflexive {
		if r.Addr().Is4() && slices.Contains(e.lan, netip.AddrPortFrom(r.Addr(), port)) {
			return r.String(), "public IP", warning
		}
	}
	for _, r := range e.reflexive {
		if r.Addr().Is4() {
			if warning == "" {
				warning = fmt.Sprintf("Не удалось открыть порт на роутере (UPnP/NAT-PMP недоступны). Телефон подключится, только если роутер пропускает входящие UDP-пакеты. Откройте на роутере UDP-порт %d → этот компьютер или укажите адрес вручную в настройках сети.", port)
			}
			return r.String(), "STUN", warning
		}
	}
	for _, l := range e.lan {
		if l.Addr().Is4() {
			return l.String(), "LAN", "Внешний адрес не определён: телефон сможет подключиться только из той же локальной сети (Wi-Fi)."
		}
	}
	return netip.AddrPortFrom(netip.IPv4Unspecified(), port).String(), "none", "Адрес компьютера не определён."
}

// AddPhone registers a new phone and returns its configuration.
func (e *Engine) AddPhone(name string) (*PhoneConfig, error) {
	if e.cfg.Role != RoleHub {
		return nil, errors.New("phones can only be added by the network owner")
	}
	priv, err := wgkey.NewPrivate()
	if err != nil {
		return nil, err
	}
	name = cleanName(name)
	if name == "?" {
		name = "Телефон"
	}
	e.mu.Lock()
	ip, err := netconf.AllocateAddr(e.cfg.Prefix, e.cfg.usedAddrs())
	if err != nil {
		e.mu.Unlock()
		return nil, err
	}
	m := &Member{Key: priv.Public(), Name: name, IP: ip, Kind: KindPhone, Added: time.Now(), PhoneKey: &priv}
	e.cfg.Members = append(e.cfg.Members, m)
	e.ensurePeerLocked(m)
	e.bumpDirLocked()
	pc, err := e.phoneConfigLocked(m)
	e.mu.Unlock()
	if err != nil {
		return nil, err
	}
	e.ipcSet(fmt.Sprintf("public_key=%s\nallowed_ip=%s/32\n", m.Key.Hex(), ip))
	e.updateRouter()
	e.save()
	e.logf("phone %q added as %s", name, ip)
	e.notifyStatus()
	return pc, nil
}

// PhoneConfig regenerates the configuration of an existing phone.
func (e *Engine) PhoneConfig(k wgkey.Key) (*PhoneConfig, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	m := e.cfg.member(k)
	if m == nil || m.Kind != KindPhone {
		return nil, errors.New("no such phone")
	}
	return e.phoneConfigLocked(m)
}

func (e *Engine) phoneConfigLocked(m *Member) (*PhoneConfig, error) {
	if m.PhoneKey == nil {
		return nil, errors.New("the private key of this phone is not stored; remove it and add it again")
	}
	ep, source, warning := e.publicEndpointLocked()
	cc := ClientConfig{
		PrivateKey: *m.PhoneKey,
		Address:    m.IP,
		Prefix:     e.cfg.Prefix,
		MTU:        e.cfg.MTU,
		Obf:        e.cfg.Obf,
		HubKey:     e.myKey,
		Endpoint:   ep,
	}
	text := cc.Text()
	png, err := qrcode.Encode(text, qrcode.Medium, 640)
	if err != nil {
		return nil, fmt.Errorf("QR code: %w", err)
	}
	return &PhoneConfig{
		Key: m.Key.String(), Name: m.Name, IP: m.IP.String(),
		Endpoint: ep, Source: source, Warning: warning,
		Config: text, QR: png,
	}, nil
}

// QRText renders a configuration as a QR code for terminals.
func QRText(text string) (string, error) {
	q, err := qrcode.New(text, qrcode.Low)
	if err != nil {
		return "", err
	}
	return q.ToSmallString(false), nil
}
